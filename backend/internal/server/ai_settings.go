package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) handleAISettings(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	if r.URL.RawQuery != "" || r.ContentLength != 0 || !validAIClusterID(cluster) {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var out ai.PersonalSettings
	entry := contract.AuditEntry{ActorID: u.ID, ClusterID: cluster, Action: "eligibility.check"}
	err := ai.RunAudited(ctx, s.AI.Audit, entry, func(_ *contract.AuditEntry) error {
		var err error
		out, err = s.AI.SettingsForTarget(ctx, u, cluster, r.Header.Get("X-AI-Generation"), r.Header.Get("X-AI-Target"))
		if err != nil || len(out.Models) == 0 {
			return err
		}
		reviews, err := s.reviewedModels(ctx, cluster)
		if err != nil {
			return err
		}
		for i := range out.Models {
			m := &out.Models[i]
			for _, review := range reviews {
				if review.GrantID == m.GrantID && review.AssignmentID == m.AssignmentID && review.PolicyRev == m.PolicyRev {
					m.ReviewedEndpoint = review.Endpoint
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, out)
}

type aiConnectionTest struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	Revision    int64                      `json:"revision"`
}

func (s *Server) handleAIConnectionTest(w http.ResponseWriter, r *http.Request) {
	var req aiConnectionTest
	s.aiAudited(w, r, "connection.test", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		id := chi.URLParam(r, "id")
		if r.URL.RawQuery != "" || !validConnectionID(id) || req.Revision < 1 || req.OperationID == "" {
			return nil, errAIInvalid
		}
		if err := s.AI.Router.TestPersonalConnection(r.Context(), u.ID, id, req.Revision); err != nil {
			return nil, err
		}
		e.RouteID, e.RouteRev = id, req.Revision
		return map[string]bool{"ready": true}, nil
	})
}

type aiModelReader interface {
	SharedModels(context.Context) ([]contract.ModelSnapshot, error)
}

func (s *Server) handleAIModels(w http.ResponseWriter, r *http.Request) {
	if !s.aiAvailable(w) {
		return
	}
	reader, ok := s.AI.Store.(aiModelReader)
	if !ok || s.AI.Router == nil {
		aiUnavailable(w)
		return
	}
	rows, err := reader.SharedModels(r.Context())
	if err != nil {
		aiUnavailable(w)
		return
	}
	// Administration needs destination policy, not the caller's personal
	// eligibility check (which can involve live Kubernetes reads).
	reviews, err := s.reviewedModels(r.Context(), middleware.ClusterIDFromContext(r.Context()))
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, map[string]any{"gatewayOnly": s.AI.Router.GatewayOnly, "capabilities": rows, "reviewed": reviews})
}

type aiBudgetStore interface {
	ClusterBudgets(context.Context, string) ([]contract.Budget, error)
	CreateBudget(context.Context, contract.Budget) error
}

// Amounts are decimal strings on the wire to avoid rounding in browsers.
// The immutable window ID also correlates the audit attempt and result.
type aiBudgetWindow struct {
	ID         contract.PolicyOperationID `json:"id"`
	BindingID  string                     `json:"bindingId"`
	StartsAt   time.Time                  `json:"startsAt"`
	EndsAt     time.Time                  `json:"endsAt"`
	Calls      int64                      `json:"calls,string"`
	Bytes      int64                      `json:"bytes,string"`
	Tokens     int64                      `json:"tokens,string"`
	CostMicros *int64                     `json:"costMicros,string,omitempty"`
	Currency   string                     `json:"currency,omitempty"`
}

func (s *Server) handleAIBudgets(w http.ResponseWriter, r *http.Request) {
	if !s.aiAvailable(w) {
		return
	}
	store, ok := s.AI.Store.(aiBudgetStore)
	if !ok {
		aiUnavailable(w)
		return
	}
	ctx := r.Context()
	cluster := middleware.ClusterIDFromContext(ctx)
	if r.Method == http.MethodGet {
		p, err := s.AI.Store.Policies(ctx, cluster)
		if err != nil || p.ClusterID != cluster || p.BindingID == "" {
			aiUnavailable(w)
			return
		}
		windows, err := store.ClusterBudgets(ctx, p.BindingID)
		if err != nil {
			aiUnavailable(w)
			return
		}
		out := make([]aiBudgetWindow, 0, len(windows))
		for _, b := range windows {
			if b.BindingID == p.BindingID && b.ActorID == "" && b.RouteID == "" && b.AgentID == "" && b.Model == "" {
				out = append(out, aiBudgetWindow{ID: contract.PolicyOperationID(b.ID), BindingID: p.BindingID, StartsAt: b.StartsAt.UTC(), EndsAt: b.EndsAt.UTC(), Calls: b.Calls, Bytes: b.Bytes, Tokens: b.Tokens, CostMicros: b.CostMicros, Currency: b.Currency})
			}
		}
		httputil.WriteData(w, out)
		return
	}
	var req aiBudgetWindow
	s.aiAudited(w, r, "budget.create", &req, func(_ *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || req.ID == "" || req.BindingID == "" || req.StartsAt.IsZero() || !req.StartsAt.Before(req.EndsAt) || !req.EndsAt.After(time.Now()) ||
			req.Calls < 1 || req.Bytes < 1 || req.Tokens < 1 {
			return nil, errAIInvalid
		}
		p, err := s.AI.Store.Policies(ctx, cluster)
		if err != nil {
			return nil, err
		}
		if p.ClusterID != cluster || p.BindingID != req.BindingID {
			return nil, contract.ErrConflict
		}
		e.BindingID = p.BindingID
		b := contract.Budget{ID: string(req.ID), BindingID: p.BindingID, StartsAt: req.StartsAt, EndsAt: req.EndsAt, Calls: req.Calls, Bytes: req.Bytes, Tokens: req.Tokens, CostMicros: req.CostMicros, Currency: req.Currency}
		if err := store.CreateBudget(ctx, b); errors.Is(err, contract.ErrInvalidUsage) {
			return nil, errAIInvalid
		} else if err != nil {
			return nil, err
		}
		return req, nil
	})
}

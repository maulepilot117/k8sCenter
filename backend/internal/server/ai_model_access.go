package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

type modelChoiceStore interface {
	ListModelChoices(context.Context, string, string) ([]contract.ModelAccess, contract.ModelDefault, bool, error)
	SaveModelChoice(context.Context, *auth.User, string, contract.ModelAccess) (contract.ModelAccess, error)
	SetDefaultModel(context.Context, string, string, contract.ModelDefault) (contract.ModelDefault, error)
}

type modelAccessWrite struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	AccessID    string                     `json:"accessId,omitempty"`
	AccessRev   int64                      `json:"accessRev,omitempty"`
	RouteID     string                     `json:"routeId"`
	RouteRev    int64                      `json:"routeRev"`
	Model       string                     `json:"model"`
	Billing     string                     `json:"billing"`
	DataScope   string                     `json:"dataScope"`
	Audience    []string                   `json:"audience"`
}

type defaultModelWrite struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	Revision    *int64                     `json:"revision"`
	AccessID    string                     `json:"accessId"`
	AccessRev   int64                      `json:"accessRev"`
	RouteID     string                     `json:"routeId,omitempty"`
	RouteRev    int64                      `json:"routeRev,omitempty"`
}

// The public route is always the shared template. Never serialize internal
// policy pins, connection owners, personal routes or credential state.
type modelChoice struct {
	AccessID  string   `json:"accessId"`
	AccessRev int64    `json:"accessRev"`
	RouteID   string   `json:"routeId"`
	RouteRev  int64    `json:"routeRev"`
	Model     string   `json:"model"`
	Endpoint  string   `json:"endpoint"`
	Provider  string   `json:"provider"`
	Billing   string   `json:"billing"`
	DataScope string   `json:"dataScope"`
	Owned     bool     `json:"owned"`
	Audience  []string `json:"audience,omitempty"`
	NeedsKey  bool     `json:"needsKey,omitempty"`
}

func publicModelChoice(a contract.ModelAccess, c contract.Connection, actor string, selected bool) modelChoice {
	v := modelChoice{
		AccessID: a.ID, AccessRev: a.Revision, RouteID: c.ID, RouteRev: c.Revision,
		Model: a.Model, Endpoint: c.Endpoint, Provider: c.Kind,
		Billing: a.Billing, DataScope: a.DataScope, Owned: actor == a.OwnerID,
		NeedsKey: a.Billing == contract.PersonalKey && !selected,
	}
	if v.Owned {
		v.Audience = a.Audience
	}
	return v
}

func (s *Server) modelSession(ctx context.Context, u *auth.User, admin bool) (modelChoiceStore, error) {
	if s.AI.Router == nil || s.AI.Session == nil {
		return nil, contract.ErrDispatchUnavailable
	}
	db, ok := s.AI.Router.Store.(modelChoiceStore)
	if !ok {
		return nil, contract.ErrDispatchUnavailable
	}
	if u.Scope != "" || u.ID == "" || u.SessionID == "" {
		return nil, contract.ErrDispatchDenied
	}
	live, end, err := s.AI.Session(ctx, u.ID, u.SessionID)
	if err != nil {
		return nil, err
	}
	if live == nil || live.ID != u.ID || live.SessionID != u.SessionID || live.Scope != "" || live.SessionEpoch != u.SessionEpoch || !end.After(time.Now()) || admin && !auth.IsAdmin(live) {
		return nil, contract.ErrDispatchDenied
	}
	return db, nil
}

func (s *Server) handleAIModelChoices(w http.ResponseWriter, r *http.Request) {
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
	var out struct {
		Models           []modelChoice `json:"models"`
		DefaultRevision  int64         `json:"defaultRevision"`
		DefaultAccessID  string        `json:"defaultAccessId,omitempty"`
		DefaultAccessRev int64         `json:"defaultAccessRev,omitempty"`
		Governed         bool          `json:"governed"`
		GatewayOnly      bool          `json:"gatewayOnly"`
	}
	e := contract.AuditEntry{ActorID: u.ID, ClusterID: cluster, Action: "eligibility.check", Tool: "model.list"}
	err := ai.RunAudited(ctx, s.AI.Audit, e, func(e *contract.AuditEntry) error {
		db, err := s.modelSession(ctx, u, false)
		if err != nil {
			return err
		}
		router := s.AI.Router
		choices, d, governed, err := db.ListModelChoices(ctx, u.ID, cluster)
		if err != nil {
			return err
		}
		out.Governed, out.GatewayOnly, out.DefaultRevision = governed, router.GatewayOnly, d.Revision
		out.Models = make([]modelChoice, 0, len(choices))
		if governed || len(choices) == 0 {
			return nil
		}
		templates, err := router.Store.Connections(ctx, u.ID, true)
		if err != nil {
			return err
		}
		active := make(map[string]contract.Connection)
		for _, c := range templates {
			if approved, err := router.Prepare(c); err == nil && approved == c && c.Shared && !c.Revoked {
				active[c.ID] = c
			}
		}
		for _, a := range choices {
			c, ok := active[a.TemplateID]
			if !ok || a.Governed || a.ClusterID != cluster || c.Revision != a.TemplateRev || c.OwnerID != a.OwnerID || !ai.ValidChoiceModel(c.Kind, a.Model, a.Billing) {
				continue
			}
			selected := a.ID == d.AccessID && a.Revision == d.AccessRev
			if selected {
				out.DefaultAccessID, out.DefaultAccessRev = a.ID, a.Revision
			}
			out.Models = append(out.Models, publicModelChoice(a, c, u.ID, selected))
		}
		e.Verdict = "allow"
		return nil
	})
	if errors.Is(err, contract.ErrDispatchDenied) {
		httputil.WriteErrorWithReason(w, 403, "AI access denied", "export_denied", nil)
		return
	}
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, out)
}

func (s *Server) handleAIModelAccess(w http.ResponseWriter, r *http.Request) {
	var req modelAccessWrite
	s.aiAudited(w, r, "policy.replace", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || req.OperationID == "" || !validConnectionID(req.RouteID) || req.RouteRev < 1 ||
			req.AccessID == "" && req.AccessRev != 0 || req.AccessID != "" && (!validConnectionID(req.AccessID) || req.AccessRev < 1) ||
			req.Model == "" || len(req.Model) > 256 ||
			req.Billing != contract.PersonalKey && req.Billing != contract.SharedCredential || req.DataScope != contract.ModelChat && req.DataScope != contract.ModelSummaries {
			return nil, errAIInvalid
		}
		ctx := r.Context()
		db, err := s.modelSession(ctx, u, true)
		if err != nil {
			return nil, err
		}
		router := s.AI.Router
		c, err := router.Store.Connection(ctx, u.ID, req.RouteID, req.RouteRev)
		if err != nil {
			return nil, err
		}
		if !c.Shared || c.OwnerID != u.ID || c.Revoked || c.ID != req.RouteID || c.Revision != req.RouteRev {
			return nil, contract.ErrDispatchDenied
		}
		if approved, err := router.Prepare(c); err != nil || approved != c {
			return nil, ai.ErrModelTrust
		}
		if !ai.ValidChoiceModel(c.Kind, req.Model, req.Billing) {
			return nil, ai.ErrModelID
		}
		if c.HasCredential {
			key, err := router.Store.ConnectionCredential(ctx, u.ID, c)
			defer clear(key)
			if err != nil {
				return nil, err
			}
			if len(key) == 0 || bytes.Contains([]byte(req.Model), key) {
				return nil, ai.ErrModelID
			}
		}
		a, err := db.SaveModelChoice(ctx, u, e.ClusterID, contract.ModelAccess{
			ID: req.AccessID, Revision: req.AccessRev, RouteID: c.ID, RouteRev: c.Revision,
			Model: req.Model, Audience: req.Audience, DataScope: req.DataScope, Billing: req.Billing,
		})
		if err != nil {
			return nil, err
		}
		e.Verdict, e.RouteID, e.RouteRev, e.Target = "allow", c.ID, c.Revision, a.ID
		return publicModelChoice(a, c, u.ID, false), nil
	})
}

func (s *Server) handleAIDefaultModel(w http.ResponseWriter, r *http.Request) {
	var req defaultModelWrite
	s.aiAudited(w, r, "eligibility.check", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || req.OperationID == "" || req.Revision == nil || *req.Revision < 0 || !validConnectionID(req.AccessID) || req.AccessRev < 1 ||
			req.RouteID == "" && req.RouteRev != 0 || req.RouteID != "" && (!validConnectionID(req.RouteID) || req.RouteRev < 1) {
			return nil, errAIInvalid
		}
		ctx := r.Context()
		db, err := s.modelSession(ctx, u, false)
		if err != nil {
			return nil, err
		}
		d := contract.ModelDefault{Revision: *req.Revision, AccessID: req.AccessID, AccessRev: req.AccessRev, RouteID: req.RouteID, RouteRev: req.RouteRev}
		if err := s.AI.CheckDefaultModel(ctx, u, e.ClusterID, d); err != nil {
			return nil, err
		}
		saved, err := db.SetDefaultModel(ctx, u.ID, e.ClusterID, d)
		if err != nil {
			return nil, err
		}
		e.Verdict, e.Target = "allow", saved.AccessID
		return map[string]int64{"revision": saved.Revision}, nil
	})
}

type accessTransitionStore interface {
	PreviewAccessTransition(context.Context, string, string, contract.AccessTransitionRequest, contract.TransitionChecks) (contract.AccessTransitionPreview, error)
	ApplyAccessTransition(context.Context, string, string, contract.AccessTransitionApply, contract.TransitionChecks) (contract.AccessTransitionResult, error)
	ListAccessTransitions(context.Context, string) ([]contract.AccessTransitionMarker, error)
}

func (s *Server) reviewedModels(ctx context.Context, cluster string) ([]contract.AccessTransitionMarker, error) {
	db, ok := s.AI.Store.(accessTransitionStore)
	if !ok {
		return nil, nil
	}
	return db.ListAccessTransitions(ctx, cluster)
}

func (s *Server) transitionSession(r *http.Request, u *auth.User, req contract.AccessTransitionRequest) (accessTransitionStore, error) {
	if r.URL.RawQuery != "" || !validConnectionID(req.GrantID) || req.AssignmentID != "" && !validConnectionID(req.AssignmentID) {
		return nil, errAIInvalid
	}
	db, err := s.modelSession(r.Context(), u, true)
	if err != nil {
		return nil, err
	}
	transitions, ok := db.(accessTransitionStore)
	if !ok {
		return nil, contract.ErrDispatchUnavailable
	}
	return transitions, nil
}

func (s *Server) handleAITransitionPreview(w http.ResponseWriter, r *http.Request) {
	var req contract.AccessTransitionRequest
	s.aiAudited(w, r, "eligibility.check", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		db, err := s.transitionSession(r, u, req)
		if err != nil {
			return nil, err
		}
		preview, err := db.PreviewAccessTransition(r.Context(), u.ID, e.ClusterID, req, s.AI.Agents.TransitionChecks())
		if err != nil {
			return nil, err
		}
		e.Verdict, e.Target, e.RouteID, e.RouteRev = "allow", req.GrantID, preview.Before.RouteID, preview.RouteRev
		return preview, nil
	})
}

func (s *Server) handleAITransitionApply(w http.ResponseWriter, r *http.Request) {
	var req contract.AccessTransitionApply
	s.aiAudited(w, r, "policy.replace", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if req.OperationID == "" || req.PolicyRev < 1 || req.RouteRev < 1 || req.Digest == "" || req.ExpiresAt.IsZero() || req.Confirmed == nil {
			return nil, errAIInvalid
		}
		db, err := s.transitionSession(r, u, req.AccessTransitionRequest)
		if err != nil {
			return nil, err
		}
		result, err := db.ApplyAccessTransition(r.Context(), u.ID, e.ClusterID, req, s.AI.Agents.TransitionChecks())
		if err != nil {
			return nil, err
		}
		e.Verdict, e.Target, e.RouteRev = "allow", req.GrantID, req.RouteRev
		return result, nil
	})
}

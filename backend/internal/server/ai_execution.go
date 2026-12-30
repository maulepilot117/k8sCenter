package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

type aiExecutionRequest struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	Digest      string                     `json:"digest"`
}

// Repeat the same access-token check as the authenticated route at each
// policy boundary, including between objects. Never persist the bearer token.
type executionPolicy struct {
	server *Server
	token  string
}

func (p executionPolicy) PlanDecision(ctx context.Context, u *auth.User, cluster, generation, grant, assignment string) (contract.Decision, contract.WorkloadConstraints, error) {
	current, err := p.liveUser(ctx, u)
	if err != nil {
		return contract.Decision{}, contract.WorkloadConstraints{}, err
	}
	return p.server.AI.PlanDecision(ctx, current, cluster, generation, grant, assignment)
}

// ScaleScope is consulted before claiming an approval and immediately before
// writing. Disabling new scale approvals leaves operation receipts readable.
func (p executionPolicy) ScaleScope(ctx context.Context, u *auth.User, plan contract.Plan) (change.Scope, error) {
	live, err := p.liveUser(ctx, u)
	if err != nil {
		return change.Scope{}, err
	}
	q := plan.Scope
	return p.server.currentScaleScope(ctx, live, q.ClusterID, q.InvestigationID, plan.ConversationJobID, plan.OperationID, plan.ConversationRevision)
}

func (p executionPolicy) liveUser(ctx context.Context, u *auth.User) (*auth.User, error) {
	if p.server.TokenValidator == nil || p.server.AI == nil || p.server.AI.Session == nil {
		return nil, contract.ErrDispatchUnavailable
	}
	_, live, err := p.server.TokenValidator.Validate(ctx, p.token)
	if errors.Is(err, auth.ErrSessionCheckUnavailable) {
		return nil, contract.ErrDispatchUnavailable
	}
	if err != nil || live == nil || u == nil || live.ID != u.ID || live.SessionID == "" || live.SessionID != u.SessionID || live.Scope != "" || live.KubernetesUsername != u.KubernetesUsername || !slices.Equal(live.KubernetesGroups, u.KubernetesGroups) {
		return nil, contract.ErrDispatchDenied
	}
	current, end, err := p.server.AI.Session(ctx, live.ID, live.SessionID)
	if err != nil {
		return nil, err
	}
	if current == nil || !end.After(time.Now()) || current.ID != live.ID || current.SessionID != live.SessionID ||
		current.SessionEpoch != live.SessionEpoch || current.Provider != live.Provider || current.Scope != "" ||
		current.KubernetesUsername != live.KubernetesUsername || !slices.Equal(current.KubernetesGroups, live.KubernetesGroups) {
		return nil, contract.ErrDispatchDenied
	}
	return current, nil
}

func (s *Server) aiExecutor(r *http.Request, cluster string) (*change.Executor, error) {
	store, ok := s.AI.Store.(change.ApprovalStore)
	if !ok || !s.ChangesService.Available() || s.TokenValidator == nil {
		return nil, contract.ErrDispatchUnavailable
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return &change.Executor{Store: store, Clients: k8s.SingleWriteClients{ClusterClients: s.AI.Clients}, ClusterID: cluster,
		Policy: executionPolicy{s, token}, Changes: s.ChangesService, Audit: s.auditAIItem}, nil
}

func (s *Server) handleAIPlanApproval(w http.ResponseWriter, r *http.Request) {
	var in aiExecutionRequest
	s.aiAudited(w, r, "plan.approve", &in, func(u *auth.User, entry *contract.AuditEntry) (any, error) {
		planID := chi.URLParam(r, "id")
		op, err := uuid.Parse(string(in.OperationID))
		digest, decodeErr := hex.DecodeString(in.Digest)
		if err != nil || op.Version() != 4 || op.Variant() != uuid.RFC4122 || !validConnectionID(planID) || r.URL.RawQuery != "" ||
			decodeErr != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != in.Digest {
			return nil, errAIInvalid
		}
		if u.Scope != "" || u.SessionID == "" {
			return nil, contract.ErrDispatchDenied
		}
		entry.ApproverID = u.ID
		exec, err := s.aiExecutor(r, entry.ClusterID)
		if err != nil {
			return nil, err
		}
		exec.OperationID = op
		id, err := exec.Approve(r.Context(), u, planID, in.Digest)
		if id != uuid.Nil {
			// A consumed approval can have a partial or unknown result. The client
			// already knows its operation ID even if this response is lost.
			entry.Verdict = "allow"
			if err != nil {
				entry.Outcome = "uncertain"
			}
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"operationId": id.String()}, nil
	})
}

func (s *Server) handleAIOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	id := chi.URLParam(r, "id")
	if !validConnectionID(id) || !validAIClusterID(cluster) || r.ContentLength != 0 || r.URL.RawQuery != "" {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	exec, err := s.aiExecutor(r, cluster)
	if err != nil {
		aiUnavailable(w)
		return
	}
	op, err := exec.Operation(r.Context(), u, id)
	switch {
	case err == nil:
		httputil.WriteData(w, op)
	case errors.Is(err, contract.ErrConflict), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "AI operation not found", "operation_not_found", nil)
	default:
		aiUnavailable(w)
	}
}

func (s *Server) auditAIItem(ctx context.Context, u *auth.User, p contract.Plan, item *contract.OperationItem, run func() error) error {
	index := slices.IndexFunc(p.Items, func(i contract.PlanItem) bool { return i.OperationID == item.OperationID })
	if index < 0 {
		return contract.ErrConflict
	}
	q := p.Scope
	entry := contract.AuditEntry{ActorID: u.ID, ApproverID: u.ID, OperationID: item.OperationID, Action: "plan.execute", ClusterID: q.ClusterID, BindingID: q.BindingID,
		AgentID: q.AgentID, AgentRev: q.AgentRev, PolicyRev: q.PolicyRev, RouteID: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(q.RouteID))), RouteRev: q.RouteRev,
		Model: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(q.Model))), Target: p.Items[index].Target}
	return ai.RunAudited(ctx, s.AI.Audit, entry, func(e *contract.AuditEntry) error {
		err := run()
		switch {
		case errors.Is(err, contract.ErrDispatchDenied):
			e.Verdict, e.Outcome = "deny", "denied"
		case item.Status == "uncertain":
			e.Verdict, e.Outcome = "allow", "uncertain"
		case item.Status == "diverged":
			e.Verdict, e.Outcome = "allow", "conflict"
		case item.Status == "succeeded":
			e.Verdict = "allow"
		}
		return err
	})
}

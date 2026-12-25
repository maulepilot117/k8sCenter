package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type aiPlanRequest struct {
	OperationID  contract.PolicyOperationID `json:"operationId"`
	GrantID      string                     `json:"grantId"`
	AssignmentID string                     `json:"assignmentId,omitempty"`
	Generation   string                     `json:"generation"`
	YAML         string                     `json:"yaml"`
}

type planWriter interface {
	SavePlan(context.Context, contract.Plan) (contract.Plan, error)
}

func (s *Server) handleAIPlan(w http.ResponseWriter, r *http.Request) {
	var in aiPlanRequest
	s.aiAudited(w, r, "plan.preview", &in, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || in.OperationID == "" || in.Generation == "" || !validConnectionID(in.GrantID) || in.AssignmentID != "" && !validConnectionID(in.AssignmentID) ||
			len(in.YAML) == 0 || len(in.YAML) > change.MaxInput {
			return nil, errAIInvalid
		}
		if u.Scope != "" || u.SessionID == "" {
			return nil, contract.ErrDispatchDenied
		}
		ctx := r.Context()
		d, c, err := s.AI.PlanDecision(ctx, u, e.ClusterID, in.Generation, in.GrantID, in.AssignmentID)
		if err != nil {
			return nil, err
		}
		if !d.Allowed {
			return nil, contract.ErrDispatchDenied
		}
		store, ok := s.AI.Store.(planWriter)
		if !ok {
			return nil, contract.ErrDispatchUnavailable
		}
		e.AgentID, e.AgentRev, e.PolicyRev, e.BindingID = d.Scope.AgentID, d.Scope.AgentRev, d.Scope.PolicyRev, d.Scope.BindingID
		e.RouteID = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(d.Scope.RouteID)))
		e.RouteRev = d.Scope.RouteRev
		e.Model = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(d.Scope.Model)))
		planner := change.Planner{Clients: s.AI.Clients}
		if (!s.ChangesService.Available() || s.AI.Session == nil) && d.Level == 3 {
			d.Level = 2
		}
		p, err := planner.Preview(ctx, change.Scope{Decision: d, Constraints: c, GrantID: in.GrantID, OperationID: string(in.OperationID)}, []byte(in.YAML))
		if errors.Is(err, change.ErrInvalid) {
			return nil, errAIInvalid
		}
		if err != nil {
			return nil, err
		}
		var targets []string
		for _, item := range p.Items {
			targets = append(targets, item.Target)
		}
		e.Target = strings.Join(targets, ",")
		p, err = store.SavePlan(ctx, p)
		if err != nil {
			return nil, err
		}
		e.Verdict = "allow"
		return aiPlanResponse(p), nil
	})
}

// Never serialize the internal grant, session, or raw policy selectors.
func aiPlanResponse(p contract.Plan) map[string]any {
	return map[string]any{"id": p.ID, "operationId": p.OperationID, "revision": p.Revision, "digest": p.Digest,
		"clusterId": p.Scope.ClusterID, "generation": p.Scope.Generation, "agentId": p.Scope.AgentID, "agentRev": p.Scope.AgentRev,
		"policyRev": p.Scope.PolicyRev, "createdAt": p.CreatedAt, "expiresAt": p.ExpiresAt, "advisory": p.Advisory,
		"approvalEligible": p.ApprovalEligible, "items": p.Items, "observations": p.Observations, "predictions": p.Predictions}
}

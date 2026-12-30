package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type aiPlanRequest struct {
	OperationID    contract.PolicyOperationID `json:"operationId"`
	GrantID        string                     `json:"grantId"`
	AssignmentID   string                     `json:"assignmentId,omitempty"`
	Generation     string                     `json:"generation"`
	ExpectedTarget json.RawMessage            `json:"expectedTarget,omitempty"`
	YAML           string                     `json:"yaml"`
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
		// Only standalone drafts omit the pin. Explicit null must not opt out.
		var expected string
		if in.ExpectedTarget != nil {
			if json.Unmarshal(in.ExpectedTarget, &expected) != nil {
				return nil, errAIInvalid
			}
			_, _, _, uid, kind := ai.NativeTarget(expected)
			if uid == "" || uid == "absent" || (kind != "Deployment" && kind != "Service") {
				return nil, errAIInvalid
			}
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
		if expected != "" && !slices.Contains(d.Scope.Targets, expected) {
			return nil, contract.ErrConflict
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
		// A Service may be authorized but missing from a Deployment-only draft.
		if expected != "" && !slices.ContainsFunc(p.Items, func(item contract.PlanItem) bool {
			return !item.ExpectedAbsence && item.Target+"/"+item.UID == expected
		}) {
			return nil, contract.ErrConflict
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

type aiScaleRequest struct {
	ThreadRevision int64                      `json:"threadRevision"`
	OperationID    contract.PolicyOperationID `json:"operationId"`
	JobID          string                     `json:"jobId"`
	Draft          *change.ScaleDraft         `json:"draft"`
}

func (s *Server) currentScaleScope(ctx context.Context, u *auth.User, cluster, id, job, op string, revision int64) (change.Scope, error) {
	d, limits, grant, err := s.AI.Investigations.ScaleDecision(ctx, u, cluster, id, job, revision)
	if err != nil {
		return change.Scope{}, err
	}
	if s.Config.AI.DisableScaleApproval || !s.ChangesService.Available() || s.TokenValidator == nil || s.AI.Session == nil {
		d.Level = 2
	}
	return change.Scope{Decision: d, Constraints: limits, GrantID: grant, ConversationJobID: job, ConversationRevision: revision, OperationID: op}, nil
}

func sameScaleScope(scope change.Scope, p contract.Plan) bool {
	return (!p.ApprovalEligible || scope.Decision.Level == 3 && p.ScaleLevel == 3) &&
		scope.GrantID == p.GrantID && contract.SameScope(scope.Decision.Scope, p.Scope) && slices.Equal(scope.Decision.Scope.Groups, p.Scope.Groups)
}

func (s *Server) checkScaleSource(ctx context.Context, u *auth.User, p contract.Plan) error {
	fresh, err := s.currentScaleScope(ctx, u, p.Scope.ClusterID, p.Scope.InvestigationID, p.ConversationJobID, p.OperationID, p.ConversationRevision)
	if err != nil {
		return err
	}
	if !sameScaleScope(fresh, p) {
		return contract.ErrConflict
	}
	return nil
}

func (s *Server) handleAIScalePreview(w http.ResponseWriter, r *http.Request) {
	var in aiScaleRequest
	s.aiAudited(w, r, "plan.preview", &in, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		id := chi.URLParam(r, "id")
		if r.URL.RawQuery != "" || !validConnectionID(id) || !validConnectionID(in.JobID) || in.ThreadRevision < 1 || in.OperationID == "" || in.Draft == nil || in.Draft.Replicas < 0 {
			return nil, errAIInvalid
		}
		store, ok := s.AI.Store.(planWriter)
		if !ok || s.AI.Clients == nil {
			return nil, contract.ErrDispatchUnavailable
		}
		ctx := r.Context()
		scope, err := s.currentScaleScope(ctx, u, e.ClusterID, id, in.JobID, string(in.OperationID), in.ThreadRevision)
		if err != nil {
			return nil, err
		}
		q := scope.Decision.Scope
		e.AgentID, e.AgentRev, e.PolicyRev, e.BindingID = q.AgentID, q.AgentRev, q.PolicyRev, q.BindingID
		e.Target = q.ContextTarget
		planner := change.Planner{Clients: s.AI.Clients}
		p, err := planner.PreviewScale(ctx, scope, *in.Draft)
		if errors.Is(err, change.ErrInvalid) {
			return nil, errAIInvalid
		}
		if err != nil {
			return nil, err
		}
		if err = s.checkScaleSource(ctx, u, p); err != nil {
			return nil, err
		}
		saved, err := store.SavePlan(ctx, p)
		if err != nil {
			return nil, err
		}
		e.Verdict = "allow"
		return aiPlanResponse(saved), nil
	})
}

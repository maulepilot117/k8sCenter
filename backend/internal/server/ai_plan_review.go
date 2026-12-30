package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type planReviewStore interface {
	ReviewPlan(context.Context, string, string, string, string) (contract.Plan, error)
	RejectPlan(context.Context, string, string, string, string, string) error
}

// Only disclose a review or rollout after both audit records are durable.
func (s *Server) aiAuditedRead(ctx context.Context, actor, cluster, tool, id string, read func() error) error {
	entry := contract.AuditEntry{ActorID: actor, ClusterID: cluster, Action: "eligibility.check", Tool: tool, Target: id}
	return ai.RunAudited(ctx, s.AI.Audit, entry, func(e *contract.AuditEntry) error {
		err := read()
		switch {
		case err == nil:
			e.Verdict = "allow"
		case errors.Is(err, contract.ErrDispatchDenied):
			e.Verdict, e.Outcome = "deny", "denied"
		}
		return err
	})
}

func (s *Server) handleAIPlanRead(w http.ResponseWriter, r *http.Request) {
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
	store, ok := s.AI.Store.(planReviewStore)
	if !ok {
		aiUnavailable(w)
		return
	}
	ctx := r.Context()
	var p contract.Plan
	err := s.aiAuditedRead(ctx, u.ID, cluster, "plan.read", id, func() error {
		var err error
		p, err = store.ReviewPlan(ctx, u.ID, u.SessionID, cluster, id)
		if err != nil {
			return err
		}
		if err = s.authorizePlanRead(r, u, p); err != nil {
			return err
		}
		// Never hold the database lock during Kubernetes calls. Another tab
		// may have rejected or consumed the plan while reads were in flight.
		fresh, err := store.ReviewPlan(ctx, u.ID, u.SessionID, cluster, id)
		if err != nil {
			return err
		}
		if fresh.ID != p.ID || fresh.Revision != p.Revision || fresh.Digest != p.Digest {
			return contract.ErrConflict
		}
		return nil
	})
	switch {
	case err == nil:
		httputil.WriteData(w, aiPlanResponse(p))
	case errors.Is(err, contract.ErrConflict), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "AI plan not found", "plan_not_found", nil)
	default:
		aiUnavailable(w)
	}
}

// A saved review includes live object metadata and dependency evidence.
// Repeat the impersonated reads without issuing any write or dry run.
func (s *Server) authorizePlanRead(r *http.Request, u *auth.User, p contract.Plan) error {
	ctx := r.Context()
	q := p.Scope
	if u.Scope != "" || u.KubernetesUsername == "" || u.ID != p.Initiator || u.ID != q.ActorID || u.SessionID != q.SessionID || !slices.Equal(u.KubernetesGroups, q.Groups) {
		return contract.ErrDispatchDenied
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	policy := executionPolicy{s, token}
	if p.ConversationJobID != "" {
		if len(p.Items) != 1 || p.Items[0].Scale == nil || p.Items[0].Verb != "scale" {
			return contract.ErrDispatchDenied
		}
		scope, err := s.currentScaleScope(ctx, u, q.ClusterID, q.InvestigationID, p.ConversationJobID, p.OperationID, p.ConversationRevision)
		if err != nil {
			return err
		}
		if !sameScaleScope(scope, p) {
			return contract.ErrConflict
		}
		planner := change.Planner{Clients: s.AI.Clients}
		if err := planner.CheckScale(ctx, scope, p.Items[0]); err != nil {
			return err
		}
		return s.checkScaleSource(ctx, u, p)
	}
	decision := func() (contract.Decision, error) {
		d, _, err := policy.PlanDecision(ctx, u, q.ClusterID, q.Generation, p.GrantID, q.AssignmentID)
		if err != nil {
			return contract.Decision{}, err
		}
		if !d.Allowed || d.Level < 2 || p.ApprovalEligible && d.Level != 3 || !contract.SameScope(d.Scope, q) {
			return contract.Decision{}, contract.ErrDispatchDenied
		}
		return d, nil
	}
	d, err := decision()
	if err != nil {
		return err
	}
	dyn, err := s.AI.Clients.DynamicClientForCluster(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || dyn == nil {
		return contract.ErrDispatchUnavailable
	}
	// Check again after client lookup so a replacement cannot receive a read.
	current, err := s.AI.Clients.TargetSchemaFor(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || current == nil || current.ClusterID != q.ClusterID || current.Generation != q.Generation {
		return contract.ErrConflict
	}
	for _, item := range p.Items {
		uid := item.UID
		if item.ExpectedAbsence {
			uid = "absent"
		}
		pin := item.Target + "/" + uid
		resource, ns, name, _, kind := ai.NativeTarget(pin)
		if !slices.Contains(q.Targets, pin) || (kind != "Deployment" && kind != "Service") {
			return contract.ErrDispatchDenied
		}
		live, err := dyn.Resource(resource).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if item.ExpectedAbsence && apierrors.IsNotFound(err) {
			continue
		}
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return contract.ErrDispatchDenied
		}
		if apierrors.IsNotFound(err) {
			return contract.ErrConflict
		}
		if err != nil || live == nil {
			return contract.ErrDispatchUnavailable
		}
		if item.ExpectedAbsence || live.GetKind() != kind || live.GetAPIVersion() != resource.GroupVersion().String() ||
			live.GetNamespace() != ns || live.GetName() != name || string(live.GetUID()) != uid || live.GetResourceVersion() != item.ResourceVersion {
			return contract.ErrConflict
		}
		if observation := native.PreviewDependencies(ctx, d, dyn, live); observation != "" && !slices.Contains(p.Observations, observation) {
			return contract.ErrConflict
		}
	}
	if !p.ExpiresAt.After(time.Now()) {
		return contract.ErrConflict
	}
	// Session membership, registration or policy may have changed while
	// reading the workload and its dependencies.
	_, err = decision()
	return err
}

func (s *Server) handleAIPlanReject(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Digest string `json:"digest"`
	}
	s.aiAudited(w, r, "plan.preview", &in, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		e.Tool = "reject"
		id := chi.URLParam(r, "id")
		digest, err := hex.DecodeString(in.Digest)
		if !validConnectionID(id) || r.URL.RawQuery != "" || err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != in.Digest {
			return nil, errAIInvalid
		}
		e.Target = id
		store, ok := s.AI.Store.(planReviewStore)
		if !ok {
			return nil, contract.ErrDispatchUnavailable
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		current, err := (executionPolicy{s, token}).liveUser(r.Context(), u)
		if err != nil {
			return nil, err
		}
		if err := store.RejectPlan(r.Context(), current.ID, current.SessionID, e.ClusterID, id, in.Digest); err != nil {
			return nil, err
		}
		e.Verdict = "allow"
		return map[string]string{"id": id, "status": "rejected"}, nil
	})
}

package ai

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type WorkloadChoice struct {
	GrantID      string                       `json:"grantId"`
	AssignmentID string                       `json:"assignmentId,omitempty"`
	Model        string                       `json:"model"`
	Level        int                          `json:"level"`
	Workload     contract.WorkloadConstraints `json:"workload"`
}
type WorkloadOptions struct {
	Generation string           `json:"generation"`
	Choices    []WorkloadChoice `json:"choices"`
	Incomplete bool             `json:"incomplete"`
}

// Workloads is separate from model discovery. An absent object can be a
// preview target but must never become a readable source for an agent.
func (a *Service) Workloads(ctx context.Context, u *auth.User, cluster string) (WorkloadOptions, error) {
	var zero WorkloadOptions
	if u == nil || u.Scope != "" || u.ID == "" || u.SessionID == "" || u.KubernetesUsername == "" {
		return zero, contract.ErrDispatchDenied
	}
	p, err := a.Store.Policies(ctx, cluster)
	if err != nil {
		return zero, err
	}
	if p.ClusterID != cluster || p.BindingID == "" || !ValidPolicies(p) {
		return zero, contract.ErrConflict
	}
	out := WorkloadOptions{Generation: p.Generation, Choices: []WorkloadChoice{}}
	subject := contract.Scope{ActorID: u.ID, Groups: u.KubernetesGroups}
	checks := 32
	var scopes []contract.Scope
	var earliest time.Time
grants:
	for _, g := range p.Grants {
		if g.Workload == nil || !slices.ContainsFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" && matchesSubject(r, subject) }) {
			continue
		}
		choices := g.Assignments
		if choices == nil {
			choices = []contract.Assignment{{AgentID: g.AgentID}}
		}
		for _, assignment := range choices {
			if assignment.AgentID != "deployment" {
				continue
			}
			if checks == 0 {
				out.Incomplete = true
				break grants
			}
			checks--
			d, c, err := a.PlanDecision(ctx, u, cluster, p.Generation, g.ID, assignment.ID)
			if errors.Is(err, contract.ErrDispatchDenied) {
				continue
			}
			if err != nil {
				return zero, err
			}
			if !d.Allowed {
				continue
			}
			q := d.Scope
			if q.BindingID != p.BindingID || q.PolicyRev != p.Revision {
				return zero, contract.ErrConflict
			}
			dyn, err := a.Clients.DynamicClientForCluster(ctx, cluster, u.KubernetesUsername, u.KubernetesGroups)
			if err != nil || dyn == nil {
				return zero, contract.ErrDispatchUnavailable
			}
			if ok, err := a.checkRegistration(ctx, u, q); err != nil || !ok {
				return zero, contract.ErrConflict
			}
			deployment, service := false, false
			for _, raw := range q.Targets {
				t, ok := parseTarget(raw)
				if !ok || t.gvr.Resource != "deployments" && t.gvr.Resource != "services" {
					continue
				}
				obj, err := dyn.Resource(t.gvr).Namespace(t.namespace).Get(ctx, t.name, metav1.GetOptions{})
				if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
					continue
				}
				if err != nil && !apierrors.IsNotFound(err) {
					return zero, contract.ErrDispatchUnavailable
				}
				match := apierrors.IsNotFound(err) && t.uid == "absent" || err == nil && obj != nil && t.uid != "absent" && string(obj.GetUID()) == t.uid && obj.GetName() == t.name && obj.GetNamespace() == t.namespace
				if t.gvr.Resource == "deployments" {
					deployment = match
				} else {
					service = match
				}
			}
			if !deployment {
				continue
			}
			if !service {
				c.Service = ""
			}
			if earliest.IsZero() || q.ExpiresAt.Before(earliest) {
				earliest = q.ExpiresAt
			}
			out.Choices = append(out.Choices, WorkloadChoice{GrantID: g.ID, AssignmentID: assignment.ID, Model: q.Model, Level: d.Level, Workload: c})
			scopes = append(scopes, q)
		}
	}
	// Agent and destination revocations are independent of policy revisions.
	// Reauthorize all choices after the last impersonated GET.
	for i, choice := range out.Choices {
		d, _, err := a.PlanDecision(ctx, u, cluster, p.Generation, choice.GrantID, choice.AssignmentID)
		if err != nil {
			return zero, err
		}
		if !d.Allowed || d.Level != choice.Level || !contract.SameScope(d.Scope, scopes[i]) || !earliest.After(time.Now()) {
			return zero, contract.ErrConflict
		}
	}
	return out, nil
}

// ScaleDecision derives the maximum human approval level from the completed
// investigation. It never changes the model's read scope or registered tools.
func (i *Investigations) ScaleDecision(ctx context.Context, u *auth.User, cluster, id, job string, revision int64) (contract.Decision, contract.WorkloadConstraints, string, error) {
	var limits contract.WorkloadConstraints
	if i == nil || i.svc == nil || i.store == nil || i.Session == nil {
		return denied(), limits, "", contract.ErrDispatchUnavailable
	}
	v, err := i.Detail(ctx, u, cluster, id)
	if err != nil || revision < 1 || v.ScalePreview != revision || job != v.JobID {
		return denied(), limits, "", contract.ErrDispatchDenied
	}
	live, _, err := i.live(ctx, u.ID, u.SessionID)
	if err != nil {
		return denied(), limits, "", err
	}
	if !sameReadIdentity(live, u) {
		return denied(), limits, "", contract.ErrDispatchDenied
	}
	source := v.scaleSource
	q := source.Scope
	q.Groups = slices.Clone(live.KubernetesGroups)
	// Simple access relies on the user's live Kubernetes permissions and
	// explicit approval. A governed workload also needs a level-three grant.
	level := 3
	if q.AccessID != "" {
		if source.Grant != "" || i.svc.RecheckRead(ctx, live, q) != nil {
			return denied(), limits, "", contract.ErrDispatchDenied
		}
	} else {
		d, c, err := i.svc.PlanDecision(ctx, live, cluster, q.Generation, source.Grant, q.AssignmentID)
		if err != nil {
			return denied(), limits, "", err
		}
		a := d.Scope
		if !d.Allowed || d.Level < 2 || a.PolicyRev != q.PolicyRev || a.BindingID != q.BindingID || a.AgentID != q.AgentID || a.AgentRev != q.AgentRev ||
			a.RouteID != q.RouteID || a.RouteRev != q.RouteRev || a.Model != q.Model || !slices.Contains(a.Targets, q.ContextTarget) {
			return denied(), limits, "", contract.ErrDispatchDenied
		}
		limits = c
		level = d.Level
		q.Targets = []string{q.ContextTarget}
		q.Namespaces = []string{c.Namespace}
		if a.ExpiresAt.Before(q.ExpiresAt) {
			q.ExpiresAt = a.ExpiresAt
		}
	}
	return contract.Decision{Allowed: true, Scope: q, Level: level}, limits, source.Grant, nil
}

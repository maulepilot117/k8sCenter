package change

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	apps "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	autoscaling "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	kjson "sigs.k8s.io/json"
)

// ScaleDraft is the entire user-supplied operation. No target or manifest
// from a suggestion participates in selecting the live Deployment.
type ScaleDraft struct {
	Replicas int32 `json:"replicas"`
}

func (d *ScaleDraft) UnmarshalJSON(data []byte) error {
	var input struct {
		Replicas *int32 `json:"replicas"`
	}
	violations, err := kjson.UnmarshalStrict(data, &input)
	if err != nil || len(violations) != 0 || input.Replicas == nil || *input.Replicas < 0 {
		return ErrInvalid
	}
	d.Replicas = *input.Replicas
	return nil
}

type scaleSnapshot struct {
	client    kubernetes.Interface
	live      autoscaling.Scale
	ownership string
}

// scaleAccess is shared by preview and saved review. It never sends an update.
func (p *Planner) scaleAccess(ctx context.Context, s Scope, desired int32) (scaleSnapshot, error) {
	var out scaleSnapshot
	if desired < 0 {
		return out, ErrInvalid
	}
	u, ok := auth.UserFromContext(ctx)
	d := s.Decision
	q := d.Scope
	_, ns, name, uid, kind := ai.NativeTarget(q.ContextTarget)
	if !ok || u == nil || u.Scope != "" || u.ID == "" || u.ID != q.ActorID || u.KubernetesUsername == "" || !slices.Equal(q.Groups, u.KubernetesGroups) ||
		u.SessionID == "" || u.SessionID != q.SessionID || !d.Allowed || q.InvestigationID == "" || s.ConversationJobID == "" || s.ConversationRevision < 1 ||
		q.ClusterID == "" || q.Generation == "" || q.BindingID == "" || q.PolicyRev < 1 || q.RouteID == "" || q.RouteRev < 1 || q.Model == "" || !q.ExpiresAt.After(time.Now()) ||
		kind != "Deployment" || uid == "absent" || len(q.Targets) != 1 || q.Targets[0] != q.ContextTarget || !slices.Contains(q.Namespaces, ns) {
		return out, contract.ErrDispatchDenied
	}
	if s.GrantID == "" {
		if !q.ModelRead() || q.ReadPrincipal != u.KubernetesUsername || (d.Level != 2 && d.Level != 3) {
			return out, contract.ErrDispatchDenied
		}
	} else if q.AccessID != "" || q.AccessRev != 0 || q.AgentID != "deployment" || q.AgentRev < 1 || d.Level < 2 || d.Level > 3 ||
		s.Constraints.Namespace != ns || s.Constraints.Deployment != name || s.Constraints.MaxReplicas < 1 || desired > s.Constraints.MaxReplicas {
		return out, contract.ErrDispatchDenied
	}
	if p.Clients == nil {
		return out, contract.ErrDispatchUnavailable
	}
	client, err := p.Clients.ClientForCluster(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || client == nil {
		return out, contract.ErrDispatchUnavailable
	}
	target, err := p.Clients.TargetSchemaFor(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || target == nil {
		return out, contract.ErrDispatchUnavailable
	}
	if target.ClusterID != q.ClusterID || target.Generation != q.Generation {
		return out, contract.ErrConflict
	}
	for _, verb := range []string{"get", "update"} {
		attrs := &authv1.ResourceAttributes{Namespace: ns, Group: "apps", Version: "v1", Resource: "deployments", Name: name, Subresource: "scale", Verb: verb}
		access, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attrs}}, metav1.CreateOptions{})
		if err != nil || access == nil || access.Status.EvaluationError != "" {
			return out, contract.ErrDispatchUnavailable
		}
		if !access.Status.Allowed || access.Status.Denied {
			return out, contract.ErrDispatchDenied
		}
	}
	deps := client.AppsV1().Deployments(ns)
	dep, err := deps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return out, readError(err)
	}
	if dep == nil || dep.Name != name || dep.Namespace != ns || string(dep.UID) != uid || dep.ResourceVersion == "" || dep.Spec.Replicas == nil {
		return out, contract.ErrConflict
	}
	live, err := deps.GetScale(ctx, name, metav1.GetOptions{})
	if err != nil {
		return out, readError(err)
	}
	if live == nil || live.Name != name || live.Namespace != ns || live.UID != dep.UID || live.ResourceVersion != dep.ResourceVersion || live.Spec.Replicas != *dep.Spec.Replicas || live.Spec.Replicas < 0 {
		return out, contract.ErrConflict
	}
	// Retain only the concurrency preconditions and count, never metadata or status.
	out.live = autoscaling.Scale{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: live.UID, ResourceVersion: live.ResourceVersion}, Spec: live.Spec}
	out.client = client
	out.ownership = scaleOwnership(ctx, client, dep)
	if ctx.Err() != nil || !q.ExpiresAt.After(time.Now()) {
		return scaleSnapshot{}, contract.ErrDispatchDenied
	}
	return out, nil
}

func scaleOwnership(ctx context.Context, client kubernetes.Interface, dep *apps.Deployment) string {
	if len(dep.OwnerReferences) != 0 || len(dep.Finalizers) != 0 || dep.DeletionTimestamp != nil ||
		dep.Labels["app.kubernetes.io/managed-by"] != "" || dep.Annotations["meta.helm.sh/release-name"] != "" ||
		dep.Annotations["argocd.argoproj.io/tracking-id"] != "" {
		return "unknown"
	}
	for _, field := range dep.ManagedFields {
		if field.Operation == metav1.ManagedFieldsOperationApply {
			return "unknown"
		}
	}
	// A truncated list cannot establish absence. Keep the review advisory.
	list, err := client.AutoscalingV2().HorizontalPodAutoscalers(dep.Namespace).List(ctx, metav1.ListOptions{Limit: 100})
	if err != nil || list == nil {
		return "unknown"
	}
	for _, h := range list.Items {
		ref := h.Spec.ScaleTargetRef
		if ref.Kind == "Deployment" && ref.Name == dep.Name {
			return "autoscaled"
		}
	}
	if list.Continue != "" {
		return "unknown"
	}
	return "unmanaged"
}

func (p *Planner) CheckScale(ctx context.Context, s Scope, item contract.PlanItem) error {
	if item.Verb != "scale" || item.Scale == nil || item.ExpectedAbsence || item.Target+"/"+item.UID != s.Decision.Scope.ContextTarget {
		return contract.ErrConflict
	}
	snapshot, err := p.scaleAccess(ctx, s, item.Scale.Desired)
	if err != nil {
		return err
	}
	if item.ResourceVersion != snapshot.live.ResourceVersion || item.Scale.Current != snapshot.live.Spec.Replicas || item.Ownership != snapshot.ownership {
		return contract.ErrConflict
	}
	return nil
}

// Only a level-three decision and a successful dry run permit approval.
func (p *Planner) PreviewScale(ctx context.Context, s Scope, draft ScaleDraft) (Plan, error) {
	snapshot, err := p.scaleAccess(ctx, s, draft.Replicas)
	if err != nil {
		return Plan{}, err
	}
	q := s.Decision.Scope
	scale := snapshot.live
	item := Item{
		Verb: "scale", Target: strings.TrimSuffix(q.ContextTarget, "/"+string(scale.UID)),
		UID: string(scale.UID), ResourceVersion: scale.ResourceVersion, Ownership: snapshot.ownership,
		Scale: &contract.ScaleChange{Current: scale.Spec.Replicas, Desired: draft.Replicas},
		Risks: []string{"Changing replica count can interrupt service or increase resource usage."},
	}
	item.Request, _ = json.Marshal(draft)
	item.Diff, _ = json.Marshal(struct {
		Spec ScaleDraft `json:"spec"`
	}{draft})
	if draft.Replicas == 0 {
		item.Risks = append(item.Risks, "Scaling to zero removes all replicas.")
	}
	if item.Ownership == "unmanaged" {
		scale.Spec.Replicas = draft.Replicas
		admitted, err := snapshot.client.AppsV1().Deployments(scale.Namespace).UpdateScale(ctx, scale.Name, &scale, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict})
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			return Plan{}, ErrInvalid
		}
		if err != nil {
			return Plan{}, readError(err)
		}
		if admitted == nil || admitted.UID != scale.UID || admitted.Name != scale.Name || admitted.Namespace != scale.Namespace || admitted.Spec.Replicas != draft.Replicas {
			return Plan{}, ErrInvalid
		}
		item.DryRun, _ = json.Marshal(ScaleDraft{Replicas: admitted.Spec.Replicas})
	} else {
		item.Risks = append(item.Risks, "Controller ownership is active or uncertain. No dry run was attempted.")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !q.ExpiresAt.After(now) {
		return Plan{}, contract.ErrDispatchDenied
	}
	plan := Plan{
		ID: uuid.NewString(), CreatedAt: now, ScaleLevel: s.Decision.Level,
		OperationID: s.OperationID, ConversationJobID: s.ConversationJobID, ConversationRevision: s.ConversationRevision,
		Initiator: q.ActorID, GrantID: s.GrantID, Revision: 1, Scope: q,
		ExpiresAt: now.Add(5 * time.Minute), Items: []Item{item}, Advisory: item.DryRun == nil,
		Observations: []string{item.Target + " was observed at version " + item.ResourceVersion + "."},
		Predictions:  []string{"The Deployment may add or remove Pods to reach the desired replica count."},
	}
	if q.ExpiresAt.Before(plan.ExpiresAt) {
		plan.ExpiresAt = q.ExpiresAt
	}
	plan.ApprovalEligible = !plan.Advisory && plan.ScaleLevel == 3
	plan.Items[0].OperationID = uuid.NewString()
	plan.Digest, err = contract.ScaleDigest(plan)
	if err != nil {
		return Plan{}, ErrInvalid
	}
	return plan, nil
}

// ScaleScope resolves the original conversation and live authorization. An
// executor configured only for workload bundles cannot approve a scale.
type scalePolicy interface {
	ScaleScope(context.Context, *auth.User, Plan) (Scope, error)
}

func (e *Executor) recheckScale(ctx context.Context, p Plan, s Scope) error {
	fresh, err := (&Planner{Clients: e.Clients}).PreviewScale(ctx, s, ScaleDraft{Replicas: p.Items[0].Scale.Desired})
	if err != nil {
		return err
	}
	// Rebuilding must never extend the original five-minute review window.
	if !fresh.ApprovalEligible || p.ExpiresAt.After(fresh.ExpiresAt) || !p.ExpiresAt.After(time.Now()) {
		return contract.ErrConflict
	}
	fresh.ExpiresAt = p.ExpiresAt
	digest, err := contract.ScaleDigest(fresh)
	if err != nil || digest != p.Digest {
		return contract.ErrConflict
	}
	return nil
}

// Keep the parent Deployment identity in the change receipt. Only the
// autoscaling/v1 representation goes to the scale subresource.
func scaleTarget(item Item) (*unstructured.Unstructured, error) {
	_, ns, name, uid, kind := ai.NativeTarget(item.Target + "/" + item.UID)
	if kind != "Deployment" || uid == "" || uid == "absent" || item.ResourceVersion == "" || item.Scale == nil || item.ExpectedAbsence {
		return nil, ErrInvalid
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": name, "namespace": ns, "uid": uid, "resourceVersion": item.ResourceVersion},
		"spec":     map[string]any{"replicas": int64(item.Scale.Desired)},
	}}
	return obj, nil
}

package change

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// canaryTarget is only composed by the guarded disposable launch fixture.
// A recorded simulation or an ordinary monitor cannot supply this authority.
type canaryTarget struct {
	Clients k8s.ClusterClients
	Changes interface {
		Available() bool
		TrackedApply(context.Context, changes.TrackedApplyRequest, changes.ApplyFunc) (*changes.TrackedApplyResult, error)
	}
	// Metrics resolves trusted event evidence pinned to this Deployment revision.
	// Service degradation is distinct from Kubernetes rollout readiness.
	Metrics func(context.Context, remediation.Permit, *appsv1.Deployment, string) (remediation.Observation, error)
}

var _ remediation.Target = canaryTarget{}

func (c canaryTarget) canaryRegistration(ctx context.Context, p remediation.Permit) error {
	if c.Clients == nil || ctx.Err() != nil || p.ClusterID == "" || p.Generation == "" || len(validation.IsDNS1123Label(p.Rule.IdentityID)) != 0 {
		return contract.ErrDispatchDenied
	}
	target, err := c.Clients.TargetSchemaFor(ctx, p.ClusterID, "kubecenter-monitor:"+p.Rule.IdentityID, nil)
	if err != nil || target == nil || target.ClusterID != p.ClusterID || target.Generation != p.Generation {
		return contract.ErrConflict
	}
	return nil
}

func (c canaryTarget) canaryDeployment(ctx context.Context, p remediation.Permit) (*appsv1.Deployment, error) {
	r := p.Rule
	if r.UID == "" || len(validation.IsDNS1123Label(r.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(r.Name)) != 0 || c.canaryRegistration(ctx, p) != nil {
		return nil, contract.ErrDispatchDenied
	}
	typed, err := c.Clients.ClientForCluster(ctx, p.ClusterID, "kubecenter-monitor:"+r.IdentityID, nil)
	if err != nil || typed == nil {
		return nil, contract.ErrDispatchUnavailable
	}
	d, err := typed.AppsV1().Deployments(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil || d == nil || d.Namespace != r.Namespace || d.Name != r.Name || string(d.UID) != r.UID || d.ResourceVersion == "" || d.Generation < 1 ||
		d.DeletionTimestamp != nil || d.Spec.Paused || d.Spec.Replicas == nil || len(d.OwnerReferences) > 0 || len(d.Finalizers) > 0 {
		return nil, contract.ErrConflict
	}
	for _, field := range d.ManagedFields {
		if field.Operation == metav1.ManagedFieldsOperationApply {
			return nil, contract.ErrConflict
		}
	}
	// HPAs do not own their targets via ownerReferences. Check every entry,
	// including targets expressed with an older Deployment API version.
	hpas, err := typed.AutoscalingV2().HorizontalPodAutoscalers(r.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, contract.ErrDispatchUnavailable
	}
	if err := validateCanaryHPAs(ctx, hpas, r.Name); err != nil {
		return nil, err
	}
	return d, nil
}

// Keep a single fresh read per check. Paging would extend the gap between
// the ownership snapshot and the guarded write. A prefix never proves absence.
func validateCanaryHPAs(ctx context.Context, hpas *autoscalingv2.HorizontalPodAutoscalerList, name string) error {
	if hpas == nil || hpas.Continue != "" || (hpas.RemainingItemCount != nil && *hpas.RemainingItemCount != 0) {
		return contract.ErrDispatchUnavailable
	}
	for i := range hpas.Items {
		ref := &hpas.Items[i].Spec.ScaleTargetRef
		if ref.Name == "" || ref.Kind == "" {
			return contract.ErrDispatchUnavailable
		}
		if ref.Name == name && strings.EqualFold(ref.Kind, "Deployment") {
			return contract.ErrConflict
		}
	}
	if ctx.Err() != nil {
		return contract.ErrDispatchUnavailable
	}
	return nil
}

func canaryReady(d *appsv1.Deployment, baseline int32) (bool, error) {
	s, n := d.Status, *d.Spec.Replicas
	if baseline < 1 || n < baseline || s.ObservedGeneration > d.Generation || s.ObservedGeneration < d.Generation-1 ||
		s.Replicas < baseline || s.Replicas > n || s.UpdatedReplicas != s.Replicas || s.ReadyReplicas < baseline ||
		s.ReadyReplicas > s.Replicas || s.AvailableReplicas < baseline || s.AvailableReplicas > s.ReadyReplicas ||
		s.UnavailableReplicas < 0 || s.UnavailableReplicas > n-s.AvailableReplicas ||
		s.TerminatingReplicas != nil && *s.TerminatingReplicas != 0 {
		return false, contract.ErrConflict
	}
	var available corev1.ConditionStatus
	for _, condition := range s.Conditions {
		switch condition.Type {
		case appsv1.DeploymentAvailable:
			available = condition.Status
		case appsv1.DeploymentProgressing:
			if condition.Status != corev1.ConditionTrue {
				return false, contract.ErrConflict
			}
		case appsv1.DeploymentReplicaFailure:
			if condition.Status != corev1.ConditionFalse {
				return false, contract.ErrConflict
			}
		}
	}
	// Available may briefly be False as the new pod starts. An absent or
	// unknown condition cannot establish that this is normal progress.
	if available != corev1.ConditionTrue && available != corev1.ConditionFalse {
		return false, contract.ErrConflict
	}
	return available == corev1.ConditionTrue && s.ObservedGeneration == d.Generation && s.AvailableReplicas == n, nil
}

func (c canaryTarget) Observe(ctx context.Context, p remediation.Permit, event string) (remediation.Sample, error) {
	var zero remediation.Sample
	if event == "" || c.Metrics == nil {
		return zero, contract.ErrDispatchUnavailable
	}
	d, err := c.canaryDeployment(ctx, p)
	if err != nil {
		return zero, err
	}
	if ready, err := canaryReady(d, *d.Spec.Replicas); err != nil || !ready {
		return zero, contract.ErrConflict
	}
	o, err := c.Metrics(ctx, p, d.DeepCopy(), event)
	if err != nil || o.UID != string(d.UID) || o.ResourceVersion != d.ResourceVersion || o.CPUPercent == nil || o.Attempts == nil || o.ActiveOperations == nil || o.LastAttemptAt != nil {
		return zero, contract.ErrConflict
	}
	// Live reads supply ownership and replica count. Reject contradictory evidence.
	if (o.Controller != "" && o.Controller != "none") || (o.Replicas != nil && *o.Replicas != int(*d.Spec.Replicas)) {
		return zero, contract.ErrConflict
	}
	// Snapshot scalar values so a subsequent refresh cannot mutate our baseline.
	o.Replicas = new(int(*d.Spec.Replicas))
	o.Controller = "none"
	o.CPUPercent, o.Attempts, o.ActiveOperations = new(*o.CPUPercent), new(*o.Attempts), new(*o.ActiveOperations)
	return remediation.Sample{ObservationID: event, Observation: o, Generation: d.Generation}, nil
}

func (c canaryTarget) Scale(ctx context.Context, p remediation.Permit, s remediation.Sample, n int, check, fence func(context.Context) error) error {
	id, err := uuid.Parse(p.OperationID)
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != p.OperationID || check == nil || fence == nil ||
		!p.Approved || !p.Disposable || p.Level != 4 || p.Rule.MaxAttempts != 1 || c.Changes == nil || !c.Changes.Available() {
		return contract.ErrDispatchDenied
	}
	now := time.Now()
	verdict := remediation.Evaluate(p.Rule, s.Observation, now)
	if !remediation.ValidScenario(p.Rule.Limits, s.Observation, now) || verdict.Outcome != "eligible" || verdict.TargetReplicas != n {
		return contract.ErrConflict
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": p.Rule.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": s.Observation.ResourceVersion},
		{"op": "test", "path": "/spec/replicas", "value": *s.Observation.Replicas},
		{"op": "replace", "path": "/spec/replicas", "value": n},
	})
	if err != nil {
		return contract.ErrDispatchUnavailable
	}
	// Bind the digest to the reviewed target and event as well as the patch.
	raw, err := json.Marshal(struct {
		Permit remediation.Permit
		Sample remediation.Sample
		Patch  json.RawMessage
	}{p, s, patch})
	if err != nil {
		return contract.ErrDispatchUnavailable
	}
	user := "kubecenter-monitor:" + p.Rule.IdentityID
	doc := &unstructured.Unstructured{}
	doc.SetAPIVersion("apps/v1")
	doc.SetKind("Deployment")
	doc.SetName(p.Rule.Name)
	doc.SetNamespace(p.Rule.Namespace)
	req := changes.TrackedApplyRequest{
		OperationID: id, User: &auth.User{ID: p.OwnerID, Username: user, KubernetesUsername: user},
		ClusterID: p.ClusterID, ClusterGen: p.Generation, RawBody: raw, Docs: []*unstructured.Unstructured{doc},
	}
	var called, recorded bool
	result, err := c.Changes.TrackedApply(ctx, req, func(observe changes.ApplyObserverFunc) changes.TrackedApplyOutcome {
		if called || observe == nil {
			return changes.TrackedApplyOutcome{Stopped: contract.ErrConflict}
		}
		called = true
		obs := changes.ApplyObservation{
			Group: "apps", Version: "v1", Resource: "deployments", Kind: "Deployment",
			Name: p.Rule.Name, Namespace: p.Rule.Namespace, UID: p.Rule.UID, Action: changes.ActionConfigured,
		}
		if class := c.patchCanary(ctx, p, s, n, patch, check, fence); class != "" {
			obs.Action, obs.Error, obs.ErrorClass = changes.ActionFailed, "canary scale unconfirmed", class
		}
		stop := observe(obs)
		recorded = stop == nil && obs.Action == changes.ActionConfigured
		return changes.TrackedApplyOutcome{Attempted: []changes.ApplyObservation{obs}, Stopped: stop}
	})
	if err != nil || !recorded || result == nil || result.Tracking.Replayed || result.Tracking.State != store.ReceiptApplied ||
		result.Tracking.OperationID != p.OperationID || result.Tracking.ClusterID != p.ClusterID || result.Tracking.ClusterGeneration != p.Generation ||
		result.Tracking.RecordedThrough != 1 || len(result.Results) != 1 || result.Results[0].Action != changes.ActionConfigured || result.Results[0].UID != p.Rule.UID {
		return contract.ErrDispatchUnavailable
	}
	return nil
}

// patchCanary returns the receipt error class, empty on confirmed success.
// Only an attempted PATCH can have an indeterminate outcome.
func (c canaryTarget) patchCanary(ctx context.Context, p remediation.Permit, s remediation.Sample, n int, patch []byte, check, fence func(context.Context) error) string {
	fresh, err := c.Observe(ctx, p, s.ObservationID)
	if err != nil || !reflect.DeepEqual(s, fresh) {
		return changes.ErrorClassConflict
	}
	clients := k8s.SingleWriteClients{ClusterClients: c.Clients}
	dyn, err := clients.DynamicClientForCluster(ctx, p.ClusterID, "kubecenter-monitor:"+p.Rule.IdentityID, nil)
	if err != nil || dyn == nil {
		return changes.ErrorClassOther
	}
	if check(ctx) != nil {
		return changes.ErrorClassForbidden
	}
	// A new HPA does not change the Deployment revision. Check ownership
	// after the blocking authority calls as well as during observation.
	d, err := c.canaryDeployment(ctx, p)
	if err != nil || d.ResourceVersion != s.Observation.ResourceVersion || d.Generation != s.Generation ||
		c.canaryRegistration(ctx, p) != nil || ctx.Err() != nil {
		return changes.ErrorClassConflict
	}
	if v := remediation.Evaluate(p.Rule, fresh.Observation, time.Now()); v.Outcome != "eligible" || v.TargetReplicas != n {
		return changes.ErrorClassConflict
	}
	resource := dyn.Resource(appsv1.SchemeGroupVersion.WithResource("deployments")).Namespace(p.Rule.Namespace)
	if fence(ctx) != nil {
		return changes.ErrorClassForbidden
	}
	out, err := resource.Patch(k8s.WithSingleWrite(ctx), p.Rule.Name, types.JSONPatchType, patch, metav1.PatchOptions{}, "scale")
	if err != nil {
		return changes.ClassifyAPIError(err)
	}
	if out == nil || out.GetKind() != "Scale" || out.GetAPIVersion() != "autoscaling/v1" || out.GetNamespace() != p.Rule.Namespace ||
		out.GetName() != p.Rule.Name || string(out.GetUID()) != p.Rule.UID || out.GetResourceVersion() == "" || out.GetResourceVersion() == s.Observation.ResourceVersion {
		return changes.ErrorClassIndeterminate
	}
	replicas, found, err := unstructured.NestedInt64(out.Object, "spec", "replicas")
	if err != nil || !found || replicas != int64(n) {
		return changes.ErrorClassIndeterminate
	}
	return ""
}

func (c canaryTarget) Healthy(ctx context.Context, p remediation.Permit, s remediation.Sample, n int) (bool, error) {
	d, err := c.canaryDeployment(ctx, p)
	if err != nil {
		return false, err
	}
	if d.Generation != s.Generation+1 || d.ResourceVersion == s.Observation.ResourceVersion || int(*d.Spec.Replicas) != n ||
		s.Observation.Replicas == nil || s.Observation.UID != string(d.UID) || c.canaryRegistration(ctx, p) != nil {
		return false, contract.ErrConflict
	}
	return canaryReady(d, int32(*s.Observation.Replicas))
}

package change

import (
	"context"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type RolloutVerification struct {
	OperationID string             `json:"operationId"`
	Items       []VerificationItem `json:"items"`
}

// Keep zero replica counts distinct from observations that were never made.
// Never forward controller messages, object identifiers or raw API errors.
type VerificationItem struct {
	OperationID        string `json:"operationId"`
	Status             string `json:"status"`
	Generation         *int64 `json:"generation,omitempty"`
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
	DesiredReplicas    *int32 `json:"desiredReplicas,omitempty"`
	AvailableReplicas  *int32 `json:"availableReplicas,omitempty"`
}

// VerifyRollout takes one read-only snapshot. Execution history remains
// authoritative even if the live object has changed or disappeared.
func (e *Executor) VerifyRollout(ctx context.Context, u *auth.User, id string) (RolloutVerification, error) {
	var zero RolloutVerification
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := e.approvalIdentity(ctx, u); err != nil {
		return zero, err
	}
	op, err := e.Store.ApprovalOperation(ctx, u.ID, e.ClusterID, id)
	if err != nil {
		return zero, err
	}
	if op.ID != id || op.ClusterID != e.ClusterID || op.Generation == "" || len(op.Items) < 1 || len(op.Items) > 2 {
		return zero, contract.ErrConflict
	}
	p, err := e.Store.ApprovalPlan(ctx, u.ID, e.ClusterID, op.PlanID, "")
	if err != nil {
		return zero, err
	}
	if p.ID != op.PlanID || p.Scope.Generation != op.Generation || p.Advisory || !p.ApprovalEligible || len(p.Items) != len(op.Items) {
		return zero, contract.ErrConflict
	}
	for i, v := range op.Items {
		if v.OperationID == "" || v.OperationID != p.Items[i].OperationID {
			return zero, contract.ErrConflict
		}
	}

	s, err := e.currentDecision(ctx, u, p)
	if err != nil {
		return zero, err
	}
	var dyn dynamic.Interface
	out := RolloutVerification{OperationID: id}
	for i, v := range op.Items {
		if v.Status == "succeeded" && dyn == nil {
			dyn, err = e.Clients.DynamicClientForCluster(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
			if err != nil || dyn == nil {
				return zero, contract.ErrDispatchUnavailable
			}
		}
		target, err := e.Clients.TargetSchemaFor(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
		if err != nil || target == nil || target.ClusterID != e.ClusterID || target.Generation != op.Generation {
			return zero, contract.ErrConflict
		}
		item := e.verifyItemSnapshot(ctx, dyn, p, s, p.Items[i], v)
		// Discard observations if access changed during a GET. The same check
		// authorizes the next item, which uses its own impersonated GET.
		s, err = e.currentDecision(ctx, u, p)
		if err != nil {
			return zero, err
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (e *Executor) verifyItemSnapshot(ctx context.Context, dyn dynamic.Interface, p Plan, s Scope, item Item, v contract.OperationItem) VerificationItem {
	out := VerificationItem{OperationID: v.OperationID, Status: "uncertain"}
	switch v.Status {
	case "failed", "skipped":
		out.Status = v.Status
		return out
	case "diverged":
		out.Status = "drifted"
		return out
	case "succeeded":
		if v.UID == "" || v.ReceiptID != v.OperationID {
			return out
		}
	default:
		return out
	}
	_, ref := e.verifiedReceipt(ctx, p, item, v.UID)
	if ref == nil {
		return out
	}
	if ref.Kind == "Deployment" && !slices.Contains(p.Scope.Fields, "status") {
		out.Status = "unknown"
		return out
	}
	group := ref.Group
	if group == "" {
		group = "core"
	}
	key := group + "/" + ref.Version + "/" + ref.Resource + "/" + ref.Namespace + "/" + ref.Name
	pin := item.UID
	if item.ExpectedAbsence {
		pin = "absent"
	}
	if item.Target != key || !slices.Contains(p.Scope.Targets, key+"/"+pin) || !slices.Contains(p.Scope.Namespaces, ref.Namespace) {
		return out
	}
	gvr := schema.GroupVersionResource{Group: ref.Group, Version: ref.Version, Resource: ref.Resource}
	live, err := dyn.Resource(gvr).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		out.Status = "drifted"
	case err != nil || live == nil || live.GetUID() == "":
		out.Status = "unknown"
	case string(live.GetUID()) != v.UID || !matchesAdmission(item, live, s.Constraints):
		out.Status = "drifted"
	case ref.Kind == "Service":
		// A ClusterIP Service has no rollout. Only its identity and admitted
		// configuration are verified, never endpoint readiness or connectivity.
		out.Status = "healthy"
	default:
		return rolloutSnapshot(v.OperationID, live)
	}
	return out
}

func rolloutSnapshot(id string, live *unstructured.Unstructured) VerificationItem {
	out := VerificationItem{OperationID: id, Status: "unknown"}
	var dep appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, &dep); err != nil || dep.Generation < 1 || dep.Spec.Replicas == nil {
		return out
	}
	st := dep.Status
	if st.ObservedGeneration < 0 || st.ObservedGeneration > dep.Generation || st.AvailableReplicas < 0 || st.UpdatedReplicas < 0 || st.Replicas < 0 {
		return out
	}
	out.Generation = &dep.Generation
	out.ObservedGeneration = &st.ObservedGeneration
	out.DesiredReplicas = dep.Spec.Replicas
	out.AvailableReplicas = &st.AvailableReplicas
	out.Status = "progressing"
	if st.ObservedGeneration < dep.Generation {
		return out
	}
	for _, c := range st.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" ||
			c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue {
			out.Status = "failed"
			return out
		}
	}
	// Old replicas can still be available while new Pods are unready.
	desired := *dep.Spec.Replicas
	if st.UpdatedReplicas == desired && st.Replicas == desired && st.AvailableReplicas == desired && st.UnavailableReplicas == 0 {
		out.Status = "healthy"
	}
	return out
}

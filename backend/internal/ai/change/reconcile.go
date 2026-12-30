package change

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Operation never resumes a bundle. An interrupted attempt may have a
// durable receipt but no final AI record. Resolve that evidence for this
// response only, without racing a still-running writer or changing history.
func (e *Executor) Operation(ctx context.Context, u *auth.User, id string) (contract.Operation, error) {
	var zero contract.Operation
	if err := e.approvalIdentity(ctx, u); err != nil {
		return zero, err
	}
	op, err := e.Store.ApprovalOperation(ctx, u.ID, e.ClusterID, id)
	if err != nil {
		return zero, err
	}
	target, err := e.Clients.TargetSchemaFor(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || target == nil || target.ClusterID != e.ClusterID || op.ClusterID != e.ClusterID || target.Generation != op.Generation || op.ID != id {
		return zero, contract.ErrConflict
	}
	for i, v := range op.Items {
		if v.Status != "running" && v.Status != "uncertain" && v.Status != "pending" {
			continue
		}
		p, err := e.Store.ApprovalPlan(ctx, u.ID, e.ClusterID, op.PlanID, "")
		if errors.Is(err, contract.ErrConflict) {
			// A writer could have started between the first read and expiry.
			// Only pending items in a fresh snapshot can now be skipped.
			fresh, err := e.Store.ApprovalOperation(ctx, u.ID, e.ClusterID, id)
			if err != nil {
				return zero, err
			}
			target, err := e.Clients.TargetSchemaFor(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
			if err != nil || target == nil || target.ClusterID != e.ClusterID || target.Generation != op.Generation ||
				fresh.ID != id || fresh.ClusterID != e.ClusterID || fresh.Generation != op.Generation || fresh.PlanID != op.PlanID {
				return zero, contract.ErrConflict
			}
			op = fresh
			for j, item := range op.Items {
				switch item.Status {
				case "running":
					op.Items[j].Status = "uncertain"
				case "pending":
					op.Items[j].Status = "skipped"
				}
			}
			return op, nil
		}
		if err != nil {
			return zero, err
		}
		if p.ID != op.PlanID || p.Scope.Generation != op.Generation || i >= len(p.Items) || p.Items[i].OperationID != v.OperationID {
			return zero, contract.ErrConflict
		}
		if v.Status == "pending" || v.ReceiptID == "" || v.ReceiptID != v.OperationID {
			return op, nil
		}
		s, err := e.currentDecision(ctx, u, p)
		if err != nil && p.ScaleLevel != 0 {
			// A disabled execution switch must not hide a durable receipt.
			// Without current permission, never infer success from live state.
			op.Items[i].Status = "uncertain"
			return op, nil
		}
		if err != nil {
			return zero, err
		}
		dyn, err := e.Clients.DynamicClientForCluster(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
		if err != nil || dyn == nil {
			return zero, contract.ErrDispatchUnavailable
		}
		target, err = e.Clients.TargetSchemaFor(ctx, e.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
		if err != nil || target == nil || target.ClusterID != e.ClusterID || target.Generation != op.Generation {
			return zero, contract.ErrConflict
		}
		status, uid := e.checkReceipt(ctx, p, p.Items[i], s.Constraints, dyn, v.UID)
		if status == "succeeded" && v.UID == "" {
			// A receipt proves the write, not the admission comparison.
			// A later correction can make a divergent object match.
			// The writer may still be finalizing, so leave pending items alone.
			op.Items[i].Status = "uncertain"
			return op, nil
		}
		if status != "running" {
			op.Items[i].Status = status
			if uid != "" {
				op.Items[i].UID = uid
			}
			if status == "failed" {
				for j := i + 1; j < len(op.Items); j++ {
					if op.Items[j].Status == "pending" {
						op.Items[j].Status = "skipped"
					}
				}
			}
		}
		break
	}
	return op, nil
}

// The receipt must prove which mutation returned this UID. In particular,
// observing a matching name, selector or spec after a timeout proves nothing.
func (e *Executor) verifiedReceipt(ctx context.Context, p Plan, item Item, expectedUID string) (string, *store.ReceiptObject) {
	id, err := uuid.Parse(item.OperationID)
	if err != nil {
		return "uncertain", nil
	}
	r, err := e.Changes.Get(ctx, id)
	if err != nil || r == nil || r.ID != id || r.OwnerID != p.Initiator || r.ClusterID != p.Scope.ClusterID || r.ClusterGeneration != p.Scope.Generation ||
		r.ContentDigest != fmt.Sprintf("sha256:%x", sha256.Sum256(item.Request)) || r.DocumentCount != 1 || r.Force || r.RepairOf != nil {
		return "uncertain", nil
	}
	if r.State == store.ReceiptApplying {
		return "running", nil
	}
	if len(r.Objects) != 1 {
		return "uncertain", nil
	}
	var obj *unstructured.Unstructured
	if item.Verb == "scale" {
		obj, err = scaleTarget(item)
	} else {
		obj, err = approvedRequest(item)
	}
	if err != nil {
		return "uncertain", nil
	}
	gvr := approvalResource(obj)
	ref := r.Objects[0]
	action := changes.ActionConfigured
	if item.ExpectedAbsence {
		action = changes.ActionCreated
	}
	if ref.Index != 0 || ref.Group != gvr.Group || ref.Version != gvr.Version || ref.Resource != gvr.Resource || ref.Kind != obj.GetKind() || ref.Namespace != obj.GetNamespace() || ref.Name != obj.GetName() {
		return "uncertain", nil
	}
	if r.State == store.ReceiptFailed && ref.Action == changes.ActionFailed && ref.ErrorClass != "" && ref.ErrorClass != changes.ErrorClassIndeterminate && expectedUID == "" {
		return "failed", nil
	}
	if r.State != store.ReceiptApplied || ref.Action != action || ref.UID == "" || expectedUID != "" && expectedUID != ref.UID || !item.ExpectedAbsence && ref.UID != item.UID {
		return "uncertain", nil
	}
	return "succeeded", &ref
}

func (e *Executor) checkReceipt(ctx context.Context, p Plan, item Item, c contract.WorkloadConstraints, dyn dynamic.Interface, expectedUID string) (string, string) {
	status, ref := e.verifiedReceipt(ctx, p, item, expectedUID)
	if ref == nil {
		return status, ""
	}
	gvr := schema.GroupVersionResource{Group: ref.Group, Version: ref.Version, Resource: ref.Resource}
	live, err := dyn.Resource(gvr).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil || live == nil || string(live.GetUID()) != ref.UID {
		return "uncertain", ""
	}
	if !matchesAdmission(item, live, c) {
		// A later edit can change the live spec. Only the original API
		// response can establish divergence during admission.
		return "uncertain", ""
	}
	return "succeeded", ref.UID
}

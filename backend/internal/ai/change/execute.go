package change

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type ApprovalStore interface {
	ApprovalPlan(context.Context, string, string, string, string) (Plan, error)
	ConsumeApproval(context.Context, Plan, uuid.UUID) error
	SetApprovalItem(context.Context, uuid.UUID, contract.OperationItem) error
	ApprovalOperation(context.Context, string, string, string) (contract.Operation, error)
}

type Executor struct {
	Store   ApprovalStore
	Clients k8s.ClusterClients
	Policy  interface {
		PlanDecision(context.Context, *auth.User, string, string, string, string) (contract.Decision, contract.WorkloadConstraints, error)
	}
	Changes interface {
		Available() bool
		TrackedApply(context.Context, changes.TrackedApplyRequest, changes.ApplyFunc) (*changes.TrackedApplyResult, error)
		Get(context.Context, uuid.UUID) (*store.ChangeReceipt, error)
	}
	OperationID uuid.UUID
	ClusterID   string
	Audit       func(context.Context, *auth.User, Plan, *contract.OperationItem, func() error) error
}

func (e *Executor) approvalIdentity(ctx context.Context, u *auth.User) error {
	actor, ok := auth.UserFromContext(ctx)
	if !ok || actor == nil || u == nil || u.Scope != "" || u.ID == "" || u.SessionID == "" || u.KubernetesUsername == "" || !reflect.DeepEqual(actor, u) {
		return contract.ErrDispatchDenied
	}
	if e == nil || e.ClusterID == "" || e.Store == nil || e.Policy == nil || e.Clients == nil || e.Changes == nil || !e.Changes.Available() {
		return contract.ErrDispatchUnavailable
	}
	return ctx.Err()
}

// A nonzero ID means the preview was consumed, even when execution stopped.
// Neither a lost response nor a failed audit permits a second attempt.
func (e *Executor) Approve(ctx context.Context, u *auth.User, planID, digest string) (uuid.UUID, error) {
	if err := e.approvalIdentity(ctx, u); err != nil {
		return uuid.Nil, err
	}
	if e.Audit == nil {
		return uuid.Nil, contract.ErrDispatchUnavailable
	}
	id := e.OperationID
	if id.Version() != 4 || id.Variant() != uuid.RFC4122 || len(digest) != 64 || planID == "" {
		return uuid.Nil, contract.ErrConflict
	}
	p, err := e.Store.ApprovalPlan(ctx, u.ID, e.ClusterID, planID, digest)
	if err != nil {
		return uuid.Nil, err
	}
	if p.ID != planID || p.Digest != digest || !p.ApprovalEligible || p.Advisory || p.Revision != 1 || len(p.Items) < 1 || len(p.Items) > 2 {
		return uuid.Nil, contract.ErrConflict
	}
	s, err := e.currentDecision(ctx, u, p)
	if err != nil {
		return uuid.Nil, err
	}
	if p.ScaleLevel != 0 {
		if err = e.recheckScale(ctx, p, s); err != nil {
			return uuid.Nil, err
		}
	}
	if err = e.Store.ConsumeApproval(ctx, p, id); err != nil {
		return uuid.Nil, err
	}
	for i, item := range p.Items {
		result := contract.OperationItem{OperationID: item.OperationID, Status: "running"}
		err = e.Audit(ctx, u, p, &result, func() error {
			return e.applyApproved(ctx, u, p, i, &result)
		})
		if result.Status == "running" {
			result.Status = "failed"
		}
		if err != nil && result.Status == "succeeded" {
			// The mutation completed but its audit outcome could not be confirmed.
			result.Status = "uncertain"
		}
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		saveErr := e.Store.SetApprovalItem(final, id, result)
		cancel()
		if saveErr != nil {
			return id, contract.ErrDispatchUnavailable
		}
		if err != nil {
			return id, err
		}
		if result.Status != "succeeded" {
			return id, contract.ErrConflict
		}
	}
	return id, nil
}

func (e *Executor) currentDecision(ctx context.Context, u *auth.User, p Plan) (Scope, error) {
	q := p.Scope
	if err := e.approvalIdentity(ctx, u); err != nil {
		return Scope{}, err
	}
	if u.ID != p.Initiator || u.ID != q.ActorID || u.SessionID != q.SessionID || !slices.Equal(u.KubernetesGroups, q.Groups) || q.ClusterID != e.ClusterID {
		return Scope{}, contract.ErrDispatchDenied
	}
	var s Scope
	var err error
	if p.ScaleLevel != 0 {
		policy, ok := e.Policy.(scalePolicy)
		if !ok || p.ScaleLevel != 3 || !p.ApprovalEligible || p.Advisory {
			return Scope{}, contract.ErrDispatchDenied
		}
		if digest, err := contract.ScaleDigest(p); err != nil || digest != p.Digest {
			return Scope{}, contract.ErrConflict
		}
		s, err = policy.ScaleScope(ctx, u, p)
		if err == nil && (s.GrantID != p.GrantID || s.OperationID != p.OperationID || s.ConversationJobID != p.ConversationJobID || s.ConversationRevision != p.ConversationRevision) {
			return Scope{}, contract.ErrConflict
		}
	} else {
		if q.AgentID != "deployment" {
			return Scope{}, contract.ErrDispatchDenied
		}
		for _, item := range p.Items {
			if item.Verb == "scale" || item.Scale != nil {
				return Scope{}, contract.ErrConflict
			}
		}
		s.GrantID, s.OperationID = p.GrantID, p.OperationID
		s.Decision, s.Constraints, err = e.Policy.PlanDecision(ctx, u, q.ClusterID, q.Generation, p.GrantID, q.AssignmentID)
	}
	d := s.Decision
	if err != nil {
		return Scope{}, err
	}
	if !d.Allowed || d.Level != 3 {
		return Scope{}, contract.ErrDispatchDenied
	}
	// JSON retains instants but drops timezone names and monotonic clocks.
	if !d.Scope.ExpiresAt.Equal(q.ExpiresAt) || !d.Scope.Since.Equal(q.Since) || !d.Scope.Until.Equal(q.Until) || !d.Scope.LogUntil.Equal(q.LogUntil) {
		return Scope{}, contract.ErrConflict
	}
	d.Scope.ExpiresAt, d.Scope.Since, d.Scope.Until, d.Scope.LogUntil = q.ExpiresAt, q.Since, q.Until, q.LogUntil
	if !reflect.DeepEqual(d.Scope, q) || !p.ExpiresAt.After(time.Now()) || p.ExpiresAt.After(q.ExpiresAt) {
		return Scope{}, contract.ErrConflict
	}
	s.Decision = d
	return s, nil
}

func approvalResource(o *unstructured.Unstructured) schema.GroupVersionResource {
	if o.GetKind() == "Service" {
		return schema.GroupVersionResource{Version: "v1", Resource: "services"}
	}
	return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
}

// Reconstruct planner input by removing only the pins the planner itself
// supplied. The write below always uses the original, pinned request.
func approvedRequest(item Item) (*unstructured.Unstructured, error) {
	o := &unstructured.Unstructured{}
	if len(item.DryRun) == 0 || len(item.Request) > MaxInput || o.UnmarshalJSON(item.Request) != nil {
		return nil, ErrInvalid
	}
	if item.ExpectedAbsence {
		if item.Verb != "create" || item.UID != "" || item.ResourceVersion != "" || o.GetUID() != "" || o.GetResourceVersion() != "" {
			return nil, ErrInvalid
		}
	} else {
		if item.Verb != "update" || item.UID == "" || item.ResourceVersion == "" || string(o.GetUID()) != item.UID || o.GetResourceVersion() != item.ResourceVersion {
			return nil, ErrInvalid
		}
		o.SetUID("")
		o.SetResourceVersion("")
		if o.GetKind() == "Service" {
			for _, key := range []string{"clusterIP", "clusterIPs", "ipFamilies", "ipFamilyPolicy"} {
				unstructured.RemoveNestedField(o.Object, "spec", key)
			}
		}
	}
	return o, nil
}

// Re-run the full preview before the first write, including dependency
// observations. After it succeeds the Deployment is no longer at its old
// version. Recheck the remaining Service and verify the Deployment by receipt.
func (e *Executor) recheckApproval(ctx context.Context, u *auth.User, p Plan, i int, dyn dynamic.Interface, s Scope) error {
	if i == 0 {
		var docs [][]byte
		for _, item := range p.Items {
			o, err := approvedRequest(item)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(o.Object)
			if err != nil {
				return ErrInvalid
			}
			docs = append(docs, raw)
		}
		fresh, err := (&Planner{Clients: e.Clients}).Preview(ctx, s, bytes.Join(docs, []byte("\n---\n")))
		if err != nil {
			return err
		}
		if !fresh.ApprovalEligible || fresh.Digest != p.Digest || len(fresh.Items) != len(p.Items) {
			return contract.ErrConflict
		}
		for j, item := range p.Items {
			if !reflect.DeepEqual(item.ForComparison(), fresh.Items[j].ForComparison()) {
				return contract.ErrConflict
			}
		}
		return nil
	}
	item := p.Items[i]
	o, err := approvedRequest(item)
	if err != nil || o.GetKind() != "Service" || validateWorkload(s.Constraints, o, false) != nil {
		return ErrInvalid
	}
	target, err := e.Clients.TargetSchemaFor(ctx, p.Scope.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || target == nil || target.Mapper == nil || target.ClusterID != p.Scope.ClusterID || target.Generation != p.Scope.Generation {
		return contract.ErrConflict
	}
	typed, err := e.Clients.ClientForCluster(ctx, p.Scope.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || typed == nil {
		return contract.ErrDispatchUnavailable
	}
	fresh, err := previewItem(ctx, s, o, target.Mapper, dyn, typed, &Plan{})
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(item.ForComparison(), fresh.ForComparison()) {
		return contract.ErrConflict
	}
	if status, _ := e.checkReceipt(ctx, p, p.Items[0], s.Constraints, dyn, ""); status != "succeeded" {
		return contract.ErrConflict
	}
	return nil
}

func (e *Executor) applyApproved(ctx context.Context, u *auth.User, p Plan, i int, result *contract.OperationItem) error {
	item := p.Items[i]
	id, err := uuid.Parse(item.OperationID)
	obj := &unstructured.Unstructured{}
	if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != item.OperationID {
		return ErrInvalid
	}
	if item.Verb == "scale" {
		obj, err = scaleTarget(item)
		if err != nil {
			return err
		}
	} else if obj.UnmarshalJSON(item.Request) != nil {
		return ErrInvalid
	}
	req := changes.TrackedApplyRequest{OperationID: id, User: u, ClusterID: p.Scope.ClusterID, ClusterGen: p.Scope.Generation, RawBody: item.Request, Docs: []*unstructured.Unstructured{obj}}
	gvr := approvalResource(obj)
	var runErr error
	tracked, err := e.Changes.TrackedApply(ctx, req, func(observe changes.ApplyObserverFunc) changes.TrackedApplyOutcome {
		// Only this callback can prove the intent was freshly inserted.
		// Link it durably before allowing the request to leave the process.
		result.ReceiptID = item.OperationID
		obs := changes.ApplyObservation{Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(), Action: changes.ActionFailed}
		runErr = e.Store.SetApprovalItem(ctx, e.OperationID, *result)
		if runErr == nil {
			runErr = e.writeApproved(ctx, u, p, i, obj, &obs, result)
		}
		if obs.Action == changes.ActionFailed {
			obs.Error = "approved operation failed"
			if obs.ErrorClass == "" {
				obs.ErrorClass = changes.ErrorClassOther
			}
		}
		return changes.TrackedApplyOutcome{Attempted: []changes.ApplyObservation{obs}, Stopped: observe(obs)}
	})
	if err != nil {
		var conflict *changes.OperationConflictError
		if errors.As(err, &conflict) {
			return contract.ErrConflict
		}
		return contract.ErrDispatchUnavailable
	}
	// A replay means someone already used the preview's receipt ID. It
	// cannot stand in for a write observed during this approval.
	if result.ReceiptID == "" {
		return contract.ErrConflict
	}
	if runErr != nil {
		return runErr
	}
	if tracked == nil || tracked.Tracking.State != store.ReceiptApplied || tracked.Tracking.OperationID != item.OperationID {
		result.Status = "uncertain"
		return contract.ErrDispatchUnavailable
	}
	return nil
}

func (e *Executor) writeApproved(ctx context.Context, u *auth.User, p Plan, i int, obj *unstructured.Unstructured, obs *changes.ApplyObservation, result *contract.OperationItem) error {
	s, err := e.currentDecision(ctx, u, p)
	if err != nil {
		return err
	}
	dyn, err := e.Clients.DynamicClientForCluster(ctx, p.Scope.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || dyn == nil {
		return contract.ErrDispatchUnavailable
	}
	if p.ScaleLevel != 0 {
		err = e.recheckScale(ctx, p, s)
	} else {
		err = e.recheckApproval(ctx, u, p, i, dyn, s)
	}
	if err != nil {
		return err
	}
	target, err := e.Clients.TargetSchemaFor(ctx, p.Scope.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || target == nil || target.ClusterID != p.Scope.ClusterID || target.Generation != p.Scope.Generation {
		return contract.ErrConflict
	}
	current, err := e.currentDecision(ctx, u, p)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current.Constraints, s.Constraints) {
		return contract.ErrConflict
	}
	item := p.Items[i]
	client := dyn.Resource(approvalResource(obj)).Namespace(obj.GetNamespace())
	var admitted *unstructured.Unstructured
	ctx = k8s.WithSingleWrite(ctx)
	if item.Verb == "scale" {
		// Only the dynamic execution client carries the single-write transport.
		scale := obj.DeepCopy()
		scale.SetAPIVersion("autoscaling/v1")
		scale.SetKind("Scale")
		admitted, err = client.Update(ctx, scale, metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict}, "scale")
	} else if item.ExpectedAbsence {
		admitted, err = client.Create(ctx, obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
	} else {
		admitted, err = client.Update(ctx, obj, metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict})
	}
	if err != nil {
		obs.ErrorClass = changes.ClassifyAPIError(err)
		if obs.ErrorClass == changes.ErrorClassIndeterminate {
			result.Status = "uncertain"
		}
		return readError(err)
	}
	if admitted == nil || admitted.GetUID() == "" {
		obs.ErrorClass = changes.ErrorClassIndeterminate
		result.Status = "uncertain"
		return contract.ErrDispatchUnavailable
	}
	obs.Action = changes.ActionConfigured
	if item.ExpectedAbsence {
		obs.Action = changes.ActionCreated
	}
	obs.UID = string(admitted.GetUID())
	result.UID = obs.UID
	if item.Verb == "scale" && (admitted.GetKind() != "Scale" || admitted.GetAPIVersion() != "autoscaling/v1") || !matchesAdmission(item, admitted, s.Constraints) {
		result.Status = "diverged"
		return contract.ErrConflict
	}
	result.Status = "succeeded"
	return nil
}

func matchesAdmission(item Item, o *unstructured.Unstructured, c contract.WorkloadConstraints) bool {
	if item.Verb == "scale" {
		replicas, found, err := unstructured.NestedInt64(o.Object, "spec", "replicas")
		// ScaleSpec.Replicas is omitted at its default of zero. A live
		// Deployment, in contrast, must have an explicit replica count.
		if !found && err == nil && o.GetKind() == "Scale" && o.GetAPIVersion() == "autoscaling/v1" {
			spec, ok := o.Object["spec"].(map[string]any)
			_, explicit := spec["replicas"]
			found = ok && !explicit
		}
		return err == nil && found && item.Scale != nil && replicas == int64(item.Scale.Desired) && string(o.GetUID()) == item.UID && item.Target == "apps/v1/deployments/"+o.GetNamespace()+"/"+o.GetName()
	}
	if !standalone(o) || validateWorkload(c, o, true) != nil || !item.ExpectedAbsence && string(o.GetUID()) != item.UID {
		return false
	}
	actual := item
	var err error
	actual.DryRun, err = reviewBytes(o)
	return err == nil && bytes.Equal(item.ForComparison().DryRun, actual.ForComparison().DryRun)
}

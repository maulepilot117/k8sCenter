// Package change prepares and executes bounded, human-reviewed changes.
// The planner only performs dry runs and reads. The executor writes only
// after an authorized human approves the exact preview.
package change

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/yaml"
	authv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	sigsyaml "sigs.k8s.io/yaml"
)

const MaxInput = 1 << 20

var ErrInvalid = errors.New("invalid or unsupported workload")

type Plan = contract.Plan
type Item = contract.PlanItem

// Scope is constructed by the authenticated handler from a current decision.
type Scope struct {
	ConversationJobID    string
	ConversationRevision int64
	Decision             contract.Decision
	Constraints          contract.WorkloadConstraints
	GrantID, OperationID string
}

type Planner struct{ Clients k8s.ClusterClients }

func parseWorkload(raw []byte, c contract.WorkloadConstraints) ([]*unstructured.Unstructured, error) {
	if len(raw) > MaxInput || yaml.CheckSecurity(raw) != nil {
		return nil, ErrInvalid
	}
	objects, err := yaml.ParseMultiDoc(raw)
	if err != nil || len(objects) > 2 {
		return nil, ErrInvalid
	}
	// ParseMultiDoc accepts duplicate keys and concatenated JSON. Require
	// one unambiguous value per document for a reviewed operation.
	reader := yaml.NewDocumentReader(raw)
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, ErrInvalid
		}
		if _, err = sigsyaml.YAMLToJSONStrict(doc); err != nil {
			return nil, ErrInvalid
		}
	}
	var dep, svc *unstructured.Unstructured
	for _, o := range objects {
		// Restore Kubernetes integer types before schema checks and serialization.
		b, err := json.Marshal(o.Object)
		if err != nil || len(b) > MaxInput {
			return nil, ErrInvalid
		}
		var obj unstructured.Unstructured
		if obj.UnmarshalJSON(b) != nil || validateWorkload(c, &obj, false) != nil {
			return nil, ErrInvalid
		}
		switch obj.GetKind() {
		case "Deployment":
			if dep != nil {
				return nil, ErrInvalid
			}
			dep = &obj
		case "Service":
			if svc != nil {
				return nil, ErrInvalid
			}
			svc = &obj
		default:
			return nil, ErrInvalid
		}
	}
	if validatePair(dep, svc) != nil {
		return nil, ErrInvalid
	}
	if svc == nil {
		return []*unstructured.Unstructured{dep}, nil
	}
	return []*unstructured.Unstructured{dep, svc}, nil
}

func (p *Planner) Preview(ctx context.Context, s Scope, raw []byte) (Plan, error) {
	u, ok := auth.UserFromContext(ctx)
	q := s.Decision.Scope
	c := s.Constraints
	if !ok || u == nil || u.Scope != "" || u.ID == "" || u.ID != q.ActorID || u.SessionID == "" || u.SessionID != q.SessionID || u.KubernetesUsername == "" ||
		!s.Decision.Allowed || s.Decision.Level < 2 || s.Decision.Level > 3 || !ai.ValidWorkloadConstraints(c) ||
		q.AgentID != "deployment" || q.AgentRev < 1 || !slices.Contains(q.Namespaces, c.Namespace) ||
		q.ClusterID == "" || q.Generation == "" || q.BindingID == "" || q.PolicyRev < 1 || !q.ExpiresAt.After(time.Now()) {
		return Plan{}, contract.ErrDispatchDenied
	}
	objects, err := parseWorkload(raw, c)
	if err != nil {
		return Plan{}, err
	}
	if p.Clients == nil {
		return Plan{}, contract.ErrDispatchUnavailable
	}
	target, err := p.Clients.TargetSchemaFor(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || target == nil || target.Mapper == nil {
		return Plan{}, contract.ErrDispatchUnavailable
	}
	if target.ClusterID != q.ClusterID || target.Generation != q.Generation {
		return Plan{}, contract.ErrConflict
	}
	dyn, err := p.Clients.DynamicClientForCluster(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || dyn == nil {
		return Plan{}, contract.ErrDispatchUnavailable
	}
	typed, err := p.Clients.ClientForCluster(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || typed == nil {
		return Plan{}, contract.ErrDispatchUnavailable
	}
	// A re-registration between the discovery and client lookups must not
	// direct either member of a proposal to the replacement cluster.
	current, err := p.Clients.TargetSchemaFor(ctx, q.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || current == nil || current.ClusterID != q.ClusterID || current.Generation != q.Generation {
		return Plan{}, contract.ErrConflict
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	plan := Plan{ID: uuid.NewString(), Revision: 1, Scope: q, GrantID: s.GrantID, OperationID: s.OperationID, Initiator: u.ID, CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	if q.ExpiresAt.Before(plan.ExpiresAt) {
		plan.ExpiresAt = q.ExpiresAt
	}
	var total int
	for _, obj := range objects {
		item, err := previewItem(ctx, s, obj, target.Mapper, dyn, typed, &plan)
		if err != nil {
			return Plan{}, err
		}
		total += len(item.Request)
		if total > MaxInput {
			return Plan{}, ErrInvalid
		}
		if item.DryRun == nil {
			plan.Advisory = true
		}
		plan.Items = append(plan.Items, item)
		if item.ExpectedAbsence {
			plan.Observations = append(plan.Observations, item.Target+" was absent.")
		} else {
			plan.Observations = append(plan.Observations, item.Target+" was observed at version "+item.ResourceVersion+".")
		}
	}
	if len(objects) == 2 && validatePair(objects[0], objects[1]) != nil {
		return Plan{}, ErrInvalid
	}
	plan.Observations = append(plan.Observations, "Dependency coverage is incomplete. Other consumers and controllers were not enumerated.")
	plan.Predictions = []string{"The Deployment may replace Pods or change capacity."}
	if len(objects) == 2 {
		plan.Predictions = append(plan.Predictions, "The Service may direct traffic to any Pod matching its selector in this namespace.")
	}
	plan.ApprovalEligible = s.Decision.Level == 3 && !plan.Advisory
	// Do not include server-generated preview IDs and clocks in retry identity.
	items := make([]Item, len(plan.Items))
	for i, item := range plan.Items {
		items[i] = item.ForComparison()
		plan.Items[i].OperationID = uuid.NewString()
	}
	material, err := json.Marshal(struct {
		Scope        contract.Scope
		GrantID      string
		Items        []Item
		Observations []string
		Eligible     bool
	}{q, s.GrantID, items, plan.Observations, plan.ApprovalEligible})
	if err != nil {
		return Plan{}, ErrInvalid
	}
	sum := sha256.Sum256(material)
	plan.Digest = hex.EncodeToString(sum[:])
	return plan, nil
}

func previewItem(ctx context.Context, s Scope, obj *unstructured.Unstructured, mapper meta.RESTMapper, dyn dynamic.Interface, typed kubernetes.Interface, plan *Plan) (Item, error) {
	gvk := obj.GroupVersionKind()
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	if obj.GetKind() == "Service" {
		gvr = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	}
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil || mapping == nil || mapping.Resource != gvr || mapping.GroupVersionKind != gvk || mapping.Scope == nil || mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		return Item{}, contract.ErrDispatchUnavailable
	}
	group := gvr.Group
	if group == "" {
		group = "core"
	}
	key := strings.Join([]string{group, gvr.Version, gvr.Resource, obj.GetNamespace(), obj.GetName()}, "/")
	q := s.Decision.Scope
	if !slices.ContainsFunc(q.Targets, func(t string) bool { return strings.HasPrefix(t, key+"/") }) {
		return Item{}, contract.ErrDispatchDenied
	}
	client := dyn.Resource(gvr).Namespace(obj.GetNamespace())
	live, err := client.Get(ctx, obj.GetName(), metav1.GetOptions{})
	item := Item{Target: key, Ownership: "unmanaged", Risks: []string{"Admission and live dependencies may change before execution."}}
	before := []byte("{}")
	switch {
	case apierrors.IsNotFound(err):
		if !slices.Contains(q.Targets, key+"/absent") {
			return Item{}, contract.ErrConflict
		}
		item.Verb, item.ExpectedAbsence, item.Ownership = "create", true, "new"
	case err != nil:
		return Item{}, readError(err)
	default:
		if live == nil || live.GroupVersionKind() != gvk || live.GetUID() == "" || live.GetResourceVersion() == "" || live.GetUID() == "absent" ||
			!slices.Contains(q.Targets, key+"/"+string(live.GetUID())) {
			return Item{}, contract.ErrConflict
		}
		if !standalone(live) || validateWorkload(s.Constraints, live, true) != nil || !preservesSecurity(live, obj) {
			return Item{}, ErrInvalid
		}
		item.Verb, item.UID, item.ResourceVersion = "update", string(live.GetUID()), live.GetResourceVersion()
		if observation := native.PreviewDependencies(ctx, s.Decision, dyn, live); observation != "" {
			plan.Observations = append(plan.Observations, observation)
		}
		obj.SetUID(live.GetUID())
		obj.SetResourceVersion(item.ResourceVersion)
		if obj.GetKind() == "Service" {
			// Preserve server-allocated network identity during a full replacement.
			for _, field := range []string{"clusterIP", "clusterIPs", "ipFamilies", "ipFamilyPolicy"} {
				if v, ok, _ := unstructured.NestedFieldCopy(live.Object, "spec", field); ok {
					if unstructured.SetNestedField(obj.Object, v, "spec", field) != nil {
						return Item{}, ErrInvalid
					}
				}
			}
		}
		before, err = reviewBytes(live)
		if err != nil {
			return Item{}, err
		}
	}
	item.Request, err = json.Marshal(obj.Object)
	if err != nil || len(item.Request) > MaxInput {
		return Item{}, ErrInvalid
	}
	// Check the actual verb. Only an explicit lack of write permission is
	// advisory. Admission errors, missing GET access and stale pins fail closed.
	attrs := &authv1.ResourceAttributes{Namespace: obj.GetNamespace(), Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Verb: item.Verb}
	if item.Verb == "update" {
		attrs.Name = obj.GetName()
	}
	access, err := typed.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attrs}}, metav1.CreateOptions{})
	if err != nil || access == nil || access.Status.EvaluationError != "" {
		return Item{}, contract.ErrDispatchUnavailable
	}
	after := item.Request
	if !access.Status.Allowed || access.Status.Denied {
		item.Risks = append(item.Risks, "Advisory only. Dry-run permission is missing and admission was not evaluated.")
	} else {
		var admitted *unstructured.Unstructured
		if item.ExpectedAbsence {
			admitted, err = client.Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict})
		} else {
			admitted, err = client.Update(ctx, obj, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict})
		}
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			return Item{}, ErrInvalid
		}
		if err != nil {
			return Item{}, readError(err)
		}
		if admitted == nil || admitted.GroupVersionKind() != gvk || !standalone(admitted) || !item.ExpectedAbsence && string(admitted.GetUID()) != item.UID ||
			validateWorkload(s.Constraints, admitted, true) != nil || !preservesSecurity(obj, admitted) {
			return Item{}, ErrInvalid
		}
		item.DryRun, err = reviewBytes(admitted)
		if err != nil {
			return Item{}, err
		}
		after = item.DryRun
		*obj = *admitted
	}
	item.Diff, err = jsonpatch.CreateMergePatch(before, after)
	if err != nil {
		return Item{}, ErrInvalid
	}
	return item, nil
}

func standalone(o *unstructured.Unstructured) bool {
	if len(o.GetOwnerReferences()) != 0 || len(o.GetFinalizers()) != 0 || o.GetDeletionTimestamp() != nil {
		return false
	}
	for _, m := range o.GetManagedFields() {
		if m.Operation == metav1.ManagedFieldsOperationApply {
			return false
		}
	}
	return true
}

// Exclude status messages, managed fields and generated identifiers. Only
// validated desired state participates in the diff and admission comparison.
func reviewBytes(o *unstructured.Unstructured) ([]byte, error) {
	b, err := json.Marshal(map[string]any{"apiVersion": o.GetAPIVersion(), "kind": o.GetKind(), "metadata": map[string]any{"name": o.GetName(), "namespace": o.GetNamespace(), "labels": o.GetLabels()}, "spec": o.Object["spec"]})
	if err != nil || len(b) > MaxInput {
		return nil, ErrInvalid
	}
	return b, nil
}
func readError(err error) error {
	switch {
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err), apierrors.IsNotFound(err):
		return contract.ErrConflict
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return contract.ErrDispatchDenied
	default:
		return contract.ErrDispatchUnavailable
	}
}

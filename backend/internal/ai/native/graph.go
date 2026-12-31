package native

import (
	"context"
	"encoding/json"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/diagnostics"
	"github.com/kubecenter/kubecenter/internal/topology"
)

const maxGraphReads = 8

func graphSource(ctx context.Context, dyn dynamic.Interface, root *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	if src.ObservedAt.Before(src.Scope.Since) || src.ObservedAt.After(time.Now()) {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	if !src.Scope.Until.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, src.Scope.Until)
		defer cancel()
	}
	target := &diagnostics.DiagnosticTarget{Kind: root.GetKind(), Name: root.GetName(), Namespace: root.GetNamespace()}
	nodes := 1
	switch target.Kind {
	case "Deployment":
		target.Object = new(appsv1.Deployment)
		// An allowlist of pins cannot establish the absence of additional
		// replicas. Normalize will still retain findings on observed pods.
		src.Complete = false
		if src.Scope.AccessID != "" {
			nodes += scopedChildren(ctx, dyn, root, &src)
		} else {
			children, err := graphChildren(ctx, dyn, root, &src, target)
			if err != nil {
				if ctx.Err() != nil {
					return ai.Source{}, ctx.Err()
				}
				return ai.Source{}, contract.ErrDispatchUnavailable
			}
			nodes += children
		}
	case "Pod":
		pod := new(corev1.Pod)
		target.Object = pod
		target.Pods = []*corev1.Pod{pod}
		if src.Kind == "graph" {
			// The root alone cannot establish full dependency coverage.
			src.Complete = false
			if src.Scope.AccessID != "" {
				owner := metav1.GetControllerOf(root)
				if owner != nil && graphControlledBy(root, "ReplicaSet", owner.Name, owner.UID) {
					raw := "apps/v1/replicasets/" + root.GetNamespace() + "/" + owner.Name + "/" + string(owner.UID)
					if p, ok := parsePin(raw); ok && p.namespace == root.GetNamespace() {
						if _, err := p.readPinned(ctx, dyn); err == nil {
							src.ReadPins = append(src.ReadPins, contract.ReadPin{Target: raw, Verb: "get"})
							nodes++
						}
					}
				}
				break
			}
			for _, raw := range src.Scope.Targets {
				if ctx.Err() != nil {
					break
				}
				p, ok := parsePin(raw)
				if !ok || p.namespace != target.Namespace || p.gvr != appsv1.SchemeGroupVersion.WithResource("replicasets") || !graphControlledBy(root, "ReplicaSet", p.name, types.UID(p.uid)) {
					continue
				}
				rs, err := dyn.Resource(p.gvr).Namespace(p.namespace).Get(ctx, p.name, metav1.GetOptions{})
				if err == nil && p.matches(rs) {
					nodes++
				}
				break
			}
		}
	default:
		return ai.Source{}, contract.ErrDispatchDenied
	}
	if ctx.Err() != nil {
		return ai.Source{}, ctx.Err()
	}
	// The aggregate includes related reads made after the initial root GET.
	// Even a client which ignored its deadline must not backdate a result.
	src.ObservedAt = time.Now().UTC()
	if !src.Scope.Until.IsZero() && src.ObservedAt.After(src.Scope.Until) {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	if src.Kind == "graph" {
		var err error
		src.Raw, err = json.Marshal(map[string]any{"target": src.Target, "nodeCount": nodes, "edgeCount": nodes - 1})
		return src, err
	}
	if runtime.DefaultUnstructuredConverter.FromUnstructured(root.Object, target.Object) != nil {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	results := diagnostics.RunDiagnostics(ctx, target)
	if ctx.Err() != nil {
		return ai.Source{}, ctx.Err()
	}
	return graphSummary(src, target, results)
}

func graphControlledBy(child *unstructured.Unstructured, kind, name string, uid types.UID) bool {
	owner := metav1.GetControllerOf(child)
	return owner != nil && owner.APIVersion == "apps/v1" && owner.Kind == kind && owner.Name == name && owner.UID == uid
}

// Read ReplicaSets before pods regardless of pin order. Count a child only
// after the full controller chain back to the exact root has been verified.
func graphChildren(ctx context.Context, dyn dynamic.Interface, root *unstructured.Unstructured, src *ai.Source, target *diagnostics.DiagnosticTarget) (int, error) {
	sets := map[types.UID]string{}
	seen := map[string]bool{}
	reason := diagnostics.ReasonSourceUnavailable
	for _, gvr := range []schema.GroupVersionResource{appsv1.SchemeGroupVersion.WithResource("replicasets"), corev1.SchemeGroupVersion.WithResource("pods")} {
		var pins []pin
		cut := false
		for _, raw := range src.Scope.Targets {
			if ctx.Err() != nil {
				break
			}
			p, ok := parsePin(raw)
			if !ok || seen[raw] || p.namespace != target.Namespace || p.gvr != gvr {
				continue
			}
			if len(seen) >= maxGraphReads {
				cut = true
				break
			}
			seen[raw] = true
			pins = append(pins, p)
		}
		// A phase contains only independently authorized, named reads.
		// Validate identities and attach children serially in pin order.
		type read struct {
			obj *unstructured.Unstructured
			err error
		}
		results := make([]read, len(pins))
		err := auth.RunPermissionChecks(ctx, len(pins), func(ctx context.Context, i int) error {
			p := pins[i]
			results[i].obj, results[i].err = dyn.Resource(p.gvr).Namespace(p.namespace).Get(ctx, p.name, metav1.GetOptions{})
			return nil
		})
		// A canceled preview can still report verified links. Unstarted
		// slots have nil objects and cannot pass the pin check.
		for i, p := range pins {
			obj, err := results[i].obj, results[i].err
			if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
				reason = diagnostics.ReasonPermissionDenied
			}
			if err != nil || !p.matches(obj) {
				continue
			}
			if gvr.Resource == "replicasets" {
				if graphControlledBy(obj, "Deployment", root.GetName(), root.GetUID()) {
					sets[obj.GetUID()] = obj.GetName()
				}
				continue
			}
			owner := metav1.GetControllerOf(obj)
			if owner == nil || sets[owner.UID] == "" || !graphControlledBy(obj, "ReplicaSet", sets[owner.UID], owner.UID) {
				continue
			}
			pod := new(corev1.Pod)
			if runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, pod) == nil {
				target.Pods = append(target.Pods, pod)
			}
		}
		if err != nil {
			return len(sets) + len(target.Pods), err
		}
		if cut {
			src.Truncated = true
			reason = diagnostics.ReasonTruncated
		}
	}
	target.Limitations = []diagnostics.Limitation{{Kind: topology.KindPods, Reason: reason}}
	return len(sets) + len(target.Pods), nil
}

func graphSummary(src ai.Source, target *diagnostics.DiagnosticTarget, results []diagnostics.Result) (ai.Source, error) {
	checks := diagnostics.Normalize(src.Scope.ClusterID, target, src.ObservedAt, results)
	// Never forward diagnostic prose, links, or remediation. The check DTO
	// has no warning status, so a warning cannot be reported as a pass.
	name, status := "", ""
	for i, check := range checks {
		if check.Status == diagnostics.CheckInconclusive {
			src.Complete = false
		}
		if status == "fail" {
			continue
		}
		switch check.Status {
		case diagnostics.CheckFail:
			name, status = results[i].RuleName, "fail"
		case diagnostics.CheckPass:
			if name == "" {
				name, status = results[i].RuleName, "pass"
			}
		default:
			if status != "unknown" {
				name, status = results[i].RuleName, "unknown"
			}
		}
	}
	if name == "" {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	var err error
	src.Raw, err = json.Marshal(map[string]string{"target": src.Target, "name": name, "status": status})
	return src, err
}

// scopedChildren uses the Deployment's selector only for discovery. Both the
// list entry and the exact GET must match the same verified controller chain.
// A single page per kind and a shared GET budget bound even broad selectors.
func scopedChildren(ctx context.Context, dyn dynamic.Interface, root *unstructured.Unstructured, src *ai.Source) int {
	rawSelector, ok, err := unstructured.NestedMap(root.Object, "spec", "selector")
	var spec metav1.LabelSelector
	if err != nil || !ok || runtime.DefaultUnstructuredConverter.FromUnstructured(rawSelector, &spec) != nil {
		return 0
	}
	selector, err := metav1.LabelSelectorAsSelector(&spec)
	if err != nil || selector.Empty() {
		return 0
	}
	ns := root.GetNamespace()
	seen := map[string]bool{}
	sets := map[types.UID]string{}
	nodes := 0
	for _, kind := range []struct {
		gvr    schema.GroupVersionResource
		prefix string
	}{
		{appsv1.SchemeGroupVersion.WithResource("replicasets"), "apps/v1/replicasets/"},
		{corev1.SchemeGroupVersion.WithResource("pods"), "core/v1/pods/"},
	} {
		if len(seen) >= maxGraphReads || kind.gvr.Resource == "pods" && len(sets) == 0 {
			break
		}
		page, err := dyn.Resource(kind.gvr).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: selector.String(), Limit: maxGraphReads})
		if err != nil || page == nil || len(page.Items) > maxGraphReads {
			return nodes
		}
		// Scoped graphs are always incomplete. Pagination or budget exhaustion
		// could reveal objects whose GET did not contribute a replay pin.
		for i := range page.Items {
			item := &page.Items[i]
			raw := kind.prefix + ns + "/" + item.GetName() + "/" + string(item.GetUID())
			p, ok := parsePin(raw)
			if !ok || seen[raw] || !p.matches(item) || !selector.Matches(labels.Set(item.GetLabels())) {
				continue
			}
			parent, name, uid := "Deployment", root.GetName(), root.GetUID()
			if p.kind == "Pod" {
				owner := metav1.GetControllerOf(item)
				if owner == nil || sets[owner.UID] == "" {
					continue
				}
				parent, name, uid = "ReplicaSet", sets[owner.UID], owner.UID
			}
			if !graphControlledBy(item, parent, name, uid) {
				continue
			}
			if len(seen) >= maxGraphReads {
				return nodes
			}
			seen[raw] = true
			obj, err := p.readPinned(ctx, dyn)
			if err != nil || !graphControlledBy(obj, parent, name, uid) || !selector.Matches(labels.Set(obj.GetLabels())) {
				continue
			}
			if p.kind == "ReplicaSet" {
				sets[obj.GetUID()] = obj.GetName()
			}
			nodes++
			src.ReadPins = append(src.ReadPins, contract.ReadPin{Target: raw, Verb: "get"}, contract.ReadPin{Target: raw, Verb: "list"})
		}
	}
	return nodes
}

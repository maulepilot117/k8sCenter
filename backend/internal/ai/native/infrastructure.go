package native

import (
	"encoding/json"
	"math"
	"slices"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Summarize only the pinned object. Never follow selectors, storage references
// or addresses. No probe or namespace-wide list is authorized by a get.
func infrastructureSource(root *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	deny := func() (ai.Source, error) { return ai.Source{}, contract.ErrDispatchUnavailable }
	obj := root.Object
	out := map[string]any{"target": src.Target, "name": ai.InfrastructureTool(root.GetKind())}
	switch root.GetKind() {
	case "Service":
		kind, _, err := unstructured.NestedString(obj, "spec", "type")
		if err != nil || !slices.Contains([]string{"ClusterIP", "NodePort", "LoadBalancer", "ExternalName"}, kind) {
			return deny()
		}
		ports, _, err := unstructured.NestedSlice(obj, "spec", "ports")
		if err != nil {
			return deny()
		}
		selector, _, err := unstructured.NestedStringMap(obj, "spec", "selector")
		if err != nil {
			return deny()
		}
		ingress, _, err := unstructured.NestedSlice(obj, "status", "loadBalancer", "ingress")
		if err != nil {
			return deny()
		}
		out["type"], out["ports"], out["selectorKeys"], out["ingressPoints"] = kind, len(ports), len(selector), len(ingress)
	case "EndpointSlice":
		endpoints, found, err := unstructured.NestedSlice(obj, "endpoints")
		if err != nil || !found || len(endpoints) > 1000 {
			return deny()
		}
		ready, unknown := 0, 0
		for _, entry := range endpoints {
			ep, ok := entry.(map[string]any)
			if !ok {
				return deny()
			}
			value, present, err := unstructured.NestedBool(ep, "conditions", "ready")
			if err != nil {
				return deny()
			}
			if !present {
				unknown++
			} else if value {
				ready++
			}
		}
		out["endpoints"], out["ready"], out["unknown"] = len(endpoints), ready, unknown
	case "NetworkPolicy":
		types, _, err := unstructured.NestedStringSlice(obj, "spec", "policyTypes")
		if err != nil || len(types) == 0 || len(types) > 2 {
			return deny()
		}
		ingress, egress := slices.Contains(types, "Ingress"), slices.Contains(types, "Egress")
		if !ingress && !egress || len(types) == 2 && (!ingress || !egress) {
			return deny()
		}
		in, _, err := unstructured.NestedSlice(obj, "spec", "ingress")
		if err != nil || !ingress && len(in) > 0 {
			return deny()
		}
		e, _, err := unstructured.NestedSlice(obj, "spec", "egress")
		if err != nil || !egress && len(e) > 0 {
			return deny()
		}
		out["ingress"], out["egress"], out["ingressRules"], out["egressRules"] = ingress, egress, len(in), len(e)
	case "PersistentVolumeClaim":
		phase, _, err := unstructured.NestedString(obj, "status", "phase")
		if err != nil || !slices.Contains([]string{"Bound", "Lost", "Pending"}, phase) {
			return deny()
		}
		requested, _, err := unstructured.NestedString(obj, "spec", "resources", "requests", "storage")
		if err != nil {
			return deny()
		}
		size, ok := storageBytes(requested)
		if !ok {
			return deny()
		}
		out["phase"], out["requestedBytes"] = phase, size
		capacity, present, err := unstructured.NestedString(obj, "status", "capacity", "storage")
		if err != nil || phase == "Bound" && !present {
			return deny()
		}
		if present {
			size, ok = storageBytes(capacity)
			if !ok {
				return deny()
			}
			out["capacityBytes"] = size
		}
	default:
		return deny()
	}
	raw, err := json.Marshal(out)
	src.Raw = raw
	return src, err
}

func storageBytes(raw string) (int64, bool) {
	// Use the same byte units as the metrics collector and reject saturated
	// binary quantities or fractional bytes instead of rounding a capacity.
	if len(raw) > 32 || !memoryUnits.MatchString(raw) {
		return 0, false
	}
	q, err := resource.ParseQuantity(raw)
	if err != nil || q.Sign() <= 0 || q.CmpInt64(math.MaxInt64) >= 0 {
		return 0, false
	}
	n := q.Value()
	return n, q.CmpInt64(n) == 0
}

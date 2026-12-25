package native

import (
	"encoding/json"
	"math"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Each summary derives only from the exact impersonated GET. Never follow
// an owner reference, retrieve Helm storage, or trigger an on-demand scan.
func analysisSource(root *unstructured.Unstructured, src ai.Source, tool string) (ai.Source, error) {
	deny := func() (ai.Source, error) { return ai.Source{}, contract.ErrDispatchDenied }
	out := map[string]any{"target": src.Target, "name": tool}
	obj := root.Object
	switch tool {
	case "findings":
		for _, key := range []string{"criticalCount", "highCount", "mediumCount", "lowCount", "unknownCount"} {
			n, ok, err := unstructured.NestedInt64(obj, "report", "summary", key)
			// Some report formats omit this bucket. Don't invent a zero.
			if err == nil && !ok && key == "unknownCount" {
				continue
			}
			if err != nil || !ok || n < 0 {
				return deny()
			}
			out[key] = n
		}
	case "backup":
		phase, ok, err := unstructured.NestedString(obj, "status", "phase")
		if err != nil || !ok {
			return deny()
		}
		out["phase"] = phase
		for _, key := range []string{"errors", "warnings"} {
			// Velero omits zero-valued counters.
			n, _, err := unstructured.NestedInt64(obj, "status", key)
			if err != nil || n < 0 {
				return deny()
			}
			out[key] = n
		}
	case "helm-summary":
		if root.GetKind() == "Deployment" {
			a := root.GetAnnotations()
			if root.GetLabels()["app.kubernetes.io/managed-by"] != "Helm" || a["meta.helm.sh/release-name"] == "" || a["meta.helm.sh/release-namespace"] != root.GetNamespace() {
				return deny()
			}
			desired, ok, err := unstructured.NestedInt64(obj, "spec", "replicas")
			if err != nil || !ok || desired < 0 {
				return deny()
			}
			ready, _, err := unstructured.NestedInt64(obj, "status", "readyReplicas")
			if err != nil || ready < 0 {
				return deny()
			}
			out["desiredReplicas"], out["readyReplicas"] = desired, ready
		} else {
			suspended, _, err := unstructured.NestedBool(obj, "spec", "suspend")
			if err != nil {
				return deny()
			}
			conditions, _, err := unstructured.NestedSlice(obj, "status", "conditions")
			if err != nil {
				return deny()
			}
			ready, found := "Unknown", false
			for _, raw := range conditions {
				condition, ok := raw.(map[string]any)
				if !ok {
					return deny()
				}
				if condition["type"] == "Ready" {
					if found {
						return deny()
					}
					ready, found = condition["status"].(string)
					if !found {
						return deny()
					}
				}
			}
			out["ready"], out["suspended"] = ready, suspended
		}
	case "change-history":
		// Managed fields are the last recorded changes by field manager.
		// They are neither a full event log nor an attribution of identity.
		entries, ok, err := unstructured.NestedSlice(obj, "metadata", "managedFields")
		if err != nil || !ok || len(entries) == 0 || len(entries) > 1024 {
			return deny()
		}
		var applies, updates int
		var last time.Time
		for _, raw := range entries {
			entry, _ := raw.(map[string]any)
			switch entry["operation"] {
			case "Apply":
				applies++
			case "Update":
				updates++
			default:
				return deny()
			}
			stamp, _ := entry["time"].(string)
			t, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil || t.After(src.ObservedAt) {
				return deny()
			}
			if t.After(last) {
				last = t
			}
		}
		out["applyEntries"], out["updateEntries"], out["lastChangeUnix"] = applies, updates, last.Unix()
	case "resource-requests":
		if !appRequests(root, out) {
			return deny()
		}
	default:
		return deny()
	}
	raw, err := json.Marshal(out)
	src.Raw = raw
	return src, err
}

// Count omitted requests independently. Never interpret them as zero demand.
// Pod-level overhead and init containers are outside this app-container sum.
func appRequests(root *unstructured.Unstructured, out map[string]any) bool {
	items, ok, err := unstructured.NestedSlice(root.Object, "spec", "containers")
	if err != nil || !ok || len(items) == 0 || len(items) > 256 {
		return false
	}
	var cpu, memory resource.Quantity
	var missingCPU, missingMemory int
	for _, item := range items {
		container, ok := item.(map[string]any)
		if !ok {
			return false
		}
		cores, found, err := unstructured.NestedString(container, "resources", "requests", "cpu")
		if err != nil {
			return false
		}
		if !found {
			missingCPU++
		} else {
			if len(cores) > 32 || !cpuUnits.MatchString(cores) {
				return false
			}
			q, err := resource.ParseQuantity(cores)
			if err != nil {
				return false
			}
			cpu.Add(q)
		}
		bytes, found, err := unstructured.NestedString(container, "resources", "requests", "memory")
		if err != nil {
			return false
		}
		if !found {
			missingMemory++
		} else {
			if len(bytes) > 32 || !memoryUnits.MatchString(bytes) {
				return false
			}
			q, err := resource.ParseQuantity(bytes)
			if err != nil {
				return false
			}
			memory.Add(q)
		}
	}
	if cpu.Cmp(*resource.NewMilliQuantity(math.MaxInt64, resource.DecimalSI)) > 0 || memory.CmpInt64(math.MaxInt64) >= 0 {
		return false
	}
	out["containers"], out["cpuMilli"], out["memoryBytes"] = len(items), cpu.MilliValue(), memory.Value()
	out["missingCpu"], out["missingMemory"], out["rates"] = missingCPU, missingMemory, "unavailable"
	return true
}

package native

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	cpuUnits    = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?[num]?$`)
	memoryUnits = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?([KMGTPE]i|[kMGTPE])?$`)
)

func metricSource(ctx context.Context, dyn dynamic.Interface, pod *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	names, err := podContainers(pod)
	created := pod.GetCreationTimestamp().Time
	if err != nil || created.IsZero() {
		return ai.Source{}, errPodEvidence
	}
	gvr := schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
	m, err := dyn.Resource(gvr).Namespace(pod.GetNamespace()).Get(ctx, pod.GetName(), metav1.GetOptions{})
	if err != nil || m.GetAPIVersion() != gvr.GroupVersion().String() || m.GetKind() != "PodMetrics" || m.GetNamespace() != pod.GetNamespace() || m.GetName() != pod.GetName() || (m.GetUID() != "" && m.GetUID() != pod.GetUID()) {
		return ai.Source{}, errPodEvidence
	}
	stamp, _ := m.Object["timestamp"].(string)
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || ts.After(time.Now()) || (!src.Scope.Until.IsZero() && ts.After(src.Scope.Until)) {
		return ai.Source{}, errPodEvidence
	}
	rawWindow, _ := m.Object["window"].(string)
	window, err := time.ParseDuration(rawWindow)
	if err != nil || window <= 0 || ts.Add(-window).Before(created) || ts.Add(-window).Before(src.Scope.Since) {
		return ai.Source{}, errPodEvidence
	}
	samples, _ := m.Object["containers"].([]any)
	if len(samples) != len(names) {
		return ai.Source{}, errPodEvidence
	}
	var cpu, memory resource.Quantity
	for _, sample := range samples {
		c, _ := sample.(map[string]any)
		name, _ := c["name"].(string)
		if !names[name] {
			return ai.Source{}, errPodEvidence
		}
		delete(names, name)
		usage, _ := c["usage"].(map[string]any)
		cores, _ := usage["cpu"].(string)
		bytes, _ := usage["memory"].(string)
		if len(cores) > 32 || len(bytes) > 32 || !cpuUnits.MatchString(cores) || !memoryUnits.MatchString(bytes) {
			return ai.Source{}, errPodEvidence
		}
		cpuQ, err := resource.ParseQuantity(cores)
		if err != nil {
			return ai.Source{}, errPodEvidence
		}
		memQ, err := resource.ParseQuantity(bytes)
		if err != nil {
			return ai.Source{}, errPodEvidence
		}
		cpu.Add(cpuQ)
		memory.Add(memQ)
	}
	// Round once for the entire pod. BinarySI parsing can saturate at MaxInt64.
	if cpu.Cmp(*resource.NewMilliQuantity(math.MaxInt64, resource.DecimalSI)) > 0 || memory.CmpInt64(math.MaxInt64) >= 0 {
		return ai.Source{}, errPodEvidence
	}
	src.ObservedAt = ts
	src.Raw, err = json.Marshal(map[string]any{"target": src.Target, "cpuMilli": cpu.MilliValue(), "memoryBytes": memory.Value()})
	return src, err
}

package native

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestNativePodMetrics(t *testing.T) {
	pod, src := sourcePod("metrics")
	pod.Object["spec"] = map[string]any{"containers": []any{map[string]any{"name": "web"}, map[string]any{"name": "worker"}}}
	ts := src.ObservedAt.Add(-time.Second)
	raw := `{"apiVersion":"metrics.k8s.io/v1beta1","kind":"PodMetrics","metadata":{"name":"web","namespace":"dev"},"timestamp":"` + ts.Format(time.RFC3339) + `","window":"30s","containers":[{"name":"web","usage":{"cpu":"500000n","memory":"1Mi"}},{"name":"worker","usage":{"cpu":"500u","memory":"1Ki"}}]}`
	for _, tc := range []struct{ from, to string }{
		{"", ""}, {"worker", "web"}, {"worker", "other"}, {"30s", "0s"}, {"30s", "1m"}, {"30s", "2h"},
		{"dev", "other"}, {"web", "unknown"}, {"PodMetrics", "NodeMetrics"},
		{"500u", "1Mi"}, {"1Ki", "-1"}, {"1Mi", "10Ei"}, {"500u", "9999999999999999999"},
		{"1Mi", "9223372036854775800"}, {"500000n", "9223372036854775807m"},
		{ts.Format(time.RFC3339), src.ObservedAt.Add(time.Second).Format(time.RFC3339)},
	} {
		m := &unstructured.Unstructured{}
		if err := json.Unmarshal([]byte(strings.Replace(raw, tc.from, tc.to, 1)), m); err != nil {
			t.Fatal(err)
		}
		dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
		dyn.PrependReactor("get", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
			if action.(ktesting.GetAction).GetName() != "web" {
				t.Errorf("wrong target")
			}
			return true, m, nil
		})
		got, err := metricSource(t.Context(), dyn, pod, src)
		if tc.from != "" {
			if err == nil || len(got.Raw) > 0 {
				t.Errorf("accepted %s -> %s", tc.from, tc.to)
			}
			continue
		}
		if err != nil || !got.ObservedAt.Equal(ts) {
			t.Fatalf("sample: %v", err)
		}
		actions := dyn.Actions()
		if len(actions) != 1 || actions[0].GetVerb() != "get" || actions[0].GetResource().String() != "metrics.k8s.io/v1beta1, Resource=pods" || actions[0].GetNamespace() != "dev" {
			t.Fatalf("unexpected actions %v", actions)
		}
		ev, err := ai.Project(contract.Decision{Allowed: true, Level: 1, Scope: src.Scope}, got)
		if err != nil || string(ev.Sanitized) != `{"cpuMilli":1,"memoryBytes":1049600}` {
			t.Fatalf("metrics projection: %s %v", ev.Sanitized, err)
		}
		started := src
		started.ObservedAt = ts.Add(-time.Second)
		if got, err := metricSource(t.Context(), dyn, pod, started); err != nil || !got.ObservedAt.Equal(ts) {
			t.Error("lost a sample produced during the read")
		}
		replacement := pod.DeepCopy()
		replacement.SetCreationTimestamp(metav1.NewTime(ts.Add(-time.Second)))
		if got, err := metricSource(t.Context(), dyn, replacement, src); err == nil || len(got.Raw) != 0 {
			t.Error("accepted window spanning pod replacement")
		}
		srcUntil := src
		srcUntil.Scope.Until = ts.Add(-time.Second)
		if got, err := metricSource(t.Context(), dyn, pod, srcUntil); err == nil || len(got.Raw) != 0 {
			t.Error("accepted sample after grant end")
		}
	}
}

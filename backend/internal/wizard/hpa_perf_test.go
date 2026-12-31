package wizard

import (
	"strconv"
	"testing"
)

func BenchmarkP4HPA(b *testing.B) {
	for _, n := range []int{2, 100, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var zero int32
			h := HPAInput{Name: "test", Namespace: "ns", TargetKind: "Deployment", TargetName: "test", MinReplicas: &zero, MaxReplicas: 10, Metrics: make([]HPAMetricInput, n)}
			for i := range h.Metrics {
				h.Metrics[i] = HPAMetricInput{Type: "Resource", ResourceName: "cpu", TargetType: "Utilization", TargetAverageValue: 60}
			}
			h.Metrics[n-1] = HPAMetricInput{Type: "External", MetricName: "depth", TargetType: "Value", TargetAverageValue: 20}
			b.ReportAllocs()
			for b.Loop() {
				if errs := h.Validate(); len(errs) > 0 {
					b.Fatal(errs)
				}
			}
		})
	}
}

func TestP4MetricErrorOrder(t *testing.T) {
	var zero int32
	h := HPAInput{Name: "test", Namespace: "ns", TargetKind: "Deployment", TargetName: "test", MinReplicas: &zero, MaxReplicas: 1, Metrics: []HPAMetricInput{{Type: "Resource"}}}
	check := func(want ...string) {
		t.Helper()
		errs := h.Validate()
		if len(errs) != len(want) {
			t.Fatalf("errors %+v, want fields %v", errs, want)
		}
		for i, e := range errs {
			if e.Field != want[i] {
				t.Fatalf("error %d: got %q, want %q", i, e.Field, want[i])
			}
		}
	}
	check("minReplicas", "metrics[0].resourceName", "metrics[0].targetType", "metrics[0].targetAverageValue")
	h.Metrics = append(h.Metrics, HPAMetricInput{Type: "External"})
	check("metrics[0].resourceName", "metrics[0].targetType", "metrics[0].targetAverageValue", "metrics[1].metricName", "metrics[1].targetType", "metrics[1].targetAverageValue")
}

func BenchmarkP4InvalidHPA(b *testing.B) {
	var zero int32
	h := HPAInput{Name: "api", Namespace: "default", TargetKind: "Deployment", TargetName: "api", MinReplicas: &zero, MaxReplicas: 5, Metrics: make([]HPAMetricInput, 1000)}
	b.ReportAllocs()
	for b.Loop() {
		if got := len(h.Validate()); got != 4001 {
			b.Fatal(got)
		}
	}
}

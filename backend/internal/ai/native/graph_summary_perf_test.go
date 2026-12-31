package native

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/diagnostics"
)

func BenchmarkP4GraphSummary(b *testing.B) {
	for _, n := range []int{0, 16, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			results := []diagnostics.Result{{RuleName: "readiness", Status: "fail"}}
			for i := range n {
				results[0].Links = append(results[0].Links, diagnostics.Link{Kind: "Pod", Name: fmt.Sprintf("pod-%d", i)})
			}
			src := ai.Source{Target: "test"}
			target := new(diagnostics.DiagnosticTarget)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := graphSummary(src, target, results); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A later inconclusive result must still downgrade completeness when an
// earlier failure has already determined the displayed status.
func TestP4GraphSummaryProjection(t *testing.T) {
	for _, tc := range []struct {
		statuses     []string
		name, status string
		complete     bool
	}{
		{[]string{"pass", "pass"}, "rule-0", "pass", true},
		{[]string{"pass", "warn"}, "rule-1", "unknown", true},
		{[]string{"warn", "fail", "fail"}, "rule-1", "fail", true},
		{[]string{"fail", "unsupported"}, "rule-0", "fail", false},
	} {
		var results []diagnostics.Result
		for i, status := range tc.statuses {
			results = append(results, diagnostics.Result{RuleName: fmt.Sprintf("rule-%d", i), Status: status, Message: "detail", Remediation: "remediation", Links: []diagnostics.Link{{Kind: "Pod", Name: "linked-pod"}}})
		}
		got, err := graphSummary(ai.Source{Target: "test", Complete: true}, new(diagnostics.DiagnosticTarget), results)
		if err != nil {
			t.Fatal(err)
		}
		var summary map[string]string
		if err := json.Unmarshal(got.Raw, &summary); err != nil {
			t.Fatal(err)
		}
		if len(summary) != 3 || summary["target"] != "test" || summary["name"] != tc.name || summary["status"] != tc.status || got.Complete != tc.complete {
			t.Errorf("%v: summary %s, complete %t", tc.statuses, got.Raw, got.Complete)
		}
	}
}

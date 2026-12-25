package monitor

import (
	"context"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

// ValidCollection preserves event-only monitors by default. An explicit rule
// must match both the trigger source and the exact authorized fields.
func ValidCollection(c contract.MonitorConfig) bool {
	r := c.Collection
	if r == nil {
		return slices.Contains([]string{"alert", "rollout", "diagnostic"}, c.Source) &&
			slices.Equal(c.Fields, []string{"metadata", "output"})
	}
	_, _, _, uid, kind := ai.NativeTarget(c.Target)
	if kind == "" || uid == "absent" || r.Mode != c.Source || !c.Budget.ValidMaximum() ||
		!c.Budget.CostKnown || c.Budget.CostMicros <= 0 || r.IntervalSeconds < 60 ||
		86400%r.IntervalSeconds != 0 || r.MaxSeconds < 1 || r.MaxSeconds > 30 {
		return false
	}
	switch r.Mode {
	case "scheduled":
		return kind == "Deployment" && slices.Equal(c.Fields, []string{"output", "status"}) &&
			r.WindowSeconds == 0 && r.SampleEvery == 0 && r.MaxLines == 0 && r.MaxBytes == 0
	case "continuous":
		return kind == "Pod" && slices.Equal(c.Fields, []string{"logs", "output"}) &&
			r.IntervalSeconds <= 3600 && r.WindowSeconds >= 1 && r.WindowSeconds <= r.IntervalSeconds &&
			r.SampleEvery >= 1 && r.SampleEvery <= 100 && r.MaxLines >= 1 && r.MaxLines <= 200 &&
			r.MaxBytes >= 1024 && r.MaxBytes <= 64<<10 && int64(r.MaxBytes) <= c.Budget.Bytes
	}
	return false
}

// WindowEnd returns the latest closed UTC boundary, even after downtime.
func WindowEnd(now time.Time, rule contract.CollectionRule) time.Time {
	return now.UTC().Truncate(time.Duration(rule.IntervalSeconds) * time.Second)
}

// LogSummary runs between live owner and delegate authorization checks.
func LogSummary(ctx context.Context, clients k8s.ClusterClients, m contract.Monitor, d contract.Decision, start, end time.Time) (contract.WindowSummary, error) {
	c := m.Config
	if c.Source != "continuous" || !ValidCollection(c) || !end.Equal(WindowEnd(end, *c.Collection)) ||
		!start.Equal(end.Add(-time.Duration(c.Collection.WindowSeconds)*time.Second)) {
		return contract.WindowSummary{}, contract.ErrDispatchDenied
	}
	return native.MonitorLogs(ctx, clients, m, d, start, end)
}

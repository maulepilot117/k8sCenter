package remediation

import (
	"context"
	"time"
)

// A timer callback may still be queued when a late response arrives.
func canaryExpired(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	return ctx.Err() != nil || bounded && !time.Now().Before(deadline)
}

// Poll only a known progressing rollout. The first unknown or unexpected
// observation is terminal, even if a subsequent read might look healthy.
func verifyHealth(ctx context.Context, c Config, sample Sample, replicas int, authorized func(context.Context) bool) string {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for !canaryExpired(ctx) {
		if !authorized(ctx) {
			return "access_changed"
		}
		healthy, err := c.Target.Healthy(ctx, c.Permit, sample, replicas)
		if canaryExpired(ctx) {
			break
		}
		if err != nil {
			return "impact"
		}
		if healthy {
			return "limit_reached"
		}
		select {
		case <-ctx.Done():
			return "health_failed"
		case <-ticker.C:
		}
	}
	return "health_failed"
}

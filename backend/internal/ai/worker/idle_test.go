package worker

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type idleClaims struct {
	Client
	at []time.Time
}

func (c *idleClaims) Claim(_ context.Context, _ string) (*contract.WorkerGrant, error) {
	c.at = append(c.at, time.Now())
	return nil, nil
}
func TestHealthyIdleWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := new(idleClaims)
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 140*time.Second)
		defer cancel()
		_ = Run(ctx, c, "shared")
		var waits []int64
		for i := 1000; i < 13000; i++ {
			arrival := start.Add(time.Duration(i) * 10 * time.Millisecond)
			for _, stamp := range c.at {
				if !stamp.Before(arrival) {
					waits = append(waits, stamp.Sub(arrival).Milliseconds())
					break
				}
			}
		}
		slices.Sort(waits)
		p95 := waits[len(waits)*95/100]
		t.Logf("idle claim p95=%d ms, calls per 140s=%d", p95, len(c.at))
		if p95 > 2100 || len(c.at) > 85 || len(waits) != 12000 {
			t.Fatal("claim delay or request budget")
		}
	})
}

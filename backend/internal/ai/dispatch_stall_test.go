package ai

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type stalledFence struct {
	DispatchStore
	combined bool
	calls    int
}

func (s *stalledFence) CheckDispatch(ctx context.Context, _ contract.Lease, _ contract.DispatchAttempt) error {
	s.calls++
	<-ctx.Done()
	return ctx.Err()
}

func (s *stalledFence) CheckDispatchWithRun(ctx context.Context, l contract.Lease, a contract.DispatchAttempt, _ any) (bool, error) {
	s.combined = true
	return true, s.CheckDispatch(ctx, l, a)
}

func TestStalledDispatchFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(stalledFence)
		d := Dispatcher{Store: s, Service: &Service{Agents: &Registry{}}}
		var a contract.DispatchAttempt
		a.Consent.Purpose = "investigation"
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go d.watchDispatch(ctx, cancel, contract.Lease{}, a, done)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("stalled watch failed to cancel")
		}
		t.Logf("combined=%t cancellation=%v", s.combined, time.Since(start))
		if !s.combined || s.calls != 1 || ctx.Err() == nil || time.Since(start) != 1250*time.Millisecond {
			t.Fatal("changed cancellation budget")
		}
	})
}

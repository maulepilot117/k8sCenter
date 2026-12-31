// Package discovery coordinates local endpoint probes.
package discovery

import (
	"context"
	"sync"
)

// Flight shares only overlapping refreshes on one discoverer. Each discoverer
// owns its cluster, client and configuration. No result survives a refresh.
type Flight struct {
	mu        sync.Mutex
	active    chan struct{}
	completed uint64
}

// Do runs refresh in the initiating caller. A waiter can leave independently.
// If the leader is canceled, a live waiter retries with its own context.
func (f *Flight) Do(ctx context.Context, refresh func(context.Context)) {
	f.mu.Lock()
	// A retry can finish before all waiters wake. Those callers were already
	// waiting for that refresh and must not each start another one.
	observed := f.completed
	for f.active != nil && f.completed == observed {
		done := f.active
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		f.mu.Lock()
	}
	if f.completed != observed || ctx.Err() != nil {
		f.mu.Unlock()
		return
	}
	f.active = make(chan struct{})
	f.mu.Unlock()

	complete := false
	defer func() {
		f.mu.Lock()
		if complete {
			f.completed++
		}
		close(f.active)
		f.active = nil
		f.mu.Unlock()
	}()
	refresh(ctx)
	complete = ctx.Err() == nil
}

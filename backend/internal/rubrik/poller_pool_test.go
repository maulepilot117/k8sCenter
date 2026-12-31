package rubrik

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/store"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type poolStore struct {
	PollerStore
	entered      chan string
	release      chan struct{}
	mu           sync.Mutex
	active, peak int
}

func (s *poolStore) ListMappings(context.Context, string) ([]store.RubrikClusterMapping, error) {
	return []store.RubrikClusterMapping{{ClusterID: "slow"}, {ClusterID: "slow"}, {ClusterID: "fast"}, {ClusterID: "last"}}, nil
}
func (s *poolStore) AcquireOrRenewPollerLease(ctx context.Context, id, _ string, _ time.Duration) (store.RubrikPollerLease, error) {
	s.mu.Lock()
	s.active++
	s.peak = max(s.active, s.peak)
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.active--; s.mu.Unlock() }()
	s.entered <- id
	if id == "slow" {
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	}
	return store.RubrikPollerLease{}, store.ErrRubrikPollerLeaseHeld
}
func TestPollerMappingPool(t *testing.T) {
	s := &poolStore{entered: make(chan string, 4), release: make(chan struct{})}
	p := NewPoller(&Service{logger: slog.Default()}, s, "holder")
	done := make(chan struct{})
	go func() { defer close(done); p.tick(t.Context()) }()
	seen := map[string]bool{}
	for range 3 {
		select {
		case id := <-s.entered:
			seen[id] = true
		case <-time.After(2 * time.Second):
			close(s.release)
			<-done
			t.Fatal("blocked behind slow mapping")
		}
	}
	close(s.release)
	<-done
	if len(seen) != 3 || len(s.entered) != 0 || s.peak > 2 {
		t.Fatalf("seen %v extra %d peak %d", seen, len(s.entered), s.peak)
	}
}

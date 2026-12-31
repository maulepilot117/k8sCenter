package k8s

import (
	"context"
	"errors"
	"github.com/kubecenter/kubecenter/internal/store"
	"log/slog"
	"testing"
	"time"
)

type scheduledProbeStore struct {
	ClusterStatusStore
	slow, fast, release chan struct{}
}

func (s *scheduledProbeStore) List(context.Context) ([]store.ClusterRecord, error) {
	return []store.ClusterRecord{{ID: "slow"}, {ID: "fast"}}, nil
}
func (s *scheduledProbeStore) Get(ctx context.Context, id string) (*store.ClusterRecord, error) {
	if id == "slow" {
		close(s.slow)
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	} else {
		close(s.fast)
	}
	return nil, errors.New("stop at store")
}
func TestProbeSchedulingAndExclusion(t *testing.T) {
	s := &scheduledProbeStore{slow: make(chan struct{}), fast: make(chan struct{}), release: make(chan struct{})}
	p := NewClusterProber(s, "", nil, slog.Default())
	done := make(chan struct{})
	go func() { defer close(done); p.probeAll(t.Context()) }()
	defer func() { close(s.release); <-done }()
	for _, ch := range []chan struct{}{s.slow, s.fast} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked behind another cluster")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.ProbeOne(ctx, "slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("duplicate probe reached store: %v", err)
	}
}

func TestStaleProbeDoesNotEmit(t *testing.T) {
	fs := &fakeProbeStore{records: map[string]*store.ClusterRecord{"a": {ID: "a", UpdatedAt: time.Now()}}}
	p := NewClusterProber(fs, "", func(context.Context, string, string, string) { t.Fatal("stale notification") }, slog.Default())
	if err := p.recordProbe(t.Context(), &store.ClusterRecord{ID: "a"}, StatusConnected, "", "", 1); err == nil || len(fs.updates) > 0 {
		t.Fatal("accepted stale probe")
	}
}

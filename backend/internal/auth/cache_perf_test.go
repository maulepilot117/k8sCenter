package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type delayedEpoch struct{ reads atomic.Int64 }

func (s *delayedEpoch) SessionEpoch(context.Context, string) (int64, error) {
	s.reads.Add(1)
	time.Sleep(4 * time.Millisecond)
	return 2, nil
}

func BenchmarkP3Epoch(b *testing.B) {
	s := new(delayedEpoch)
	v := NewTokenValidator(nil, s)
	for b.Loop() {
		v.InvalidateEpoch("user")
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if !errors.Is(v.CheckEpoch(b.Context(), "local", "user", 1), ErrSessionRevoked) {
					b.Error("revoked stream accepted")
				}
			})
		}
		wg.Wait()
	}
	b.ReportMetric(float64(s.reads.Load())/float64(b.N), "reads/op")
}

func BenchmarkP3RBAC(b *testing.B) {
	var retained int
	for b.Loop() {
		f := new(rulesFactory)
		c := NewRBACChecker(f, slog.Default())
		for i := range rbacCacheMaxSize + 1 {
			if _, err := c.GetSummary(b.Context(), &User{KubernetesUsername: fmt.Sprint(i)}, nil); err != nil {
				b.Fatal(err)
			}
		}
		retained += len(c.cache)
	}
	b.ReportMetric(float64(retained)/float64(b.N), "retained/op")
}

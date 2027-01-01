//go:build queueprofile

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Track only the interval from the advisory lock reply to the commit
// reply. This includes round trips and is a proxy for lock hold time.
// No SQL, arguments or job identifiers are retained.
type queueProfileTracer struct{}
type queueSample struct {
	start        time.Time
	held         time.Duration
	lock, commit bool
}
type queueProfileKey struct{}

func (queueProfileTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if s, ok := ctx.Value(queueProfileKey{}).(*queueSample); ok {
		s.lock = strings.HasPrefix(d.SQL, queueLockSQL)
		s.commit = strings.EqualFold(d.SQL, "commit")
	}
	return ctx
}
func (queueProfileTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if s, ok := ctx.Value(queueProfileKey{}).(*queueSample); ok && d.Err == nil {
		if s.lock && d.CommandTag.RowsAffected() > 0 {
			s.start = time.Now()
		}
		if s.commit && !s.start.IsZero() {
			s.held = time.Since(s.start)
		}
	}
}

// Run with a disposable test database using go test -tags queueprofile
// -v -count=1 -run '^TestAIQueueBurstProfile$' ./internal/store.
func TestAIQueueBurstProfile(t *testing.T) {
	ctx := t.Context()
	fixture := aiQueueFixture(t)
	for _, width := range []int{1, 4, 12} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			cfg := fixture.db.Pool.Config()
			cfg.MaxConns = int32(width)
			cfg.MinConns = 0
			cfg.ConnConfig.Tracer = queueProfileTracer{}
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
			if err := s.ConfigurePools(ctx, width, 0, 0); err != nil {
				t.Fatal(err)
			}
			times := map[string][]time.Duration{}
			var mu sync.Mutex
			claim := func(phase string) string {
				sample := &queueSample{}
				start := time.Now()
				lease, err := s.Claim(context.WithValue(ctx, queueProfileKey{}, sample), "worker", "shared")
				elapsed := time.Since(start)
				if phase == "empty" && !errors.Is(err, contract.ErrNoJob) || phase != "empty" && err != nil {
					t.Errorf("%s unexpected claim result %v", phase, err)
				}
				mu.Lock()
				defer mu.Unlock()
				times[phase] = append(times[phase], elapsed)
				times[phase+"_held"] = append(times[phase+"_held"], sample.held)
				return lease.JobID
			}
			for range 30 {
				for range 4 {
					claim("empty")
				}
				want := map[string]bool{}
				for range width {
					job := aiQueueJob("interactive")
					if _, err := s.Enqueue(ctx, job); err != nil {
						t.Fatal(err)
					}
					want[job.ID] = true
				}
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := s.Claim(cancelled, "worker", "shared"); err == nil {
					t.Fatal("cancelled claim succeeded")
				}
				got := make([]string, width)
				var wg sync.WaitGroup
				for i := range got {
					wg.Go(func() { got[i] = claim("busy") })
				}
				wg.Wait()
				for _, id := range got {
					if !want[id] {
						t.Fatal("duplicate or unknown lease")
					}
					delete(want, id)
				}
				if _, err := pool.Exec(ctx, "DELETE FROM ai_jobs"); err != nil {
					t.Fatal(err)
				}
			}
			for phase, values := range times {
				slices.Sort(values)
				n := len(values)
				t.Logf("width=%d phase=%s count=%d p95_us=%d p99_us=%d", width, phase, n, values[(95*n-1)/100].Microseconds(), values[(99*n-1)/100].Microseconds())
			}
		})
	}
}

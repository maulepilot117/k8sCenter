package store

import (
	"context"
	"errors"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestDispatchPollBudget(t *testing.T) {
	ctx := t.Context()
	s, _, j, a := readAdmissionFixture(t)
	thread := contract.Thread{ID: j.Scope.InvestigationID, ClusterID: j.Scope.ClusterID, OwnerID: j.Scope.ActorID, Data: []byte("{}")}
	if err := s.AdmitThread(ctx, j, &thread, "", 0); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	for _, combined := range []bool{false, true} {
		before := s.db.Pool.Stat().AcquireCount()
		start := time.Now()
		for range 20 {
			if combined {
				if used, err := s.CheckDispatchWithRun(ctx, l, a, s); !used || err != nil {
					t.Fatalf("combined %v %v", used, err)
				}
			} else {
				if err := s.CheckDispatch(ctx, l, a); err != nil {
					t.Fatal(err)
				}
				if _, _, err := s.CheckAgentRun(ctx, j.Scope); err != nil {
					t.Fatal(err)
				}
			}
		}
		acquisitions := s.db.Pool.Stat().AcquireCount() - before
		t.Logf("combined=%t acquisitions=%d elapsed=%v", combined, acquisitions, time.Since(start))
		if combined && acquisitions != 20 {
			t.Fatal(acquisitions)
		}
	}
	if used, _ := s.CheckDispatchWithRun(ctx, l, a, &AIStore{}); used {
		t.Fatal("different registry")
	}
	if err := s.ExpireAgentRun(ctx, j.Scope); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckDispatchWithRun(ctx, l, a, s); err == nil {
		t.Fatal("expired run")
	}
}
func TestPoolPressure(t *testing.T) {
	url := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires PostgreSQL")
	}
	db, err := New(t.Context(), url, 2, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c1, err := db.Pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Release()
	c2, err := db.Pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err = db.Pool.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	c1.Release()
	c2.Release()
	var waits [120]time.Duration
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			for j := range 10 {
				start := time.Now()
				c, err := db.Pool.Acquire(t.Context())
				if err != nil {
					t.Error(err)
					return
				}
				waits[i*10+j] = time.Since(start)
				_, err = c.Exec(t.Context(), "SELECT pg_sleep(0.001)")
				c.Release()
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	slices.Sort(waits[:])
	t.Logf("acquired=%d canceled=%d wait=%s p99=%v", db.Pool.Stat().AcquireCount(), db.Pool.Stat().CanceledAcquireCount(), db.Pool.Stat().EmptyAcquireWaitTime(), waits[118])
	if db.pressure.timeouts.Load() != 1 || db.Pool.Stat().EmptyAcquireWaitTime() == 0 {
		t.Fatal("pressure missing")
	}
}

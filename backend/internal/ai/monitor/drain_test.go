package monitor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestDrainDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, limit := range []int{1, 4} {
			pending := 12
			start := time.Now()
			tick := func(ctx context.Context, _ time.Time, claimed *bool) error {
				if pending != 0 {
					pending--
					*claimed = true
					time.Sleep(10 * time.Millisecond)
				}
				return nil
			}
			for pending > 0 {
				time.Sleep(5*time.Second - time.Since(start)%(5*time.Second))
				if err := drainDue(t.Context(), limit, tick); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("batch=%d last window=%v", limit, time.Since(start))
			if time.Since(start) > time.Duration(12/limit)*5*time.Second+50*time.Millisecond {
				t.Fatal("late")
			}
		}
		n := 0
		if err := drainDue(t.Context(), 4, func(ctx context.Context, now time.Time, claimed *bool) error {
			n++
			*claimed = n < 2
			return nil
		}); err != nil || n != 2 {
			t.Fatal("did not stop after empty claim")
		}
		n = 0
		if err := drainDue(t.Context(), 4, func(ctx context.Context, now time.Time, claimed *bool) error {
			n++
			*claimed = true
			time.Sleep(6 * time.Second)
			return nil
		}); err != nil || n != 1 {
			t.Fatal("slow tick admitted another window")
		}
	})
}

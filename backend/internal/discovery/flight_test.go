package discovery

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestFlight(t *testing.T) {
	for _, abort := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var f, other Flight
			var runs atomic.Int32
			refresh := func(context.Context) { runs.Add(1) }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			go f.Do(ctx, func(context.Context) { <-release })
			synctest.Wait()
			waiter, leave := context.WithCancel(t.Context())
			left := make(chan struct{})
			go func() { defer close(left); f.Do(waiter, refresh) }()
			for range 8 {
				go f.Do(t.Context(), refresh)
			}
			synctest.Wait()
			leave()
			<-left
			other.Do(t.Context(), refresh)
			if runs.Load() != 1 {
				t.Fatal("unexpected overlap or shared scope")
			}
			if abort {
				cancel()
			}
			close(release)
			synctest.Wait()
			if !abort && runs.Load() != 1 || abort && runs.Load() != 2 {
				t.Fatal("unexpected refreshes", runs.Load())
			}
			n := runs.Load()
			f.Do(t.Context(), refresh)
			if runs.Load() != n+1 {
				t.Fatal("sequential refresh skipped")
			}
		})
	}
}

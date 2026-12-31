package retention

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgconn"
	"testing"
	"testing/synctest"
	"time"
)

type fakeBatches struct {
	remaining int
	cancel    context.CancelFunc
}

func (f *fakeBatches) Exec(ctx context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	if f.cancel != nil {
		f.cancel()
	}
	if f.remaining == 0 {
		return pgconn.NewCommandTag("DELETE 0"), nil
	}
	f.remaining--
	return pgconn.NewCommandTag("DELETE 1"), nil
}
func TestSweepPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		n, err := Sweep(t.Context(), &fakeBatches{remaining: 250}, "", start, 1)
		if n != 250 || err != nil || time.Since(start) != time.Second {
			t.Fatal(n, err, time.Since(start))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		start = time.Now()
		n, err = Sweep(ctx, &fakeBatches{remaining: 250}, "", start, 1)
		if n != 250 || err != nil || time.Since(start) != 0 {
			t.Fatal(n, err, time.Since(start))
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		n, err = Sweep(ctx, &fakeBatches{remaining: 2, cancel: stop}, "", start, 1)
		if n != 1 || !errors.Is(err, context.Canceled) {
			t.Fatal(n, err)
		}
	})
}

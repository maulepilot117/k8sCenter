package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestWarmPermissionChecks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var seen [12]atomic.Int32
	release := make(chan struct{})
	err := RunWarmPermissionChecks(ctx, len(seen), func(ctx context.Context, i int) error {
		seen[i].Add(1)
		switch i {
		case 0:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		case 1:
			close(release)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range seen {
		if seen[i].Load() != 1 {
			t.Fatalf("check %d skipped or duplicated", i)
		}
	}
	if err := RunWarmPermissionChecks(ctx, 4, func(context.Context, int) error { panic("fixture") }); !errors.Is(err, errPermissionPanic) {
		t.Fatalf("panic returned %v", err)
	}
	cancel()
	if err := RunWarmPermissionChecks(ctx, 4, func(context.Context, int) error { t.Error("ran after cancellation"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

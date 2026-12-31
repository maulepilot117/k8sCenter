package auth

import (
	"context"
	"errors"
	"testing"
)

func TestPermissionTaskFailure(t *testing.T) {
	for _, n := range []int{1, 8} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := RunPermissionChecks(ctx, n, func(context.Context, int) error { t.Error("ran canceled task"); return nil }); err != context.Canceled {
			t.Fatal(err)
		}
		if err := RunPermissionChecks(t.Context(), n, func(ctx context.Context, i int) error {
			if i == 0 {
				panic("synthetic")
			}
			<-ctx.Done()
			return ctx.Err()
		}); err != errPermissionPanic {
			t.Fatal(err)
		}
	}
}

func TestPermissionWorkerCancelCause(t *testing.T) {
	failure := errors.New("review unavailable")
	for _, n := range []int{1, 8} {
		var first context.Context
		err := RunPermissionChecks(t.Context(), n, func(work context.Context, i int) error {
			if i == 0 {
				first = work
				return failure
			}
			<-work.Done()
			if context.Cause(work) != failure {
				t.Errorf("worker cause = %v", context.Cause(work))
			}
			return work.Err()
		})
		if err != failure || first == nil || context.Cause(first) != failure {
			t.Fatalf("%d tasks lost cancellation cause, error = %v", n, err)
		}
	}
}

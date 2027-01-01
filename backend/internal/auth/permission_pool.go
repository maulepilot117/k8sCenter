package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

var errPermissionPanic = errors.New("permission check panicked")

// RunPermissionChecks bounds the number of outstanding Kubernetes reviews
// per request. A worker owns its index until completion. Callers decide
// whether a failed review aborts the request or only omits that result.
func RunPermissionChecks(ctx context.Context, n int, check func(context.Context, int) error) error {
	return runPermissionChecks(ctx, n, check, false)
}

// RunWarmPermissionChecks lets the caller drain a hot group inline. If a
// review blocks, the other workers join without waiting for it to finish.
// Scheduling is the only difference. No decision or TTL is reused here.
func RunWarmPermissionChecks(ctx context.Context, n int, check func(context.Context, int) error) error {
	return runPermissionChecks(ctx, n, check, true)
}

func runPermissionChecks(ctx context.Context, n int, check func(context.Context, int) error, warm bool) error {
	if n <= 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	if n == 1 {
		// Preserve the child lifetime and never turn a recovered panic
		// into a successful authorization check.
		work, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		err := errPermissionPanic
		recoverutil.Safe(nil, "permission checks", func() { err = check(work, 0) })
		if err != nil {
			cancel(err)
			return err
		}
		return ctx.Err()
	}
	const workers = 4
	// Count the caller as one worker. This saves a goroutine and avoids
	// handing the whole check set off to the scheduler on a warm request.
	work, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var once sync.Once
	var first error
	run := func() error {
		for work.Err() == nil {
			i := int(next.Add(1) - 1)
			if i >= n {
				return nil
			}
			if err := check(work, i); err != nil {
				return err
			}
		}
		return work.Err()
	}
	worker := func() {
		err := errPermissionPanic
		recoverutil.Safe(nil, "permission checks", func() { err = run() })
		if err != nil {
			once.Do(func() {
				first = err
				cancel(err)
			})
		}
	}
	var wg sync.WaitGroup
	start := func() {
		for range min(workers, n) - 1 {
			wg.Go(worker)
		}
	}
	if warm {
		// Hold a slot until the timer either stops or has added its workers.
		// This keeps Wait from racing with a late Add.
		wg.Add(1)
		timer := time.AfterFunc(100*time.Microsecond, func() {
			defer wg.Done()
			start()
		})
		worker()
		if timer.Stop() {
			wg.Done()
		}
	} else {
		start()
		worker()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

package auth

import (
	"context"
	"sync/atomic"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"golang.org/x/sync/errgroup"
)

// RunPermissionChecks bounds the number of outstanding Kubernetes reviews
// per request. A worker owns its index until completion. Callers decide
// whether a failed review aborts the request or only omits that result.
func RunPermissionChecks(ctx context.Context, n int, check func(context.Context, int) error) error {
	const workers = 4
	g, work := errgroup.WithContext(ctx)
	var next atomic.Int64
	for range min(workers, n) {
		recoverutil.Go(g, nil, "permission checks", func() error {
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
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

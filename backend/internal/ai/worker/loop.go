package worker

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// No job content, tool arguments or identity cross the worker channel.
// Only the backend can issue another step under the same renewable lease.
func investigationLoop(ctx context.Context, c Client, grant func() *contract.WorkerGrant) error {
	for step := 0; step < 16; step++ {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := c.Dispatch(ctx, *grant()); err != nil {
			return err
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		action, err := c.Next(ctx, *grant())
		if err != nil {
			return err
		}
		switch action {
		case "parked":
			return nil
		case "investigate":
		default:
			return contract.ErrInvalidJob
		}
	}
	return contract.ErrBudgetExceeded
}

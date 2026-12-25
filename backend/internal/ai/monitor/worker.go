package monitor

import (
	"context"
	"errors"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// WorkerBridge routes by the durable association, never by an action or
// monitor identifier supplied by the worker.
type WorkerBridge struct {
	Monitors    *MonitorService
	Interactive interface {
		Next(context.Context, contract.Lease) (string, error)
		Ready(context.Context, contract.Lease) (bool, error)
		Dispatch(context.Context, contract.Lease) error
	}
}

func (b WorkerBridge) Next(ctx context.Context, l contract.Lease) (string, error) {
	_, err := b.Monitors.Store.MonitorRun(ctx, l.JobID)
	if errors.Is(err, contract.ErrNoJob) {
		return b.Interactive.Next(ctx, l)
	}
	if err != nil {
		return "", err
	}
	return "monitor", nil
}

func (b WorkerBridge) Ready(ctx context.Context, l contract.Lease) (bool, error) {
	_, err := b.Monitors.Store.MonitorRun(ctx, l.JobID)
	if errors.Is(err, contract.ErrNoJob) {
		return b.Interactive.Ready(ctx, l)
	}
	return err == nil, err
}

func (b WorkerBridge) Dispatch(ctx context.Context, l contract.Lease) error {
	_, err := b.Monitors.Store.MonitorRun(ctx, l.JobID)
	if errors.Is(err, contract.ErrNoJob) {
		return b.Interactive.Dispatch(ctx, l)
	}
	if err != nil {
		return err
	}
	return b.Monitors.Dispatch(ctx, l)
}

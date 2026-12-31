// Package worker runs an isolated AI worker over the private backend API.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Client is safe for concurrent renewal during a step. Claim returns nil, nil
// when the pool is empty.
type Client interface {
	Claim(context.Context, string) (*contract.WorkerGrant, error)
	Renew(context.Context, contract.WorkerGrant) (*contract.WorkerGrant, error)
	Next(context.Context, contract.WorkerGrant) (string, error)
	Dispatch(context.Context, contract.WorkerGrant) error
	Event(context.Context, contract.WorkerGrant, contract.Event) (int64, error)
	Finish(context.Context, contract.WorkerGrant, string) error
}

// Run owns one job at a time. After an ambiguous result only the backend
// decides whether the job may be claimed again.
func Run(ctx context.Context, client Client, pool string) error {
	if client == nil || !validPool(pool) {
		return contract.ErrInvalidJob
	}
	delay := time.Second
	claimFailed := false
	for ctx.Err() == nil {
		grant, err := client.Claim(ctx, pool)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		// Report transitions only. Never log a grant, response or raw error.
		if err != nil && !claimFailed {
			slog.Warn("AI worker claim failed, check backend connectivity and pool credentials", "pool", pool)
		} else if err == nil && claimFailed {
			slog.Info("AI worker claim endpoint recovered", "pool", pool)
		}
		claimFailed = err != nil
		if err == nil && grant != nil && grant.Pool == pool && runJob(ctx, client, grant) == nil {
			delay = time.Second
			continue
		}
		// Empty claims are healthy. Spread idle workers over a small
		// interval, keeping exponential backoff for failures only.
		wait := delay
		if err == nil && grant == nil {
			wait = 1800*time.Millisecond + rand.N(400*time.Millisecond)
			delay = time.Second
		} else {
			delay = min(8*time.Second, delay*2)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(wait):
		}
	}
	return context.Cause(ctx)
}

func validPool(pool string) bool {
	return pool == "shared" || pool == "interactive" || pool == "background"
}

func runJob(parent context.Context, client Client, initial *contract.WorkerGrant) error {
	if !initial.Lease.ExpiresAt.After(time.Now()) {
		return ErrStaleLease
	}
	ctx, cancel := context.WithCancelCause(parent)
	var current atomic.Pointer[contract.WorkerGrant]
	current.Store(initial)
	// Expiry cancels work even if a renewal is blocked. Never restart an
	// expired timer or accept a late renewal for a different claim.
	expiry := time.AfterFunc(time.Until(initial.Lease.ExpiresAt), func() { cancel(ErrStaleLease) })
	done := make(chan struct{})
	defer func() {
		cancel(nil)
		<-done
		expiry.Stop()
	}()
	go func() {
		defer close(done)
		ticker := time.NewTicker(contract.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				old := current.Load()
				renewCtx, stop := context.WithTimeout(ctx, contract.HeartbeatInterval)
				next, err := client.Renew(renewCtx, *old)
				stop()
				if err != nil {
					cancel(err)
					return
				}
				if next == nil || next.Pool != old.Pool || next.Lease.JobID != old.Lease.JobID ||
					next.Lease.WorkerID != old.Lease.WorkerID || next.Lease.Epoch != old.Lease.Epoch ||
					!expiry.Stop() || !old.Lease.ExpiresAt.After(time.Now()) || !next.Lease.ExpiresAt.After(time.Now()) {
					cancel(ErrStaleLease)
					return
				}
				current.Store(next)
				expiry.Reset(time.Until(next.Lease.ExpiresAt))
			}
		}
	}()

	action, err := client.Next(ctx, *initial)
	if err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	switch action {
	case "investigate":
		return investigationLoop(ctx, client, current.Load)
	case "monitor":
		// The backend seals the finding and closes this lease atomically.
		return client.Dispatch(ctx, *current.Load())
	case "parked":
		return nil
	case "dispatch":
		// Keep renewing during the call. Never retry an ambiguous result.
		if err := client.Dispatch(ctx, *current.Load()); err != nil {
			if !errors.Is(err, contract.ErrConsentRequired) {
				return err
			}
			if err := context.Cause(ctx); err != nil {
				return err
			}
			// No progress was made. Release the slot until fresh approval.
			return client.Finish(ctx, *current.Load(), "waiting")
		}
	case "wait":
	default:
		return contract.ErrInvalidJob
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	event := contract.Event{JobID: initial.Lease.JobID, Kind: "progress"}
	if _, err := client.Event(ctx, *current.Load(), event); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return client.Finish(ctx, *current.Load(), "waiting")
}

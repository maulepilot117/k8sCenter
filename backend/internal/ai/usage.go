package ai

import (
	"context"
	"errors"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type UsageReader interface {
	UsageSummary(context.Context, string) (contract.UsageSummary, error)
}

type BudgetLedger interface {
	Reserve(context.Context, string, contract.Scope, contract.Usage) error
	Settle(context.Context, string, contract.Usage) error
}

var (
	ErrProviderAttempt  = errors.New("AI provider attempt failed")
	ErrUsageUnavailable = errors.New("AI accounting unavailable")
)

// RunBudgeted runs inside RunAudited with its fresh dispatch attempt ID.
// The caller must authorize the request separately. A failed or interrupted
// attempt retains every hold, even if the provider returned partial counts.
func RunBudgeted(ctx context.Context, ledger BudgetLedger, attemptID string, scope contract.Scope, max contract.Usage,
	call func(context.Context) (contract.Usage, error)) (actual contract.Usage, err error) {
	if ledger == nil || call == nil {
		return contract.Usage{}, ErrUsageUnavailable
	}
	now := time.Now()
	if attemptID == "" || !contract.ValidBudgetScope(scope, now) || !max.ValidMaximum() ||
		max.Bytes > 1<<20 || (scope.MaxBytes > 0 && max.Bytes > scope.MaxBytes) {
		return contract.Usage{}, contract.ErrInvalidUsage
	}
	deadline := now.Add(2 * time.Minute)
	if scope.ExpiresAt.Before(deadline) {
		deadline = scope.ExpiresAt
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	if err = ledger.Reserve(ctx, attemptID, scope, max); err != nil {
		switch {
		case errors.Is(err, contract.ErrConflict):
			return contract.Usage{}, contract.ErrConflict
		case errors.Is(err, contract.ErrBudgetExceeded):
			return contract.Usage{}, contract.ErrBudgetExceeded
		case ctx.Err() != nil:
			return contract.Usage{}, ctx.Err()
		default:
			return contract.Usage{}, ErrUsageUnavailable
		}
	}
	defer func() {
		final, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if ledger.Settle(final, attemptID, actual) != nil {
			actual, err = contract.Usage{}, ErrUsageUnavailable
		}
	}()
	if err = ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	result, callErr := call(ctx)
	switch {
	case ctx.Err() != nil:
		return contract.Usage{}, ctx.Err()
	case errors.Is(callErr, context.DeadlineExceeded):
		return contract.Usage{}, context.DeadlineExceeded
	case errors.Is(callErr, context.Canceled):
		return contract.Usage{}, context.Canceled
	case callErr != nil:
		return contract.Usage{}, ErrProviderAttempt
	case !result.Fits(max):
		return contract.Usage{}, contract.ErrInvalidUsage
	default:
		return result, nil
	}
}

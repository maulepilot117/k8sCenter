package ai

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

var ErrAuditUnavailable = errors.New("AI auditing unavailable")

type Recorder interface {
	Record(context.Context, contract.AuditEntry) error
}

type AuditStore interface {
	Recorder
	ListAudit(context.Context, contract.AuditFilter) ([]contract.AuditEntry, error)
	Retention(context.Context) (contract.Retention, error)
	SetRetention(context.Context, contract.Retention) error
}

// RunAudited persists the attempt before entering run. An operation can have
// multiple attempts. A missing outcome after a crash is an unknown result,
// never permission to retry. Consent and policy checks remain the caller's job.
func RunAudited(ctx context.Context, recorder Recorder, e contract.AuditEntry, run func(*contract.AuditEntry) error) (err error) {
	if recorder == nil || run == nil {
		return ErrAuditUnavailable
	}
	if e.OperationID == "" {
		e.OperationID = uuid.NewString()
	}
	e.AttemptID = uuid.NewString()
	e.Phase = "attempt"
	e.Outcome = ""
	if e.Validate() != nil || recorder.Record(ctx, e) != nil {
		return ErrAuditUnavailable
	}
	result := e
	completed := false
	defer func() {
		// Preserve the attempt identity even if the callback updates metadata.
		result.ActorID, result.ClusterID, result.OperationID, result.AttemptID, result.Action = e.ActorID, e.ClusterID, e.OperationID, e.AttemptID, e.Action
		result.Phase = "outcome"
		if !completed {
			result.Outcome = "failure"
		} else if result.Outcome == "" {
			switch {
			case err == nil:
				result.Outcome = "success"
			case errors.Is(err, contract.ErrConflict):
				result.Outcome = "conflict"
			default:
				result.Outcome = "failure"
			}
		}
		// The request can disappear while its side effect commits. Bound
		// the final write independently, including on panic unwinding.
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if recorder.Record(final, result) != nil {
			err = ErrAuditUnavailable
		}
	}()
	if e.Action == "dispatch" && e.Verdict != "allow" {
		completed = true
		result.Outcome = "denied"
		return errors.New("AI dispatch not authorized")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	err = run(&result)
	completed = true
	return err
}

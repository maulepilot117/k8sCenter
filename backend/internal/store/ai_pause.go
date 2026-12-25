package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func RollbackAIPauseMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 59, "migrations/000059_ai_pause.down.sql")
}

func (s *AIStore) AIPaused(ctx context.Context) (bool, error) {
	var paused bool
	err := s.db.Pool.QueryRow(ctx, "SELECT paused FROM ai_pause WHERE singleton").Scan(&paused)
	return paused, err
}

// Check in a new snapshot after waiting for competing claims and pause requests.
func lockAdmission(ctx context.Context, tx pgx.Tx) error {
	if err := lockQueue(ctx, tx); err != nil {
		return err
	}
	var paused bool
	if err := tx.QueryRow(ctx, "SELECT paused FROM ai_pause WHERE singleton").Scan(&paused); err != nil {
		return err
	}
	if paused {
		return contract.ErrDispatchDenied
	}
	return nil
}

// SetAIPaused serializes with queue admission and claims. Only jobs without
// a submitted operation or transfer count as canceled. Existing recovery
// triggers retain uncertain charges and settle the matching audit attempt.
func (s *AIStore) SetAIPaused(ctx context.Context, actor, cluster string, paused bool) (int, error) {
	action := "operations.resume"
	if paused {
		action = "operations.pause"
	}
	e := contract.AuditEntry{ActorID: actor, ClusterID: cluster, Action: action, OperationID: uuid.NewString(), AttemptID: uuid.NewString(), Phase: "attempt", Verdict: "allow"}
	if err := s.Record(ctx, e); err != nil {
		return 0, err
	}
	e.Phase = "outcome"
	var canceled int
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE ai_pause SET paused=$1 WHERE singleton", paused)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrDispatchUnavailable
		}
		if paused {
			err = tx.QueryRow(ctx, `WITH stopped AS (
				UPDATE ai_jobs SET status=CASE WHEN attempt_id IS NULL AND operation_id IS NULL
					THEN 'canceled' ELSE 'uncertain' END,worker_id=NULL,lease_until=NULL,consent_wake=NULL
				WHERE status IN ('queued','running','waiting') RETURNING status)
			SELECT count(*) FROM stopped WHERE status='canceled'`).Scan(&canceled)
			if err != nil {
				return err
			}
		}
		e.Outcome = "success"
		return recordAudit(ctx, tx, e)
	})
	if err != nil {
		// A disconnect during commit is ambiguous. The unique outcome key
		// prevents a late error from contradicting a successful transition.
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		e.Outcome = "uncertain"
		_ = s.Record(final, e)
		return 0, err
	}
	return canceled, nil
}

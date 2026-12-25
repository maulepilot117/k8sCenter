package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ConfigureAIContentQuota installs a shared hard ceiling. Zero disables the
// ceiling for profiles without a quota, while continuing to track usage.
// Lowering it never discards data. Growth resumes after sufficient cleanup.
func (s *AIStore) ConfigureAIContentQuota(ctx context.Context, limitBytes int64) error {
	if limitBytes < 0 {
		return errors.New("invalid AI content quota")
	}
	tag, err := s.db.Pool.Exec(ctx, "UPDATE ai_content_quota SET limit_bytes=$1 WHERE singleton", limitBytes)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("missing AI content quota")
	}
	return nil
}

// AIContentUsage reports charged envelope bytes including key rotation
// headroom. It does not read any content or estimate physical disk usage.
func (s *AIStore) AIContentUsage(ctx context.Context) (usedBytes, limitBytes int64, err error) {
	err = s.db.Pool.QueryRow(ctx, "SELECT used_bytes,limit_bytes FROM ai_content_quota WHERE singleton").
		Scan(&usedBytes, &limitBytes)
	return
}

// IsAIContentQuota identifies the trigger's refusal even through wrapped errors.
func IsAIContentQuota(err error) bool {
	return isPgError(err, "KC056")
}

// PurgeJobContent releases expired input and event bytes while retaining
// replay, consent and operation identities. Bound both jobs and events per
// pass. A job with remaining events stays on the partial expiry index.
func (s *AIStore) PurgeJobContent(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.queueTx(ctx, func(tx pgx.Tx) error {
		// Maintenance also runs with AI disabled. Without claims or new
		// admissions, overdue jobs would otherwise never become terminal.
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		return expireJobs(ctx, tx)
	}); err != nil {
		return err
	}
	// Terminal jobs cannot be claimed again. Release the queue lock before
	// deleting content, which may wait on the installation quota counter.
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM ai_jobs
			WHERE ciphertext IS NOT NULL AND status IN ('completed','failed','expired','uncertain','canceled')
			AND created_at <= statement_timestamp() - interval '720 hours'
			ORDER BY created_at,id LIMIT 100 FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM ai_job_events WHERE (job_id,sequence) IN (
			SELECT job_id,sequence FROM ai_job_events WHERE job_id=ANY($1::uuid[])
			ORDER BY job_id,sequence LIMIT 500 FOR UPDATE SKIP LOCKED)`, ids); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE ai_jobs SET ciphertext=NULL,key_version=NULL
			WHERE id=ANY($1::uuid[]) AND NOT EXISTS (SELECT FROM ai_job_events WHERE job_id=ai_jobs.id)`, ids)
		return err
	})
}

// RollbackAIContentQuotaMigration preserves changed settings and terminal
// jobs whose payloads have already been erased.
func RollbackAIContentQuotaMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 56, "migrations/000056_ai_content_quota.down.sql")
}

package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Record writes one event in its own transaction so a failed operation
// cannot roll back its attempt. Only the database supplies identity and time.
func (s *AIStore) Record(ctx context.Context, e contract.AuditEntry) error {
	return recordAudit(ctx, s.db.Pool, e)
}

func recordAudit(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, e contract.AuditEntry) error {
	if err := e.Validate(); err != nil {
		return err
	}
	tag, err := db.Exec(ctx, `INSERT INTO ai_audit_events (
    attempt_id, operation_id, actor_id, approver_id, cluster_id, binding_id,
    action, phase, verdict, outcome, agent_id, agent_rev, route_id, route_rev,
    model, policy_rev, tool, target, input_tokens, output_tokens)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		e.AttemptID, e.OperationID, e.ActorID, e.ApproverID, e.ClusterID, e.BindingID,
		e.Action, e.Phase, e.Verdict, e.Outcome, e.AgentID, e.AgentRev, e.RouteID, e.RouteRev,
		e.Model, e.PolicyRev, e.Tool, e.Target, e.InputTokens, e.OutputTokens)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("AI audit event was not inserted")
	}
	return nil
}

// ListAudit is installation-wide. Callers must authorize access before
// applying these optional filters. Time bounds are [Since, Before).
func (s *AIStore) ListAudit(ctx context.Context, f contract.AuditFilter) ([]contract.AuditEntry, error) {
	if f.Limit == 0 {
		f.Limit = 50
	}
	if f.Limit < 1 || f.Limit > 100 {
		return nil, errors.New("invalid AI audit limit")
	}
	var since, before any
	if !f.Since.IsZero() {
		since = f.Since
	}
	if !f.Before.IsZero() {
		before = f.Before
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text,
    attempt_id::text, operation_id::text, actor_id, approver_id, cluster_id, binding_id,
    action, phase, verdict, outcome, agent_id, agent_rev, route_id, route_rev,
    model, policy_rev, tool, target, input_tokens, output_tokens, occurred_at
    FROM ai_audit_events
    WHERE ($1 = '' OR actor_id = $1) AND ($2 = '' OR action = $2)
      AND ($3 = '' OR cluster_id = $3) AND ($4 = '' OR operation_id = NULLIF($4,'')::uuid)
      AND ($5::timestamptz IS NULL OR occurred_at >= $5)
      AND ($6::timestamptz IS NULL OR occurred_at < $6)
    ORDER BY occurred_at DESC, ai_audit_events.id DESC LIMIT $7`,
		f.ActorID, f.Action, f.ClusterID, f.OperationID, since, before, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.AuditEntry, error) {
		var e contract.AuditEntry
		err := row.Scan(&e.ID, &e.AttemptID, &e.OperationID, &e.ActorID, &e.ApproverID, &e.ClusterID, &e.BindingID,
			&e.Action, &e.Phase, &e.Verdict, &e.Outcome, &e.AgentID, &e.AgentRev, &e.RouteID, &e.RouteRev,
			&e.Model, &e.PolicyRev, &e.Tool, &e.Target, &e.InputTokens, &e.OutputTokens, &e.OccurredAt)
		e.OccurredAt = e.OccurredAt.UTC()
		return e, err
	})
}

func (s *AIStore) Retention(ctx context.Context) (contract.Retention, error) {
	var r contract.Retention
	err := s.db.Pool.QueryRow(ctx, "SELECT days, revision FROM ai_retention WHERE singleton").Scan(&r.Days, &r.Revision)
	return r, err
}

func (s *AIStore) SetRetention(ctx context.Context, r contract.Retention) error {
	if r.Days < 1 || r.Days > 3650 {
		return errors.New("invalid AI retention period")
	}
	tag, err := s.db.Pool.Exec(ctx, `UPDATE ai_retention SET days=$1, revision=revision+1
    WHERE singleton AND revision=$2`, r.Days, r.Revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

// PruneAudit deletes at most limit attempts and their expired outcomes,
// returning the number of events removed. Share-lock the setting through
// deletion so a concurrent retention increase cannot take effect mid-batch.
func (s *AIStore) PruneAudit(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 1000 {
		return 0, errors.New("invalid AI audit batch size")
	}
	tag, err := s.db.Pool.Exec(ctx, `WITH policy AS (
    SELECT statement_timestamp() - days * interval '24 hours' AS cutoff
    FROM ai_retention WHERE singleton FOR SHARE
 ), expired AS (
    SELECT a.attempt_id FROM ai_audit_events a CROSS JOIN policy
    WHERE a.phase='attempt' AND a.occurred_at < policy.cutoff
      AND NOT EXISTS (
        SELECT FROM ai_dispatches d WHERE d.attempt_id=a.attempt_id AND d.outcome IS NULL
      )
      AND NOT EXISTS (
        SELECT FROM ai_audit_events o WHERE o.attempt_id=a.attempt_id
        AND o.phase='outcome' AND o.occurred_at >= policy.cutoff
      )
    ORDER BY a.occurred_at, a.id LIMIT $1 FOR UPDATE OF a SKIP LOCKED
 )
 DELETE FROM ai_audit_events e USING expired WHERE e.attempt_id=expired.attempt_id`, limit)
	return tag.RowsAffected(), err
}

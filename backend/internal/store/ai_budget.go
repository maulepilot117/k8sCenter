package store

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func validBudgetID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}

// CreateBudget installs an immutable accounting window. Backdated windows
// include existing reservations, even when the original rate was unknown.
func (s *AIStore) CreateBudget(ctx context.Context, b contract.Budget) error {
	if !validBudgetID(b.ID) || b.StartsAt.IsZero() || b.EndsAt.IsZero() ||
		!b.StartsAt.Truncate(time.Microsecond).Before(b.EndsAt.Truncate(time.Microsecond)) ||
		b.Calls <= 0 || b.Bytes <= 0 || b.Tokens <= 0 {
		return contract.ErrInvalidUsage
	}
	for _, selector := range []string{b.ActorID, b.BindingID, b.RouteID, b.AgentID, b.Model} {
		if len(selector) > 1024 || strings.TrimSpace(selector) != selector || strings.IndexFunc(selector, unicode.IsControl) >= 0 {
			return contract.ErrInvalidUsage
		}
	}
	cost := contract.Usage{CostKnown: b.CostMicros != nil, Currency: b.Currency}
	if !cost.Valid() || b.CostMicros != nil && *b.CostMicros < 0 {
		return contract.ErrInvalidUsage
	}
	tag, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_budgets
        (id,actor_id,binding_id,route_id,agent_id,model,starts_at,ends_at,calls,bytes,tokens,cost_micros,currency)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (id) DO NOTHING`,
		b.ID, b.ActorID, b.BindingID, b.RouteID, b.AgentID, b.Model, b.StartsAt.UTC(), b.EndsAt.UTC(),
		b.Calls, b.Bytes, b.Tokens, b.CostMicros, b.Currency)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

// Reserve binds one call to a durable allow attempt. A retry must have its
// own attempt and a new reservation, including after an ambiguous commit.
func (s *AIStore) Reserve(ctx context.Context, attemptID string, scope contract.Scope, maximum contract.Usage) error {
	// Only BeginDispatch can bind a model read to a live lease and consent.
	if hasReadSelection(scope) {
		return contract.ErrDispatchDenied
	}
	if !validBudgetID(attemptID) {
		return contract.ErrInvalidUsage
	}
	return pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_audit_events
            WHERE attempt_id=$1 AND phase='attempt' AND action='dispatch' AND verdict='allow'
              AND actor_id=$2 AND cluster_id=$3 AND binding_id=$4 AND route_id=$5 AND route_rev=$6
              AND agent_id=$7 AND agent_rev=$8 AND model=$9 AND policy_rev=$10 FOR UPDATE`,
			attemptID, scope.ActorID, scope.ClusterID, scope.BindingID, scope.RouteID, scope.RouteRev,
			scope.AgentID, scope.AgentRev, scope.Model, scope.PolicyRev)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}

		// An outcome's parent FK takes a key-share lock. Check again in a
		// fresh snapshot after waiting on that lock or a concurrent Reserve.
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_audit_events WHERE attempt_id=$1 AND phase='outcome')
            OR EXISTS(SELECT FROM ai_reservations WHERE attempt_id=$1)`, attemptID).Scan(&used); err != nil {
			return err
		}
		if used {
			return contract.ErrConflict
		}
		if !maximum.ValidMaximum() || !contract.ValidBudgetScope(scope, time.Now()) ||
			scope.MaxBytes > 0 && maximum.Bytes > scope.MaxBytes {
			return contract.ErrInvalidUsage
		}
		return s.reserveBudget(ctx, tx, attemptID, scope, maximum, nil)
	})
}

const matchingBudgets = `(actor_id='' OR actor_id=$1) AND (binding_id='' OR binding_id=$2)
    AND (route_id='' OR route_id=$3) AND (agent_id='' OR agent_id=$4) AND (model='' OR model=$5)`

func (s *AIStore) reserveBudget(ctx context.Context, tx pgx.Tx, attemptID string, scope contract.Scope, maximum contract.Usage, consent *contract.Consent) error {
	// SHARE permits concurrent admissions but excludes inserting a new
	// ceiling during the check. Lock future windows too in case one opens
	// while waiting for an earlier reservation.
	if _, err := tx.Exec(ctx, "LOCK TABLE ai_budgets IN SHARE MODE"); err != nil {
		return err
	}
	// Resolve after taking SHARE. A concurrent insert, including an expired
	// window on a related route, must not race an optional decision.
	optional := false
	if hasReadSelection(scope) {
		a, err := s.checkModelAccess(ctx, tx, scope)
		if err != nil {
			return err
		}
		optional = !a.BudgetRequired
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM ai_budgets WHERE `+matchingBudgets+`
        AND ends_at>statement_timestamp() ORDER BY id FOR UPDATE`,
		scope.ActorID, scope.BindingID, scope.RouteID, scope.AgentID, scope.Model); err != nil {
		return err
	}

	if consent != nil && !hasReadSelection(scope) {
		// Lock policy after the budget rows. Changes to a grant during
		// a capacity wait must invalidate this attempt before admission.
		var err error
		optional, err = s.reviewedBudgetOptional(ctx, tx, *consent)
		if err != nil {
			return err
		}
	}

	// READ COMMITTED gives this statement a fresh view of the previous
	// holder's insert. PostgreSQL SUM(bigint) returns numeric, so aggregate
	// spend cannot wrap. Unknown components retain their own ceilings.
	tag, err := tx.Exec(ctx, `WITH active AS (
        SELECT * FROM ai_budgets WHERE `+matchingBudgets+`
            AND starts_at<=statement_timestamp() AND ends_at>statement_timestamp()
    ), permitted AS (
        SELECT CASE WHEN count(*)=0 THEN $19::boolean ELSE bool_and(spent.calls < b.calls AND spent.bytes + $6::bigint <= b.bytes
            AND spent.tokens + $7::bigint <= b.tokens
            AND (b.cost_micros IS NULL OR ($8::boolean AND b.currency=$9 AND spent.priced
                AND spent.cost + $10::bigint <= b.cost_micros))) END AS allowed
        FROM active b CROSS JOIN LATERAL (
            SELECT count(*) AS calls, coalesce(sum(coalesce(actual_bytes,max_bytes)),0) AS bytes,
                coalesce(sum(coalesce(actual_input_tokens,max_input_tokens)
                           + coalesce(actual_output_tokens,max_output_tokens)),0) AS tokens,
                coalesce(sum(coalesce(actual_cost_micros,max_cost_micros)),0) AS cost,
                count(*) FILTER (WHERE currency<>b.currency OR
                    coalesce(actual_cost_micros,max_cost_micros) IS NULL) = 0 AS priced
            FROM ai_reservations r
            WHERE r.reserved_at>=b.starts_at AND r.reserved_at<b.ends_at
                AND (b.actor_id='' OR r.actor_id=b.actor_id) AND (b.binding_id='' OR r.binding_id=b.binding_id)
                AND (b.route_id='' OR r.route_id=b.route_id) AND (b.agent_id='' OR r.agent_id=b.agent_id)
                AND (b.model='' OR r.model=b.model)
        ) spent
    )
    INSERT INTO ai_reservations (actor_id,binding_id,route_id,agent_id,model,max_bytes,
        max_cost_micros,currency,max_input_tokens,max_output_tokens,attempt_id,cluster_id,
        route_revision,agent_revision,policy_revision,reserved_at)
    SELECT $1,$2,$3,$4,$5,$6,CASE WHEN $8 THEN $10 END,$9,$11,$12,$13,$14,$15,$16,$17,statement_timestamp()
    FROM permitted WHERE allowed AND clock_timestamp()<$18`,
		scope.ActorID, scope.BindingID, scope.RouteID, scope.AgentID, scope.Model, maximum.Bytes,
		maximum.Tokens(), maximum.CostKnown, maximum.Currency, maximum.CostMicros,
		maximum.InputTokens, maximum.OutputTokens, attemptID, scope.ClusterID, scope.RouteRev, scope.AgentRev,
		scope.PolicyRev, scope.ExpiresAt, optional)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrBudgetExceeded
	}
	return nil
}

// Settle finalizes the first result only. Unknowns remain NULL even on a
// completed attempt. Settlement can only reduce holds, never refund a call.
func (s *AIStore) Settle(ctx context.Context, attemptID string, actual contract.Usage) error {
	if !validBudgetID(attemptID) || !actual.Valid() {
		return contract.ErrInvalidUsage
	}
	return pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		return settleBudget(ctx, tx, attemptID, actual, false)
	})
}

// A dispatch reservation must settle inside EndDispatch with its outcome and
// job fence. Check ownership in the same snapshot as the reservation lookup.
func settleBudget(ctx context.Context, tx pgx.Tx, attemptID string, actual contract.Usage, dispatch bool) error {
	maximum := contract.Usage{BytesKnown: true, InputKnown: true, OutputKnown: true}
	err := tx.QueryRow(ctx, `SELECT max_bytes,max_input_tokens,max_output_tokens,
            max_cost_micros IS NOT NULL,coalesce(max_cost_micros,0),currency
            FROM ai_reservations WHERE attempt_id=$1 AND settled_at IS NULL
              AND EXISTS (SELECT FROM ai_dispatches WHERE attempt_id=$1) = $2 FOR UPDATE`, attemptID, dispatch).
		Scan(&maximum.Bytes, &maximum.InputTokens, &maximum.OutputTokens, &maximum.CostKnown, &maximum.CostMicros, &maximum.Currency)
	if err == pgx.ErrNoRows {
		return contract.ErrConflict
	}
	if err != nil {
		return err
	}
	if !actual.Fits(maximum) {
		return contract.ErrInvalidUsage
	}
	tag, err := tx.Exec(ctx, `UPDATE ai_reservations SET settled_at=clock_timestamp(),
            actual_bytes=CASE WHEN $2 THEN $3::bigint END,
            actual_input_tokens=CASE WHEN $4 THEN $5::bigint END,
            actual_output_tokens=CASE WHEN $6 THEN $7::bigint END,
            actual_cost_micros=CASE WHEN $8 THEN $9::bigint END,
            currency=CASE WHEN $8 THEN $10 ELSE currency END
            WHERE attempt_id=$1 AND settled_at IS NULL`, attemptID, actual.BytesKnown, actual.Bytes,
		actual.InputKnown, actual.InputTokens, actual.OutputKnown, actual.OutputTokens,
		actual.CostKnown, actual.CostMicros, actual.Currency)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// SharedModels exposes only current administrator-managed reports, without
// loading any credential or making discovery requests.
func (s *AIStore) SharedModels(ctx context.Context) ([]contract.ModelSnapshot, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT m.connection_id::text,m.connection_revision,m.model,m.observed_at,
        m.streaming,m.tools,m.structured_output,m.usage_support,m.context_limit
        FROM ai_models m JOIN ai_connections c ON c.id=m.connection_id AND c.revision=m.connection_revision
        WHERE c.shared AND NOT c.revoked ORDER BY m.observed_at DESC,m.id LIMIT 256`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.ModelSnapshot, error) {
		var m contract.ModelSnapshot
		err := row.Scan(&m.RouteID, &m.RouteRev, &m.Model, &m.ObservedAt, &m.Streaming, &m.Tools, &m.StructuredOutput, &m.UsageSupport, &m.ContextLimit)
		m.ObservedAt = m.ObservedAt.UTC()
		return m, err
	})
}

// ClusterBudgets lists unexpired windows applying to the whole registration.
// More specific limits and installation-wide limits remain independently
// enforced at admission. Do not expose personal budgets in this view.
func (s *AIStore) ClusterBudgets(ctx context.Context, binding string) ([]contract.Budget, error) {
	if binding == "" {
		return nil, contract.ErrInvalidUsage
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text,starts_at,ends_at,calls,bytes,tokens,cost_micros,currency
        FROM ai_budgets WHERE binding_id=$1 AND actor_id='' AND route_id='' AND agent_id='' AND model=''
        AND ends_at>statement_timestamp() ORDER BY starts_at,id LIMIT 256`, binding)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.Budget, error) {
		b := contract.Budget{BindingID: binding}
		err := row.Scan(&b.ID, &b.StartsAt, &b.EndsAt, &b.Calls, &b.Bytes, &b.Tokens, &b.CostMicros, &b.Currency)
		return b, err
	})
}

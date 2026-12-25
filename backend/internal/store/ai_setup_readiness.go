package store

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// SetupCapacity mirrors reserveBudget's accounting, including pending attempts
// and full holds for missing measurements. Dispatch still checks under lock.
func (s *AIStore) SetupCapacity(ctx context.Context, scope contract.Scope) (contract.SetupCapacity, error) {
	var c contract.SetupCapacity
	err := s.db.Pool.QueryRow(ctx, `WITH active AS (
 SELECT * FROM ai_budgets WHERE `+matchingBudgets+`
 AND starts_at<=statement_timestamp() AND ends_at>statement_timestamp()
 )
 SELECT greatest(0,min(b.calls-spent.calls))::bigint,
        greatest(0,min(b.tokens-spent.tokens))::bigint,
        greatest(0,min(b.bytes-spent.bytes))::bigint,
        coalesce(bool_or(b.cost_micros IS NOT NULL),false)
 FROM active b CROSS JOIN LATERAL (
 SELECT count(*) AS calls, coalesce(sum(coalesce(actual_bytes,max_bytes)),0) AS bytes,
        coalesce(sum(coalesce(actual_input_tokens,max_input_tokens)
                      + coalesce(actual_output_tokens,max_output_tokens)),0) AS tokens
 FROM ai_reservations r WHERE r.reserved_at>=b.starts_at AND r.reserved_at<b.ends_at
   AND (b.actor_id='' OR r.actor_id=b.actor_id) AND (b.binding_id='' OR r.binding_id=b.binding_id)
   AND (b.route_id='' OR r.route_id=b.route_id) AND (b.agent_id='' OR r.agent_id=b.agent_id)
   AND (b.model='' OR r.model=b.model)
 ) spent`, scope.ActorID, scope.BindingID, scope.RouteID, scope.AgentID, scope.Model).Scan(&c.Calls, &c.Tokens, &c.Bytes, &c.RequiresPrice)
	return c, err
}

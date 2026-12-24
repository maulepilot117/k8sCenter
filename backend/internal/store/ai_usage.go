package store

import (
	"context"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// UsageSummary computes totals and currency breakdowns from one snapshot.
// Count attempts once even when they consumed several overlapping budgets.
func (s *AIStore) UsageSummary(ctx context.Context, actor string) (contract.UsageSummary, error) {
	if actor == "" || strings.TrimSpace(actor) != actor {
		return contract.UsageSummary{}, contract.ErrInvalidUsage
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT GROUPING(currency)=1, coalesce(currency,''),
    count(*), count(*) FILTER (WHERE settled_at IS NULL),
    count(*) FILTER (WHERE actual_bytes IS NOT NULL AND actual_input_tokens IS NOT NULL
        AND actual_output_tokens IS NOT NULL AND actual_cost_micros IS NOT NULL),
    coalesce(sum(actual_bytes),0)::text, coalesce(sum(max_bytes) FILTER (WHERE actual_bytes IS NULL),0)::text,
    count(*)-count(actual_bytes),
    coalesce(sum(actual_input_tokens),0)::text, coalesce(sum(max_input_tokens) FILTER (WHERE actual_input_tokens IS NULL),0)::text,
    count(*)-count(actual_input_tokens),
    coalesce(sum(actual_output_tokens),0)::text, coalesce(sum(max_output_tokens) FILTER (WHERE actual_output_tokens IS NULL),0)::text,
    count(*)-count(actual_output_tokens),
    CASE WHEN GROUPING(currency)=0 THEN coalesce(sum(actual_cost_micros),0)::text ELSE '0' END,
    CASE WHEN GROUPING(currency)=0 THEN coalesce(sum(max_cost_micros) FILTER (WHERE actual_cost_micros IS NULL),0)::text ELSE '0' END,
    count(*)-count(actual_cost_micros)
    FROM ai_reservations WHERE actor_id=$1
    GROUP BY GROUPING SETS ((), (currency))
    ORDER BY GROUPING(currency) DESC, currency`, actor)
	if err != nil {
		return contract.UsageSummary{}, err
	}
	defer rows.Close()
	var result contract.UsageSummary
	for rows.Next() {
		var total bool
		var r contract.UsageSummary
		var c contract.CurrencyUsage
		if err := rows.Scan(&total, &c.Currency, &r.Attempts, &r.Pending, &r.Settled,
			&r.Bytes.Known, &r.Bytes.Reserved, &r.Bytes.UnknownAttempts,
			&r.InputTokens.Known, &r.InputTokens.Reserved, &r.InputTokens.UnknownAttempts,
			&r.OutputTokens.Known, &r.OutputTokens.Reserved, &r.OutputTokens.UnknownAttempts,
			&c.Micros.Known, &c.Micros.Reserved, &c.Micros.UnknownAttempts); err != nil {
			return contract.UsageSummary{}, err
		}
		if total {
			r.Uncertain = r.Attempts - r.Pending - r.Settled
			r.UnknownCostAttempts = c.Micros.UnknownAttempts
			r.Costs = []contract.CurrencyUsage{}
			result = r
		} else if c.Currency != "" {
			result.Costs = append(result.Costs, c)
		}
	}
	if err := rows.Err(); err != nil {
		return contract.UsageSummary{}, err
	}
	return result, nil
}

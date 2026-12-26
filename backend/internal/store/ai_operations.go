package store

import "context"

// AIActivity counts only the bounded active queue and samples at most the last
// 100 dispatch outcomes. No historical table scan or content decryption.
func (s *AIStore) AIActivity(ctx context.Context) (queued, running, waiting, failures int, err error) {
	err = s.db.Pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE status='queued'),count(*) FILTER(WHERE status='running'),
 count(*) FILTER(WHERE status='waiting' AND (`+liveWait+`)),(SELECT count(*) FROM
   (SELECT outcome FROM ai_audit_events WHERE action='dispatch' AND phase='outcome'
    AND occurred_at>=statement_timestamp()-interval '15 minutes' ORDER BY occurred_at DESC,id DESC LIMIT 100) AS recent
   WHERE outcome IN ('failure','uncertain'))
 FROM ai_jobs WHERE status IN ('queued','running','waiting')`).Scan(&queued, &running, &waiting, &failures)
	return
}

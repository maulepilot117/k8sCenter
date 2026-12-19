package notifications

import (
	"testing"
	"time"
)

// TestPruneOlderThan_DeletesInBatches backdates five rows past the cutoff,
// keeps one fresh row, and prunes with a batch of two: every old row must go
// (so the loop ran past the first batch) and the fresh one must stay.
func TestPruneOlderThan_DeletesInBatches(t *testing.T) {
	s := testNotifStore(t)
	ctx := t.Context()

	saved := pruneBatchSize
	pruneBatchSize = 2
	t.Cleanup(func() { pruneBatchSize = saved })

	var old []string
	for range 5 {
		old = append(old, mustInsert(t, s, baseNotification(t)))
	}
	fresh := mustInsert(t, s, baseNotification(t))
	if _, err := s.pool.Exec(ctx,
		`UPDATE nc_notifications SET created_at = now() - interval '100 days' WHERE id = ANY($1::uuid[])`,
		old); err != nil {
		t.Fatalf("backdating: %v", err)
	}

	n, err := s.PruneOlderThan(ctx, 90*24*time.Hour)
	if err != nil {
		t.Fatalf("PruneOlderThan: %v", err)
	}
	if n < int64(len(old)) {
		t.Errorf("pruned %d rows; want at least %d", n, len(old))
	}

	var left, freshLeft int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE id = ANY($1::uuid[])), count(*) FILTER (WHERE id = $2::uuid)
		   FROM nc_notifications`, old, fresh).Scan(&left, &freshLeft); err != nil {
		t.Fatalf("counting: %v", err)
	}
	if left != 0 || freshLeft != 1 {
		t.Errorf("after prune: %d old rows left (want 0), fresh row present = %d (want 1)", left, freshLeft)
	}
}

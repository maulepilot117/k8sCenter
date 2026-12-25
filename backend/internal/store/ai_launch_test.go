package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Pre-monitor delivery simulation. Replay the same incident under distinct
// event IDs against the actual database deduplication and lease fences.
func TestAILaunchBurst(t *testing.T) {
	s := aiQueueFixture(t)
	ctx := t.Context()
	j := aiQueueJob("background")
	j.DedupKey = "synthetic-alert"
	first := j.ID
	for i := 0; i < 100; i++ {
		if id, err := s.Enqueue(ctx, j); err != nil || id != first {
			t.Fatalf("event %d: %v", i, err)
		}
		j.ID = uuid.NewString()
	}
	if queued, running, waiting, failures, err := s.AIActivity(ctx); err != nil || queued != 1 || running+waiting+failures != 0 {
		t.Fatalf("unexpected launch activity %d/%d/%d/%d: %v", queued, running, waiting, failures, err)
	}
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	if err != nil || l.JobID != first {
		t.Fatal("unexpected first claim", err)
	}
	var jobs, events int
	if err = s.db.Pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM ai_jobs),(SELECT count(*) FROM ai_job_requests)").Scan(&jobs, &events); err != nil || jobs != 1 || events != 100 {
		t.Fatalf("jobs %d triggers %d: %v", jobs, events, err)
	}
	if _, err = s.Claim(ctx, uuid.NewString(), "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("second claim: %v", err)
	}
}

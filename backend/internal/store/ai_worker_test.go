package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIWorkerLease(t *testing.T) {
	s := aiQueueFixture(t)
	ctx := t.Context()
	if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	// Restarting with the same profile must not stop current workers.
	if err := s.ConfigurePools(ctx, 1, 0, 0); err != nil {
		t.Fatalf("same profile on restart: %v", err)
	}
	if err := s.CheckLease(ctx, l); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*contract.Lease){
		func(l *contract.Lease) { l.WorkerID = uuid.NewString() },
		func(l *contract.Lease) { l.Epoch++ },
		func(l *contract.Lease) { l.JobID = uuid.NewString() },
	} {
		other := l
		change(&other)
		if err := s.CheckLease(ctx, other); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("unfenced read: %v", err)
		}
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1", l.JobID); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckLease(ctx, l); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("expired read: %v", err)
	}
}

package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// A successful SQL command tag alone is not proof of a durable insert.
func TestAIAuditSuppressedInsert(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(46); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `CREATE FUNCTION skip_event() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RETURN NULL; END $$;
		CREATE TRIGGER skip_audit BEFORE INSERT ON ai_audit_events
		FOR EACH ROW EXECUTE FUNCTION skip_event()`); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", "")
	e := contract.AuditEntry{AttemptID: uuid.NewString(), OperationID: uuid.NewString(), ActorID: "alice", Action: "policy.replace", Phase: "attempt"}
	if err := s.Record(ctx, e); err == nil {
		t.Fatal("zero-row INSERT accepted as durable audit")
	}
}

func TestAIAuditStore(t *testing.T) {
	ctx := t.Context()
	s := NewAIStore(&DB{Pool: testDB(t)}, "local", "")
	attempt := contract.AuditEntry{AttemptID: uuid.NewString(), OperationID: uuid.NewString(), ActorID: testOwnerID(t), Action: "policy.replace", Phase: "attempt", ClusterID: "local"}
	outcome := attempt
	outcome.Phase = "outcome"
	outcome.Outcome = "success"
	outcome.PolicyRev = 5
	if err := s.Record(ctx, outcome); !isPgError(err, "23503") {
		t.Fatalf("orphan outcome: %v", err)
	}
	if err := s.Record(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, attempt); !isPgError(err, "23505") {
		t.Fatalf("duplicate attempt: %v", err)
	}
	for _, change := range []func(*contract.AuditEntry){
		func(e *contract.AuditEntry) { e.ActorID = "other" },
		func(e *contract.AuditEntry) { e.OperationID = uuid.NewString() },
		func(e *contract.AuditEntry) { e.Action = "eligibility.check" },
	} {
		bad := outcome
		change(&bad)
		if err := s.Record(ctx, bad); !isPgError(err, "23503") {
			t.Fatalf("mismatched outcome: %v", err)
		}
	}
	if err := s.Record(ctx, outcome); err != nil {
		t.Fatal(err)
	}
	filter := contract.AuditFilter{ActorID: attempt.ActorID, OperationID: attempt.OperationID, Action: attempt.Action, ClusterID: "local"}
	got, err := s.ListAudit(ctx, filter)
	if err != nil || len(got) != 2 {
		t.Fatalf("audit pair: %v, %v", got, err)
	}
	for i, want := range []contract.AuditEntry{outcome, attempt} {
		if uuid.Validate(got[i].ID) != nil || got[i].OccurredAt.IsZero() {
			t.Fatalf("missing server fields: %+v", got[i])
		}
		want.ID, want.OccurredAt = got[i].ID, got[i].OccurredAt
		if got[i] != want {
			t.Fatalf("got %+v want %+v", got[i], want)
		}
	}
	for _, change := range []func(*contract.AuditFilter){
		func(f *contract.AuditFilter) { f.ActorID = "other" },
		func(f *contract.AuditFilter) { f.OperationID = uuid.NewString() },
		func(f *contract.AuditFilter) { f.ClusterID = "other" },
		func(f *contract.AuditFilter) { f.Action = "dispatch" },
		func(f *contract.AuditFilter) { f.Since = got[0].OccurredAt.Add(time.Second) },
		func(f *contract.AuditFilter) { f.Before = got[1].OccurredAt },
	} {
		f := filter
		change(&f)
		if rows, err := s.ListAudit(ctx, f); err != nil || len(rows) != 0 {
			t.Fatalf("filter %+v: %v %v", f, rows, err)
		}
	}
	for _, limit := range []int{-1, 101} {
		filter.Limit = limit
		if _, err := s.ListAudit(ctx, filter); err == nil {
			t.Fatalf("accepted limit %d", limit)
		}
	}
	filter.Limit = 1
	if rows, err := s.ListAudit(ctx, filter); err != nil || len(rows) != 1 || rows[0] != got[0] {
		t.Fatalf("limit: %v %v", rows, err)
	}
}

func TestAIAuditRetention(t *testing.T) {
	// Retention is global. Never change settings or prune the shared test DB.
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(46); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", "")
	ctx := t.Context()
	r, err := s.Retention(ctx)
	if err != nil || r.Days != 90 || r.Revision != 1 {
		t.Fatalf("initial retention: %+v %v", r, err)
	}
	for _, days := range []int{0, 3651} {
		r.Days = days
		if err := s.SetRetention(ctx, r); err == nil {
			t.Fatalf("accepted %d days", r.Days)
		}
	}
	r.Days = 1
	other, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, writer := range []*AIStore{s, NewAIStore(&DB{Pool: other}, "local", "")} {
		go func() {
			<-start
			results <- writer.SetRetention(ctx, r)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, contract.ErrConflict) {
		t.Fatalf("want one commit and one conflict: %v, %v", first, second)
	}
	if saved, err := s.Retention(ctx); err != nil || saved.Days != 1 || saved.Revision != 2 {
		t.Fatalf("saved retention: %+v %v", saved, err)
	}
	e := contract.AuditEntry{ActorID: "admin", Action: "retention.update", OperationID: uuid.NewString(), AttemptID: uuid.NewString(), Phase: "attempt"}
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_audit_events SET occurred_at=now()-interval '3 days'"); err != nil {
		t.Fatal(err)
	}
	e.Phase, e.Outcome = "outcome", "success"
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneAudit(ctx, 1); err != nil || n != 0 {
		t.Fatalf("recent outcome lost: %d %v", n, err)
	}
	e.Phase, e.Outcome, e.AttemptID = "attempt", "", uuid.NewString()
	if err := s.Record(ctx, e); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_audit_events SET occurred_at=now()-interval '2 days' WHERE phase='outcome' OR attempt_id=$1", e.AttemptID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{2, 1, 0} {
		if n, err := s.PruneAudit(ctx, 1); err != nil || n != want {
			t.Fatalf("pruned %d want %d: %v", n, want, err)
		}
	}
}

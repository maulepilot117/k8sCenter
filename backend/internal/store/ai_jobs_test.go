package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func aiQueueFixture(t *testing.T) *AIStore {
	t.Helper()
	// Capacity is global, so every test needs its own slot table.
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	return NewAIStore(&DB{Pool: pool}, "local", testAIKey)
}

func aiQueueJob(pool string) contract.Job {
	now := time.Now().UTC()
	return contract.Job{
		ID: uuid.NewString(), Pool: pool, InputRef: uuid.NewString(), Deadline: now.Add(5 * time.Minute),
		Scope: contract.Scope{ActorID: uuid.NewString(), SessionID: uuid.NewString(), ClusterID: "local", BindingID: uuid.NewString(),
			Generation: "local", InvestigationID: uuid.NewString(), AgentID: "general", AgentRev: 1, RouteID: uuid.NewString(),
			RouteRev: 2, PolicyRev: 3, Model: "synthetic", MaxBytes: 1024, ExpiresAt: now.Add(time.Hour)},
	}
}

func TestAIQueueInvalidHead(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	bad, good := aiQueueJob("interactive"), aiQueueJob("interactive")
	for _, j := range []contract.Job{bad, good} {
		if _, err := s.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// A temporarily missing key must leave both jobs untouched.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET key_version=2 WHERE id=$1`, bad.ID); err != nil {
		t.Fatal(err)
	}
	if l, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, errAIRing) || l.JobID != "" {
		t.Errorf("unavailable version: %+v %v", l, err)
	}
	var unchanged bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT bool_and(status='queued' AND epoch=0) FROM ai_jobs`).Scan(&unchanged); err != nil || !unchanged {
		t.Fatalf("key outage consumed job: %v", err)
	}
	// The right key authenticates the envelope, but a mismatched owner is
	// permanent. A rollback would select the same bad job forever.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET key_version=1,owner_id='other' WHERE id=$1`, bad.ID); err != nil {
		t.Fatal(err)
	}
	if l, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, errAIRecord) || l.JobID != "" {
		t.Errorf("invalid owner: %+v %v", l, err)
	}
	if l, err := s.Claim(ctx, "worker", "shared"); err != nil || l.JobID != good.ID {
		t.Fatalf("healthy job blocked: %+v %v", l, err)
	}
	var failed bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT status='failed' AND worker_id IS NULL AND lease_until IS NULL FROM ai_jobs WHERE id=$1`, bad.ID).Scan(&failed); err != nil || !failed {
		t.Fatalf("invalid job still pending: %v", err)
	}
}

func TestAIQueueUnavailableKey(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	bad, good := aiQueueJob("interactive"), aiQueueJob("interactive")
	for _, j := range []contract.Job{bad, good} {
		if _, err := s.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// A ciphertext authentication failure could also mean the mounted key
	// material is wrong for this version. Keep the normal retry ceiling.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET ciphertext=decode('00','hex') WHERE id=$1`, bad.ID); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if l, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, errAIRecord) || l.JobID != "" {
			t.Fatalf("invalid claim %d: %+v %v", i, l, err)
		}
		tag, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second'
			WHERE id=$1 AND status='running' AND retries=$2`, bad.ID, i)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("retry %d not recorded: %v", i, err)
		}
	}
	if l, err := s.Claim(ctx, "worker", "shared"); err != nil || l.JobID != good.ID {
		t.Fatalf("healthy job blocked: %+v %v", l, err)
	}
}

func TestAILeaseRace(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	pool := s.db.Pool
	other, err := pgxpool.NewWithConfig(ctx, pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	peer := NewAIStore(&DB{Pool: other}, "local", testAIKey)
	job := aiQueueJob("interactive")
	if id, err := s.Enqueue(ctx, job); err != nil || id != job.ID {
		t.Fatalf("enqueue: %q, %v", id, err)
	}

	race := func(f func(int, *AIStore) error, loser error) int {
		t.Helper()
		var errs [2]error
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, store := range []*AIStore{s, peer} {
			wg.Go(func() {
				<-start
				errs[i] = f(i, store)
			})
		}
		close(start)
		wg.Wait()
		winner := 0
		if errs[0] != nil {
			winner = 1
		}
		if errs[winner] != nil || !errors.Is(errs[1-winner], loser) {
			t.Fatalf("race errors = %v, want one success and %v", errs, loser)
		}
		return winner
	}

	var leases [2]contract.Lease
	var before, after time.Time
	if err := pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	winner := race(func(i int, store *AIStore) error {
		l, err := store.Claim(ctx, uuid.NewString(), "shared")
		leases[i] = l
		return err
	}, contract.ErrNoJob)
	stale := leases[winner]
	if stale.JobID != job.ID || stale.Epoch < 1 {
		t.Fatalf("claims = %+v", leases)
	}
	if err := pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if stale.ExpiresAt.Before(before.Add(30*time.Second)) || stale.ExpiresAt.After(after.Add(30*time.Second)) {
		t.Fatalf("lease expiry %v outside 30s from DB claim window [%v, %v]", stale.ExpiresAt, before, after)
	}
	event := contract.Event{JobID: job.ID, Kind: "progress", Payload: []byte("private progress")}
	checkFenced := func(reason string, lease contract.Lease) {
		t.Helper()
		if _, err := s.Renew(ctx, lease); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("%s renew = %v", reason, err)
		}
		if _, err := s.Append(ctx, lease, event); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("%s append = %v", reason, err)
		}
		if err := s.MarkSubmitted(ctx, lease, uuid.NewString()); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("%s mark submitted = %v", reason, err)
		}
		if err := s.Finish(ctx, lease, "completed"); !errors.Is(err, contract.ErrLeaseLost) {
			t.Fatalf("%s completion = %v", reason, err)
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET lease_until=now()-interval '1 second' WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	checkFenced("expired", stale)
	// Reuse the worker ID to isolate the epoch check from the worker check.
	current, err := peer.Claim(ctx, stale.WorkerID, "shared")
	if err != nil || current.JobID != job.ID || current.Epoch <= stale.Epoch {
		t.Fatalf("reassignment = %+v, %v after %+v", current, err, stale)
	}
	checkFenced("stale epoch", stale)
	wrongWorker := current
	wrongWorker.WorkerID = uuid.NewString()
	checkFenced("wrong worker", wrongWorker)
	for i := range 19 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatalf("queued job %d: %v", i+1, err)
		}
	}
	// Race the last slot. Exactly one of jobs 20 and 21 must be rejected.
	race(func(_ int, store *AIStore) error {
		_, err := store.Enqueue(ctx, aiQueueJob("interactive"))
		return err
	}, contract.ErrQueueFull)
	if _, err := s.Claim(ctx, uuid.NewString(), "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("second active job: %v", err)
	}
	var active, queued, events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='running'),count(*) FILTER (WHERE status='queued'),
		(SELECT count(*) FROM ai_job_events WHERE job_id=$1) FROM ai_jobs`, job.ID).Scan(&active, &queued, &events); err != nil {
		t.Fatal(err)
	}
	if active != 1 || queued != 20 || events != 0 {
		t.Fatalf("active=%d queued=%d stale events=%d", active, queued, events)
	}

	renewed, err := s.Renew(ctx, current)
	if err != nil || renewed.Epoch != current.Epoch || !renewed.ExpiresAt.After(current.ExpiresAt) {
		t.Fatalf("renew = %+v, %v after %+v", renewed, err, current)
	}
	var seq [2]int64
	race(func(i int, store *AIStore) error {
		n, err := store.Append(ctx, renewed, event)
		seq[i] = n
		return err
	}, nil)
	if seq != [2]int64{1, 2} && seq != [2]int64{2, 1} {
		t.Fatalf("concurrent sequences = %v", seq)
	}
	var input, payload []byte
	var jobKey, eventKey int
	if err := pool.QueryRow(ctx, `SELECT j.ciphertext,e.ciphertext,j.key_version,e.key_version FROM ai_jobs j
		JOIN ai_job_events e ON e.job_id=j.id WHERE j.id=$1 AND e.sequence=2`, job.ID).Scan(&input, &payload, &jobKey, &eventKey); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(input, []byte(job.InputRef)) || bytes.Contains(payload, event.Payload) {
		t.Fatal("plaintext job or event")
	}
	raw, err := s.Open(RecordBinding{job.Scope.ActorID, job.ID, "ai_jobs", 1}, input, jobKey)
	var saved contract.Job
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved.InputRef != job.InputRef {
		t.Fatalf("encrypted job input did not round trip: %v", err)
	}
	raw, err = s.Open(RecordBinding{job.Scope.ActorID, job.ID, "ai_job_events", 2}, payload, eventKey)
	var got contract.Event
	if err != nil || json.Unmarshal(raw, &got) != nil || got.Sequence != 2 || got.JobID != job.ID || !bytes.Equal(got.Payload, event.Payload) {
		t.Fatalf("encrypted event did not round trip: %v", err)
	}
}

func TestAIQueueLifecycle(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	pool := s.db.Pool
	enqueue := func(job contract.Job, wantID string) {
		t.Helper()
		if id, err := s.Enqueue(ctx, job); err != nil || id != wantID {
			t.Fatalf("enqueue = %q, %v, want %q", id, err, wantID)
		}
	}
	claim := func(wantID string) contract.Lease {
		t.Helper()
		l, err := s.Claim(ctx, uuid.NewString(), "shared")
		if err != nil || l.JobID != wantID {
			t.Fatalf("claim = %+v, %v, want %q", l, err, wantID)
		}
		return l
	}
	status := func(id, want string) {
		t.Helper()
		var got string
		if err := pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", id).Scan(&got); err != nil || got != want {
			t.Fatalf("job %q status = %q, %v, want %q", id, got, err, want)
		}
	}

	monitor := aiQueueJob("background")
	monitor.DedupKey = uuid.NewString()
	enqueue(monitor, monitor.ID)
	enqueue(monitor, monitor.ID) // Idempotent retry with the original encrypted input.
	changed := monitor
	changed.InputRef = uuid.NewString()
	if _, err := s.Enqueue(ctx, changed); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("changed input under same job ID = %v", err)
	}
	repeat := monitor
	repeat.ID = uuid.NewString()
	enqueue(repeat, monitor.ID)
	other := repeat
	other.ID, other.Scope.ActorID = uuid.NewString(), uuid.NewString()
	enqueue(other, other.ID)
	if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET deadline=clock_timestamp()-interval '1 second' WHERE id=$1", other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimScheduled(ctx, "worker", "shared", func() bool { return false }); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("interactive-only shared worker claimed monitoring work: %v", err)
	}

	job := aiQueueJob("interactive")
	enqueue(job, job.ID)
	l := claim(job.ID) // Interactive work overtakes the earlier monitoring trigger.
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	status(job.ID, "waiting")
	background := claim(monitor.ID) // Waiting for human input freed the shared slot.
	if err := s.Finish(ctx, background, "completed"); err != nil {
		t.Fatal(err)
	}
	enqueue(repeat, monitor.ID)
	changed = repeat
	changed.InputRef = uuid.NewString()
	if _, err := s.Enqueue(ctx, changed); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("changed coalesced input: %v", err)
	}
	if _, err := s.Claim(ctx, uuid.NewString(), "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("claimed expired or duplicate work: %v", err)
	}
	status(other.ID, "expired")
	if err := s.Resume(ctx, job.ID, l.Epoch+1); err == nil {
		t.Fatal("resumed with wrong epoch")
	}
	if err := s.Resume(ctx, job.ID, l.Epoch); err != nil {
		t.Fatal(err)
	}
	resumed := claim(job.ID)
	if resumed.Epoch <= l.Epoch {
		t.Fatalf("resumed epoch %d after %d", resumed.Epoch, l.Epoch)
	}

	if err := s.MarkSubmitted(ctx, resumed, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, resumed, "waiting"); err == nil {
		t.Fatal("paused a submitted write")
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, uuid.NewString(), "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("reclaimed submitted write: %v", err)
	}
	status(job.ID, "uncertain")
	if err := s.Resume(ctx, job.ID, resumed.Epoch); err == nil {
		t.Fatal("resumed an uncertain write")
	}
}

func TestAIQueueIsolation(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	active := aiQueueJob("interactive")
	if _, err := s.Enqueue(ctx, active); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "w", "shared"); err != nil {
		t.Fatal(err)
	}
	for range 19 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
	}
	// Hold the admission lock until both competing calls have begun. A
	// repeatable-read snapshot taken before the wait cannot see the winner.
	conf := s.db.Pool.Config()
	conf.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	conf.ConnConfig.RuntimeParams["application_name"] = "queue_contender"
	other, err := pgxpool.NewWithConfig(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	peer := NewAIStore(&DB{Pool: other}, "local", testAIKey)
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := lockQueue(ctx, tx); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := peer.Enqueue(ctx, aiQueueJob("interactive")); results <- err }()
	}
	for until := time.Now().Add(5 * time.Second); ; {
		var n int
		if err := s.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND application_name='queue_contender' AND wait_event_type='Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 2 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("contenders did not reach lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a, b := <-results, <-results
	if !(a == nil && errors.Is(b, contract.ErrQueueFull) || b == nil && errors.Is(a, contract.ErrQueueFull)) {
		t.Fatalf("last slot results: %v, %v", a, b)
	}
}

func TestAIQueueSkipLockedAndBoundRetries(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	first, second := aiQueueJob("interactive"), aiQueueJob("background")
	for _, j := range []contract.Job{first, second} {
		if _, err := s.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT 1 FROM ai_jobs WHERE id=$1 FOR UPDATE", first.ID); err != nil {
		t.Fatal(err)
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for epoch := int64(1); epoch <= 3; epoch++ {
		l, err := s.Claim(bounded, "worker", "shared")
		if err != nil || l.JobID != second.ID || l.Epoch != epoch {
			t.Fatalf("claim %d: %+v %v", epoch, l, err)
		}
		if err := s.ConfigurePools(bounded, 0, 2, 2); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("changed active pool: %v", err)
		}
		if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1", second.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Claim(bounded, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("retry budget: %v", err)
	}
	var status string
	if err := tx.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", second.ID).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("job %q: %v", status, err)
	}
}

func TestAIQueueLockedTrigger(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	old := aiQueueJob("background")
	old.DedupKey = uuid.NewString()
	if _, err := s.Enqueue(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET deadline=clock_timestamp()-interval '1 second' WHERE id=$1", old.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate a concurrent update. This lock blocks the expiry sweep but
	// still allows a foreign key reference to the obsolete job.
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT id FROM ai_jobs WHERE id=$1 FOR NO KEY UPDATE", old.ID); err != nil {
		t.Fatal(err)
	}
	trigger := old
	trigger.ID = uuid.NewString()
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if id, err := s.Enqueue(bounded, trigger); !errors.Is(err, contract.ErrConflict) || id != "" {
		t.Fatalf("locked trigger: %q %v", id, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if id, err := s.Enqueue(ctx, trigger); err != nil || id != trigger.ID {
		t.Fatalf("fresh trigger: %q %v", id, err)
	}
}

func TestAIQueueDownsize(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := s.ConfigurePools(ctx, 0, 2, 2); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
		l, err := s.Claim(ctx, "worker", "interactive")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, l, "waiting"); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConfigurePools(ctx, 1, 0, 0); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("admitted 24 jobs under a 21-job limit: %v", err)
	}
	if _, err := s.Claim(ctx, "worker", "interactive"); err != nil {
		t.Fatalf("lost existing profile: %v", err)
	}
}

func TestAIPoolSplit(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := s.ConfigurePools(ctx, 0, 2, 2); err != nil {
		t.Fatal(err)
	}
	for _, pool := range []string{"background", "interactive"} {
		for range 3 {
			if _, err := s.Enqueue(ctx, aiQueueJob(pool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// More replicas than slots. A third background worker cannot borrow
	// either of the free interactive slots, even with interactive work ready.
	for _, pool := range []string{"background", "interactive"} {
		for range 2 {
			l, err := s.Claim(ctx, uuid.NewString(), pool)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			if err := s.db.Pool.QueryRow(ctx, "SELECT pool FROM ai_jobs WHERE id=$1", l.JobID).Scan(&got); err != nil || got != pool {
				t.Fatalf("%s worker claimed %q: %v", pool, got, err)
			}
		}
		if _, err := s.Claim(ctx, uuid.NewString(), pool); !errors.Is(err, contract.ErrNoJob) {
			t.Fatalf("third %s claim = %v", pool, err)
		}
	}
}

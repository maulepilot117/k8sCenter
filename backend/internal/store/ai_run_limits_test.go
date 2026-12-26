package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIInteractiveWaitExpiry(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	pool := s.db.Pool
	park := func(kind string) contract.Lease {
		t.Helper()
		j := aiQueueJob(kind)
		j.Deadline = j.Scope.ExpiresAt
		if _, err := s.Enqueue(ctx, j); err != nil {
			t.Fatal(err)
		}
		l, err := s.Claim(ctx, "worker", "shared")
		if err != nil || l.JobID != j.ID {
			t.Fatal(l, err)
		}
		// An old job can still have a fresh pause.
		if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET created_at=now()-interval '1 hour' WHERE id=$1", j.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, l, "waiting"); err != nil {
			t.Fatal(err)
		}
		return l
	}
	fg, bg := park("interactive"), park("background")
	if err := s.Resume(ctx, fg.JobID, fg.Epoch); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx, "worker", "shared")
	if err != nil || next.JobID != fg.JobID {
		t.Fatal(next, err)
	}
	if err := s.Finish(ctx, next, "waiting"); err != nil {
		t.Fatal(err)
	}
	// Two parked jobs leave room for 19 more in the 20+1 shared pool.
	for range 19 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
	}
	j := aiQueueJob("interactive")
	if _, err := s.Enqueue(ctx, j); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("fresh wait lost its slot: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET waiting_since=now()-interval '15 minutes' WHERE id=$1", fg.JobID); err != nil {
		t.Fatal(err)
	}
	restarted := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	if err := restarted.Resume(ctx, next.JobID, next.Epoch); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatalf("resumed stale wait: %v", err)
	}
	if _, err := restarted.Enqueue(ctx, j); err != nil {
		t.Fatalf("admission did not reclaim the stale slot: %v", err)
	}
	var expired, held bool
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT status='expired' AND deadline>now() FROM ai_jobs WHERE id=$1),
		(SELECT status='waiting' AND waiting_since IS NULL FROM ai_jobs WHERE id=$2)`,
		fg.JobID, bg.JobID).Scan(&expired, &held); err != nil || !expired || !held {
		t.Fatalf("interactive expired=%v background held=%v: %v", expired, held, err)
	}
}

func TestAIInteractiveWaitWake(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	// Even a still-live approval cannot revive an expired wait.
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET waiting_since=now()-interval '16 minutes' WHERE id=$1", l.JobID); err != nil {
		t.Fatal(err)
	}
	a.Consent.ID = uuid.NewString()
	if err := s.SaveConsent(ctx, a.Consent); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("late approval: %v", err)
	}
	if _, _, waiting, _, err := s.AIActivity(ctx); err != nil || waiting != 0 {
		t.Fatalf("stale waiting count %d: %v", waiting, err)
	}
	if _, err := s.Claim(ctx, "other", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("claimed stale approval: %v", err)
	}
	var expired bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT status='expired' AND consent_wake IS NULL FROM ai_jobs WHERE id=$1", l.JobID).Scan(&expired); err != nil || !expired {
		t.Fatalf("claim did not expire stale wait: %v", err)
	}
}

func TestAIRunLimitsMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(64); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
	    VALUES(gen_random_uuid(),'owner','interactive','waiting',now()+interval '1 hour','opaque',1);
	    INSERT INTO ai_consents(id,job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at)
	    SELECT gen_random_uuid(),id,gen_random_uuid(),1,'investigation',true,sha256(ciphertext),
	        sha256(ciphertext),sha256(ciphertext),now()+interval '1 minute' FROM ai_jobs`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(65); err != nil {
		t.Fatal(err)
	}
	var automatic bool
	if err := pool.QueryRow(ctx, "SELECT automatic FROM ai_consents").Scan(&automatic); err != nil || automatic {
		t.Fatal("legacy consent became automatic", err)
	}
	refused := func() {
		t.Helper()
		if err := RollbackAIRunLimitsMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatalf("rollback guard: %v", err)
		}
		if v, dirty, err := m.Version(); err != nil || dirty || v != 65 {
			t.Fatalf("version %d dirty=%t: %v", v, dirty, err)
		}
	}
	refused()
	if _, err := pool.Exec(ctx, "UPDATE ai_jobs SET status='completed'"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIRunLimitsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if columnExists(t, pool, "ai_jobs", "waiting_since") || columnExists(t, pool, "ai_consents", "automatic") {
		t.Fatal("run limit columns survived rollback")
	}
	if err := m.Migrate(65); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_consents(id,job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at,automatic)
	    SELECT gen_random_uuid(),job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,now()+interval '1 minute',true FROM ai_consents`); err != nil {
		t.Fatal(err)
	}
	refused()
}

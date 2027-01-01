package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIQueueIdleClaimLock(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := s.ConfigurePools(ctx, 1, 0, 0); err != nil {
		t.Fatal(err)
	}
	check := func(pool string, empty bool) {
		t.Helper()
		tx, err := s.db.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := lockQueue(ctx, tx); err != nil {
			t.Fatal(err)
		}
		// An active queue must never authorize a claim while another replica
		// holds the lock, even for work outside the polling worker's pool.
		wait := time.Second
		if !empty {
			wait = 100 * time.Millisecond
		}
		poll, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		l, err := s.Claim(poll, "worker", pool)
		want := contract.ErrNoJob
		if !empty {
			want = context.DeadlineExceeded
		}
		if l.JobID != "" || !errors.Is(err, want) {
			t.Fatalf("pool=%s, empty=%v, job=%q, err=%v", pool, empty, l.JobID, err)
		}
	}
	check("shared", true)
	j := aiQueueJob("interactive")
	if _, err := s.Enqueue(ctx, j); err != nil {
		t.Fatal(err)
	}
	check("shared", false)
	check("background", false)
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil || l.JobID != j.ID {
		t.Fatal("first claim after idle", err)
	}
	check("shared", false)
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	check("shared", false)
	// A waiting job is the only active row. Even a poll for a different
	// pool must perform global expiry before reporting an empty queue.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_jobs SET waiting_since=now()-interval '16 minutes' WHERE id=$1`, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "worker", "background"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("unexpected background claim", err)
	}
	var status string
	if err := s.db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", j.ID).Scan(&status); err != nil || status != "expired" {
		t.Fatal("waiting job did not expire", status, err)
	}
	check("shared", true)
}

func TestAIWorkflowTiedPages(t *testing.T) {
	s, a, _, _ := workflowFixture(t)
	ctx := t.Context()
	// All copies share a timestamp. The first page boundary splits the
	// revisions of one workflow and must not change its next version.
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_workflows
 (binding_id,generation,id,version,actors,budget,steps,reviewer,state,created_at)
 SELECT binding_id,generation,'copies',v,actors,budget,steps,reviewer,'superseded',statement_timestamp()
 FROM ai_workflows CROSS JOIN generate_series(1,30) v`); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListWorkflows(ctx, a, true, 25)
	if err != nil || len(rows) != 6 || rows[0].Version != 5 || rows[0].NextVersion != 31 {
		t.Fatal("admin page", err)
	}
	if rows, err := s.ListWorkflows(ctx, a, false, 0); err != nil || len(rows) != 1 || rows[0].NextVersion != 0 || rows[0].Reviewer != "" || len(rows[0].Actors) != 0 {
		t.Fatal("actor page", err)
	}
	hash := sha256.Sum256([]byte(a.SessionID))
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_workflow_runs
 (id,binding_id,generation,workflow_id,version,cluster_id,actor_id,session_hash,policy_revision,credentials,state)
 SELECT gen_random_uuid(),binding_id,generation,id,version,$1,$2,$3,1,'{}','completed' FROM ai_workflows`, a.ClusterID, a.ActorID, hash[:]); err != nil {
		t.Fatal(err)
	}
	first, err := s.WorkflowHistory(ctx, a, 0)
	if err != nil || len(first) != 25 {
		t.Fatal("first page", err)
	}
	other := a
	other.SessionID += "other"
	if rows, err := s.WorkflowHistory(ctx, other, 25); err != nil || len(rows) != 0 {
		t.Fatal("session boundary", err)
	}
	other = a
	other.ActorID += "-other"
	if rows, err := s.WorkflowHistory(ctx, other, 25); err != nil || len(rows) != 0 {
		t.Fatal("actor boundary", err)
	}
	next, err := s.WorkflowHistory(ctx, a, 25)
	if err != nil || len(next) != 6 || first[24].ID >= next[0].ID {
		t.Fatal("history order", err)
	}
	// Revoking the grant between requests must hide the still-active
	// workflow, including on a repeat of the same numbered page.
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_workflows SET actors=ARRAY['other'] WHERE state='active'"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.ListWorkflows(ctx, a, false, 0); err != nil || len(rows) != 0 {
		t.Fatal("revoked workflow visible", err)
	}
}

package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIJobTransfer(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := NewAIStore(&DB{Pool: pool}, "local", strings.Repeat("k", 32))
	scope := contract.Scope{ActorID: testOwnerID(t), SessionID: uuid.NewString(), ClusterID: "local", BindingID: uuid.NewString(), Generation: "local", RouteID: uuid.NewString(), RouteRev: 1, PolicyRev: 2, AgentID: "general", AgentRev: 3, Model: "test", ExpiresAt: time.Now().Add(time.Hour)}
	scope.MaxBytes = 100
	job := contract.Job{ID: uuid.NewString(), Pool: "interactive", Scope: scope, Deadline: time.Now().Add(time.Minute), InputRef: "private"}
	if _, err := store.Enqueue(ctx, job); err != nil {
		t.Fatal(err)
	}
	l, err := store.Claim(ctx, "w", "shared")
	if err != nil {
		t.Fatal(err)
	}
	reserve := func(actor string) string {
		t.Helper()
		id := uuid.NewString()
		_, err := pool.Exec(ctx, `INSERT INTO ai_reservations(attempt_id,actor_id,cluster_id,binding_id,route_id,route_revision,agent_id,agent_revision,model,policy_revision,max_bytes,max_input_tokens,max_output_tokens)
		VALUES($1,$2,'local',$3,$4,1,'general',3,'test',2,100,100,100)`, id, actor, scope.BindingID, scope.RouteID)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if err := store.BeginTransfer(ctx, l, reserve("other")); err == nil {
		t.Fatal("accepted reservation from another actor")
	}
	oversize := reserve(scope.ActorID)
	if _, err := pool.Exec(ctx, "UPDATE ai_reservations SET max_bytes=101 WHERE attempt_id=$1", oversize); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginTransfer(ctx, l, oversize); err == nil {
		t.Fatal("reservation exceeded job byte ceiling")
	}
	attempt := reserve(scope.ActorID)
	if err := store.BeginTransfer(ctx, l, attempt); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteTransfer(ctx, l, attempt); err == nil {
		t.Fatal("cleared unsettled transfer")
	}
	if err := store.Finish(ctx, l, "waiting"); err == nil {
		t.Fatal("paused an in-flight transfer")
	}
	if err := store.Settle(ctx, attempt, contract.Usage{BytesKnown: true, Bytes: 1, InputKnown: true, OutputKnown: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteTransfer(ctx, l, attempt); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginTransfer(ctx, l, attempt); err == nil {
		t.Fatal("reused settled reservation")
	}
	attempt = reserve(scope.ActorID)
	if err := store.BeginTransfer(ctx, l, attempt); err != nil {
		t.Fatal(err)
	}
	if err := store.Settle(ctx, attempt, contract.Usage{}); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteTransfer(ctx, l, attempt); err == nil {
		t.Fatal("cleared ambiguous transfer")
	}
	if _, err := pool.Exec(ctx, `UPDATE ai_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(ctx, "replacement", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("unsafe retry: %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM ai_jobs WHERE id=$1`, job.ID).Scan(&status); err != nil || status != "uncertain" {
		t.Fatalf("status %q: %v", status, err)
	}
}

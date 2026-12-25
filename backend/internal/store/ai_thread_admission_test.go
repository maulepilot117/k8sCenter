package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIThreadAdmission(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	j := aiQueueJob("interactive")
	j.InputRef = j.Scope.InvestigationID
	row := contract.Thread{ID: j.InputRef, OwnerID: j.Scope.ActorID, ClusterID: j.Scope.ClusterID, Data: []byte("{}")}
	if err := s.AdmitThread(ctx, j, nil, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitThread(ctx, j, &row, "", 0); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate job promoted temporary thread: %v", err)
	}
	for range 19 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
	}
	j.ID = uuid.NewString()
	if err := s.AdmitThread(ctx, j, &row, "", 0); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("admission: %v", err)
	}
	var count int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_threads").Scan(&count); err != nil || count != 0 {
		t.Fatalf("retained %d snapshots: %v", count, err)
	}
}

func TestAIThreadHandoff(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	j := aiQueueJob("interactive")
	j.InputRef = j.Scope.InvestigationID
	j.Scope.AgentPin = uuid.NewString()
	if err := s.SetAgentRun(ctx, j.Scope, "", j.Deadline, 2); err != nil {
		t.Fatal(err)
	}
	row := contract.Thread{ID: j.InputRef, OwnerID: j.Scope.ActorID, ClusterID: j.Scope.ClusterID, Data: []byte("{}")}
	if err := s.AdmitThread(ctx, j, &row, "", 0); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	next := j
	next.ID = uuid.NewString()
	next.Scope.AgentID = "sre"
	next.Scope.AgentPin = uuid.NewString()
	row.Revision = 1
	if err := s.AdmitThread(ctx, next, &row, j.ID, l.Epoch); err == nil {
		t.Fatal("handoff bypassed agent pin")
	}
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch, uuid.NewString(), 1); err == nil {
		t.Fatal("accepted unrelated pin")
	}
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch, j.Scope.AgentPin, 3); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("raised agent ceiling: %v", err)
	}
	forged := next
	forged.Scope.SessionID = uuid.NewString()
	if err := s.AdmitHandoff(ctx, forged, &row, j.ID, l.Epoch, j.Scope.AgentPin, 1); err == nil {
		t.Fatal("cross-session handoff accepted")
	}
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch+1, j.Scope.AgentPin, 1); err == nil {
		t.Fatal("stale epoch accepted")
	}
	row.Revision = 2
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch, j.Scope.AgentPin, 1); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale snapshot: %v", err)
	}
	var status string
	if err := s.db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", j.ID).Scan(&status); err != nil || status != "waiting" {
		t.Fatalf("failed handoff changed old job: %s %v", status, err)
	}
	row.Revision = 1
	// An already full queue must roll cancellation back too. Parking one
	// background job frees queue room but keeps every unfinished slot full.
	for range 20 {
		if _, err := s.Enqueue(ctx, aiQueueJob("background")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch, j.Scope.AgentPin, 1); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("full handoff: %v", err)
	}
	if _, level, err := s.CheckAgentRun(ctx, j.Scope); err != nil || level != 2 {
		t.Fatalf("rejected handoff changed pin: %d %v", level, err)
	}
	if _, _, err := s.CheckAgentRun(ctx, next.Scope); err == nil {
		t.Fatal("rejected agent active")
	}
	other, err := s.Claim(ctx, "other", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, other, "waiting"); err != nil {
		t.Fatal(err)
	}
	// Now the handoff can succeed only if the old slot is released first.
	if err := s.AdmitHandoff(ctx, next, &row, j.ID, l.Epoch, j.Scope.AgentPin, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", j.ID).Scan(&status); err != nil || status != "canceled" {
		t.Fatalf("old job: %s %v", status, err)
	}
	if _, level, err := s.CheckAgentRun(ctx, next.Scope); err != nil || level != 1 {
		t.Fatalf("new pin: %d %v", level, err)
	}
	if _, _, err := s.CheckAgentRun(ctx, j.Scope); err == nil {
		t.Fatal("previous agent still active")
	}
	if got, err := s.Claim(ctx, "worker", "shared"); err != nil || got.JobID != next.ID {
		t.Fatalf("replacement job: %v", err)
	}
	if got, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID); err != nil || got.Revision != 2 {
		t.Fatalf("snapshot revision %d, %v", got.Revision, err)
	}
}

func TestAIThreadResume(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	j := aiQueueJob("interactive")
	j.InputRef = j.Scope.InvestigationID
	row := contract.Thread{ID: j.InputRef, OwnerID: j.Scope.ActorID, ClusterID: j.Scope.ClusterID, Data: []byte("{}")}
	if err := s.AdmitThread(ctx, j, &row, "", 0); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, l, "waiting"); err != nil {
		t.Fatal(err)
	}
	row.Revision = 2
	if err := s.AdmitThread(ctx, j, &row, j.ID, l.Epoch); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale follow-up: %v", err)
	}
	row.Revision = 1
	if err := s.AdmitThread(ctx, j, &row, j.ID, l.Epoch); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Claim(ctx, "worker", "shared"); err != nil || got.JobID != j.ID || got.Epoch != l.Epoch+1 {
		t.Fatalf("resume: %v", err)
	}
	if got, err := s.LoadThread(ctx, row.OwnerID, row.ClusterID, row.ID); err != nil || got.Revision != 2 {
		t.Fatalf("snapshot revision %d, %v", got.Revision, err)
	}
	a := j.Scope
	if err := s.StopConsent(ctx, a.ActorID, a.SessionID, a.ClusterID, a.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	row.Revision = 2
	if err := s.AdmitThread(ctx, j, &row, j.ID, l.Epoch+1); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("accepted stopped job: %v", err)
	}
}

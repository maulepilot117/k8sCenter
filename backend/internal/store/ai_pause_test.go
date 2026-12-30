package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIPauseTransfer(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	if err := s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: a.Consent.Scope.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := s.CheckDispatch(ctx, l, a); err == nil {
		t.Fatal("transfer still live")
	}
	var settled bool
	if err := s.db.Pool.QueryRow(ctx, `SELECT j.status='uncertain' AND d.outcome='uncertain' AND r.settled_at IS NOT NULL
 FROM ai_jobs j JOIN ai_dispatches d USING(attempt_id) JOIN ai_reservations r USING(attempt_id) WHERE j.id=$1`, l.JobID).Scan(&settled); err != nil || !settled {
		t.Fatal("lost reservation", err)
	}
	if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("admission while paused", err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("replayed paused work", err)
	}
	audit, err := s.ListAudit(ctx, contract.AuditFilter{ActorID: "admin", Action: "operations.pause"})
	if err != nil || len(audit) != 2 || audit[0].Outcome != "success" {
		t.Fatal(audit, err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), s.db.Pool.Config().ConnConfig.Database)
	if err := RollbackAIScaleApprovalMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAccessTransitionMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIModelAccessMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIRunLimitsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAISimulationMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIWorkflowsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIMCPMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAnalysisMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIKnowledgeMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPauseMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("dropped pause history", err)
	}
}

func TestAIPauseWrites(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	id := uuid.New()
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, id); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("approval consumed while paused", err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, id); err != nil {
		t.Fatal(err)
	}
	first := contract.OperationItem{OperationID: p.Items[0].OperationID, ReceiptID: p.Items[0].OperationID, Status: "running"}
	if err := s.SetApprovalItem(ctx, id, first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	first.Status = "succeeded"
	if err := s.SetApprovalItem(ctx, id, first); err != nil {
		t.Fatal("failed to preserve submitted result", err)
	}
	if err := s.SetApprovalItem(ctx, id, contract.OperationItem{OperationID: p.Items[1].OperationID, Status: "running"}); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("allowed next write", err)
	}
	op, err := s.ApprovalOperation(ctx, p.Initiator, p.Scope.ClusterID, id.String())
	if err != nil || len(op.Items) != 2 || op.Items[0] != first {
		t.Fatal(op, err)
	}
}

func TestAIPauseCollection(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, _ := monitorFixture(t, s)
	m.Config.Collection = &contract.CollectionRule{Mode: "scheduled", IntervalSeconds: 300}
	m.Revision++
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(24 * time.Hour)
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimCollection(ctx, now); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("claimed paused window", err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	if w, err := s.ClaimCollection(ctx, now); err != nil || w.ID != m.ID || !w.End.Equal(now.Truncate(5*time.Minute)) {
		t.Fatal("missed latest window", w, err)
	}
	if _, err := s.ClaimCollection(ctx, now); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("replayed old windows", err)
	}
}

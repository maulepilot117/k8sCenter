package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIOperationsScope(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	who := p.Initiator
	m, r := monitorFixture(t, s)
	r.Scope.BindingID = p.Scope.BindingID
	r.Held = true
	if _, err := s.AdmitMonitor(ctx, r, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FindingMonitor(ctx, who, "local", r.JobID); err != contract.ErrNoJob {
		t.Fatal("foreign lookup", err)
	}
	if id, err := s.FindingMonitor(ctx, m.OwnerID, "local", r.JobID); err != nil || id != m.ID {
		t.Fatal(id, err)
	}
	view, err := s.Overview(ctx, m.OwnerID, "session", "local")
	if err != nil || len(view.Approvals) != 1 || view.Approvals[0].ID != r.JobID || len(view.Monitors) != 1 || len(view.Findings) != 1 {
		t.Fatalf("held: %+v %v", view, err)
	}
	j := aiQueueJob("interactive")
	j.Scope.ActorID = who
	j.Scope.BindingID = p.Scope.BindingID
	if _, err := s.Enqueue(ctx, j); err != nil {
		t.Fatal(err)
	}
	stale := aiQueueJob("interactive")
	stale.Scope.ActorID = who
	if _, err := s.Enqueue(ctx, stale); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"plan.preview", "dispatch"} {
		e := contract.AuditEntry{ActorID: who, ClusterID: "local", BindingID: p.Scope.BindingID, OperationID: p.OperationID, AttemptID: uuid.NewString(), Action: action, RouteID: p.Scope.RouteID, Phase: "attempt"}
		if err := s.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
		e.Phase, e.Outcome, e.Verdict = "outcome", "success", "allow"
		if err := s.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := s.Overview(ctx, who, p.Scope.SessionID, "local")
	if err != nil || len(pending.Approvals) != 1 || pending.Approvals[0].ID != p.ID || len(pending.Providers) != 1 || pending.Providers[0].RouteID != p.Scope.RouteID || len(pending.Audit) != 2 {
		t.Fatal("missing recent activity", err)
	}
	op := uuid.New()
	if err := s.ConsumeApproval(ctx, p, op); err != nil {
		t.Fatal(err)
	}
	if err := s.SetApprovalItem(ctx, op, contract.OperationItem{OperationID: p.Items[0].OperationID, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	view, err = s.Overview(ctx, who, p.Scope.SessionID, "local")
	if err != nil || len(view.Approvals) != 0 || view.Backlog != 1 || len(view.Jobs) != 1 || view.Jobs[0].ID != j.ID || len(view.SubmittedWrites) != 1 || view.SubmittedWrites[0].ID != op.String() {
		t.Fatalf("personal: %+v %v", view, err)
	}
	raw, _ := json.Marshal(view)
	for _, canary := range []string{stale.ID, r.JobID, m.ID, j.Scope.SessionID, r.Prompt, p.Digest, p.Items[0].Target} {
		if strings.Contains(string(raw), canary) {
			t.Fatal("private field in overview")
		}
	}
	writes, err := s.SubmittedAIWrites(ctx)
	if err != nil || len(writes) != 1 || writes[0].PlanID != "" {
		t.Fatal("admin summary exposed plan", err)
	}
	if _, err = s.db.Pool.Exec(ctx, "UPDATE ai_monitor_runs SET created_at=now()-interval '31 days' WHERE job_id=$1", r.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.FindingMonitor(ctx, m.OwnerID, "local", r.JobID); err != contract.ErrNoJob {
		t.Fatal("expired finding still visible", err)
	}
	if old, err := s.Overview(ctx, m.OwnerID, "session", "local"); err != nil || len(old.Findings) != 0 || len(old.Approvals) != 0 {
		t.Fatal("expired run in overview", err)
	}
	if _, err = s.db.Pool.Exec(ctx, "UPDATE ai_monitor_runs SET created_at=now() WHERE job_id=$1", r.JobID); err != nil {
		t.Fatal(err)
	}
	m.State = "disabled"
	m.Revision++
	if err = s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err = s.FindingMonitor(ctx, m.OwnerID, "local", r.JobID); err != contract.ErrNoJob {
		t.Fatal("disabled lookup", err)
	}
}

func TestAIPauseRollback(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(59); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPauseMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(59); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	for _, paused := range []bool{true, false} {
		if _, err := s.SetAIPaused(ctx, "admin", "local", paused); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIPauseMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatalf("missing rollback guard: %v", err)
		}
		if v, dirty, err := m.Version(); v != 59 || dirty || err != nil {
			t.Fatal(v, dirty, err)
		}
	}
}

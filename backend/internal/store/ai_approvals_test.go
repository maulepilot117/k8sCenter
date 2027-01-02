package store

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func approvalFixture(t *testing.T, ttl time.Duration) (*AIStore, contract.Plan) {
	t.Helper()
	s, ctx := aiQueueFixture(t), t.Context()
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	route, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	q := contract.Scope{ActorID: "owner", Groups: []string{"operators"}, SessionID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: policy.BindingID, PolicyRev: 1,
		AgentID: "deployment", AgentRev: 1, RouteID: route.ID, RouteRev: 1, Model: "review", Namespaces: []string{"apps"}, ExpiresAt: time.Now().UTC().Add(time.Hour)}
	g := contract.ExportGrant{ID: uuid.NewString(), AgentID: q.AgentID, AgentRev: q.AgentRev, RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: q.ExpiresAt}}}
	policy.Grants = []contract.ExportGrant{g}
	if err := s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p, err := s.SavePlan(ctx, contract.Plan{ID: uuid.NewString(), OperationID: uuid.NewString(), Initiator: q.ActorID, Scope: q, Revision: 1, GrantID: g.ID, Digest: strings.Repeat("a", 64), CreatedAt: now, ExpiresAt: now.Add(ttl), ApprovalEligible: true,
		Items: []contract.PlanItem{
			{OperationID: uuid.NewString(), Verb: "create", ExpectedAbsence: true, Target: "apps/v1/deployments/apps/web", Request: []byte("{}"), DryRun: []byte("{}"), Diff: []byte("{}")},
			{OperationID: uuid.NewString(), Verb: "create", ExpectedAbsence: true, Target: "core/v1/services/apps/web", Request: []byte("{}"), DryRun: []byte("{}"), Diff: []byte("{}")},
		}})
	if err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestAIApprovalRace(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	type result struct {
		id  uuid.UUID
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			id := uuid.New()
			<-start
			results <- result{id, s.ConsumeApproval(ctx, p, id)}
		}()
	}
	close(start)
	win, lose := <-results, <-results
	if win.err != nil {
		win, lose = lose, win
	}
	if win.err != nil || !errors.Is(lose.err, contract.ErrConflict) {
		t.Fatalf("concurrent consumption: %v / %v", win.err, lose.err)
	}
	if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("replay: %v", err)
	}
	if got, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, ""); err != nil || !reflect.DeepEqual(got, p) {
		t.Fatalf("lost reconciliation snapshot: %v", err)
	}
	for _, key := range [][3]string{{"other", "local", win.id.String()}, {"owner", "remote", win.id.String()}, {"owner", "local", lose.id.String()}} {
		if got, err := s.ApprovalOperation(ctx, key[0], key[1], key[2]); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
			t.Fatalf("unauthorized operation: %v", err)
		}
	}
	first := contract.OperationItem{OperationID: p.Items[0].OperationID, Status: "running"}
	second := contract.OperationItem{OperationID: p.Items[1].OperationID, Status: "running"}
	if err := s.SetApprovalItem(ctx, win.id, second); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("out of order: %v", err)
	}
	if err := s.SetApprovalItem(ctx, lose.id, first); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("other operation: %v", err)
	}
	for range 2 {
		go func() { results <- result{win.id, s.SetApprovalItem(ctx, win.id, first)} }()
	}
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, contract.ErrConflict) {
		t.Fatalf("concurrent start: %v / %v", a.err, b.err)
	}
	first.Status, first.ReceiptID, first.UID = "uncertain", first.OperationID, "object-uid"
	if err := s.SetApprovalItem(ctx, win.id, first); err != nil {
		t.Fatal(err)
	}
	if err := s.SetApprovalItem(ctx, win.id, second); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("restarted skipped item: %v", err)
	}
	if err := s.SetApprovalItem(ctx, win.id, first); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("rewrote result: %v", err)
	}
	op, err := s.ApprovalOperation(ctx, "owner", "local", win.id.String())
	second.Status = "skipped"
	if err != nil || op.ID != win.id.String() || op.Generation != "local" || op.ClusterID != "local" || op.PlanID != p.ID || !reflect.DeepEqual(op.Items, []contract.OperationItem{first, second}) {
		t.Fatalf("operation: %+v %v", op, err)
	}
}

// The guarded rollback starts at exactly v68. Only use on the isolated
// scratch databases created by aiQueueFixture, after testing current schema.
func scaleRollbackFixture(t *testing.T, s *AIStore) string {
	t.Helper()
	latest, err := latestEmbeddedMigrationVersion()
	if err != nil {
		t.Fatal(err)
	}
	if latest > 68 {
		m := olderBinaryMigrator(t, s.db.Pool, uint64(latest))
		if err := m.Migrate(68); err != nil {
			t.Fatal(err)
		}
	}
	return withDatabase(t, migrationTestBaseURL(t), s.db.Pool.Config().ConnConfig.Database)
}

func TestAIApprovalValidation(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	for _, key := range [][3]string{{"other", "local", p.Digest}, {"owner", "remote", p.Digest}, {"owner", "local", ""}, {"owner", "local", strings.Repeat("b", 64)}} {
		if got, err := s.ApprovalPlan(ctx, key[0], key[1], p.ID, key[2]); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
			t.Fatalf("unauthorized preview: %v", err)
		}
	}
	got, err := s.ApprovalPlan(ctx, "owner", "local", p.ID, p.Digest)
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatalf("failed to load exact preview: %v", err)
	}
	for i, mutate := range []func(*contract.Plan){
		func(p *contract.Plan) { p.Items[0].Request = []byte(`{"changed":true}`) },
		func(p *contract.Plan) { p.Items[1].OperationID = uuid.NewString() },
		func(p *contract.Plan) { p.Scope.Groups = nil },
		func(p *contract.Plan) { p.Scope.Generation = "other" },
		func(p *contract.Plan) { p.ExpiresAt = p.ExpiresAt.Add(time.Second) },
		func(p *contract.Plan) { p.Digest = "" },
	} {
		altered := p
		altered.Items = append([]contract.PlanItem(nil), p.Items...)
		mutate(&altered)
		if err := s.ConsumeApproval(ctx, altered, uuid.New()); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("accepted mutation %d: %v", i, err)
		}
	}
	if err := s.ConsumeApproval(ctx, p, uuid.Nil); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("invalid operation: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_plan_items SET operation_id=gen_random_uuid() WHERE plan_id=$1 AND position=2", p.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, uuid.New()); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("accepted substituted item: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_plan_items SET operation_id=$2 WHERE plan_id=$1 AND position=2", p.ID, p.Items[1].OperationID); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	policy.Grants = nil
	if err := s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, uuid.New()); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("accepted revoked grant: %v", err)
	}

	t.Run("ordered completion and registration replacement", func(t *testing.T) {
		s, p := approvalFixture(t, time.Minute)
		id := uuid.New()
		if err := s.ConsumeApproval(ctx, p, id); err != nil {
			t.Fatal(err)
		}
		for _, planned := range p.Items {
			item := contract.OperationItem{OperationID: planned.OperationID, Status: "succeeded"}
			if err := s.SetApprovalItem(ctx, id, item); !errors.Is(err, contract.ErrConflict) {
				t.Fatalf("completion without start: %v", err)
			}
			item.Status = "running"
			if err := s.SetApprovalItem(ctx, id, item); err != nil {
				t.Fatal(err)
			}
			item.Status, item.ReceiptID = "succeeded", uuid.NewString()
			if err := s.SetApprovalItem(ctx, id, item); !errors.Is(err, contract.ErrConflict) {
				t.Fatalf("unrelated receipt: %v", err)
			}
			item.ReceiptID = item.OperationID
			if err := s.SetApprovalItem(ctx, id, item); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.db.Pool.Exec(ctx, "DELETE FROM clusters WHERE is_local"); err != nil {
			t.Fatal(err)
		}
		if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApprovalOperation(ctx, "owner", "local", id.String()); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("old operation after re-registration: %v", err)
		}
		if _, err := s.ApprovalPlan(ctx, "owner", "local", p.ID, ""); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("old reconciliation data after re-registration: %v", err)
		}
		url := scaleRollbackFixture(t, s)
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
		if err := RollbackAIPauseMigration(ctx, url); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAICollectionMigration(ctx, url); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIMonitorsMigration(ctx, url); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIContentQuotaMigration(ctx, url); err != nil {
			t.Fatal(err)
		}
		if err := RollbackAIApprovalsMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatalf("discarded execution history: %v", err)
		}

	})

	t.Run("status survives expiry", func(t *testing.T) {
		s, p := approvalFixture(t, time.Second)
		id := uuid.New()
		if err := s.ConsumeApproval(ctx, p, id); err != nil {
			t.Fatal(err)
		}
		item := contract.OperationItem{OperationID: p.Items[0].OperationID, Status: "failed"}
		if err := s.SetApprovalItem(ctx, id, item); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
		if err := s.PurgePlans(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApprovalPlan(ctx, "owner", "local", p.ID, ""); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("expired snapshot: %v", err)
		}
		op, err := s.ApprovalOperation(ctx, "owner", "local", id.String())
		if err != nil || len(op.Items) != 2 || op.Items[0] != item || op.Items[1].Status != "skipped" || op.Generation != "local" {
			t.Fatalf("lost outcome: %+v %v", op, err)
		}
	})
}

func TestAIApprovalMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	latest, err := latestEmbeddedMigrationVersion()
	if err != nil {
		t.Fatal(err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(55); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIApprovalsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if columnExists(t, pool, "ai_approvals", "cluster_generation") || columnExists(t, pool, "ai_plan_items", "receipt_id") {
		t.Fatal("approval columns survived rollback")
	}
	if err := m.Migrate(55); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		if v, dirty, err := m.Version(); err != nil || dirty || v != latest {
			t.Fatalf("startup left version %d dirty=%v: %v", v, dirty, err)
		}
	}
	// Startup applies every migration. Return this empty scratch database
	// to the exact version the scale approval rollback accepts.
	if latest > 68 {
		if err := m.Migrate(68); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAIScaleApprovalMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if columnExists(t, pool, "ai_approvals", "scale_session_hash") {
		t.Fatal("scale session binding survived rollback")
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
	if err := RollbackAIPauseMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAICollectionMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIMonitorsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIContentQuotaMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"plan.approve", "plan.execute"} {
		if _, err := pool.Exec(ctx, "INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase) VALUES('actor',gen_random_uuid(),gen_random_uuid(),$1,'attempt')", action); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAIApprovalsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("discarded audit history: %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 55 {
		t.Fatalf("rollback left version %d dirty=%v: %v", v, dirty, err)
	}
}

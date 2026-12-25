package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIAgentMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(50); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := m.Migrate(51); err != nil {
			t.Fatal(err)
		}
		var agents, grants int
		if err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM ai_agents),(SELECT count(*) FROM ai_export_grants)").Scan(&agents, &grants); err != nil || agents != 2 || grants != 0 {
			t.Fatalf("agents %d grants %d err %v", agents, grants, err)
		}
		if i == 0 {
			if err := RollbackAIAgentsMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if columnExists(t, pool, "ai_agents", "id") || columnExists(t, pool, "ai_agent_revisions", "revision") {
				t.Fatal("incomplete rollback")
			}
		}
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase) VALUES ('admin',gen_random_uuid(),gen_random_uuid(),'agent.test','attempt')"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAgentsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("audit guard: %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 51 {
		t.Fatalf("failed rollback left version %d dirty %t: %v", v, dirty, err)
	}
}

func TestAIAgentStore(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	for _, id := range []string{"general", "sre"} {
		a, err := s.Agent(ctx, id, 0)
		if err != nil || a.Config.MaxLevel != 1 || a.ActiveRev != 1 || a.State != "published" {
			t.Fatalf("seed %+v %v", a, err)
		}
	}
	a := contract.AgentRevision{ID: uuid.NewString(), OwnerID: "admin", PublisherID: "admin", Revision: 1, OperationID: uuid.NewString(), State: "published", Action: "publish", Config: contract.AgentConfig{Name: "payments", Instructions: "private instructions"}}
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	q := contract.Scope{ClusterID: "local", BindingID: p.BindingID, Generation: p.Generation, PolicyRev: 1, AgentID: a.ID, AgentRev: 1, RouteID: grantTestRoute(t, s), RouteRev: 1, Model: "review", ExpiresAt: time.Now().Add(time.Hour)}
	a.Config.ClusterID, a.Config.BindingID, a.Config.RouteID, a.Config.RouteRev, a.Config.Model = q.ClusterID, q.BindingID, q.RouteID, q.RouteRev, q.Model
	p.Grants = []contract.ExportGrant{{ID: uuid.NewString(), RouteID: q.RouteID, RouteRev: 1, Model: q.Model, AgentID: q.AgentID, AgentRev: 1, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: q.ExpiresAt}}}}
	if err = s.PutPolicies(ctx, "admin", p); err != nil {
		t.Fatal(err)
	}
	if err = ImportAIModel(ctx, s.db.Pool, AIModelReport{ConnectionID: q.RouteID, ConnectionRevision: 1, Kind: "litellm", Model: q.Model, Streaming: new(true), ContextLimit: new(int64(8192)), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveAgent(ctx, a, 0, q); err != nil {
		t.Fatal(err)
	}
	other := a
	other.Revision = 2
	other.OperationID = uuid.NewString()
	other.State = "draft"
	other.Action = "draft"
	other.Config.Instructions = "new instructions"
	rival := other
	rival.OperationID = uuid.NewString()
	ch := make(chan error, 1)
	go func() { _, err := s.SaveAgent(ctx, other, 1, contract.Scope{}); ch <- err }()
	_, e1 := s.SaveAgent(ctx, rival, 1, contract.Scope{})
	e2 := <-ch
	if !(e1 == nil && errors.Is(e2, contract.ErrConflict) || e2 == nil && errors.Is(e1, contract.ErrConflict)) {
		t.Fatalf("competing edits: %v %v", e1, e2)
	}
	latest, err := s.Agent(ctx, a.ID, 0)
	if err != nil || latest.ActiveRev != 1 || latest.Revision != 2 || latest.Config.Instructions != other.Config.Instructions {
		t.Fatalf("draft changed current publication %+v %v", latest, err)
	}
	active, err := s.ActiveAgents(ctx, []string{a.ID})
	if err != nil || len(active) != 1 || active[0].Revision != 1 || active[0].Config.Instructions != a.Config.Instructions {
		t.Fatalf("active publication behind draft: %+v %v", active, err)
	}
	if old, err := s.SaveAgent(ctx, a, 0, q); err != nil || old.Revision != 1 {
		t.Fatalf("retry %v", err)
	}
	changed := a
	changed.Config.Name = "other"
	if _, err := s.SaveAgent(ctx, changed, 0, q); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("operation reused %v", err)
	}
	var ciphertext []byte
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext FROM ai_agent_revisions WHERE agent_id=$1 AND revision=1", a.ID).Scan(&ciphertext); err != nil || len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(a.Config.Instructions)) {
		t.Fatalf("unprotected revision %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_agent_revisions SET publisher_id='other' WHERE agent_id=$1", a.ID); !isPgError(err, "P0001") {
		t.Fatalf("mutable revision: %v", err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 1, 0} {
		if n, err := rotated.RewrapAgents(ctx, 1); n != want || err != nil {
			t.Fatalf("rewrap %d %v", n, err)
		}
	}
	replaceAIRing(t, path, ringTwo)
	if list, err := rotated.Agents(ctx, a.ID, 10, 0); err != nil || len(list) != 2 || list[1].Config.Instructions != a.Config.Instructions {
		t.Fatalf("history %v %v", list, err)
	}
}

func TestAIAgentReceipts(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	op := uuid.NewString()
	fp := [32]byte{9}
	claim := func() error {
		_, _, replay, err := s.ClaimAgentTest(ctx, "admin", op, fp)
		if replay {
			t.Error("replayed an unfinished test")
		}
		return err
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- claim() }()
	}
	x, y := <-results, <-results
	if x != nil {
		x, y = y, x
	}
	if x != nil || !errors.Is(y, contract.ErrConflict) {
		t.Fatal("concurrent claim", x, y)
	}
	a := contract.AgentRevision{ID: uuid.NewString(), OwnerID: "admin", PublisherID: "admin", Revision: 1, OperationID: op, State: "draft", Action: "draft"}
	if _, err := s.SaveAgent(ctx, a, 0, contract.Scope{}); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("reused preview operation", err)
	}
	if err := s.CompleteAgentTest(ctx, "admin", op, fp, 2, true); err != nil {
		t.Fatal(err)
	}
	if count, strict, replay, err := s.ClaimAgentTest(ctx, "admin", op, fp); err != nil || !replay || !strict || count != 2 {
		t.Fatal("receipt lost", err)
	}
	if _, _, _, err := s.ClaimAgentTest(ctx, "admin", op, [32]byte{1}); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("changed request accepted", err)
	}
	a.OperationID = uuid.NewString()
	if _, err := s.SaveAgent(ctx, a, 0, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.ClaimAgentTest(ctx, "admin", a.OperationID, fp); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("reused draft operation", err)
	}
}

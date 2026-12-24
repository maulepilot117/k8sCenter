package store

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAISettingsMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(51); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := m.Migrate(52); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := RollbackAISettingsMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 51 {
				t.Fatalf("version %d dirty %t: %v", v, dirty, err)
			}
		}
	}
	s := NewAIStore(&DB{Pool: pool}, "local", "")
	for _, action := range []string{"connection.test", "budget.create"} {
		if err := s.Record(ctx, contract.AuditEntry{ActorID: testOwnerID(t), AttemptID: uuid.NewString(), OperationID: uuid.NewString(), Action: action, Phase: "attempt"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackAISettingsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("audit guard: %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 52 {
		t.Fatalf("refused rollback left version %d dirty %t: %v", v, dirty, err)
	}
}

func TestAISettingsStore(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	now := time.Now().UTC()
	b := contract.Budget{ID: uuid.NewString(), BindingID: uuid.NewString(), Calls: 5, Bytes: 9007199254740993, Tokens: 8, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), CostMicros: new(int64(0)), Currency: "USD"}
	for _, change := range []func(*contract.Budget){
		func(*contract.Budget) {},
		func(b *contract.Budget) { b.ID = uuid.NewString(); b.BindingID = uuid.NewString() },
		func(b *contract.Budget) { b.ID = uuid.NewString(); b.ActorID = testOwnerID(t) },
		func(b *contract.Budget) { b.ID = uuid.NewString(); b.EndsAt = now.Add(-time.Minute) },
	} {
		window := b
		change(&window)
		if err := s.CreateBudget(ctx, window); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ClusterBudgets(ctx, b.BindingID)
	if err != nil || len(rows) != 1 || rows[0].ID != b.ID || rows[0].Bytes != b.Bytes || rows[0].CostMicros == nil || *rows[0].CostMicros != 0 {
		t.Fatalf("windows %v err %v", rows, err)
	}
	route := grantTestRoute(t, s)
	if err := ImportAIModel(ctx, s.db.Pool, AIModelReport{ConnectionID: route, ConnectionRevision: 1, Kind: "litellm", Model: "settings-model", Streaming: new(true), Tools: new(false), ObservedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	models, err := s.SharedModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.RouteID == route {
			if m.RouteRev != 1 || m.Model != "settings-model" || m.Streaming == nil || !*m.Streaming || m.Tools == nil || *m.Tools || m.ContextLimit != nil || m.UsageSupport != nil {
				t.Fatalf("snapshot %v", m)
			}
			return
		}
	}
	t.Fatal("missing shared capability snapshot")
}

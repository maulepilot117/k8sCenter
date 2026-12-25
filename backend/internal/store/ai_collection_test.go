package store

import (
	"errors"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAICollectionMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	for n := range 2 {
		if err := m.Migrate(58); err != nil {
			t.Fatal(err)
		}
		var agents int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_agents WHERE id IN ('networking','storage') AND active=1").Scan(&agents); err != nil || agents != 2 {
			t.Fatal("missing specialist", agents, err)
		}
		if n == 0 {
			if err := RollbackAICollectionMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if columnExists(t, pool, "mobile_push_devices", "owner_id") || columnExists(t, pool, "ai_monitor_runs", "incident_id") {
				t.Fatal("collection columns survived downgrade")
			}
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_monitors VALUES(gen_random_uuid(),'owner','local','draft',1,'encrypted',1,sha256('id'::bytea),true)`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAICollectionMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("lost schedule: %v", err)
	}
	if v, dirty, err := m.Version(); v != 58 || dirty || err != nil {
		t.Fatalf("version %d dirty=%t err=%v", v, dirty, err)
	}
}

func TestAICollectionClaims(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, _ := monitorFixture(t, s)
	m.Config.Collection = &contract.CollectionRule{Mode: "scheduled", IntervalSeconds: 300}
	m.Revision++
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(24 * time.Hour)
	var hits atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			w, err := s.ClaimCollection(ctx, now)
			if errors.Is(err, contract.ErrNoJob) {
				return
			}
			if err != nil || w.ID != m.ID || w.Revision != m.Revision || !w.End.Equal(now.Truncate(5*time.Minute)) {
				t.Errorf("unexpected claim: %+v %v", w, err)
				return
			}
			hits.Add(1)
		})
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("claims=%d", hits.Load())
	}
	w, err := s.ClaimCollection(ctx, now.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	m.Revision++
	m.State = "disabled"
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCollectionResult(ctx, w, "queued"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimCollection(ctx, now.Add(time.Hour)); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("disabled schedule", err)
	}
}

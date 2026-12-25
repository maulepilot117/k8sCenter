package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIMonitorsMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	for i := range 2 {
		if err := m.Migrate(57); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := RollbackAIMonitorsMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); v != 56 || dirty || err != nil {
				t.Fatalf("version %d dirty %t: %v", v, dirty, err)
			}
		}
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_monitors VALUES(gen_random_uuid(),'owner','cluster','draft',1,'encrypted',1,sha256('identity'::bytea))"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIMonitorsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("rollback guard: %v", err)
	}
	if v, dirty, err := m.Version(); v != 57 || dirty || err != nil {
		t.Fatalf("version %d dirty %t: %v", v, dirty, err)
	}
}

func monitorFixture(t *testing.T, s *AIStore) (contract.Monitor, contract.MonitorRun) {
	t.Helper()
	j := aiQueueJob("background")
	j.Scope.Groups = []string{"test-group"}
	m := contract.Monitor{ID: uuid.NewString(), OwnerID: j.Scope.ActorID, ClusterID: j.Scope.ClusterID, State: "active", Revision: 1, Pin: j.Scope,
		Config: contract.MonitorConfig{IdentityID: uuid.NewString()}}
	if err := s.PutMonitor(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	r := contract.MonitorRun{MonitorID: m.ID, JobID: j.ID, Scope: j.Scope, Revision: m.Revision, Source: "alert", EventID: "event-one", ObservedAt: time.Now(), ExpiresAt: j.Deadline, Prompt: "private prompt"}
	return m, r
}

func TestAIMonitorAdmission(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	if got, err := s.Monitor(ctx, m.ID); err != nil || len(got.Pin.Groups) != 1 || got.Pin.Groups[0] != "test-group" {
		t.Fatalf("missing pin: %v", err)
	}
	for _, tt := range []struct {
		cluster, owner string
		n              int
	}{{m.ClusterID, "", 1}, {m.ClusterID, m.OwnerID, 1}, {m.ClusterID, "other", 0}, {"other", "", 0}} {
		if ids, err := s.MonitorIDs(ctx, tt.cluster, tt.owner); err != nil || len(ids) != tt.n {
			t.Fatalf("list: %v %v", ids, err)
		}
	}
	var wg sync.WaitGroup
	ids := make(chan string, 100)
	for range 100 {
		wg.Go(func() {
			next := r
			next.JobID = uuid.NewString()
			id, err := s.AdmitMonitor(ctx, next, 60)
			if err != nil {
				t.Errorf("admission: %v", err)
				return
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	first := <-ids
	if first == "" {
		t.Fatal("no admission")
	}
	for id := range ids {
		if id != first {
			t.Fatal("duplicate concurrent job")
		}
	}
	alt := r
	alt.EventID = "other-event"
	if id, err := s.AdmitMonitor(ctx, alt, 60); id != "" || err != nil {
		t.Fatalf("cooldown: %s %v", id, err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_monitor_events SET created_at=created_at-interval '10 minutes'"); err != nil {
		t.Fatal(err)
	}
	if id, err := s.AdmitMonitor(ctx, alt, 60); id != "" || err != nil {
		t.Fatalf("suppressed event retried: %s %v", id, err)
	}
	if id, err := s.AdmitMonitor(ctx, r, 60); id != first || err != nil {
		t.Fatalf("duplicate after cooldown: %s %v", id, err)
	}
	r.Source = "diagnostic"
	if id, err := s.AdmitMonitor(ctx, r, 60); id != r.JobID || err != nil {
		t.Fatalf("new source: %s %v", id, err)
	}
	_, second := monitorFixture(t, s)
	if id, err := s.AdmitMonitor(ctx, second, 60); id != second.JobID || err != nil {
		t.Fatalf("separate monitor: %s %v", id, err)
	}
	if ids, err := s.MonitorRunIDs(ctx, m.ID, 1); len(ids) != 2 || err != nil {
		t.Fatalf("runs %v %v", ids, err)
	}
	m.Revision++
	m.State = "disabled"
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMonitor(ctx, m); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale CAS: %v", err)
	}
	if _, err := s.AdmitMonitor(ctx, r, 60); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale admission: %v", err)
	}
	if got, err := s.MonitorRun(ctx, first); err != nil || got.Status != "canceled" {
		t.Fatalf("pending status %s %v", got.Status, err)
	}
}

func TestAIMonitorReviewRotation(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	r.Held = true
	if err := s.ConfigureAIContentQuota(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitMonitor(ctx, r, 0); !IsAIContentQuota(err) {
		t.Fatalf("quota: %v", err)
	}
	if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitMonitor(ctx, r, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("held claim: %v", err)
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, 2); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("wrong revision: %v", err)
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, 1); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate review: %v", err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	wrong := l
	wrong.Epoch++
	if err := s.CompleteMonitor(ctx, wrong, "completed", "private finding"); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("stale lease: %v", err)
	}
	if err := s.CompleteMonitor(ctx, l, "completed", "private finding"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 1, 0} {
		if n, err := rotated.RewrapJobs(ctx, 2); err != nil || n != want {
			t.Fatalf("rotation %d %v", n, err)
		}
	}
	replaceAIRing(t, path, ringTwo)
	if _, err := rotated.Monitor(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	got, err := rotated.MonitorRun(ctx, r.JobID)
	if err != nil || !got.Approved || got.Status != "completed" || got.Finding != "private finding" || got.Prompt != r.Prompt || len(got.Scope.Groups) != 1 {
		t.Fatalf("run round trip: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_monitor_runs SET created_at=now()-interval '31 days'; UPDATE ai_jobs SET created_at=now()-interval '31 days'"); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeMonitors(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeJobContent(ctx); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, 0, 0)
	if _, err := rotated.MonitorRun(ctx, r.JobID); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatalf("purged run: %v", err)
	}
}

func TestAIMonitorFindingRefusal(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	for _, stale := range []bool{false, true} {
		m, r := monitorFixture(t, s)
		if _, err := s.AdmitMonitor(ctx, r, 0); err != nil {
			t.Fatal(err)
		}
		l, err := s.Claim(ctx, "worker", "shared")
		if err != nil {
			t.Fatal(err)
		}
		used, _, err := s.AIContentUsage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ConfigureAIContentQuota(ctx, used); err != nil {
			t.Fatal(err)
		}
		if stale {
			m.Revision++
			m.State = "disabled"
			if err := s.PutMonitor(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
		err = s.CompleteMonitor(ctx, l, "completed", "private finding")
		if stale && !errors.Is(err, contract.ErrConflict) || !stale && !IsAIContentQuota(err) {
			t.Fatalf("refused publication: %v", err)
		}
		got, err := s.MonitorRun(ctx, r.JobID)
		if err != nil || got.Status != "failed" || got.Finding != "" {
			t.Fatalf("refused job status %s %v", got.Status, err)
		}
		assertAIContentUsage(t, s, used, used)
		if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAIMonitorReviewBounds(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	r.Held = true
	if _, err := s.AdmitMonitor(ctx, r, 0); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, 1); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("queued beyond limit: %v", err)
	}
	if got, err := s.MonitorRun(ctx, r.JobID); err != nil || got.Approved || got.Status != "waiting" {
		t.Fatalf("review not rolled back: %v", err)
	}
	full := r
	full.JobID, full.EventID = uuid.NewString(), "another-event"
	if _, err := s.AdmitMonitor(ctx, full, 0); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("held beyond capacity: %v", err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, 1); err != nil {
		t.Fatal(err)
	}
}

func TestAIMonitorHeldExpiry(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	r.Held = true
	if err := s.db.Pool.QueryRow(ctx, "SELECT clock_timestamp()+interval '1 second'").Scan(&r.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdmitMonitor(ctx, r, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, "SELECT pg_sleep_until(deadline) FROM ai_jobs WHERE id=$1", r.JobID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReviewMonitor(ctx, m.ID, r.JobID, m.Revision); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatalf("expired review: %v", err)
	}
	if got, err := s.MonitorRun(ctx, r.JobID); err != nil || got.Status != "expired" || got.Approved {
		t.Fatalf("expired status %s approved %v: %v", got.Status, got.Approved, err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatalf("claimed expired job: %v", err)
	}
}

func TestAIMonitorConcurrentCooldown(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	m, r := monitorFixture(t, s)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			next := r
			next.JobID, next.EventID = uuid.NewString(), uuid.NewString()
			if _, err := s.AdmitMonitor(ctx, next, 60); err != nil {
				t.Errorf("admission: %v", err)
			}
		})
	}
	wg.Wait()
	ids, err := s.MonitorRunIDs(ctx, m.ID, m.Revision)
	if err != nil || len(ids) != 1 {
		t.Fatalf("concurrent events admitted %d: %v", len(ids), err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_monitor_events SET created_at=now()-interval '31 days'"); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeMonitors(ctx); err != nil {
		t.Fatal(err)
	}
	var retained int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_monitor_events").Scan(&retained); err != nil || retained != 1 {
		t.Fatalf("retained receipts %d: %v", retained, err)
	}
}

func TestAIMonitorDelegationLimit(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	draft := contract.Monitor{OwnerID: "owner", ClusterID: "local", State: "draft", Revision: 1, Config: contract.MonitorConfig{IdentityID: "oncall"}}
	// Concurrent attempts with fresh definition IDs compete for one delegation.
	race := func(distinct bool) contract.Monitor {
		t.Helper()
		winners := make(chan contract.Monitor, 16)
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				m := draft
				m.ID = uuid.NewString()
				if distinct {
					m.Config.IdentityID = uuid.NewString()
				}
				if err := s.PutMonitor(ctx, m); err == nil {
					winners <- m
				} else if !errors.Is(err, contract.ErrConflict) {
					t.Errorf("create: %v", err)
				}
			})
		}
		wg.Wait()
		if len(winners) != 1 {
			t.Fatalf("created %d definitions, want one", len(winners))
		}
		return <-winners
	}
	one := race(false)
	one.State, one.Revision = "disabled", 2
	if err := s.PutMonitor(ctx, one); err != nil {
		t.Fatal(err)
	}
	dup := draft
	dup.ID, dup.OwnerID = uuid.NewString(), "other"
	if err := s.PutMonitor(ctx, dup); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate disabled delegation: %v", err)
	}
	dup.ClusterID = "other"
	if err := s.PutMonitor(ctx, dup); err != nil {
		t.Fatalf("separate cluster: %v", err)
	}
	two, _ := monitorFixture(t, s)
	edit := one
	edit.State, edit.Revision, edit.OwnerID = "draft", 3, "new-owner"
	edit.Config.IdentityID = two.Config.IdentityID
	if err := s.PutMonitor(ctx, edit); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("delegation in use: %v", err)
	}
	if got, err := s.Monitor(ctx, one.ID); err != nil || got.Revision != 2 || got.State != "disabled" || got.OwnerID != one.OwnerID {
		t.Fatalf("conflicting edit mutated definition: %v", err)
	}
	edit.Config.IdentityID = "replacement"
	if err := s.PutMonitor(ctx, edit); err != nil {
		t.Fatalf("reassign disabled definition: %v", err)
	}
	if got, err := s.Monitor(ctx, one.ID); err != nil || got.OwnerID != edit.OwnerID || got.Config.IdentityID != edit.Config.IdentityID {
		t.Fatalf("replacement: %v", err)
	}
	draft.ID = uuid.NewString()
	if err := s.PutMonitor(ctx, draft); err != nil {
		t.Fatalf("reuse released delegation: %v", err)
	}
	// Fill to 255, then race distinct delegations for the final cluster slot.
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_monitors(id,owner_id,cluster_id,state,revision,ciphertext,key_version,delegation_hash)
 SELECT gen_random_uuid(),'owner','local','draft',1,'fixture',1,sha256(i::text::bytea) FROM generate_series(1,252) i`); err != nil {
		t.Fatal(err)
	}
	race(true)
	var count int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_monitors WHERE cluster_id='local'").Scan(&count); err != nil || count != 256 {
		t.Fatalf("cluster size %d: %v", count, err)
	}
}

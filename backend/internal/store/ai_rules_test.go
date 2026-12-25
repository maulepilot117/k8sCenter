package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
)

func TestAISimulationMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(63); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := m.Migrate(64); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := RollbackAISimulationMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 63 || columnExists(t, pool, "ai_simulations", "id") {
				t.Fatal(v, dirty, err)
			}
		}
	}
	refused := func() {
		t.Helper()
		if err := RollbackAISimulationMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatal("unguarded simulation rollback", err)
		}
		if v, dirty, err := m.Version(); err != nil || dirty || v != 64 {
			t.Fatal(v, dirty, err)
		}
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_simulations(id,owner_id,revision,ciphertext,key_version) VALUES(gen_random_uuid(),'owner',1,'encrypted',1)"); err != nil {
		t.Fatal(err)
	}
	refused()
	if _, err := pool.Exec(ctx, "DELETE FROM ai_simulations"); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	if err := s.Record(ctx, contract.AuditEntry{ActorID: "owner", AttemptID: uuid.NewString(), OperationID: uuid.NewString(), Action: "remediation.simulate", Phase: "attempt"}); err != nil {
		t.Fatal(err)
	}
	refused()
}

func TestAISimulationStore(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	pool := s.db.Pool
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	q := aiQueueJob("background").Scope
	q.BindingID, q.PolicyRev = p.BindingID, 1
	q.Targets = []string{"apps/v1/deployments/dev/web/uid-one"}
	q.Namespaces = []string{"dev"}
	conn, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	q.RouteID, q.RouteRev = conn.ID, conn.Revision
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: q.RouteID, RouteRev: q.RouteRev, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: q.ExpiresAt}}}
	p.Grants = []contract.ExportGrant{g}
	if err := s.PutPolicies(ctx, "admin", p); err != nil {
		t.Fatal(err)
	}
	m := contract.Monitor{ID: uuid.NewString(), OwnerID: q.ActorID, ClusterID: q.ClusterID, State: "active", Revision: 1, Pin: q,
		Config: contract.MonitorConfig{IdentityID: uuid.NewString(), GrantID: g.ID, Target: q.Targets[0]}}
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}

	at := time.Now().UTC().Add(-48 * time.Hour)
	trial := remediation.Trial{AsOf: at, Rule: remediation.Rule{Namespace: "dev", Name: "web", UID: "uid-one", IdentityID: m.Config.IdentityID,
		Limits: remediation.Limits{Effect: "scale-up", MinReplicas: 1, MaxReplicas: 10, Delta: 1, CPUThreshold: 80, CooldownSeconds: 90, MaxAttempts: 3, HealthDeadlineSeconds: 60,
			WindowStart: at.Add(-time.Hour), WindowEnd: at.Add(time.Hour), ExpiresAt: at.Add(time.Hour)}},
		Observation: remediation.Observation{UID: "uid-one", ResourceVersion: "345", Health: "degraded", Controller: "hpa", ObservedAt: at,
			Replicas: new(2), CPUPercent: new(90), Attempts: new(0), ActiveOperations: new(0)},
		Verdict: remediation.Verdict{Outcome: "eligible", TargetReplicas: 99}}
	id := uuid.NewString()
	reject := func(m contract.Monitor, trial remediation.Trial, want error) {
		t.Helper()
		if err := s.RecordSimulation(ctx, m, trial, id); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	bad := trial
	bad.Observation.ResourceVersion = strings.Repeat("x", 32768)
	reject(m, bad, contract.ErrInvalidJob)
	bad = trial
	bad.AsOf = time.Now().Add(time.Hour)
	reject(m, bad, contract.ErrInvalidJob)
	bad = trial
	bad.Rule.IdentityID = uuid.NewString()
	reject(m, bad, contract.ErrConflict)
	bad = trial
	bad.Rule.UID = "replacement"
	forged := m
	forged.Config.Target = "apps/v1/deployments/dev/web/replacement"
	forged.Pin.Targets = []string{forged.Config.Target}
	reject(forged, bad, contract.ErrConflict)
	forged = m
	forged.Pin.Generation = "old"
	reject(forged, trial, contract.ErrConflict)
	forged = m
	forged.Pin.BindingID = uuid.NewString()
	reject(forged, trial, contract.ErrConflict)
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	reject(m, trial, contract.ErrDispatchDenied)
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureAIContentQuota(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSimulation(ctx, m, trial, id); !IsAIContentQuota(err) {
		t.Fatal("missing quota refusal", err)
	}
	if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSimulation(ctx, m, trial, id); err != nil {
		t.Fatal(err)
	}
	bad = trial
	bad.Observation.Controller = "none"
	reject(m, bad, contract.ErrConflict)
	disabled := m
	disabled.State, disabled.Revision = "disabled", 2
	if err := s.PutMonitor(ctx, disabled); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSimulation(ctx, m, trial, uuid.NewString()); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale revision", err)
	}
	current := m
	current.Revision = 3
	if err := s.PutMonitor(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeConnection(ctx, "admin", true, conn.ID, conn.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSimulation(ctx, current, trial, uuid.NewString()); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("revoked route", err)
	}

	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 1, 0} {
		if n, err := rotated.RewrapJobs(ctx, 1); err != nil || n != want {
			t.Fatalf("rotation %d: %v", n, err)
		}
	}
	replaceAIRing(t, path, ringTwo)
	if more, err := s.PurgeSimulations(ctx); err != nil || more {
		t.Fatal("fresh trial", more, err)
	}
	var c []byte
	var version int
	if err := pool.QueryRow(ctx, "SELECT ciphertext,key_version FROM ai_simulations WHERE id=$1", id).Scan(&c, &version); err != nil || bytes.Contains(c, []byte(m.Config.IdentityID)) {
		t.Fatal("missing encrypted trial", err)
	}
	raw, err := rotated.Open(RecordBinding{m.OwnerID, id, "ai_simulations", m.Revision}, c, version)
	if err != nil {
		t.Fatal(err)
	}
	var saved simulationSnapshot
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	trial.Verdict = remediation.Evaluate(trial.Rule, trial.Observation, trial.AsOf)
	if saved.MonitorID != m.ID || saved.BindingID != q.BindingID || saved.Generation != q.Generation || saved.ClusterID != m.ClusterID ||
		saved.Trial.Verdict.Outcome != "blocked" || len(saved.Trial.Verdict.Checks) == 0 || !reflect.DeepEqual(saved.Trial, trial) {
		t.Fatal("simulation trace did not preserve the original server verdict or pins")
	}
	var jobs int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_jobs").Scan(&jobs); err != nil || jobs != 0 {
		t.Fatal("simulation queued work", jobs, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_simulations SET created_at=now()-interval '721 hours'"); err != nil {
		t.Fatal(err)
	}
	if more, err := s.PurgeSimulations(ctx); err != nil || more {
		t.Fatal("expired trial", more, err)
	}
	assertAIContentUsage(t, s, 0, 0)
}

func TestAISimulationPurge(t *testing.T) {
	ctx := t.Context()
	s := aiQueueFixture(t)
	pool := s.db.Pool
	if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
		t.Fatal(err)
	}
	// A full batch, one newer expired trial and one fresh trial.
	if _, err := pool.Exec(ctx, `INSERT INTO ai_simulations(id,owner_id,revision,ciphertext,key_version,created_at)
		SELECT gen_random_uuid(),'owner',i,'data',1,
			CASE WHEN i=258 THEN now() ELSE now()-interval '721 hours'+i*interval '1 second' END
		FROM generate_series(1,258) i`); err != nil {
		t.Fatal(err)
	}
	const charge = 4 + 9 // ciphertext plus key-version headroom
	assertAIContentUsage(t, s, 258*charge, 0)
	if more, err := s.PurgeSimulations(ctx); err != nil || !more {
		t.Fatal("full batch", more, err)
	}
	assertAIContentUsage(t, s, 2*charge, 0)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if tag, err := tx.Exec(ctx, "SELECT FROM ai_simulations WHERE revision=257 FOR UPDATE"); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("expected the newest expired trial to remain", err)
	}
	if more, err := s.PurgeSimulations(ctx); err != nil || !more {
		t.Fatal("locked expired trial requires retry", more, err)
	}
	assertAIContentUsage(t, s, 2*charge, 0)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if more, err := s.PurgeSimulations(ctx); err != nil || more {
		t.Fatal("drained backlog", more, err)
	}
	assertAIContentUsage(t, s, charge, 0)
	if tag, err := pool.Exec(ctx, "SELECT FROM ai_simulations WHERE revision=258"); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("fresh trial was deleted", err)
	}
}

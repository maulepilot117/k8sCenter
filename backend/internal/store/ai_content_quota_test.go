package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func assertAIContentUsage(t *testing.T, s *AIStore, used, limit int64) {
	t.Helper()
	got, capBytes, err := s.AIContentUsage(t.Context())
	if err != nil || got != used || capBytes != limit {
		t.Fatalf("used %d/%d, want %d/%d: %v", got, capBytes, used, limit, err)
	}
}

func TestAIContentQuotaMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(55); err != nil {
		t.Fatal(err)
	}
	// Old encrypted envelopes each have 4 payload bytes plus 9 bytes of
	// rotation headroom. Include an already erased plan and the seeded agents.
	_, err := pool.Exec(ctx, `
		INSERT INTO ai_threads(id,owner_id,cluster_id,revision,created_at,expires_at,ciphertext,key_version)
		VALUES(gen_random_uuid(),'owner','local',1,now()-interval '721 hours',now()-interval '1 hour','data',1);
		INSERT INTO ai_plans(id,operation_id,owner_id,revision,digest,created_at,expires_at,approval_eligible,ciphertext,key_version)
		VALUES(gen_random_uuid(),gen_random_uuid(),'owner',1,repeat('x',32)::bytea,now()-interval '2 minutes',now()-interval '1 minute',false,'data',1),
		      (gen_random_uuid(),gen_random_uuid(),'owner',1,repeat('y',32)::bytea,now()-interval '2 minutes',now()-interval '1 minute',false,NULL,NULL);
		WITH done AS (
			INSERT INTO ai_jobs(id,owner_id,pool,status,created_at,deadline,ciphertext,key_version)
			VALUES(gen_random_uuid(),'owner','interactive','completed',now()-interval '721 hours',now()-interval '720 hours','data',1)
			RETURNING id
		) INSERT INTO ai_job_events(job_id,sequence,ciphertext,key_version) SELECT id,1,'data',1 FROM done`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	const defaultLimit = 256 << 20
	for i := range 2 {
		if err := m.Migrate(56); err != nil {
			t.Fatal(err)
		}
		assertAIContentUsage(t, s, 52, defaultLimit)
		if i == 0 {
			if err := RollbackAIContentQuotaMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
		}
	}
	guarded := func() {
		t.Helper()
		if err := RollbackAIContentQuotaMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatalf("rollback guard: %v", err)
		}
		if v, dirty, err := m.Version(); err != nil || dirty || v != 56 {
			t.Fatalf("version %d dirty %t: %v", v, dirty, err)
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_threads SET quota_refused=true"); err != nil {
		t.Fatal(err)
	}
	guarded()
	if _, err := pool.Exec(ctx, "UPDATE ai_threads SET quota_refused=false"); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureAIContentQuota(ctx, 1); err != nil {
		t.Fatal(err)
	}
	guarded()
	if err := s.PurgeThreads(ctx); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, 39, 1)
	if err := s.PurgePlans(ctx); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, 26, 1)
	// Current job maintenance also sweeps interactive wait timestamps.
	// Exercise it on the current schema, then recheck the original 56 guard.
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeJobContent(ctx); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, 0, 1)
	if err := s.ConfigureAIContentQuota(ctx, defaultLimit); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(56); err != nil {
		t.Fatal(err)
	}
	guarded()
}

func TestAIContentQuotaExpiryWithoutWorkers(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	// No claims or admissions after these deadlines. A submitted operation
	// must remain fenced even when maintenance erases its events and input.
	_, err := s.db.Pool.Exec(ctx, `
		INSERT INTO ai_jobs(id,owner_id,pool,status,created_at,deadline,ciphertext,key_version)
		SELECT gen_random_uuid(),'owner','interactive',state,now()-interval '721 hours',now()-interval '720 hours','data',1
		FROM (VALUES ('queued'),('waiting')) AS states(state);
		WITH abandoned AS (
			INSERT INTO ai_jobs(id,owner_id,pool,status,created_at,deadline,ciphertext,key_version,
				worker_id,epoch,lease_until,operation_id)
			VALUES(gen_random_uuid(),'owner','interactive','running',now()-interval '721 hours',now()-interval '720 hours',
				'data',1,'gone',1,now()-interval '720 hours',gen_random_uuid()) RETURNING id
		) INSERT INTO ai_job_events(job_id,sequence,ciphertext,key_version) SELECT id,1,'data',1 FROM abandoned;
		INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
		VALUES(gen_random_uuid(),'owner','interactive','queued',now()+interval '1 hour','data',1)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeJobContent(ctx); err != nil {
		t.Fatal(err)
	}
	var expired, uncertain, queued int
	err = s.db.Pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE status='expired' AND ciphertext IS NULL),
		count(*) FILTER (WHERE status='uncertain' AND ciphertext IS NULL AND operation_id IS NOT NULL),
		count(*) FILTER (WHERE status='queued' AND ciphertext IS NOT NULL)
		FROM ai_jobs`).Scan(&expired, &uncertain, &queued)
	if err != nil || expired != 2 || uncertain != 1 || queued != 1 {
		t.Fatalf("expired %d uncertain %d queued %d: %v", expired, uncertain, queued, err)
	}
	assertAIContentUsage(t, s, 13, 256<<20)
}

func TestAIContentQuotaCleanupLock(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	if _, err := s.Enqueue(ctx, aiQueueJob("interactive")); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_jobs(id,owner_id,pool,status,created_at,deadline,ciphertext,key_version)
		VALUES(gen_random_uuid(),'owner','interactive','completed',now()-interval '721 hours',now()-interval '720 hours','data',1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT 1 FROM ai_content_quota FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.PurgeJobContent(ctx) }()
	// Wait until cleanup is blocked specifically by our transaction.
	poll, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	for {
		var blocked bool
		if err := s.db.Pool.QueryRow(poll, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)))`, tx.Conn().PgConn().PID()).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("cleanup did not reach quota update: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	renew, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := s.Renew(renew, l); err != nil {
		t.Fatalf("quota blocked renewal: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected bounded cleanup, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unbounded cleanup")
	}
}

func TestAIContentQuotaAdmission(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	j := aiQueueJob("interactive")
	j.InputRef = j.Scope.InvestigationID
	row := contract.Thread{ID: j.InputRef, OwnerID: j.Scope.ActorID, ClusterID: j.Scope.ClusterID,
		Data: []byte(`{"evidence":"` + strings.Repeat("X", 8192) + `"}`)}
	// The job fits but its private snapshot does not. Neither may survive.
	if err := s.ConfigureAIContentQuota(ctx, 4096); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitThread(ctx, j, &row, "", 0); !IsAIContentQuota(fmt.Errorf("save: %w", err)) {
		t.Fatalf("oversized admission: %v", err)
	}
	assertAIContentUsage(t, s, 0, 4096)
	if err := s.AdmitThread(ctx, j, nil, "", 0); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	var charged int64
	if err := s.db.Pool.QueryRow(ctx, "SELECT octet_length(ciphertext)+9 FROM ai_jobs").Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureAIContentQuota(ctx, charged); err != nil {
		t.Fatal(err)
	}
	e := contract.Event{JobID: j.ID, Kind: "citation", EvidenceIDs: []string{"source"}}
	if _, err := s.Append(ctx, l, e); !IsAIContentQuota(err) {
		t.Fatalf("saturated event: %v", err)
	}
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase)
		VALUES('owner',gen_random_uuid(),gen_random_uuid(),'investigation.message','attempt')`); err != nil {
		t.Fatalf("saturated audit: %v", err)
	}
	if err := s.ConfigureAIContentQuota(ctx, -1); err == nil {
		t.Fatal("negative limit")
	}
	assertAIContentUsage(t, s, charged, charged)
	if err := s.ConfigureAIContentQuota(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if seq, err := s.Append(ctx, l, e); err != nil || seq != 1 {
		t.Fatalf("event retry sequence %d: %v", seq, err)
	}
	used, limit, err := s.AIContentUsage(ctx)
	if err != nil || used <= charged || limit != 0 {
		t.Fatalf("fresh event missing, used %d/%d: %v", used, limit, err)
	}
	if err := s.ConfigureAIContentQuota(ctx, used); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, l, "completed"); err != nil {
		t.Fatalf("completion at capacity: %v", err)
	}
	if err := s.PurgeJobContent(ctx); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, used, used)
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_jobs SET created_at=now()-interval '721 hours'"); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeJobContent(ctx); err != nil {
		t.Fatal(err)
	}
	if id, err := s.Enqueue(ctx, j); err != nil || id != j.ID {
		t.Fatalf("replay after cleanup: %v", err)
	}
	assertAIContentUsage(t, s, 0, used)
}

func TestAIContentQuotaThreadUpdates(t *testing.T) {
	ctx, s := t.Context(), aiQueueFixture(t)
	row := contract.Thread{ID: uuid.NewString(), OwnerID: "owner", ClusterID: "local", Data: []byte(`{"message":"hello"}`)}
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	used, _, err := s.AIContentUsage(ctx)
	if err != nil || used <= 0 {
		t.Fatalf("thread charge %d: %v", used, err)
	}
	if err := s.ConfigureAIContentQuota(ctx, used); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate thread: %v", err)
	}
	row.Revision, row.Data = 1, []byte(`{"message":"substantially longer message"}`)
	if err := s.SaveThread(ctx, row, contract.Lease{}, ""); !IsAIContentQuota(err) {
		t.Fatalf("thread growth: %v", err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, fmt.Sprintf(`{"active":10,"keys":{"1":%q,"10":%q}}`, testAIKey, testAIKey2))
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapJobs(ctx, 1); err != nil || n != 1 {
		t.Fatalf("rotation at cap %d: %v", n, err)
	}
	assertAIContentUsage(t, s, used, used)
	row.Data = []byte("{}")
	if err := rotated.SaveThread(ctx, row, contract.Lease{}, ""); err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.AIContentUsage(ctx); err != nil || got <= 0 || got >= used {
		t.Fatalf("shrunken thread charge %d: %v", got, err)
	}
	if err := rotated.DeleteThread(ctx, row.OwnerID, row.ClusterID, row.ID, 2); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, 0, used)
}

func TestAIContentQuotaEmergencyControls(t *testing.T) {
	ctx := t.Context()
	s, plan := approvalFixture(t, time.Minute)
	j := aiQueueJob("interactive")
	if _, err := s.Enqueue(ctx, j); err != nil {
		t.Fatal(err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	var charge int64
	err = s.db.Pool.QueryRow(ctx, `SELECT (SELECT octet_length(ciphertext)+9 FROM ai_jobs)
		+ (SELECT octet_length(ciphertext)+9 FROM ai_plans)`).Scan(&charge)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureAIContentQuota(ctx, charge); err != nil {
		t.Fatal(err)
	}
	plan.ID, plan.OperationID = uuid.NewString(), uuid.NewString()
	for i := range plan.Items {
		plan.Items[i].OperationID = uuid.NewString()
	}
	if _, err := s.SavePlan(ctx, plan); !IsAIContentQuota(err) {
		t.Fatalf("saturated plan: %v", err)
	}
	q := j.Scope
	if err := s.StopConsent(ctx, q.ActorID, q.SessionID, q.ClusterID, q.InvestigationID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckLease(ctx, l); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("lease after stop: %v", err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	policy.Grants = nil
	if err := s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	a, err := s.Agent(ctx, "deployment", 1)
	if err != nil {
		t.Fatal(err)
	}
	a.PublisherID, a.OperationID, a.Revision, a.State, a.DisableEpoch = "admin", uuid.NewString(), 2, "disabled", 1
	if _, err := s.SaveAgent(ctx, a, 1, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	assertAIContentUsage(t, s, charge, charge)
}

func TestAIContentQuotaRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := aiQueueFixture(t).db.Pool
	if _, err := pool.Exec(ctx, "UPDATE ai_content_quota SET limit_bytes=16"); err != nil {
		t.Fatal(err)
	}
	// Bypass the writer's keyring lock. Even independent connections writing
	// different tables cannot both consume the last 16 bytes.
	var writers [2]*pgxpool.Conn
	for i := range writers {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		writers[i] = conn
	}
	start, results := make(chan struct{}), make(chan error, 2)
	for i, sql := range []string{
		`INSERT INTO ai_threads(id,owner_id,cluster_id,revision,created_at,expires_at,ciphertext,key_version)
		  VALUES(gen_random_uuid(),'owner','local',1,now(),now()+interval '720 hours',repeat('x',16)::bytea,1000000000)`,
		`INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
		  VALUES(gen_random_uuid(),'owner','interactive','queued',now()+interval '1 hour',repeat('x',16)::bytea,1000000000)`,
	} {
		go func() {
			<-start
			_, err := writers[i].Exec(ctx, sql)
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !isPgError(b, "KC056") {
		t.Fatalf("want one success and one quota refusal, got %v and %v", a, b)
	}
	var n, used int64
	err := writers[0].QueryRow(ctx, `SELECT (SELECT count(*) FROM ai_threads)+(SELECT count(*) FROM ai_jobs),used_bytes
		FROM ai_content_quota`).Scan(&n, &used)
	if err != nil || n != 1 || used != 16 {
		t.Fatalf("committed rows %d, bytes %d: %v", n, used, err)
	}
}

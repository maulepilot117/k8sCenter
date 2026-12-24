package store

import (
	"errors"
	neturl "net/url"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
)

func TestAIPolicyMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(44); err != nil {
		t.Fatal(err)
	}
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "existing", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(45); err != nil {
		t.Fatalf("upgrade to 45: %v", err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_export_grants").Scan(&n); err != nil || n != 0 {
		t.Fatalf("initial grants = %d, %v", n, err)
	}
	insert := `INSERT INTO ai_policies (binding_id, generation, owner_id, revision)
  SELECT ai_binding_id, 'local', 'admin', $1 FROM clusters WHERE id='existing'`
	if _, err := pool.Exec(ctx, insert, 0); !isPgError(err, "23514") {
		t.Fatalf("bad revision: %v", err)
	}
	if tag, err := pool.Exec(ctx, insert, 1); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("existing cluster lost: %v, %v", tag, err)
	}
	assertVersion := func(want uint, wantDirty bool) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || v != want || dirty != wantDirty {
			t.Fatalf("version = %d, dirty = %v, err = %v; want %d, dirty = %v", v, dirty, err, want, wantDirty)
		}
	}
	assertPolicy := func() {
		t.Helper()
		err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_policies p
			JOIN clusters c ON c.ai_binding_id = p.binding_id WHERE c.id = 'existing' AND p.revision = 1`).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("policy lost after refusal: %d, %v", n, err)
		}
	}
	err := RollbackAIPolicyMigration(ctx, url)
	assertVersion(45, false)
	if !isPgError(err, "P0001") {
		t.Fatalf("guarded downgrade with data: %v", err)
	}
	assertPolicy()
	// New migrates to the latest version, so only restart after exercising
	// the command's exact version 45 guard.
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatalf("restart after guarded refusal: %v", err)
		}
		db.Close()
	}

	// Restart upgraded to head. Pin back to 45 while newer tables are empty.
	if err := m.Migrate(45); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	assertVersion(45, false)
	// Bypassing the operator command dirties the target before running SQL.
	if err := m.Migrate(44); err == nil || !strings.Contains(err.Error(), "AI policies exist") {
		t.Fatalf("raw downgrade with data: %v", err)
	}
	assertVersion(44, true)
	assertPolicy()
	if err := RollbackAIPolicyMigration(ctx, url); err == nil || isPgError(err, "P0001") {
		t.Fatalf("expected the version guard to reject a dirty database before running SQL: %v", err)
	}
	assertVersion(44, true)
	if db, err := New(ctx, url, 0, 0, testLogger()); err == nil {
		db.Close()
		t.Fatal("startup unexpectedly cleared the dirty version")
	} else if !errors.Is(err, migrate.ErrDirty{Version: 44}) {
		t.Fatalf("startup failed for the wrong reason: %v", err)
	}
	// Simulate the manual repair in NOTES.txt only after verifying the refusal.
	if err := m.Force(45); err != nil {
		t.Fatal(err)
	}
	assertVersion(45, false)
	if _, err := pool.Exec(ctx, "DELETE FROM ai_policies"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPolicyMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	assertVersion(44, false)
	if columnExists(t, pool, "clusters", "ai_binding_id") {
		t.Fatal("binding survived down migration")
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM clusters WHERE id='existing'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("existing clusters = %d, %v", n, err)
	}
	if err := RollbackAIPolicyMigration(ctx, url); err == nil {
		t.Fatal("accepted a second downgrade from version 44")
	}
	for _, v := range []uint{45, 44, 45} {
		if err := m.Migrate(v); err != nil {
			t.Fatalf("migrate to %d: %v", v, err)
		}
		assertVersion(v, false)
	}
}

func TestAIPolicyMigrationGuards(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(45); err != nil {
		t.Fatal(err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "existing", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	// Replay history can remain without a policy or grants.
	if _, err := pool.Exec(ctx, `INSERT INTO ai_policy_operations
		(binding_id, actor_id, operation_id, request_hash, result_revision)
		SELECT ai_binding_id, 'admin', gen_random_uuid(), decode(repeat('00', 32), 'hex'), 1
		FROM clusters WHERE id = 'existing'`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPolicyMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("downgrade with operation history: %v", err)
	}
	if tag, err := pool.Exec(ctx, "DELETE FROM ai_policy_operations"); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("operation history lost: %v, %v", tag, err)
	}

	// The migration driver targets current_schema(). A second entry on
	// search_path must not become a fallback rollback target.
	if _, err := pool.Exec(ctx, "CREATE SCHEMA empty_app"); err != nil {
		t.Fatal(err)
	}
	wrongSchema, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	q := wrongSchema.Query()
	q.Set("search_path", "empty_app,public")
	wrongSchema.RawQuery = q.Encode()
	if err := RollbackAIPolicyMigration(ctx, wrongSchema.String()); !isPgError(err, "42P01") {
		t.Fatalf("expected missing version table in empty schema, got %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || v != 45 || dirty || !columnExists(t, pool, "clusters", "ai_binding_id") {
		t.Fatalf("changed fallback schema: version %d, dirty %v, error %v", v, dirty, err)
	}

	// Even with no AI data, never repair or replace an unexpected marker.
	if _, err := pool.Exec(ctx, "INSERT INTO schema_migrations VALUES (46, false)"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPolicyMigration(ctx, url); err == nil {
		t.Fatal("accepted multiple migration rows")
	}
	if _, err := pool.Exec(ctx, "DELETE FROM schema_migrations WHERE version = 46; UPDATE schema_migrations SET dirty = true"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIPolicyMigration(ctx, url); err == nil {
		t.Fatal("accepted a dirty version 45")
	}
	if v, dirty, err := m.Version(); err != nil || v != 45 || !dirty || !columnExists(t, pool, "clusters", "ai_binding_id") {
		t.Fatalf("changed dirty schema: version %d, dirty %v, error %v", v, dirty, err)
	}
}

func TestAIAuditMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(45); err != nil {
		t.Fatal(err)
	}
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, "previous", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_policies(binding_id,generation,owner_id,revision)
  SELECT ai_binding_id,'local','admin',1 FROM clusters WHERE id='previous'`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(46); err != nil {
		t.Fatal(err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	assertClean := func(want uint) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || v != want || dirty {
			t.Fatalf("version %d dirty %t: %v", v, dirty, err)
		}
		var owner string
		if err := pool.QueryRow(ctx, "SELECT owner_id FROM ai_policies").Scan(&owner); err != nil || owner != "admin" {
			t.Fatalf("previous policy lost: %s %v", owner, err)
		}
	}
	for _, stmt := range []string{"UPDATE ai_retention SET days=0", "UPDATE ai_retention SET days=3651", "UPDATE ai_retention SET revision=0"} {
		if _, err := pool.Exec(ctx, stmt); !isPgError(err, "23514") {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// An automatic rewrap does not produce audit history. The older
	// application cannot read the new envelope even at key version 1.
	if _, err := pool.Exec(ctx, `INSERT INTO ai_export_grants
		(id,policy_id,generation,route_id,route_revision,ciphertext,key_version,expires_at)
		SELECT gen_random_uuid(),id,generation,'route',1,'opaque',2,now() FROM ai_policies`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAuditMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("rollback with encrypted grant: %v", err)
	}
	assertClean(46)
	if tag, err := pool.Exec(ctx, "DELETE FROM ai_export_grants"); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lost grant: %v", err)
	}
	if err := RollbackAIAuditMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	assertClean(45)
	if columnExists(t, pool, "ai_retention", "days") || columnExists(t, pool, "ai_audit_events", "actor_id") {
		t.Fatal("audit schema survived downgrade")
	}
	if err := m.Migrate(46); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase)
 VALUES ('admin',gen_random_uuid(),gen_random_uuid(),'retention.update','attempt')`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAuditMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("history refusal: %v", err)
	}
	assertClean(46)
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	if err := m.Migrate(46); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	if tag, err := pool.Exec(ctx, "DELETE FROM ai_audit_events"); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lost audit event: %v %v", tag, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_retention SET revision=2"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAuditMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("retention refusal: %v", err)
	}
	assertClean(46)
}

func TestAIUsageMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_connections(owner_id,shared,kind,endpoint)
		VALUES ('admin',true,'custom','https://example.org')`); err != nil {
		t.Fatal(err)
	}
	assertClean := func(want uint) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || v != want || dirty {
			t.Fatalf("want clean %d, got %d dirty %t: %v", want, v, dirty, err)
		}
		var retained bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM ai_connections
			WHERE owner_id='admin' AND endpoint='https://example.org' AND revision=1)`).Scan(&retained); err != nil || !retained {
			t.Fatalf("lost existing connection: %v", err)
		}
		if columnExists(t, pool, "ai_budgets", "id") != (want == 48) ||
			columnExists(t, pool, "ai_reservations", "attempt_id") != (want == 48) {
			t.Fatalf("unexpected usage schema at %d", want)
		}
	}
	refuse := func() {
		t.Helper()
		if err := RollbackAIUsageMigration(ctx, url); !isPgError(err, "P0001") {
			t.Fatalf("expected usage rollback refusal: %v", err)
		}
		assertClean(48)
	}
	if err := m.Migrate(48); err != nil {
		t.Fatal(err)
	}
	assertClean(48)
	if _, err := pool.Exec(ctx, `INSERT INTO ai_budgets(id, starts_at, ends_at, calls, bytes, tokens)
		VALUES (gen_random_uuid(),now(),now()+interval '1 day',1,100,20)`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"UPDATE ai_budgets SET ends_at=starts_at",
		"UPDATE ai_budgets SET calls=0",
		"UPDATE ai_budgets SET cost_micros=1",
	} {
		if _, err := pool.Exec(ctx, stmt); !isPgError(err, "23514") {
			t.Fatalf("missing constraint for %s: %v", stmt, err)
		}
	}
	refuse()
	if tag, err := pool.Exec(ctx, "DELETE FROM ai_budgets WHERE calls=1"); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lost budget: %v %v", tag, err)
	}
	const reserve = `INSERT INTO ai_reservations(attempt_id, actor_id, cluster_id, binding_id, route_id, route_revision,
		agent_id, agent_revision, model, policy_revision, max_bytes, max_input_tokens, max_output_tokens)
		VALUES ('19703aea-f4c6-4f38-ada4-72869f3c6763','user','local','binding','route',1,'agent',1,'model',1,100,10,10)`
	if _, err := pool.Exec(ctx, reserve); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, reserve); !isPgError(err, "23505") {
		t.Fatalf("duplicate attempt: %v", err)
	}
	for _, stmt := range []string{
		"UPDATE ai_reservations SET max_input_tokens=9223372036854775807",
		"UPDATE ai_reservations SET actual_bytes=1",
		"UPDATE ai_reservations SET settled_at=now(),actual_output_tokens=11",
		"UPDATE ai_reservations SET settled_at=now(),actual_cost_micros=1",
	} {
		if _, err := pool.Exec(ctx, stmt); !isPgError(err, "23514") {
			t.Fatalf("missing constraint for %s: %v", stmt, err)
		}
	}
	refuse()
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatalf("restart after refusal: %v", err)
		}
		db.Close()
	}
	// Startup migrates to head. Exercise the command only at its exact version.
	if err := m.Migrate(48); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	if tag, err := pool.Exec(ctx, "DELETE FROM ai_reservations WHERE actor_id='user' AND settled_at IS NULL"); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lost pending reservation: %v %v", tag, err)
	}
	if err := RollbackAIUsageMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	assertClean(47)
	if err := m.Migrate(48); err != nil {
		t.Fatal(err)
	}
	assertClean(48)
}

func TestAIJobsMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(48); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_budgets(id, starts_at, ends_at, calls, bytes, tokens)
		VALUES (gen_random_uuid(), now(), now()+interval '1 day', 1, 100, 20)`); err != nil {
		t.Fatal(err)
	}
	assertQueueSchema := func(want uint, capacity int) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || v != want || dirty {
			t.Fatalf("want clean %d, got %d dirty %t: %v", want, v, dirty, err)
		}
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_budgets WHERE calls=1").Scan(&n); err != nil || n != 1 {
			t.Fatalf("previous budgets = %d: %v", n, err)
		}
		if columnExists(t, pool, "ai_jobs", "id") != (want == 49) ||
			columnExists(t, pool, "ai_job_requests", "request_id") != (want == 49) ||
			columnExists(t, pool, "ai_job_events", "sequence") != (want == 49) ||
			columnExists(t, pool, "ai_pool_slots", "capacity") != (want == 49) {
			t.Fatalf("unexpected queue schema at %d", want)
		}
		if want == 49 {
			var ok bool
			if err := pool.QueryRow(ctx, `SELECT count(*)=1 AND bool_and(pool='shared' AND capacity=$1)
				FROM ai_pool_slots`, capacity).Scan(&ok); err != nil || !ok {
				t.Fatalf("want one shared pool with capacity %d: %v", capacity, err)
			}
		}
	}
	if err := m.Migrate(49); err != nil {
		t.Fatal(err)
	}
	assertQueueSchema(49, 1)
	for _, sql := range []string{
		"UPDATE ai_pool_slots SET capacity=0",
		`INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
		 VALUES(gen_random_uuid(),'owner','interactive','running',now(),'opaque',1)`,
	} {
		if _, err := pool.Exec(ctx, sql); !isPgError(err, "23514") {
			t.Fatalf("missing queue constraint: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_pool_slots SET capacity=2"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIJobsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("expected rollback refusal for changed pool capacity: %v", err)
	}
	assertQueueSchema(49, 2)
	if _, err := pool.Exec(ctx, "UPDATE ai_pool_slots SET capacity=1"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIJobsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	assertQueueSchema(48, 0)
	if err := m.Migrate(49); err != nil {
		t.Fatal(err)
	}
	assertQueueSchema(49, 1)

	// Even a terminal job without stream events is retained history.
	if _, err := pool.Exec(ctx, `INSERT INTO ai_jobs(id, owner_id, pool, status, deadline, ciphertext, key_version)
		VALUES (gen_random_uuid(), 'user', 'interactive', 'expired', now(), 'opaque', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIJobsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("expected rollback refusal for retained job: %v", err)
	}
	assertQueueSchema(49, 1)
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatalf("restart with retained job: %v", err)
		}
		db.Close()
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_jobs WHERE status='expired'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("retained jobs = %d: %v", n, err)
	}
}

func TestAIConsentMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(49); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
	    VALUES(gen_random_uuid(),'owner','interactive','queued',now()+interval '1 hour','opaque',1)`); err != nil {
		t.Fatal(err)
	}
	assertClean := func(want uint) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || dirty || v != want {
			t.Fatalf("version %d dirty %t: %v", v, dirty, err)
		}
		if columnExists(t, pool, "ai_consents", "id") != (want == 50) || columnExists(t, pool, "ai_dispatches", "attempt_id") != (want == 50) || columnExists(t, pool, "ai_consent_stops", "job_id") != (want == 50) {
			t.Fatalf("schema at %d", want)
		}
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_jobs WHERE owner_id='owner'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("existing job lost: %v", err)
		}
	}
	if err := m.Migrate(50); err != nil {
		t.Fatal(err)
	}
	assertClean(50)
	if err := RollbackAIConsentMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	assertClean(49)
	if err := m.Migrate(50); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(actor_id,attempt_id,operation_id,action,phase)
	    VALUES ('owner',gen_random_uuid(),gen_random_uuid(),'investigation.stop','attempt')`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIConsentMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("audit guard: %v", err)
	}
	assertClean(50)
	if _, err := pool.Exec(ctx, `DELETE FROM ai_audit_events`); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO ai_consents(id,job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at)
	    SELECT gen_random_uuid(),id,gen_random_uuid(),1,'investigation',true,$1,decode(repeat('ab',32),'hex'),decode(repeat('cd',32),'hex'),now()+interval '1 minute' FROM ai_jobs`
	if _, err := pool.Exec(ctx, insert, []byte("short")); !isPgError(err, "23514") {
		t.Fatalf("digest constraint: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIConsentMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("history guard: %v", err)
	}
	assertClean(50)
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_consents`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("approval lost after restarts: %v", err)
	}
}

func TestAIPlansMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(53); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_budgets(id,starts_at,ends_at,calls,bytes,tokens) VALUES(gen_random_uuid(),now(),now()+interval '1 day',1,100,20)"); err != nil {
		t.Fatal(err)
	}
	check := func(version uint) {
		t.Helper()
		if v, dirty, err := m.Version(); err != nil || v != version || dirty {
			t.Fatalf("expected clean %d, got %d dirty=%t: %v", version, v, dirty, err)
		}
		for _, table := range []string{"ai_plans", "ai_plan_items", "ai_approvals"} {
			if columnExists(t, pool, table, "id") != (version == 54) {
				t.Fatalf("unexpected %s at %d", table, version)
			}
		}
		var existing, deployment bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_budgets WHERE calls=1),
			EXISTS(SELECT FROM ai_agents WHERE id='deployment' AND active=1)`).Scan(&existing, &deployment); err != nil || !existing || deployment != (version == 54) {
			t.Fatalf("existing=%t deployment=%t at %d: %v", existing, deployment, version, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := m.Migrate(54); err != nil {
			t.Fatal(err)
		}
		check(54)
		if i == 0 {
			if err := RollbackAIPlansMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			check(53)
		}
	}
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		check(54)
	}
	insert := `INSERT INTO ai_plans(id,operation_id,owner_id,revision,digest,created_at,expires_at,approval_eligible,ciphertext,key_version)
	VALUES (gen_random_uuid(),gen_random_uuid(),'owner',1,decode(repeat('ab',32),'hex'),now(),now()+$1::interval,true,'opaque',1)`
	if _, err := pool.Exec(ctx, insert, "6 minutes"); !isPgError(err, "23514") {
		t.Fatalf("missing expiry bound: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, "5 minutes"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_plans SET owner_id='other'"); !isPgError(err, "P0001") {
		t.Fatalf("mutable plan: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_plan_items(plan_id,position) SELECT id,1 FROM ai_plans"); !isPgError(err, "23502") {
		t.Fatalf("missing item operation: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO ai_plan_items(plan_id,position,operation_id) SELECT id,3,gen_random_uuid() FROM ai_plans"); !isPgError(err, "23514") {
		t.Fatalf("missing item bound: %v", err)
	}
	approve := `INSERT INTO ai_approvals(plan_id,plan_revision,approver_id,operation_id,digest)
	SELECT id,revision,owner_id,gen_random_uuid(),digest FROM ai_plans`
	if _, err := pool.Exec(ctx, strings.Replace(approve, "owner_id", "'other'", 1)); !isPgError(err, "23503") {
		t.Fatalf("cross-owner approval: %v", err)
	}
	if _, err := pool.Exec(ctx, approve); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, approve); !isPgError(err, "23505") {
		t.Fatalf("duplicate approval: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM ai_approvals"); !isPgError(err, "P0001") {
		t.Fatalf("consumption could be undone: %v", err)
	}
	if _, err := pool.Exec(ctx, strings.ReplaceAll(insert, "now()", "(now()-interval '10 minutes')"), "5 minutes"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, approve+" WHERE expires_at<now()"); !isPgError(err, "P0001") {
		t.Fatalf("expired approval: %v", err)
	}
	if err := RollbackAIPlansMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("retained plan guard: %v", err)
	}
	check(54)
}

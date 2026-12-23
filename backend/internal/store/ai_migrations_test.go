package store

import "testing"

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
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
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
	// Exercise the refusal directly so the migrator does not mark the database dirty.
	down, err := migrationsFS.ReadFile("migrations/000045_ai_policy.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(down)); !isPgError(err, "P0001") {
		t.Fatalf("destructive downgrade: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM ai_policies"); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(44); err != nil {
		t.Fatal(err)
	}
	if columnExists(t, pool, "clusters", "ai_binding_id") {
		t.Fatal("binding survived down migration")
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM clusters WHERE id='existing'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("existing clusters = %d, %v", n, err)
	}
	if err := m.Migrate(45); err != nil {
		t.Fatal(err)
	}
}

package store

import "testing"

// 000043 admits Helm update alerts; rolling back deletes them and restores
// the narrower source list.
func TestMigration000043_HelmNotificationSource(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	insert := `INSERT INTO nc_notifications (source, severity, title, message) VALUES ('helm', 'info', 't', 'm')`
	if err := m.Migrate(42); err != nil {
		t.Fatalf("migrating to 000042: %v", err)
	}
	if _, err := pool.Exec(ctx, insert); !isPgError(err, "23514") {
		t.Fatalf("helm row before 000043 = %v; want a CHECK violation", err)
	}
	if err := m.Migrate(43); err != nil {
		t.Fatalf("migrating to 000043: %v", err)
	}
	if _, err := pool.Exec(ctx, insert); err != nil {
		t.Fatalf("helm row after 000043: %v", err)
	}
	if err := m.Migrate(42); err != nil {
		t.Fatalf("rolling back 000043: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM nc_notifications WHERE source = 'helm'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("helm rows after rollback = %d, %v; want 0", n, err)
	}
}

// 000044 admits the oci/repository link kinds and the installed method;
// rolling back deletes links using them, and down then up runs cleanly.
func TestMigration000044_AcceptsNewKindsAndMethod(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(43); err != nil {
		t.Fatalf("migrating to 000043: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO helm_release_snapshots (cluster_id, namespace, release) VALUES ('', 'ns', 'web')`); err != nil {
		t.Fatal(err)
	}
	link := `INSERT INTO helm_source_links (cluster_id, namespace, release, kind, ref, method)
		VALUES ('', 'ns', 'web', 'oci', 'oci://h/p/c', 'installed')
		ON CONFLICT (cluster_id, namespace, release) DO UPDATE SET kind = EXCLUDED.kind, method = EXCLUDED.method`
	if _, err := pool.Exec(ctx, link); !isPgError(err, "23514") {
		t.Fatalf("oci/installed link before 000044 = %v; want a CHECK violation", err)
	}
	if err := m.Migrate(44); err != nil {
		t.Fatalf("migrating to 000044: %v", err)
	}
	if _, err := pool.Exec(ctx, link); err != nil {
		t.Fatalf("oci/installed link after 000044: %v", err)
	}
	if err := m.Migrate(43); err != nil {
		t.Fatalf("rolling back 000044: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM helm_source_links`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("links after rollback = %d, %v; want 0", n, err)
	}
	if err := m.Migrate(44); err != nil {
		t.Fatalf("re-applying 000044: %v", err)
	}
}

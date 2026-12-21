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

package store

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// insertTargetedNotification writes a notification of source for target
// (nil for none).
func insertTargetedNotification(ctx context.Context, pool *pgxpool.Pool, source string, target *string) error {
	_, err := pool.Exec(ctx, `INSERT INTO nc_notifications (source, severity, title, target_user_id)
		VALUES ($1, 'info', 'A passkey was added to your account', $2)`, source, target)
	return err
}

func countSecurityRows(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM nc_notifications WHERE source = 'security'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Covers U11's schema (KTD12): a security row needs a target that is a
// local user, no other row may name one, deleting the user deletes their
// alerts and read marks, and rolling back deletes security rows and
// restores the 000031 source list.
func TestMigration000037_RoundTrip(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(36); err != nil {
		t.Fatalf("migrating to 000036: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nc_notifications (source, severity, title) VALUES ('security', 'info', 't')`); !isCheckViolation(err) {
		t.Fatalf("security notification at 36 = %v; want a CHECK violation", err)
	}

	if err := m.Migrate(37); err != nil {
		t.Fatalf("migrating to 000037: %v", err)
	}
	if !columnExists(t, pool, "nc_notifications", "target_user_id") {
		t.Fatal("target_user_id missing after the up migration")
	}
	alice, bob := "alice-id", "bob-id"
	for _, id := range []string{alice, bob} {
		if err := insertLocalUser(ctx, pool, id, new("$argon2id$x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := insertTargetedNotification(ctx, pool, "security", &alice); err != nil {
		t.Fatalf("security row for alice: %v", err)
	}
	if err := insertTargetedNotification(ctx, pool, "security", &bob); err != nil {
		t.Fatalf("security row for bob: %v", err)
	}
	if err := insertTargetedNotification(ctx, pool, "audit", nil); err != nil {
		t.Errorf("an untargeted row of another source: %v", err)
	}
	for _, tc := range []struct {
		name   string
		source string
		target *string
		code   string
	}{
		{"security row without a target", "security", nil, pgCheckViolation},
		{"another source with a target", "audit", &alice, pgCheckViolation},
		{"a target that is not a local user", "security", new("ghost"), pgForeignKeyViolation},
		{"an unknown source", "not_a_source", nil, pgCheckViolation},
	} {
		if err := insertTargetedNotification(ctx, pool, tc.source, tc.target); !isPgError(err, tc.code) {
			t.Errorf("%s = %v; want SQLSTATE %s", tc.name, err, tc.code)
		}
	}

	// Deleting alice deletes her alert and its read mark, and nothing else.
	if _, err := pool.Exec(ctx, `INSERT INTO nc_reads (user_id, notification_id)
		SELECT 'alice', id FROM nc_notifications WHERE target_user_id = $1`, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM local_users WHERE id = $1`, alice); err != nil {
		t.Fatalf("deleting alice: %v", err)
	}
	var aliceRows, aliceReads, others int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM nc_notifications WHERE target_user_id = $1),
		(SELECT count(*) FROM nc_reads WHERE user_id = 'alice'),
		(SELECT count(*) FROM nc_notifications WHERE target_user_id IS DISTINCT FROM $1)`, alice).Scan(&aliceRows, &aliceReads, &others); err != nil {
		t.Fatal(err)
	}
	if aliceRows != 0 || aliceReads != 0 || others != 2 {
		t.Errorf("after deleting alice: %d of her alerts, %d read marks, %d other rows; want 0, 0, 2", aliceRows, aliceReads, others)
	}

	// The down file deletes the remaining security rows itself.
	if err := m.Migrate(36); err != nil {
		t.Fatalf("rolling back 000037: %v", err)
	}
	if columnExists(t, pool, "nc_notifications", "target_user_id") {
		t.Error("target_user_id survived the down migration")
	}
	if n := countSecurityRows(t, pool); n != 0 {
		t.Errorf("%d security rows survived the down migration", n)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nc_notifications (source, severity, title) VALUES ('security', 'info', 't')`); !isCheckViolation(err) {
		t.Errorf("security notification after rollback = %v; want a CHECK violation", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nc_notifications (source, severity, title) VALUES ('rubrik', 'info', 't')`); err != nil {
		t.Errorf("rubrik notification after rollback: %v", err)
	}

	if err := m.Migrate(37); err != nil {
		t.Fatalf("re-applying 000037: %v", err)
	}
	if err := insertTargetedNotification(ctx, pool, "security", &bob); err != nil {
		t.Errorf("security row after re-apply: %v", err)
	}
}

// Running the up file against a database already at 37 must not fail.
func TestMigration000037_UpIsIdempotent(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(37); err != nil {
		t.Fatalf("migrating to 000037: %v", err)
	}
	up, err := os.ReadFile("migrations/000037_notification_target_user.up.sql")
	if err != nil {
		t.Fatalf("reading the up file: %v", err)
	}
	if _, err := pool.Exec(t.Context(), string(up)); err != nil {
		t.Errorf("re-running 000037 up on a database at 37: %v", err)
	}
}

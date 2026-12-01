package store

// migrate_passkeys_test.go - migrations 000034 (passkey columns on
// local_users) and 000035 (passkey tables).
//
// Env-gated through migrationScratchDB: each test migrates its own throwaway
// database, so applying and rolling back schema never touches the shared one.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

var passkeyTables = []string{"webauthn_credentials", "webauthn_ceremonies", "enrollment_links"}

const lockedPasswordSentinel = "!locked:passkey-only-account-rolled-back"

func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

func columnExists(t *testing.T, pool *pgxpool.Pool, table, column string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`, table, column).Scan(&exists); err != nil {
		t.Fatalf("checking for column %s.%s: %v", table, column, err)
	}
	return exists
}

// insertLocalUser writes a user with the given password hash (nil for none).
func insertLocalUser(ctx context.Context, pool *pgxpool.Pool, id string, phc *string) error {
	_, err := pool.Exec(ctx, `INSERT INTO local_users (id, username, password_phc, k8s_username)
		VALUES ($1, $1, $2, $1)`, id, phc)
	return err
}

func filled(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }

func insertCredential(ctx context.Context, pool *pgxpool.Pool, userID string, credID []byte) error {
	_, err := pool.Exec(ctx, `INSERT INTO webauthn_credentials
		(user_id, credential_id, public_key, rp_id, aaguid, backup_eligible, backup_state, user_verified, name)
		VALUES ($1, $2, '\x01', 'localhost', $3, true, true, true, 'Laptop')`, userID, credID, filled(0, 16))
	return err
}

func insertLink(ctx context.Context, pool *pgxpool.Pool, userID string, hash []byte) error {
	_, err := pool.Exec(ctx, `INSERT INTO enrollment_links (token_hash, user_id, purpose, issued_by, expires_at)
		VALUES ($1, $2, 'enroll', 'admin', now() + interval '1 day')`, hash, userID)
	return err
}

func TestMigration000034_000035_RoundTrip(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(33); err != nil {
		t.Fatalf("migrating to 000033: %v", err)
	}
	if err := insertLocalUser(ctx, pool, "pw-user", new("$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA")); err != nil {
		t.Fatalf("writing a password user at 33: %v", err)
	}
	if err := insertLocalUser(ctx, pool, "no-pw-at-33", nil); !isPgCode(err, "23502") {
		t.Fatalf("NULL password at 33 = %v; want a not_null_violation", err)
	}

	if err := m.Migrate(35); err != nil {
		t.Fatalf("migrating to 000035: %v", err)
	}
	for _, table := range passkeyTables {
		if !tableExists(t, pool, table) {
			t.Errorf("%s missing after the up migration", table)
		}
	}
	var epoch int64
	if err := pool.QueryRow(ctx, `SELECT session_epoch FROM local_users WHERE id = 'pw-user'`).Scan(&epoch); err != nil || epoch != 0 {
		t.Errorf("existing user's session_epoch = %d, %v; want 0", epoch, err)
	}

	// A passkey-only account: no password, one passkey, an open link and a
	// pending ceremony.
	if err := insertLocalUser(ctx, pool, "pk-user", nil); err != nil {
		t.Fatalf("NULL password at 35: %v", err)
	}
	if err := insertCredential(ctx, pool, "pk-user", filled(1, 32)); err != nil {
		t.Fatalf("writing a credential: %v", err)
	}
	if err := insertCredential(ctx, pool, "pw-user", filled(1, 32)); !isPgCode(err, pgUniqueViolation) {
		t.Errorf("duplicate credential id = %v; want a unique_violation", err)
	}
	if err := insertCredential(ctx, pool, "ghost", filled(2, 32)); !isPgCode(err, pgForeignKeyViolation) {
		t.Errorf("credential for a missing user = %v; want a foreign_key_violation", err)
	}
	if err := insertLink(ctx, pool, "pk-user", filled(3, 32)); err != nil {
		t.Fatalf("writing a link: %v", err)
	}
	if err := insertLink(ctx, pool, "pk-user", filled(4, 32)); !isPgCode(err, pgUniqueViolation) {
		t.Errorf("second open link for one user = %v; want a unique_violation", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE enrollment_links SET superseded_at = now() WHERE user_id = 'pk-user'`); err != nil {
		t.Fatal(err)
	}
	if err := insertLink(ctx, pool, "pk-user", filled(4, 32)); err != nil {
		t.Errorf("new link after superseding the old one: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO webauthn_ceremonies (kind, user_id, session_data, expires_at)
		VALUES ('register', 'pk-user', '{}', now() + interval '5 minutes')`); err != nil {
		t.Fatalf("writing a ceremony: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO webauthn_ceremonies (kind, user_id, session_data, expires_at)
		VALUES ('step_up', 'pk-user', '{}', now() + interval '5 minutes')`); !isPgCode(err, pgCheckViolation) {
		t.Errorf("step_up ceremony without a session id = %v; want a check_violation", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE local_users SET webauthn_user_handle = $1 WHERE id = 'pk-user'`, filled(5, 8)); !isPgCode(err, pgCheckViolation) {
		t.Errorf("8-byte user handle = %v; want a check_violation", err)
	}

	// Deleting a user takes its passkeys, links and ceremonies with it.
	if err := insertLocalUser(ctx, pool, "doomed", nil); err != nil {
		t.Fatal(err)
	}
	if err := insertCredential(ctx, pool, "doomed", filled(6, 32)); err != nil {
		t.Fatal(err)
	}
	if err := insertLink(ctx, pool, "doomed", filled(7, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM local_users WHERE id = 'doomed'`); err != nil {
		t.Fatalf("deleting a user with passkeys: %v", err)
	}
	for _, table := range passkeyTables {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE user_id = 'doomed'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s rows left for a deleted user = %d, %v", table, n, err)
		}
	}

	// Rolling back drops the tables and locks the passkey-only account.
	if err := m.Migrate(33); err != nil {
		t.Fatalf("rolling back to 000033: %v", err)
	}
	for _, table := range passkeyTables {
		if tableExists(t, pool, table) {
			t.Errorf("%s survived the down migration", table)
		}
	}
	for _, col := range []string{"session_epoch", "webauthn_user_handle"} {
		if columnExists(t, pool, "local_users", col) {
			t.Errorf("local_users.%s survived the down migration", col)
		}
	}
	var pkPHC, pwPHC string
	if err := pool.QueryRow(ctx, `SELECT password_phc FROM local_users WHERE id = 'pk-user'`).Scan(&pkPHC); err != nil {
		t.Fatal(err)
	}
	if pkPHC != lockedPasswordSentinel {
		t.Errorf("passkey-only account after rollback has password_phc %q; want the locked sentinel", pkPHC)
	}
	if err := pool.QueryRow(ctx, `SELECT password_phc FROM local_users WHERE id = 'pw-user'`).Scan(&pwPHC); err != nil {
		t.Fatal(err)
	}
	if pwPHC != "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA" {
		t.Errorf("password account's hash changed on rollback: %q", pwPHC)
	}
	if err := insertLocalUser(ctx, pool, "no-pw-after-rollback", nil); !isPgCode(err, "23502") {
		t.Errorf("NULL password after rollback = %v; want a not_null_violation", err)
	}

	// The locked account cannot sign in with any password, including the
	// sentinel itself or an empty one.
	provider := auth.NewLocalProvider(NewUserStore(pool), testLogger())
	for _, pw := range []string{"", lockedPasswordSentinel, "password"} {
		if _, err := provider.Authenticate(ctx, auth.Credentials{Username: "pk-user", Password: pw}); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Errorf("signing in to the locked account with %q = %v; want ErrInvalidCredentials", pw, err)
		}
	}

	if err := m.Migrate(35); err != nil {
		t.Fatalf("re-applying 000035: %v", err)
	}
	if err := insertCredential(ctx, pool, "pk-user", filled(1, 32)); err != nil {
		t.Errorf("writing a credential after re-apply: %v", err)
	}
}

// Running each up file against a database already at 35 must not fail.
func TestMigration000034_000035_UpIsIdempotent(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(35); err != nil {
		t.Fatalf("migrating to 000035: %v", err)
	}
	for _, file := range []string{
		"migrations/000034_local_users_passkey_columns.up.sql",
		"migrations/000035_create_passkey_tables.up.sql",
	} {
		up, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("reading %s: %v", file, err)
		}
		if _, err := pool.Exec(t.Context(), string(up)); err != nil {
			t.Errorf("re-running %s on a database at 35: %v", file, err)
		}
	}
}

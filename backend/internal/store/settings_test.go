package store

import (
	"bytes"
	"os"
	"testing"
)

// Covers U15's schema (KTD14): the policy column arrives off on the
// singleton row, and rolling back removes it.
func TestMigration000038_RoundTrip(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(37); err != nil {
		t.Fatalf("migrating to 000037: %v", err)
	}
	if columnExists(t, pool, "app_settings", "require_passkeys") {
		t.Fatal("require_passkeys exists before 000038")
	}

	if err := m.Migrate(38); err != nil {
		t.Fatalf("migrating to 000038: %v", err)
	}
	var on *bool
	if err := pool.QueryRow(ctx, `SELECT require_passkeys FROM app_settings WHERE id = 1`).Scan(&on); err != nil {
		t.Fatalf("reading the policy: %v", err)
	}
	if on == nil || *on {
		t.Errorf("require_passkeys after the up migration = %v; want false", on)
	}
	if _, err := pool.Exec(ctx, `UPDATE app_settings SET require_passkeys = NULL WHERE id = 1`); !isPgError(err, "23502") {
		t.Errorf("setting the policy to NULL = %v; want a NOT NULL violation", err)
	}

	if err := m.Migrate(37); err != nil {
		t.Fatalf("rolling back 000038: %v", err)
	}
	if columnExists(t, pool, "app_settings", "require_passkeys") {
		t.Error("require_passkeys survived the down migration")
	}
	if err := m.Migrate(38); err != nil {
		t.Fatalf("re-applying 000038: %v", err)
	}
}

// Running the up file against a database already at 38 must not fail.
func TestMigration000038_UpIsIdempotent(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(38); err != nil {
		t.Fatalf("migrating to 000038: %v", err)
	}
	up, err := os.ReadFile("migrations/000038_require_passkeys_setting.up.sql")
	if err != nil {
		t.Fatalf("reading the up file: %v", err)
	}
	if _, err := pool.Exec(t.Context(), string(up)); err != nil {
		t.Errorf("re-running 000038 up on a database at 38: %v", err)
	}
}

// Covers U15 (KTD14): the policy is patched like every other setting, and
// RequirePasskeys sees a change made through another replica's service,
// whose cached settings this one never refreshes.
func TestSettingsService_RequirePasskeys(t *testing.T) {
	pool := testDB(t)
	lockAppSettings(t, pool)
	ctx := t.Context()
	this := NewSettingsService(pool, "")
	other := NewSettingsService(pool, "")

	policy := func(svc *SettingsService) bool {
		t.Helper()
		on, err := svc.RequirePasskeys(ctx)
		if err != nil {
			t.Fatalf("RequirePasskeys: %v", err)
		}
		return on
	}
	cached := func(svc *SettingsService) *bool {
		t.Helper()
		got, err := svc.Get(ctx)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return got.RequirePasskeys
	}

	if policy(this) {
		t.Fatal("the policy is on after lockAppSettings turned it off")
	}
	if got := cached(this); got == nil || *got {
		t.Fatalf("Get().RequirePasskeys = %v; want false", got)
	}

	if err := other.Update(ctx, AppSettings{RequirePasskeys: new(true)}); err != nil {
		t.Fatalf("turning the policy on: %v", err)
	}
	if !policy(this) {
		t.Error("RequirePasskeys missed a change made through another service")
	}
	if got := cached(other); got == nil || !*got {
		t.Errorf("the updating service's Get().RequirePasskeys = %v; want true", got)
	}

	// A patch that leaves the policy out leaves it as it is.
	if err := this.Update(ctx, AppSettings{MonitoringNamespace: new("e2e-monitoring")}); err != nil {
		t.Fatalf("patching another setting: %v", err)
	}
	if !policy(this) {
		t.Error("a patch without the policy turned it off")
	}

	if err := this.Update(ctx, AppSettings{RequirePasskeys: new(false)}); err != nil {
		t.Fatalf("turning the policy off: %v", err)
	}
	if policy(other) {
		t.Error("the policy is still on after turning it off")
	}
}

// lockAppSettings restores the row even when the test that took it stops
// early: SkipNow ends the test the same way FailNow does.
func TestLockAppSettings_RestoresAfterAnAbortedTest(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	snapshot := func() []byte {
		t.Helper()
		var row []byte
		if err := pool.QueryRow(ctx, `SELECT to_jsonb(a) FROM app_settings a WHERE id = 1`).Scan(&row); err != nil {
			t.Fatalf("reading app_settings: %v", err)
		}
		return row
	}
	before := snapshot()

	t.Run("aborted", func(t *testing.T) {
		lockAppSettings(t, pool)
		if _, err := pool.Exec(t.Context(), `UPDATE app_settings SET require_passkeys = true,
			monitoring_namespace = 'aborted', updated_at = now() WHERE id = 1`); err != nil {
			t.Fatalf("changing app_settings: %v", err)
		}
		t.SkipNow()
	})

	if after := snapshot(); !bytes.Equal(before, after) {
		t.Errorf("app_settings after the aborted test = %s; want %s", after, before)
	}
}

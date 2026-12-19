package store

import (
	"bytes"
	"os"
	"slices"
	"strings"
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

// The admin-saved passkey hostname arrives empty on the singleton row, cannot
// be NULL, and rolling back removes it.
func TestMigration000039_RoundTrip(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(38); err != nil {
		t.Fatalf("migrating to 000038: %v", err)
	}
	for _, c := range []string{"passkeys_rp_id", "passkeys_origins"} {
		if columnExists(t, pool, "app_settings", c) {
			t.Fatalf("%s exists before 000039", c)
		}
	}

	if err := m.Migrate(39); err != nil {
		t.Fatalf("migrating to 000039: %v", err)
	}
	var rpID *string
	var origins []string
	if err := pool.QueryRow(ctx, `SELECT passkeys_rp_id, passkeys_origins FROM app_settings WHERE id = 1`).Scan(&rpID, &origins); err != nil {
		t.Fatalf("reading the hostname: %v", err)
	}
	if rpID == nil || *rpID != "" || origins == nil || len(origins) != 0 {
		t.Errorf("after the up migration rp_id = %v, origins = %#v; want empty, not NULL", rpID, origins)
	}
	for _, c := range []string{"passkeys_rp_id", "passkeys_origins"} {
		if _, err := pool.Exec(ctx, `UPDATE app_settings SET `+c+` = NULL WHERE id = 1`); !isPgError(err, "23502") {
			t.Errorf("setting %s to NULL = %v; want a NOT NULL violation", c, err)
		}
	}

	// A saved hostname refuses the rollback: the release before 000039 would
	// treat passkeys as off and strip them on a password reset. The refusal
	// names the hostname and the way through, and changes nothing.
	if _, err := pool.Exec(ctx, `UPDATE app_settings SET passkeys_rp_id = 'k8s.example.com',
		passkeys_origins = '{https://k8s.example.com}' WHERE id = 1`); err != nil {
		t.Fatalf("saving a hostname: %v", err)
	}
	err := m.Migrate(38)
	if err == nil || !strings.Contains(err.Error(), "k8s.example.com") || !strings.Contains(err.Error(), "auth.passkeys.rpid") {
		t.Fatalf("rolling back 000039 with a saved hostname = %v; want a refusal naming it and auth.passkeys.rpid", err)
	}
	if !columnExists(t, pool, "app_settings", "passkeys_rp_id") || !columnExists(t, pool, "app_settings", "passkeys_origins") {
		t.Fatal("the refused rollback dropped a column; forcing the version would hide a half-applied schema")
	}
	if err := m.Force(39); err != nil {
		t.Fatalf("clearing the dirty version after the expected refusal: %v", err)
	}
	// Cleared as NOTES.txt says, the rollback goes through.
	if _, err := pool.Exec(ctx, `UPDATE app_settings SET passkeys_rp_id = '', passkeys_origins = '{}' WHERE id = 1`); err != nil {
		t.Fatalf("clearing the hostname: %v", err)
	}
	if err := m.Migrate(38); err != nil {
		t.Fatalf("rolling back 000039: %v", err)
	}
	for _, c := range []string{"passkeys_rp_id", "passkeys_origins"} {
		if columnExists(t, pool, "app_settings", c) {
			t.Errorf("%s survived the down migration", c)
		}
	}
	// Re-running the down file once the columns are gone is harmless.
	down, err := os.ReadFile("migrations/000039_passkey_hostname_setting.down.sql")
	if err != nil {
		t.Fatalf("reading the down file: %v", err)
	}
	if _, err := pool.Exec(ctx, string(down)); err != nil {
		t.Errorf("re-running 000039 down on a database at 38: %v", err)
	}
	if err := m.Migrate(39); err != nil {
		t.Fatalf("re-applying 000039: %v", err)
	}
}

// Running the up file against a database already at 39 must not fail.
func TestMigration000039_UpIsIdempotent(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(39); err != nil {
		t.Fatalf("migrating to 000039: %v", err)
	}
	up, err := os.ReadFile("migrations/000039_passkey_hostname_setting.up.sql")
	if err != nil {
		t.Fatalf("reading the up file: %v", err)
	}
	if _, err := pool.Exec(t.Context(), string(up)); err != nil {
		t.Errorf("re-running 000039 up on a database at 39: %v", err)
	}
}

// A hostname saved through one replica's service is read by another's, and
// saving with no origins stores an empty list rather than failing on NULL.
func TestSettingsService_PasskeyHostname(t *testing.T) {
	pool := testDB(t)
	lockAppSettings(t, pool)
	ctx := t.Context()
	this := NewSettingsService(pool, "")
	other := NewSettingsService(pool, "")

	read := func(svc *SettingsService) PasskeyHostname {
		t.Helper()
		h, err := svc.PasskeyHostname(ctx)
		if err != nil {
			t.Fatalf("PasskeyHostname: %v", err)
		}
		return h
	}

	if err := other.SetPasskeyHostname(ctx, PasskeyHostname{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com"}}); err != nil {
		t.Fatalf("saving the hostname: %v", err)
	}
	if got := read(this); got.RPID != "k8s.example.com" || len(got.Origins) != 1 || got.Origins[0] != "https://k8s.example.com" {
		t.Errorf("PasskeyHostname() = %+v; want the hostname saved through the other service", got)
	}

	// A settings patch leaves the hostname alone.
	if err := this.Update(ctx, AppSettings{MonitoringNamespace: new("e2e-monitoring")}); err != nil {
		t.Fatalf("patching another setting: %v", err)
	}
	if got := read(other); got.RPID != "k8s.example.com" {
		t.Errorf("a settings patch changed the hostname to %q", got.RPID)
	}

	if err := this.SetPasskeyHostname(ctx, PasskeyHostname{}); err != nil {
		t.Fatalf("clearing the hostname: %v", err)
	}
	if got := read(other); got.RPID != "" || len(got.Origins) != 0 {
		t.Errorf("PasskeyHostname() after clearing = %+v; want empty", got)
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

// The client IP proxy list arrives empty, cannot be NULL, round-trips
// through the store, and rolling back removes it.
func TestMigration000041_ClientIPProxies(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	if err := m.Migrate(40); err != nil {
		t.Fatalf("migrating to 000040: %v", err)
	}
	if columnExists(t, pool, "app_settings", "client_ip_proxy_cidrs") {
		t.Fatal("client_ip_proxy_cidrs exists before 000041")
	}
	if err := m.Migrate(41); err != nil {
		t.Fatalf("migrating to 000041: %v", err)
	}

	s := NewSettingsService(pool, "")
	got, err := s.ClientIPProxies(ctx)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("after the up migration = %#v, %v; want an empty list", got, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE app_settings SET client_ip_proxy_cidrs = NULL WHERE id = 1`); !isPgError(err, "23502") {
		t.Errorf("setting it to NULL = %v; want a NOT NULL violation", err)
	}
	want := []string{"10.0.5.0/24", "fd00::/64"}
	if err := s.SetClientIPProxies(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ClientIPProxies(ctx); err != nil || !slices.Equal(got, want) {
		t.Errorf("read back %#v, %v; want %#v", got, err, want)
	}
	if err := s.SetClientIPProxies(ctx, nil); err != nil {
		t.Fatalf("clearing the list: %v", err)
	}

	if err := m.Migrate(40); err != nil {
		t.Fatalf("rolling back 000041: %v", err)
	}
	if columnExists(t, pool, "app_settings", "client_ip_proxy_cidrs") {
		t.Error("client_ip_proxy_cidrs survived the rollback")
	}
}

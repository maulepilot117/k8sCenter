package store

// passkey_purge_test.go — expiry cleanup. Env-gated through testDB. The purge
// is global, so the test asserts only on rows it owns (its own user and
// derived token hashes); other suites' expired rows may go too, which none
// of them depends on keeping.

import (
	"testing"
)

func TestPasskeyStore_PurgeExpired(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)

	ceremony := func(expiresIn string) string {
		t.Helper()
		var cid string
		if err := pool.QueryRow(ctx, `INSERT INTO webauthn_ceremonies (kind, user_id, session_data, created_at, expires_at)
			VALUES ('register', $1, '{}', now() - interval '1 hour', now() + $2::interval) RETURNING id`, id, expiresIn).Scan(&cid); err != nil {
			t.Fatal(err)
		}
		return cid
	}
	expiredCeremony, liveCeremony := ceremony("-1 second"), ceremony("5 minutes")

	// Each link is (label, created, expires, used, superseded) as offsets
	// from now; only the old-enough finished ones are purged. Each gets its own
	// account, since an account may hold only one open link.
	links := []struct {
		label                          string
		created, expires, used, supers string
		purged                         bool
	}{
		{"open", "-1 hour", "23 hours", "", "", false},
		{"used-recently", "-2 days", "-1 day", "-1 day", "", false},
		{"used-long-ago", "-40 days", "-39 days", "-39 days", "", true},
		{"superseded-long-ago", "-40 days", "-39 days", "", "-35 days", true},
		{"expired-recently", "-2 days", "-1 day", "", "", false},
		{"expired-long-ago", "-40 days", "-31 days", "", "", true},
	}
	owners := map[string]string{}
	for _, l := range links {
		owners[l.label] = newTestLocalUser(t, users)
		if _, err := pool.Exec(ctx, `INSERT INTO enrollment_links
			(token_hash, user_id, purpose, issued_by, created_at, expires_at, used_at, superseded_at)
			VALUES ($1, $2, 'enroll', 'admin', now() + $3::interval, now() + $4::interval,
				now() + NULLIF($5, '')::interval, now() + NULLIF($6, '')::interval)`,
			testBytes(owners[l.label], l.label, 32), owners[l.label], l.created, l.expires, l.used, l.supers); err != nil {
			t.Fatalf("inserting link %s: %v", l.label, err)
		}
	}

	res, err := s.PurgeExpired(ctx)
	if err != nil {
		t.Fatalf("PurgeExpired: %v", err)
	}
	if res.Ceremonies < 1 || res.Links < 3 {
		t.Errorf("PurgeExpired = %+v; want at least this test's 1 ceremony and 3 links", res)
	}

	exists := func(query string, arg any) bool {
		t.Helper()
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (`+query+`)`, arg).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if exists(`SELECT 1 FROM webauthn_ceremonies WHERE id = $1`, expiredCeremony) {
		t.Error("expired ceremony survived the purge")
	}
	if !exists(`SELECT 1 FROM webauthn_ceremonies WHERE id = $1`, liveCeremony) {
		t.Error("live ceremony was purged")
	}
	for _, l := range links {
		if got := !exists(`SELECT 1 FROM enrollment_links WHERE token_hash = $1`, testBytes(owners[l.label], l.label, 32)); got != l.purged {
			t.Errorf("link %s purged = %v, want %v", l.label, got, l.purged)
		}
	}
}

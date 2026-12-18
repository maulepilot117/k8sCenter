package store

// passkeys_test.go — passkeys and WebAuthn ceremonies. Env-gated through
// testDB. Users come from newTestLocalUser (testOwnerID ids); credential ids
// and user handles are derived from the owner id, so every unique column a
// test writes is test-controlled (isolation contract in testdb_test.go).

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// testBytes derives n deterministic bytes unique to the owner and label.
func testBytes(owner, label string, n int) []byte {
	sum := sha256.Sum256([]byte(owner + "/" + label))
	out := sum[:]
	for len(out) < n {
		next := sha256.Sum256(out)
		out = append(out, next[:]...)
	}
	return out[:n]
}

// newPasskeyUser creates a local user with a password and a user handle.
func newPasskeyUser(t *testing.T, users *UserStore, s *PasskeyStore) string {
	t.Helper()
	id := newTestLocalUser(t, users)
	// Raw SQL, not UpdatePassword: setting a password bumps the session
	// epoch, and these tests count epochs from 0.
	if _, err := users.pool.Exec(t.Context(), `UPDATE local_users SET password_phc = $2 WHERE id = $1`, id, testPHC); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureUserHandle(t.Context(), id, testBytes(id, "handle", 32)); err != nil {
		t.Fatalf("EnsureUserHandle: %v", err)
	}
	return id
}

func testPasskey(userID, label string) auth.PasskeyCredential {
	return auth.PasskeyCredential{
		UserID:         userID,
		CredentialID:   testBytes(userID, "cred-"+label, 32),
		PublicKey:      []byte{0xa5, 0x01, 0x02},
		RPID:           "localhost",
		AAGUID:         make([]byte, 16),
		BackupEligible: true,
		BackupState:    true,
		UserVerified:   true,
		Transports:     []string{"internal", "hybrid"},
		Name:           "Passkey " + label,
	}
}

// sameJSON compares two JSON documents by value: jsonb hands back its own
// normalized text, not the bytes written.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("decoding %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("decoding %s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func passwordIsNull(t *testing.T, users *UserStore, id string) bool {
	t.Helper()
	u, err := users.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u.PasswordPHC == nil
}

func TestPasskeyStore_UserHandle(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newTestLocalUser(t, users)

	first := testBytes(id, "h1", 32)
	got, err := s.EnsureUserHandle(ctx, id, first)
	if err != nil || string(got) != string(first) {
		t.Fatalf("first EnsureUserHandle = %x, %v; want the candidate", got, err)
	}
	// A later candidate never replaces the stored handle.
	got, err = s.EnsureUserHandle(ctx, id, testBytes(id, "h2", 32))
	if err != nil || string(got) != string(first) {
		t.Errorf("second EnsureUserHandle = %x, %v; want the first handle", got, err)
	}
	if owner, err := s.UserIDByHandle(ctx, first); err != nil || owner != id {
		t.Errorf("UserIDByHandle = %q, %v; want %q", owner, err, id)
	}
	if _, err := s.UserIDByHandle(ctx, testBytes(id, "unknown", 32)); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("unknown handle = %v, want ErrUserNotFound", err)
	}
	if _, err := s.EnsureUserHandle(ctx, id, []byte("short")); !errors.Is(err, auth.ErrUserHandleInvalid) {
		t.Errorf("5-byte handle = %v, want ErrUserHandleInvalid", err)
	}
	if _, err := s.EnsureUserHandle(ctx, id+"-missing", testBytes(id, "h3", 32)); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("handle for a missing user = %v, want ErrUserNotFound", err)
	}
}

// The first passkey makes the account passkey-only and bumps its epoch; a
// second keeps the epoch.
func TestPasskeyStore_AddPasskey(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)

	first, epoch, err := s.AddPasskey(ctx, testPasskey(id, "a"))
	if err != nil {
		t.Fatalf("first AddPasskey: %v", err)
	}
	if epoch != 1 {
		t.Errorf("epoch after first passkey = %d, want 1", epoch)
	}
	if !passwordIsNull(t, users, id) {
		t.Error("password kept after the first passkey; an account never holds both")
	}
	if first.ID == "" || first.CreatedAt.IsZero() || first.LastUsedAt != nil {
		t.Errorf("stored passkey = %+v; want an id, a created time and no last use", first)
	}

	_, epoch, err = s.AddPasskey(ctx, testPasskey(id, "b"))
	if err != nil || epoch != 1 {
		t.Errorf("second AddPasskey epoch = %d, %v; want 1 (no bump)", epoch, err)
	}

	list, err := s.ListPasskeys(ctx, id)
	if err != nil || len(list) != 2 || list[0].Name != "Passkey a" || list[1].Name != "Passkey b" {
		t.Fatalf("ListPasskeys = %+v, %v; want a then b", list, err)
	}
	if got := list[0].Transports; len(got) != 2 || got[0] != "internal" {
		t.Errorf("transports = %v", got)
	}

	if _, _, err := s.AddPasskey(ctx, testPasskey(id, "a")); !errors.Is(err, auth.ErrDuplicatePasskey) {
		t.Errorf("duplicate credential id = %v, want ErrDuplicatePasskey", err)
	}
	bad := testPasskey(id, "c")
	bad.Name = "   "
	if _, _, err := s.AddPasskey(ctx, bad); !errors.Is(err, auth.ErrPasskeyNameInvalid) {
		t.Errorf("blank name = %v, want ErrPasskeyNameInvalid", err)
	}

	noHandle := newTestLocalUser(t, users)
	if _, _, err := s.AddPasskey(ctx, testPasskey(noHandle, "a")); !errors.Is(err, auth.ErrUserHandleInvalid) {
		t.Errorf("passkey for an account without a handle = %v, want ErrUserHandleInvalid", err)
	}
	if _, _, err := s.AddPasskey(ctx, testPasskey(id+"-missing", "a")); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("passkey for a missing user = %v, want ErrUserNotFound", err)
	}
}

func TestPasskeyStore_LookupRenameAndUse(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	other := newPasskeyUser(t, users, s)
	added, _, err := s.AddPasskey(ctx, testPasskey(id, "a"))
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.PasskeyByCredentialID(ctx, added.CredentialID)
	if err != nil || got.ID != added.ID || got.UserID != id {
		t.Errorf("PasskeyByCredentialID = %+v, %v", got, err)
	}
	if _, err := s.PasskeyByCredentialID(ctx, testBytes(id, "nope", 32)); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("unknown credential id = %v, want ErrPasskeyNotFound", err)
	}

	if err := s.RenamePasskey(ctx, id, added.ID, "Work laptop"); err != nil {
		t.Errorf("RenamePasskey: %v", err)
	}
	for _, tc := range []struct {
		name, userID, passkeyID, newName string
		want                             error
	}{
		{"another user's passkey", other, added.ID, "x", auth.ErrPasskeyNotFound},
		{"malformed id", id, "not-a-uuid", "x", auth.ErrPasskeyNotFound},
		{"empty name", id, added.ID, "", auth.ErrPasskeyNameInvalid},
		{"65-character name", id, added.ID, string(make([]rune, 65)), auth.ErrPasskeyNameInvalid},
	} {
		if err := s.RenamePasskey(ctx, tc.userID, tc.passkeyID, tc.newName); !errors.Is(err, tc.want) {
			t.Errorf("RenamePasskey %s = %v, want %v", tc.name, err, tc.want)
		}
	}

	use := auth.PasskeyUse{SignCount: 4294967295, BackupState: false, UserVerified: true}
	if err := s.RecordPasskeyUse(ctx, added.CredentialID, use); err != nil {
		t.Fatalf("RecordPasskeyUse: %v", err)
	}
	got, err = s.PasskeyByCredentialID(ctx, added.CredentialID)
	if err != nil || got.SignCount != 4294967295 || got.BackupState || got.LastUsedAt == nil || got.Name != "Work laptop" {
		t.Errorf("after use: %+v, %v", got, err)
	}
	if err := s.RecordPasskeyUse(ctx, testBytes(id, "nope", 32), use); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("use of an unknown credential = %v, want ErrPasskeyNotFound", err)
	}
}

// Covers AE2: the last passkey cannot be removed; with two, removal works and
// bumps the epoch.
func TestPasskeyStore_DeletePasskey(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	other := newPasskeyUser(t, users, s)
	a, _, err := s.AddPasskey(ctx, testPasskey(id, "a"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.DeletePasskey(ctx, id, a.ID); !errors.Is(err, auth.ErrLastPasskey) {
		t.Fatalf("deleting the only passkey = %v, want ErrLastPasskey", err)
	}
	b, _, err := s.AddPasskey(ctx, testPasskey(id, "b"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeletePasskey(ctx, other, a.ID); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("deleting another user's passkey = %v, want ErrPasskeyNotFound", err)
	}
	if _, err := s.DeletePasskey(ctx, id, "not-a-uuid"); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("malformed id = %v, want ErrPasskeyNotFound", err)
	}
	if _, err := s.DeletePasskey(ctx, id+"-missing", a.ID); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("missing user = %v, want ErrPasskeyNotFound", err)
	}
	epoch, err := s.DeletePasskey(ctx, id, a.ID)
	if err != nil || epoch != 2 {
		t.Fatalf("deleting one of two = %d, %v; want epoch 2", epoch, err)
	}
	if _, err := s.DeletePasskey(ctx, id, b.ID); !errors.Is(err, auth.ErrLastPasskey) {
		t.Errorf("deleting the remaining passkey = %v, want ErrLastPasskey", err)
	}
}

// Covers KTD5 and KTD6 for a user changing their own passkeys. A session
// whose epoch is no longer the account's has been ended, though another
// replica may still accept its token: it can neither add nor remove a
// passkey, and nothing is stored or removed. A current session's change
// ends every other session's step-up window and keeps its own. A change
// made without a session (setup, an admin reset) keeps none.
func TestPasskeyStore_OwnChanges(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s, grants := NewUserStore(pool), NewPasskeyStore(pool), NewStepUpStore(pool)
	id := newPasskeyUser(t, users, s)
	mine, theirs := id+"-sid-mine", id+"-sid-theirs"
	grantStepUps(t, grants, id, mine, theirs)

	// The account is at epoch 0; a session at -1 was ended before it.
	if _, _, err := s.AddOwnPasskey(ctx, testPasskey(id, "a"), mine, -1); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("an ended session's add = %v, want ErrSessionRevoked", err)
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 0 {
		t.Fatalf("passkeys after a refused add = %d, %v; want none", len(list), err)
	}
	assertGrants(t, grants, id, map[string]bool{mine: true, theirs: true})

	a, epoch, err := s.AddOwnPasskey(ctx, testPasskey(id, "a"), mine, 0)
	if err != nil || epoch != 1 {
		t.Fatalf("first own add = %d, %v; want epoch 1", epoch, err)
	}
	assertGrants(t, grants, id, map[string]bool{mine: true, theirs: false})

	// A second passkey moves no epoch, so a session still at 0 is stale.
	if _, _, err := s.AddOwnPasskey(ctx, testPasskey(id, "b"), mine, 0); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("a stale session's second add = %v, want ErrSessionRevoked", err)
	}
	b, epoch, err := s.AddOwnPasskey(ctx, testPasskey(id, "b"), mine, 1)
	if err != nil || epoch != 1 {
		t.Fatalf("second own add = %d, %v; want epoch 1 unchanged", epoch, err)
	}

	grantStepUps(t, grants, id, theirs)
	if _, err := s.DeleteOwnPasskey(ctx, id, b.ID, mine, 0); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("a stale session's removal = %v, want ErrSessionRevoked", err)
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 2 {
		t.Fatalf("passkeys after a refused removal = %d, %v; want 2", len(list), err)
	}
	if epoch, err := s.DeleteOwnPasskey(ctx, id, b.ID, mine, 1); err != nil || epoch != 2 {
		t.Fatalf("own removal = %d, %v; want epoch 2", epoch, err)
	}
	assertGrants(t, grants, id, map[string]bool{mine: true, theirs: false})

	// Without a session the bump keeps no window.
	if _, _, err := s.AddPasskey(ctx, testPasskey(id, "c")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeletePasskey(ctx, id, a.ID); err != nil {
		t.Fatal(err)
	}
	assertGrants(t, grants, id, map[string]bool{mine: false})
}

// Two concurrent deletes of an account's two passkeys: exactly one succeeds.
// The rendezvous holds the first delete's passkey count open until the
// second's completes: with the owner lock the second waits for the first to
// commit and sees one passkey left; without it both count two and both
// delete.
func TestPasskeyStore_ConcurrentLastPasskeyDeletes(t *testing.T) {
	setup := testDB(t)
	ctx := t.Context()
	users := NewUserStore(setup)
	rv := newIncidentLockRendezvous("COALESCE(bool_or(id = $2::uuid), false), count(*)")
	s := NewPasskeyStore(testDBWithOptions(t, 4, func(c *pgxpool.Config) { c.ConnConfig.Tracer = rv }))
	id := newPasskeyUser(t, users, s)
	a, _, err := s.AddPasskey(ctx, testPasskey(id, "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.AddPasskey(ctx, testPasskey(id, "b"))
	if err != nil {
		t.Fatal(err)
	}

	var ok, last atomic.Int32
	var wg sync.WaitGroup
	for _, pid := range []string{a.ID, b.ID} {
		wg.Go(func() {
			_, err := s.DeletePasskey(ctx, id, pid)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, auth.ErrLastPasskey):
				last.Add(1)
			default:
				t.Errorf("concurrent delete: %v", err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 || last.Load() != 1 {
		t.Errorf("concurrent deletes: %d succeeded and %d refused as last; want 1 and 1", ok.Load(), last.Load())
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 1 {
		t.Errorf("passkeys left = %d, %v; want 1", len(list), err)
	}
}

func TestPasskeyStore_Ceremonies(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newTestLocalUser(t, users)
	data := []byte(`{"challenge":"abc"}`)

	login, err := s.CreateCeremony(ctx, auth.PasskeyCeremony{Kind: auth.CeremonyLogin, SessionData: data})
	if err != nil {
		t.Fatalf("CreateCeremony login: %v", err)
	}
	// The wrong kind neither returns nor consumes it.
	if _, err := s.ConsumeCeremony(ctx, login, auth.CeremonyStepUp); !errors.Is(err, auth.ErrCeremonyNotFound) {
		t.Errorf("consuming a login ceremony as step-up = %v, want ErrCeremonyNotFound", err)
	}
	c, err := s.ConsumeCeremony(ctx, login, auth.CeremonyLogin)
	if err != nil || c.ID != login || c.UserID != "" || !sameJSON(t, c.SessionData, data) || c.ExpiresAt.IsZero() {
		t.Fatalf("ConsumeCeremony = %+v, %v", c, err)
	}
	if _, err := s.ConsumeCeremony(ctx, login, auth.CeremonyLogin); !errors.Is(err, auth.ErrCeremonyNotFound) {
		t.Errorf("second consume = %v, want ErrCeremonyNotFound", err)
	}
	if _, err := s.ConsumeCeremony(ctx, "not-a-uuid", auth.CeremonyLogin); !errors.Is(err, auth.ErrCeremonyNotFound) {
		t.Errorf("malformed id = %v, want ErrCeremonyNotFound", err)
	}

	link := testBytes(id, "link", 32)
	stepUp, err := s.CreateCeremony(ctx, auth.PasskeyCeremony{Kind: auth.CeremonyStepUp, UserID: id, SessionID: id + "-sid", SessionData: data})
	if err != nil {
		t.Fatalf("CreateCeremony step-up: %v", err)
	}
	if c, err := s.ConsumeCeremony(ctx, stepUp, auth.CeremonyStepUp); err != nil || c.UserID != id || c.SessionID != id+"-sid" {
		t.Errorf("step-up ceremony = %+v, %v", c, err)
	}
	reg, err := s.CreateCeremony(ctx, auth.PasskeyCeremony{Kind: auth.CeremonyRegister, UserID: id, LinkTokenHash: link, SessionData: data})
	if err != nil {
		t.Fatalf("CreateCeremony register: %v", err)
	}
	if c, err := s.ConsumeCeremony(ctx, reg, auth.CeremonyRegister); err != nil || string(c.LinkTokenHash) != string(link) {
		t.Errorf("registration ceremony = %+v, %v", c, err)
	}

	for _, tc := range []struct {
		name string
		c    auth.PasskeyCeremony
		want error
	}{
		{"login with a user", auth.PasskeyCeremony{Kind: auth.CeremonyLogin, UserID: id, SessionData: data}, auth.ErrCeremonyInvalid},
		{"step-up without a session", auth.PasskeyCeremony{Kind: auth.CeremonyStepUp, UserID: id, SessionData: data}, auth.ErrCeremonyInvalid},
		{"unknown kind", auth.PasskeyCeremony{Kind: "other", SessionData: data}, auth.ErrCeremonyInvalid},
		{"link hash on a login", auth.PasskeyCeremony{Kind: auth.CeremonyLogin, LinkTokenHash: link, SessionData: data}, auth.ErrCeremonyInvalid},
		{"no session data", auth.PasskeyCeremony{Kind: auth.CeremonyLogin}, auth.ErrCeremonyInvalid},
		{"missing user", auth.PasskeyCeremony{Kind: auth.CeremonyRegister, UserID: id + "-missing", SessionData: data}, auth.ErrUserNotFound},
	} {
		if _, err := s.CreateCeremony(ctx, tc.c); !errors.Is(err, tc.want) {
			t.Errorf("CreateCeremony %s = %v, want %v", tc.name, err, tc.want)
		}
	}

	// An expired ceremony cannot be consumed.
	var expired string
	if err := pool.QueryRow(ctx, `INSERT INTO webauthn_ceremonies (kind, user_id, session_data, expires_at)
		VALUES ('register', $1, '{}', now() - interval '1 second') RETURNING id`, id).Scan(&expired); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeCeremony(ctx, expired, auth.CeremonyRegister); !errors.Is(err, auth.ErrCeremonyNotFound) {
		t.Errorf("expired ceremony = %v, want ErrCeremonyNotFound", err)
	}
}

// The inventory counts passkeys per RP ID and passwordless accounts. It
// reads the whole database, so it runs in its own throwaway one.
func TestPasskeyStore_PasskeyInventory(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	ctx := t.Context()
	s := NewPasskeyStore(pool)

	inv, err := s.PasskeyInventory(ctx)
	if err != nil || len(inv.CredentialsByRPID) != 0 || inv.PasskeyOnlyAccounts != 0 {
		t.Fatalf("empty database = %+v, %v; want nothing counted", inv, err)
	}

	pw := new("$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA")
	for id, phc := range map[string]*string{"with-pw": pw, "no-pw-1": nil, "no-pw-2": nil} {
		if err := insertLocalUser(ctx, pool, id, phc); err != nil {
			t.Fatal(err)
		}
	}
	for i, rp := range []string{"k8s.example.com", "k8s.example.com", "old.example.com"} {
		if _, err := pool.Exec(ctx, `INSERT INTO webauthn_credentials
			(user_id, credential_id, public_key, rp_id, aaguid, backup_eligible, backup_state, user_verified, name)
			VALUES ('no-pw-1', $1, '\x01', $2, $3, true, true, true, 'Key')`, filled(byte(i+1), 16), rp, filled(0, 16)); err != nil {
			t.Fatal(err)
		}
	}
	inv, err = s.PasskeyInventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if inv.CredentialsByRPID["k8s.example.com"] != 2 || inv.CredentialsByRPID["old.example.com"] != 1 || len(inv.CredentialsByRPID) != 2 {
		t.Errorf("CredentialsByRPID = %v; want 2 on k8s.example.com and 1 on old.example.com", inv.CredentialsByRPID)
	}
	if inv.PasskeyOnlyAccounts != 2 {
		t.Errorf("PasskeyOnlyAccounts = %d; want 2", inv.PasskeyOnlyAccounts)
	}
}

func sessionEpochOf(t *testing.T, users *UserStore, id string) int64 {
	t.Helper()
	epoch, err := users.SessionEpoch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return epoch
}

// Covers R19 and KTD17 for an account that is not an admin: an admin
// revokes one passkey, or all of them, the last included (it is the
// recovery path), and every revocation ends the account's sessions.
func TestPasskeyStore_RevokePasskeys(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	other := newPasskeyUser(t, users, s)
	a, _, err := s.AddPasskey(ctx, testPasskey(id, "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.AddPasskey(ctx, testPasskey(id, "b"))
	if err != nil {
		t.Fatal(err)
	}
	theirs, _, err := s.AddPasskey(ctx, testPasskey(other, "x"))
	if err != nil {
		t.Fatal(err)
	}

	for name, rev := range map[string]auth.PasskeyRevocation{
		"another account's passkey": {UserID: id, PasskeyID: theirs.ID},
		"a malformed id":            {UserID: id, PasskeyID: "not-a-uuid"},
	} {
		if _, err := s.RevokePasskeys(ctx, rev); !errors.Is(err, auth.ErrPasskeyNotFound) {
			t.Errorf("revoking %s = %v; want ErrPasskeyNotFound", name, err)
		}
	}
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id + "-missing"}); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("revoking a missing account's passkeys = %v; want ErrUserNotFound", err)
	}

	before := sessionEpochOf(t, users, id)
	res, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id, PasskeyID: b.ID})
	if err != nil {
		t.Fatalf("revoking one passkey: %v", err)
	}
	if len(res.Revoked) != 1 || res.Revoked[0].ID != b.ID || res.Epoch != before+1 || res.Link != nil {
		t.Errorf("revoking one = %+v; want b revoked, epoch %d, no link", res, before+1)
	}

	// The last one goes too: unlike removing your own, revoking may.
	res, err = s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id})
	if err != nil {
		t.Fatalf("revoking all: %v", err)
	}
	if len(res.Revoked) != 1 || res.Revoked[0].ID != a.ID || res.Epoch != before+2 {
		t.Errorf("revoking all = %+v; want a revoked, epoch %d", res, before+2)
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 0 {
		t.Errorf("passkeys left = %d, %v; want 0", len(list), err)
	}
	if list, err := s.ListPasskeys(ctx, other); err != nil || len(list) != 1 {
		t.Errorf("the other account's passkeys = %d, %v; want 1, untouched", len(list), err)
	}

	// Revoking all of none still ends the account's sessions.
	if res, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id}); err != nil || len(res.Revoked) != 0 || res.Epoch != before+3 {
		t.Errorf("revoking all of none = %+v, %v; want nothing revoked, epoch %d", res, err, before+3)
	}
}

// A signed-in user's own registration is fenced on the session's epoch: a
// registration still in flight when an admin revokes every passkey must not
// count as a first passkey and re-mint the session the revoke ended.
func TestPasskeyStore_AddOwnPasskeyFencedOnSessionEpoch(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)

	session := sessionEpochOf(t, users, id)
	_, epoch, err := s.AddOwnPasskey(ctx, testPasskey(id, "a"), id+"-sid", session)
	if err != nil {
		t.Fatalf("AddOwnPasskey at the current epoch: %v", err)
	}
	if epoch != session+1 || !passwordIsNull(t, users, id) {
		t.Errorf("first own passkey: epoch %d, password removed %v; want %d, true", epoch, passwordIsNull(t, users, id), session+1)
	}

	// The session that added it carries on at the new epoch; the admin
	// revokes everything, ending it.
	session = epoch
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id}); err != nil {
		t.Fatalf("revoking all: %v", err)
	}
	revoked := sessionEpochOf(t, users, id)

	if _, _, err := s.AddOwnPasskey(ctx, testPasskey(id, "b"), id+"-sid", session); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("add from the revoked session = %v; want ErrSessionRevoked", err)
	}
	if list, err := s.ListPasskeys(ctx, id); err != nil || len(list) != 0 {
		t.Errorf("passkeys after the refused add = %d, %v; want 0", len(list), err)
	}
	if got := sessionEpochOf(t, users, id); got != revoked {
		t.Errorf("epoch after the refused add = %d; want %d, unchanged", got, revoked)
	}
}

// A revocation that issues a link supersedes the account's older link in
// the same transaction; a link request that is invalid changes nothing.
func TestPasskeyStore_RevokePasskeysIssuesLink(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	if _, _, err := s.AddPasskey(ctx, testPasskey(id, "a")); err != nil {
		t.Fatal(err)
	}
	older := testBytes(id, "older-link", 32)
	if _, err := s.IssueEnrollmentLink(ctx, id, older, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}

	hash := testBytes(id, "bad-link", 32)
	for name, bad := range map[string]*auth.EnrollmentLinkRequest{
		"a short hash":       {TokenHash: []byte("short"), Purpose: auth.LinkPurposeRecovery, IssuedBy: "admin"},
		"an unknown purpose": {TokenHash: hash, Purpose: "bogus", IssuedBy: "admin"},
		"no issuer":          {TokenHash: hash, Purpose: auth.LinkPurposeRecovery},
	} {
		if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id, Link: bad}); err == nil {
			t.Errorf("revoking with %s succeeded", name)
		}
	}
	if list, _ := s.ListPasskeys(ctx, id); len(list) != 1 {
		t.Errorf("passkeys after refused revocations = %d; want 1, untouched", len(list))
	}
	if _, err := s.ActiveEnrollmentLink(ctx, hash); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("a refused revocation issued its link: %v", err)
	}

	newer := testBytes(id, "newer-link", 32)
	res, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: id, Link: &auth.EnrollmentLinkRequest{
		TokenHash: newer, Purpose: auth.LinkPurposeRecovery, IssuedBy: "admin",
	}})
	if err != nil {
		t.Fatalf("revoking with a link: %v", err)
	}
	if res.Link == nil || res.Link.UserID != id || res.Link.Purpose != auth.LinkPurposeRecovery || res.Link.IssuedBy != "admin" {
		t.Errorf("issued link = %+v; want a recovery link for the account by admin", res.Link)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, newer); err != nil {
		t.Errorf("the issued link is not active: %v", err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, older); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("the older link = %v; want superseded", err)
	}
}

// scratchStores is a fresh, fully migrated database, for tests whose
// subject is every admin in it.
func scratchStores(t *testing.T) (*pgxpool.Pool, *UserStore, *PasskeyStore) {
	t.Helper()
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatalf("migrating the scratch database: %v", err)
	}
	return pool, NewUserStore(pool), NewPasskeyStore(pool)
}

// newAdmin creates an admin with a password and adds passkeys to it, which
// turns the password off (KTD4).
func newAdmin(t *testing.T, users *UserStore, s *PasskeyStore, id string, passkeys ...string) {
	t.Helper()
	ctx := t.Context()
	phc := testPHC
	if err := users.Create(ctx, auth.UserRecord{ID: id, Username: id, PasswordPHC: &phc, K8sUsername: id,
		K8sGroups: []string{}, Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureUserHandle(ctx, id, testBytes(id, "handle", 32)); err != nil {
		t.Fatal(err)
	}
	for _, label := range passkeys {
		if _, _, err := s.AddPasskey(ctx, testPasskey(id, label)); err != nil {
			t.Fatal(err)
		}
	}
}

func mustOnlyPasskey(t *testing.T, s *PasskeyStore, id string) auth.PasskeyCredential {
	t.Helper()
	list, err := s.ListPasskeys(t.Context(), id)
	if err != nil || len(list) != 1 {
		t.Fatalf("%s's passkeys = %d, %v; want 1", id, len(list), err)
	}
	return list[0]
}

// Covers KTD17: the revocation that would leave no admin able to sign in is
// refused unless it issues a link, and then changes nothing. An admin whose
// own passkeys are gone does not count as another admin, nor does one
// awaiting enrollment.
func TestPasskeyStore_RevokeLastAdmin(t *testing.T) {
	_, users, s := scratchStores(t)
	ctx := t.Context()
	newAdmin(t, users, s, "alice", "a")
	newAdmin(t, users, s, "bob", "b")
	if err := users.Create(ctx, auth.UserRecord{ID: "carol", Username: "carol", K8sUsername: "carol",
		K8sGroups: []string{}, Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}

	// bob can still sign in, so alice's passkeys may go.
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "alice"}); err != nil {
		t.Fatalf("revoking an admin's passkeys while another admin can sign in: %v", err)
	}

	// Now bob is the only admin who can sign in.
	before := sessionEpochOf(t, users, "bob")
	for name, rev := range map[string]auth.PasskeyRevocation{
		"all":               {UserID: "bob"},
		"the last, by name": {UserID: "bob", PasskeyID: mustOnlyPasskey(t, s, "bob").ID},
	} {
		if _, err := s.RevokePasskeys(ctx, rev); !errors.Is(err, auth.ErrLastAdminPasskeys) {
			t.Errorf("revoking %s of the last admin able to sign in = %v; want ErrLastAdminPasskeys", name, err)
		}
	}
	if list, _ := s.ListPasskeys(ctx, "bob"); len(list) != 1 || sessionEpochOf(t, users, "bob") != before {
		t.Errorf("after the refusals bob has %d passkeys at epoch %d; want 1 at %d, untouched",
			len(list), sessionEpochOf(t, users, "bob"), before)
	}

	// With a link the account can enroll again, so it is allowed.
	res, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "bob", Link: &auth.EnrollmentLinkRequest{
		TokenHash: testBytes("bob", "link", 32), Purpose: auth.LinkPurposeRecovery, IssuedBy: "alice",
	}})
	if err != nil || res.Link == nil || len(res.Revoked) != 1 {
		t.Errorf("revoking the last admin's passkeys with a link = %+v, %v; want allowed with the link", res, err)
	}
}

// An admin who signs in with a password is never refused: the revocation
// leaves them a way in.
func TestPasskeyStore_RevokeAdminWithPassword(t *testing.T) {
	_, users, s := scratchStores(t)
	newAdmin(t, users, s, "dave")
	if _, err := s.RevokePasskeys(t.Context(), auth.PasskeyRevocation{UserID: "dave"}); err != nil {
		t.Errorf("revoking all of a password admin's (no) passkeys: %v; want allowed", err)
	}
}

// Two admins, each the other's only fellow admin able to sign in, revoked at
// once: exactly one revocation succeeds. The rendezvous holds the first
// one's admin count open until the second's runs; with the last-admin lock
// the second waits and then sees the first's result, without it both count
// each other and both succeed, locking every admin out.
func TestPasskeyStore_ConcurrentLastAdminRevokes(t *testing.T) {
	pool, users, setup := scratchStores(t)
	newAdmin(t, users, setup, "erin", "e")
	newAdmin(t, users, setup, "frank", "f")

	rv := newIncidentLockRendezvous("= ANY(u.roles)")
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = rv
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	s := NewPasskeyStore(traced)

	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for _, id := range []string{"erin", "frank"} {
		wg.Go(func() {
			_, err := s.RevokePasskeys(t.Context(), auth.PasskeyRevocation{UserID: id})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, auth.ErrLastAdminPasskeys):
				refused.Add(1)
			default:
				t.Errorf("concurrent revoke: %v", err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != 1 {
		t.Errorf("concurrent revocations: %d succeeded and %d refused; want 1 and 1", ok.Load(), refused.Load())
	}
}

// DeleteLeavingAnAdmin keeps a local admin, and one able to sign in: the last
// admin by role is never deleted, nor the last admin able to sign in while
// the others are only awaiting enrollment. Anyone else may go, and their
// passkeys with them.
func TestUserStore_DeleteLeavingAnAdmin(t *testing.T) {
	pool, users, s := scratchStores(t)
	ctx := t.Context()
	newAdmin(t, users, s, "alice", "a")

	if err := users.DeleteLeavingAnAdmin(ctx, "alice"); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("deleting the only admin = %v; want ErrLastAdmin", err)
	}
	if err := users.DeleteLeavingAnAdmin(ctx, "nobody"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("deleting a missing account = %v; want ErrUserNotFound", err)
	}

	// bob holds the role but cannot sign in yet.
	if err := users.Create(ctx, auth.UserRecord{ID: "bob", Username: "bob", K8sUsername: "bob",
		K8sGroups: []string{}, Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	if err := users.DeleteLeavingAnAdmin(ctx, "alice"); !errors.Is(err, auth.ErrLastAdmin) {
		t.Errorf("deleting the last admin able to sign in = %v; want ErrLastAdmin", err)
	}

	// A viewer goes, passkeys and all.
	viewer := newPasskeyUser(t, users, s)
	if _, _, err := s.AddPasskey(ctx, testPasskey(viewer, "v")); err != nil {
		t.Fatal(err)
	}
	if err := users.DeleteLeavingAnAdmin(ctx, viewer); err != nil {
		t.Fatalf("deleting a viewer: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM webauthn_credentials WHERE user_id = $1`, viewer).Scan(&left); err != nil || left != 0 {
		t.Errorf("the viewer's passkeys = %d, %v; want gone", left, err)
	}

	// bob, who cannot sign in, may go while alice can.
	if err := users.DeleteLeavingAnAdmin(ctx, "bob"); err != nil {
		t.Errorf("deleting an admin awaiting enrollment: %v", err)
	}
	if _, err := users.GetByID(ctx, "alice"); err != nil {
		t.Errorf("alice after the deletes: %v", err)
	}
}

// Admins who cannot sign in yet: the last one by role stays, so
// recover-admin has an account to recover; another may go, since deleting
// it leaves no fewer admins able to sign in.
func TestUserStore_DeleteAdminsAwaitingEnrollment(t *testing.T) {
	_, users, _ := scratchStores(t)
	ctx := t.Context()
	for _, id := range []string{"zed", "yan"} {
		if err := users.Create(ctx, auth.UserRecord{ID: id, Username: id, K8sUsername: id,
			K8sGroups: []string{}, Roles: []string{"admin"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := users.DeleteLeavingAnAdmin(ctx, "yan"); err != nil {
		t.Fatalf("deleting one of two admins awaiting enrollment: %v", err)
	}
	if err := users.DeleteLeavingAnAdmin(ctx, "zed"); !errors.Is(err, auth.ErrLastAdmin) {
		t.Errorf("deleting the only admin, awaiting enrollment = %v; want ErrLastAdmin", err)
	}
}

// One admin's passkeys revoked while the other admin is deleted, at once:
// each alone leaves an admin able to sign in, both together leave none.
// Both take the last-admin lock, so the second waits for the first and is
// refused. Without the lock in the delete, the rendezvous holds the first
// admin count open until the second runs, both count the other, and both
// succeed.
func TestUserStore_DeleteAndRevokeTakeTurns(t *testing.T) {
	pool, users, setup := scratchStores(t)
	newAdmin(t, users, setup, "erin", "e")
	newAdmin(t, users, setup, "frank", "f")

	rv := newIncidentLockRendezvous("u.id <> $1 AND 'admin' = ANY(u.roles)")
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = rv
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	tracedUsers, tracedPasskeys := NewUserStore(traced), NewPasskeyStore(traced)

	var ok, refused atomic.Int32
	count := func(err error) {
		switch {
		case err == nil:
			ok.Add(1)
		case errors.Is(err, auth.ErrLastAdminPasskeys), errors.Is(err, auth.ErrLastAdmin):
			refused.Add(1)
		default:
			t.Errorf("concurrent change: %v", err)
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := tracedPasskeys.RevokePasskeys(t.Context(), auth.PasskeyRevocation{UserID: "erin"})
		count(err)
	})
	wg.Go(func() { count(tracedUsers.DeleteLeavingAnAdmin(t.Context(), "frank")) })
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != 1 {
		t.Errorf("revoke and delete at once: %d succeeded and %d refused; want 1 and 1", ok.Load(), refused.Load())
	}
}

// The guard is about the account left with no way in: revoking one of the
// last admin's two passkeys is allowed, and a non-admin's passkeys may all go
// even when no admin can sign in.
func TestPasskeyStore_RevokeGuardScope(t *testing.T) {
	_, users, s := scratchStores(t)
	ctx := t.Context()
	newAdmin(t, users, s, "henry", "h1", "h2")
	first := mustPasskeys(t, s, "henry")[0]
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "henry", PasskeyID: first.ID}); err != nil {
		t.Errorf("revoking one of the last admin's two passkeys: %v; want allowed", err)
	}
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "henry"}); !errors.Is(err, auth.ErrLastAdminPasskeys) {
		t.Errorf("revoking the last admin's remaining passkey = %v; want ErrLastAdminPasskeys", err)
	}

	// A viewer, while henry is the only admin able to sign in and is not
	// the one being revoked: nothing about admins changes.
	phc := testPHC
	if err := users.Create(ctx, auth.UserRecord{ID: "gina", Username: "gina", PasswordPHC: &phc, K8sUsername: "gina",
		K8sGroups: []string{}, Roles: []string{"viewer"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureUserHandle(ctx, "gina", testBytes("gina", "handle", 32)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPasskey(ctx, testPasskey("gina", "g")); err != nil {
		t.Fatal(err)
	}
	// henry is revoked with a link, so no admin can sign in at all.
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "henry", Link: &auth.EnrollmentLinkRequest{
		TokenHash: testBytes("henry", "link", 32), Purpose: auth.LinkPurposeRecovery, IssuedBy: "henry",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "gina"}); err != nil {
		t.Errorf("revoking a viewer's passkeys while no admin can sign in: %v; want allowed", err)
	}
}

func mustPasskeys(t *testing.T, s *PasskeyStore, id string) []auth.PasskeyCredential {
	t.Helper()
	list, err := s.ListPasskeys(t.Context(), id)
	if err != nil || len(list) == 0 {
		t.Fatalf("%s's passkeys = %d, %v; want some", id, len(list), err)
	}
	return list
}

// Covers U16's user list: each account's passkey count and the latest use
// of any of them; an account without passkeys is absent.
func TestPasskeyStore_PasskeyUsage(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	used, unused, none := newPasskeyUser(t, users, s), newPasskeyUser(t, users, s), newPasskeyUser(t, users, s)
	a, _, err := s.AddPasskey(ctx, testPasskey(used, "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.AddPasskey(ctx, testPasskey(used, "b"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddPasskey(ctx, testPasskey(unused, "c")); err != nil {
		t.Fatal(err)
	}
	// a, then b a moment later: the latest use is b's.
	for _, c := range []auth.PasskeyCredential{a, b} {
		if err := s.RecordPasskeyUse(ctx, c.CredentialID, auth.PasskeyUse{SignCount: 1, BackupState: true, UserVerified: true}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var latest *time.Time
	list, err := s.ListPasskeys(ctx, used)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == b.ID {
			latest = c.LastUsedAt
		}
	}
	if latest == nil {
		t.Fatal("b has no last use")
	}

	usage, err := s.PasskeyUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := usage[used]; got.Count != 2 || got.LastUsedAt == nil || !got.LastUsedAt.Equal(*latest) {
		t.Errorf("used account = %+v; want 2 passkeys last used %v", got, *latest)
	}
	if got, ok := usage[unused]; !ok || got.Count != 1 || got.LastUsedAt != nil {
		t.Errorf("unused account = %+v, %v; want 1 passkey never used", got, ok)
	}
	if got, ok := usage[none]; ok {
		t.Errorf("account without passkeys = %+v; want absent", got)
	}
}

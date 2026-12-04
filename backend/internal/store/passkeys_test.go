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
	if err := users.UpdatePassword(t.Context(), id, testPHC); err != nil {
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

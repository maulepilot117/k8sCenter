package store

// users_test.go - local_users persistence. Env-gated through testDB; every
// row is keyed by testOwnerID(t) per the isolation contract in testdb_test.go.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// A passwordless account (passkey plan KTD4) round-trips as a nil
// PasswordPHC, cannot sign in with a password, and becomes a password
// account when one is set.
func TestUserStore_PasswordlessAccount(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	s := NewUserStore(pool)
	id := testOwnerID(t)
	rec := auth.UserRecord{ID: id, Username: id, K8sUsername: id, K8sGroups: []string{}, Roles: []string{}}
	if err := s.Create(ctx, rec); err != nil {
		t.Fatalf("creating a passwordless user: %v", err)
	}
	t.Cleanup(func() { _ = s.Delete(t.Context(), id) })

	got, err := s.GetByUsername(ctx, id)
	if err != nil {
		t.Fatalf("GetByUsername: %v", err)
	}
	if got.PasswordPHC != nil {
		t.Errorf("PasswordPHC = %q, want nil", *got.PasswordPHC)
	}
	if byID, err := s.GetByID(ctx, id); err != nil || byID.PasswordPHC != nil {
		t.Errorf("GetByID = %+v, %v; want a nil PasswordPHC", byID, err)
	}
	users, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List with a passwordless user present: %v", err)
	}
	found := false
	for _, u := range users {
		if u.ID == id {
			found = true
			if u.PasswordPHC != nil {
				t.Errorf("listed PasswordPHC = %q, want nil", *u.PasswordPHC)
			}
		}
	}
	if !found {
		t.Error("passwordless user missing from List")
	}

	p := auth.NewLocalProvider(s, testLogger())
	if _, err := p.Authenticate(ctx, auth.Credentials{Username: id, Password: ""}); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("signing in without a password = %v, want ErrInvalidCredentials", err)
	}
	if err := p.UpdatePassword(ctx, id, "password123"); err != nil {
		t.Fatalf("setting a password: %v", err)
	}
	if _, err := p.Authenticate(ctx, auth.Credentials{Username: id, Password: "password123"}); err != nil {
		t.Errorf("signing in after setting a password: %v", err)
	}
}

// newTestLocalUser writes a password-less local user keyed by testOwnerID(t)
// and returns its id.
func newTestLocalUser(t *testing.T, s *UserStore) string {
	t.Helper()
	id := testOwnerID(t)
	rec := auth.UserRecord{ID: id, Username: id, K8sUsername: id, K8sGroups: []string{}, Roles: []string{}}
	if err := s.Create(t.Context(), rec); err != nil {
		t.Fatalf("creating test user: %v", err)
	}
	t.Cleanup(func() { _ = s.Delete(context.Background(), id) })
	return id
}

// Deleting a user ends its step-up grants in the same transaction, and
// leaves other users' grants alone.
func TestUserStore_DeleteRemovesStepUpGrants(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	s := NewUserStore(pool)
	grants := NewStepUpStore(pool)
	doomed := newTestLocalUser(t, s)
	other := newTestLocalUser(t, s)
	for _, g := range []struct{ sid, subject string }{
		{doomed + "-sid-a", doomed}, {doomed + "-sid-b", doomed}, {other + "-sid", other},
	} {
		if _, err := grants.Grant(ctx, g.sid, g.subject, auth.StepUpMethodPassword, time.Minute); err != nil {
			t.Fatalf("granting: %v", err)
		}
	}
	t.Cleanup(func() { _ = grants.RevokeSubject(context.Background(), other) })

	if err := s.Delete(ctx, doomed); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	for _, sid := range []string{doomed + "-sid-a", doomed + "-sid-b"} {
		if _, active, err := grants.Active(ctx, sid, doomed); err != nil || active {
			t.Errorf("deleted user's grant %s active = %v, %v; want gone", sid, active, err)
		}
	}
	if _, active, err := grants.Active(ctx, other+"-sid", other); err != nil || !active {
		t.Errorf("other user's grant active = %v, %v; want kept", active, err)
	}
	if err := s.Delete(ctx, doomed); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("deleting twice = %v, want ErrUserNotFound", err)
	}
}

// grantStepUps opens a minute-long step-up window for each session id of
// subject, revoking the subject's grants at cleanup.
func grantStepUps(t *testing.T, grants *StepUpStore, subject string, sessionIDs ...string) {
	t.Helper()
	for _, sid := range sessionIDs {
		if _, err := grants.Grant(t.Context(), sid, subject, auth.StepUpMethodPassword, time.Minute); err != nil {
			t.Fatalf("granting %s: %v", sid, err)
		}
	}
	t.Cleanup(func() { _ = grants.RevokeSubject(context.Background(), subject) })
}

// assertGrants checks which of subject's session ids hold an open window.
func assertGrants(t *testing.T, grants *StepUpStore, subject string, want map[string]bool) {
	t.Helper()
	for sid, open := range want {
		if _, active, err := grants.Active(t.Context(), sid, subject); err != nil || active != open {
			t.Errorf("grant %s active = %v, %v; want %v", sid, active, err, open)
		}
	}
}

// Covers KTD5: a session-epoch bump ends every step-up window the account's
// sessions hold, in the same statement, and leaves other accounts' alone.
// Another replica can still accept an ended session's token until its epoch
// cache expires, and must not find its window open.
func TestUserStore_BumpEndsStepUpGrants(t *testing.T) {
	pool := testDB(t)
	s, grants := NewUserStore(pool), NewStepUpStore(pool)
	id := newTestLocalUser(t, s)
	other := newTestLocalUser(t, s)
	grantStepUps(t, grants, id, id+"-sid-a", id+"-sid-b")
	grantStepUps(t, grants, other, other+"-sid")

	if _, err := s.BumpSessionEpoch(t.Context(), id); err != nil {
		t.Fatalf("BumpSessionEpoch: %v", err)
	}
	assertGrants(t, grants, id, map[string]bool{id + "-sid-a": false, id + "-sid-b": false})
	assertGrants(t, grants, other, map[string]bool{other + "-sid": true})
}

func TestUserStore_SessionEpoch(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	s := NewUserStore(pool)
	id := newTestLocalUser(t, s)

	if epoch, err := s.SessionEpoch(ctx, id); err != nil || epoch != 0 {
		t.Fatalf("new user's epoch = %d, %v; want 0", epoch, err)
	}
	if epoch, err := s.BumpSessionEpoch(ctx, id); err != nil || epoch != 1 {
		t.Fatalf("first bump = %d, %v; want 1", epoch, err)
	}
	if epoch, err := s.SessionEpoch(ctx, id); err != nil || epoch != 1 {
		t.Errorf("epoch after bump = %d, %v; want 1", epoch, err)
	}
	// A password sign-in reads the epoch with the hash.
	if rec, err := s.GetByUsername(ctx, id); err != nil || rec.SessionEpoch != 1 {
		t.Errorf("GetByUsername epoch after bump = %v, %v; want 1", rec, err)
	}
	if _, err := s.SessionEpoch(ctx, id+"-missing"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("SessionEpoch for a missing user = %v, want ErrUserNotFound", err)
	}
	if _, err := s.BumpSessionEpoch(ctx, id+"-missing"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("BumpSessionEpoch for a missing user = %v, want ErrUserNotFound", err)
	}

	// Concurrent bumps each see a distinct new value and none is lost.
	const n = 8
	seen := make(chan int64, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			epoch, err := s.BumpSessionEpoch(ctx, id)
			if err != nil {
				t.Errorf("concurrent bump: %v", err)
			}
			seen <- epoch
		})
	}
	wg.Wait()
	close(seen)
	values := map[int64]bool{}
	for v := range seen {
		values[v] = true
	}
	if len(values) != n {
		t.Errorf("concurrent bumps returned %d distinct values, want %d: %v", len(values), n, values)
	}
	if epoch, err := s.SessionEpoch(ctx, id); err != nil || epoch != 1+n {
		t.Errorf("epoch after %d concurrent bumps = %d, %v; want %d", n, epoch, err, 1+n)
	}
}

const testPHC = "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"

func passkeyCount(t *testing.T, s *PasskeyStore, id string) int {
	t.Helper()
	list, err := s.ListPasskeys(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// While passkeys are available an account with passkeys cannot be given a
// password (R16); the reset for installs without passkeys removes them and
// ends the account's sessions (R15, AE11 at the store).
func TestUserStore_PasswordAndPasskeysNeverCoexist(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	users, s := NewUserStore(pool), NewPasskeyStore(pool)
	id := newPasskeyUser(t, users, s)
	for _, label := range []string{"a", "b"} {
		if _, _, err := s.AddPasskey(ctx, testPasskey(id, label)); err != nil {
			t.Fatal(err)
		}
	}
	epoch, err := users.SessionEpoch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	if err := users.UpdatePassword(ctx, id, testPHC); !errors.Is(err, auth.ErrHasPasskeys) {
		t.Fatalf("password for an account with passkeys = %v, want ErrHasPasskeys", err)
	}
	if !passwordIsNull(t, users, id) || passkeyCount(t, s, id) != 2 {
		t.Fatal("a refused password change altered the account")
	}

	removed, err := users.ResetPasswordRemovingPasskeys(ctx, id, testPHC)
	if err != nil || removed != 2 {
		t.Fatalf("ResetPasswordRemovingPasskeys = %d, %v; want 2 removed", removed, err)
	}
	if passwordIsNull(t, users, id) || passkeyCount(t, s, id) != 0 {
		t.Error("after the reset the account should have a password and no passkeys")
	}
	if got, _ := users.SessionEpoch(ctx, id); got != epoch+1 {
		t.Errorf("epoch after removing passkeys = %d, want %d", got, epoch+1)
	}

	// With no passkeys to remove, a reset still ends the old sessions: they
	// may have signed in with the leaked password being replaced.
	if removed, err := users.ResetPasswordRemovingPasskeys(ctx, id, testPHC); err != nil || removed != 0 {
		t.Errorf("second reset = %d, %v; want 0 removed", removed, err)
	}
	if got, _ := users.SessionEpoch(ctx, id); got != epoch+2 {
		t.Errorf("epoch after a reset that removed nothing = %d, want %d", got, epoch+2)
	}
	if err := users.UpdatePassword(ctx, id, testPHC); err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}
	if got, _ := users.SessionEpoch(ctx, id); got != epoch+3 {
		t.Errorf("epoch after UpdatePassword = %d, want %d", got, epoch+3)
	}
	if _, err := users.ResetPasswordRemovingPasskeys(ctx, id+"-missing", testPHC); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("reset for a missing user = %v, want ErrUserNotFound", err)
	}
	if err := users.UpdatePassword(ctx, id+"-missing", testPHC); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("password for a missing user = %v, want ErrUserNotFound", err)
	}
}

// A password reset racing a first enrollment ends with a password or with
// passkeys, never both. The rendezvous holds whichever reads the account's
// passkeys first until the other has read them too: with the reset's owner
// lock the second waits instead, and without it the reset sees no passkeys,
// the enrollment commits, and the reset's password lands beside the passkey.
func TestUserStore_PasswordResetRacingFirstEnrollment(t *testing.T) {
	setup := testDB(t)
	ctx := t.Context()
	id := newPasskeyUser(t, NewUserStore(setup), NewPasskeyStore(setup))
	if _, err := setup.Exec(ctx, `UPDATE local_users SET password_phc = NULL WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	rv := newIncidentLockRendezvous("FROM webauthn_credentials WHERE user_id = $1")
	raced := testDBWithOptions(t, 4, func(c *pgxpool.Config) { c.ConnConfig.Tracer = rv })
	users, s := NewUserStore(raced), NewPasskeyStore(raced)

	var wg sync.WaitGroup
	wg.Go(func() {
		if err := users.UpdatePassword(ctx, id, testPHC); err != nil && !errors.Is(err, auth.ErrHasPasskeys) {
			t.Errorf("racing reset: %v", err)
		}
	})
	wg.Go(func() {
		if _, _, err := s.AddPasskey(ctx, testPasskey(id, "a")); err != nil {
			t.Errorf("racing enrollment: %v", err)
		}
	})
	wg.Wait()

	hasPassword := !passwordIsNull(t, NewUserStore(setup), id)
	passkeys := passkeyCount(t, NewPasskeyStore(setup), id)
	if hasPassword && passkeys > 0 {
		t.Errorf("account holds a password and %d passkey(s) after the race", passkeys)
	}
}

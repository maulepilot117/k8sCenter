package passkeytest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// newUser stores a local user with a password and returns its id.
func newUser(t *testing.T, users *auth.MemoryUserStore, id string) {
	t.Helper()
	phc := "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"
	if err := users.Create(context.Background(), auth.UserRecord{ID: id, Username: id, PasswordPHC: &phc}); err != nil {
		t.Fatal(err)
	}
}

func addPasskey(t *testing.T, s *Store, userID string, credByte byte) (auth.PasskeyCredential, int64) {
	t.Helper()
	cred, epoch, err := s.AddPasskey(context.Background(), auth.PasskeyCredential{
		UserID: userID, CredentialID: filled(credByte), PublicKey: []byte{1}, Name: "Laptop",
	})
	if err != nil {
		t.Fatalf("AddPasskey: %v", err)
	}
	return cred, epoch
}

func filled(b byte) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b
	}
	return out
}

// The in-memory store keeps the PostgreSQL store's visible rules: the first
// passkey removes the password and bumps the epoch once; later ones do
// neither; the epoch is readable as a TokenValidator source.
func TestStore_FirstPasskeyRetiresThePassword(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	s := NewStore(users)

	if e, err := s.SessionEpoch(ctx, "alice"); err != nil || e != 0 {
		t.Fatalf("epoch before any passkey = %d, %v; want 0", e, err)
	}
	if _, epoch := addPasskey(t, s, "alice", 1); epoch != 1 {
		t.Errorf("first passkey epoch = %d; want 1", epoch)
	}
	rec, err := users.GetByID(ctx, "alice")
	if err != nil || rec.PasswordPHC != nil {
		t.Fatalf("after the first passkey: password %v, %v; want none", rec, err)
	}
	if rec.Username != "alice" {
		t.Errorf("the account changed: %+v", rec)
	}
	if _, epoch := addPasskey(t, s, "alice", 2); epoch != 1 {
		t.Errorf("second passkey epoch = %d; want 1 (unchanged)", epoch)
	}
	if e, err := s.SessionEpoch(ctx, "alice"); err != nil || e != 1 {
		t.Errorf("SessionEpoch = %d, %v; want 1", e, err)
	}
	if _, err := s.SessionEpoch(ctx, "ghost"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("SessionEpoch of a missing account = %v; want ErrUserNotFound", err)
	}
}

func TestStore_RenameAndDelete(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	newUser(t, users, "bob")
	s := NewStore(users)
	first, _ := addPasskey(t, s, "alice", 1)
	second, _ := addPasskey(t, s, "alice", 2)
	bobs, _ := addPasskey(t, s, "bob", 3)

	if err := s.RenamePasskey(ctx, "alice", first.ID, "Phone"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := s.RenamePasskey(ctx, "alice", bobs.ID, "Mine now"); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("renaming another account's passkey = %v; want ErrPasskeyNotFound", err)
	}
	if err := s.RenamePasskey(ctx, "alice", first.ID, " "); !errors.Is(err, auth.ErrPasskeyNameInvalid) {
		t.Errorf("blank name = %v; want ErrPasskeyNameInvalid", err)
	}
	list, _ := s.ListPasskeys(ctx, "alice")
	if list[0].Name != "Phone" || list[1].Name != "Laptop" {
		t.Errorf("names = %q, %q; want Phone, Laptop", list[0].Name, list[1].Name)
	}

	if _, err := s.DeletePasskey(ctx, "alice", bobs.ID); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("deleting another account's passkey = %v; want ErrPasskeyNotFound", err)
	}
	if _, err := s.DeletePasskey(ctx, "bob", bobs.ID); !errors.Is(err, auth.ErrLastPasskey) {
		t.Errorf("deleting bob's last passkey = %v; want ErrLastPasskey", err)
	}
	epoch, err := s.DeletePasskey(ctx, "alice", second.ID)
	if err != nil || epoch != 2 {
		t.Fatalf("deleting one of two = epoch %d, %v; want 2", epoch, err)
	}
	if list, _ := s.ListPasskeys(ctx, "alice"); len(list) != 1 || list[0].ID != first.ID {
		t.Errorf("after delete: %+v; want only the first passkey", list)
	}
	if _, err := s.DeletePasskey(ctx, "alice", first.ID); !errors.Is(err, auth.ErrLastPasskey) {
		t.Errorf("deleting the now-last passkey = %v; want ErrLastPasskey", err)
	}
	if e, _ := s.SessionEpoch(ctx, "alice"); e != 2 {
		t.Errorf("refused deletes changed the epoch to %d; want 2", e)
	}
}

// An own change from a session whose epoch is not the account's is refused
// with ErrSessionRevoked and changes nothing, as in PostgreSQL.
func TestStore_OwnChangesRefuseEndedSessions(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	s := NewStore(users)
	cred := func(b byte) auth.PasskeyCredential {
		return auth.PasskeyCredential{UserID: "alice", CredentialID: filled(b), PublicKey: []byte{1}, Name: "Laptop"}
	}

	if _, _, err := s.AddOwnPasskey(ctx, cred(1), "sid", 1); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("add from a session at another epoch = %v; want ErrSessionRevoked", err)
	}
	first, epoch, err := s.AddOwnPasskey(ctx, cred(1), "sid", 0)
	if err != nil || epoch != 1 {
		t.Fatalf("first own add = %d, %v; want epoch 1", epoch, err)
	}
	second, _, err := s.AddOwnPasskey(ctx, cred(2), "sid", 1)
	if err != nil {
		t.Fatalf("second own add: %v", err)
	}
	if _, err := s.DeleteOwnPasskey(ctx, "alice", second.ID, "sid", 0); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("removal from an ended session = %v; want ErrSessionRevoked", err)
	}
	if list, _ := s.ListPasskeys(ctx, "alice"); len(list) != 2 {
		t.Fatalf("passkeys after refused changes = %d; want 2", len(list))
	}
	if epoch, err := s.DeleteOwnPasskey(ctx, "alice", second.ID, "sid", 1); err != nil || epoch != 2 {
		t.Fatalf("own removal = %d, %v; want epoch 2", epoch, err)
	}
	if list, _ := s.ListPasskeys(ctx, "alice"); len(list) != 1 || list[0].ID != first.ID {
		t.Errorf("after the removal: %+v; want only the first passkey", list)
	}
}

// Users keeps the PostgreSQL password rules: no password beside passkeys,
// and a reset that removes them ends the account's sessions.
func TestStore_UsersPasswordRules(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	newUser(t, users, "bob")
	s := NewStore(users)
	addPasskey(t, s, "alice", 1)
	addPasskey(t, s, "alice", 2)
	rules := s.Users()

	if err := rules.UpdatePassword(ctx, "alice", "phc-new"); !errors.Is(err, auth.ErrHasPasskeys) {
		t.Errorf("password beside passkeys = %v; want ErrHasPasskeys", err)
	}
	if rec, _ := users.GetByID(ctx, "alice"); rec.PasswordPHC != nil {
		t.Error("a refused password was stored")
	}
	if err := rules.UpdatePassword(ctx, "bob", "phc-bob"); err != nil {
		t.Errorf("password for an account without passkeys = %v", err)
	}
	if n, err := rules.ResetPasswordRemovingPasskeys(ctx, "bob", "phc-bob2"); err != nil || n != 0 {
		t.Errorf("reset without passkeys = %d, %v; want 0", n, err)
	}
	if e, _ := s.SessionEpoch(ctx, "bob"); e != 0 {
		t.Errorf("bob's epoch = %d; want 0: nothing was removed", e)
	}

	before, _ := s.SessionEpoch(ctx, "alice")
	n, err := rules.ResetPasswordRemovingPasskeys(ctx, "alice", "phc-reset")
	if err != nil || n != 2 {
		t.Fatalf("reset = %d, %v; want 2 removed", n, err)
	}
	if list, _ := s.ListPasskeys(ctx, "alice"); len(list) != 0 {
		t.Errorf("passkeys after reset = %d; want 0", len(list))
	}
	if rec, _ := users.GetByID(ctx, "alice"); rec.PasswordPHC == nil || *rec.PasswordPHC != "phc-reset" {
		t.Errorf("password after reset = %v; want phc-reset", rec.PasswordPHC)
	}
	if e, _ := s.SessionEpoch(ctx, "alice"); e != before+1 {
		t.Errorf("epoch after reset = %d; want %d", e, before+1)
	}
	// A password sign-in reads the epoch with the hash, as in PostgreSQL.
	if rec, err := rules.GetByUsername(ctx, "alice"); err != nil || rec.SessionEpoch != before+1 {
		t.Errorf("GetByUsername = %v, %v; want epoch %d", rec, err, before+1)
	}
	if _, err := rules.GetByUsername(ctx, "ghost"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("GetByUsername of a missing account = %v; want ErrUserNotFound", err)
	}
	if _, err := rules.ResetPasswordRemovingPasskeys(ctx, "ghost", "phc"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("reset of a missing account = %v; want ErrUserNotFound", err)
	}
}

func linkHash(b byte) []byte { return filled(b) }

// Enrollment links keep the PostgreSQL rules: issuing supersedes the
// account's earlier link and no one else's, links expire, a redemption is
// one use, and a redemption whose passkey cannot be stored leaves the link
// usable.
func TestStore_EnrollmentLinks(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	newUser(t, users, "bob")
	s := NewStore(users)
	enroll := auth.LinkPurposeEnroll

	for name, call := range map[string]func() error{
		"short hash":      func() error { _, err := s.IssueEnrollmentLink(ctx, "alice", []byte{1}, enroll, "admin"); return err },
		"unknown purpose": func() error { _, err := s.IssueEnrollmentLink(ctx, "alice", linkHash(9), "other", "admin"); return err },
		"no issuer":       func() error { _, err := s.IssueEnrollmentLink(ctx, "alice", linkHash(9), enroll, ""); return err },
		"unknown account": func() error { _, err := s.IssueEnrollmentLink(ctx, "ghost", linkHash(9), enroll, "admin"); return err },
	} {
		if call() == nil {
			t.Errorf("%s: issued; want an error", name)
		}
	}
	if _, err := s.ActiveEnrollmentLink(ctx, linkHash(9)); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("a refused issue stored a link: %v", err)
	}

	for _, issue := range []struct {
		user string
		hash byte
	}{{"alice", 1}, {"bob", 2}, {"alice", 3}} {
		if _, err := s.IssueEnrollmentLink(ctx, issue.user, linkHash(issue.hash), enroll, "admin"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ActiveEnrollmentLink(ctx, linkHash(1)); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("superseded link = %v; want ErrEnrollmentLinkInvalid", err)
	}
	for _, h := range []byte{2, 3} {
		if l, err := s.ActiveEnrollmentLink(ctx, linkHash(h)); err != nil || l.ExpiresAt.Sub(l.CreatedAt) != auth.EnrollLinkTTL {
			t.Errorf("link %d = %+v, %v; want active for the enroll TTL", h, l, err)
		}
	}

	// A passkey that cannot be stored leaves the link usable.
	addPasskey(t, s, "bob", 7)
	dup := auth.PasskeyCredential{CredentialID: filled(7), PublicKey: []byte{1}, Name: "Dup"}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, linkHash(3), dup); !errors.Is(err, auth.ErrDuplicatePasskey) {
		t.Fatalf("redeeming with a duplicate passkey = %v; want ErrDuplicatePasskey", err)
	}
	if _, err := s.ActiveEnrollmentLink(ctx, linkHash(3)); err != nil {
		t.Errorf("link after a failed redemption = %v; want it still active", err)
	}
	cred := auth.PasskeyCredential{UserID: "bob", CredentialID: filled(8), PublicKey: []byte{1}, Name: "Laptop"}
	stored, link, epoch, err := s.RedeemEnrollmentLink(ctx, linkHash(3), cred)
	if err != nil || stored.UserID != "alice" || link.UserID != "alice" || epoch != 1 {
		t.Fatalf("redeem = %+v, %+v, %d, %v; want alice's passkey, from the link, at epoch 1", stored, link, epoch, err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, linkHash(3), auth.PasskeyCredential{CredentialID: filled(10), PublicKey: []byte{1}, Name: "Again"}); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("second redemption = %v; want ErrEnrollmentLinkInvalid", err)
	}

	// Links expire.
	s.Now = func() time.Time { return time.Now().Add(auth.EnrollLinkTTL + time.Minute) }
	if _, err := s.ActiveEnrollmentLink(ctx, linkHash(2)); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("expired link = %v; want ErrEnrollmentLinkInvalid", err)
	}
	if _, _, _, err := s.RedeemEnrollmentLink(ctx, linkHash(2), auth.PasskeyCredential{CredentialID: filled(11), PublicKey: []byte{1}, Name: "Late"}); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("redeeming an expired link = %v; want ErrEnrollmentLinkInvalid", err)
	}
	if list, _ := s.ListPasskeys(ctx, "bob"); len(list) != 1 {
		t.Errorf("bob's passkeys = %d; want only the one added directly", len(list))
	}
}

// AddOwnPasskey refuses a session whose epoch the account has moved past, as
// the PostgreSQL store does: an admin revoke-all ends the session, and a
// registration it still had in flight must not re-mint it.
func TestStore_AddOwnPasskeyFencedOnSessionEpoch(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	newUser(t, users, "alice")
	s := NewStore(users)

	_, session, err := s.AddOwnPasskey(ctx, auth.PasskeyCredential{
		UserID: "alice", CredentialID: filled(1), PublicKey: []byte{1}, Name: "Laptop",
	}, "sid", 0)
	if err != nil || session != 1 {
		t.Fatalf("AddOwnPasskey at the current epoch = %d, %v; want 1, nil", session, err)
	}
	if _, err := s.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: "alice"}); err != nil {
		t.Fatalf("revoking all: %v", err)
	}
	if _, _, err := s.AddOwnPasskey(ctx, auth.PasskeyCredential{
		UserID: "alice", CredentialID: filled(2), PublicKey: []byte{1}, Name: "Phone",
	}, "sid", session); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("add from the revoked session = %v; want ErrSessionRevoked", err)
	}
	if list, _ := s.ListPasskeys(ctx, "alice"); len(list) != 0 {
		t.Errorf("passkeys after the refused add = %d; want 0", len(list))
	}
	if e, _ := s.SessionEpoch(ctx, "alice"); e != session+1 {
		t.Errorf("epoch after the refused add = %d; want %d (the revoke's), unchanged", e, session+1)
	}
}

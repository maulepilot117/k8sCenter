package passkeytest

import (
	"context"
	"errors"
	"testing"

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

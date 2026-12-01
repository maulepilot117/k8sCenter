package store

// users_test.go - local_users persistence. Env-gated through testDB; every
// row is keyed by testOwnerID(t) per the isolation contract in testdb_test.go.

import (
	"errors"
	"testing"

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

package auth

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func testProvider() *LocalProvider {
	return NewLocalProvider(NewMemoryUserStore(), testLogger())
}

func TestLocalProvider_CreateAndAuthenticate(t *testing.T) {
	p := testProvider()

	user, err := p.CreateUser(context.Background(), "admin", "password123", []string{"admin"}, nil)
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}
	if user.Username != "admin" {
		t.Errorf("expected username admin, got %s", user.Username)
	}
	if user.KubernetesUsername != "admin" {
		t.Errorf("expected k8s username admin, got %s", user.KubernetesUsername)
	}

	authed, err := p.Authenticate(context.Background(), Credentials{
		Username: "admin",
		Password: "password123",
	})
	if err != nil {
		t.Fatalf("Authenticate failed: %v", err)
	}
	if authed.Username != "admin" {
		t.Errorf("expected username admin, got %s", authed.Username)
	}
	if authed.ID != user.ID {
		t.Errorf("expected same user ID")
	}
}

// A password sign-in's user carries the session epoch the store read with
// the hash, so the new session starts at it rather than at one read later
// (passkey plan KTD6).
func TestLocalProvider_AuthenticateCarriesStoredEpoch(t *testing.T) {
	store := NewMemoryUserStore()
	p := NewLocalProvider(store, testLogger())
	rec, err := p.hashAndBuild(context.Background(), "admin", "password123", []string{"admin"})
	if err != nil {
		t.Fatalf("hashAndBuild: %v", err)
	}
	rec.SessionEpoch = 7
	if err := store.Create(context.Background(), *rec); err != nil {
		t.Fatalf("Create: %v", err)
	}

	user, err := p.Authenticate(context.Background(), Credentials{Username: "admin", Password: "password123"})
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if user.SessionEpoch != 7 {
		t.Errorf("SessionEpoch = %d, want 7", user.SessionEpoch)
	}
}

func TestLocalProvider_WrongPassword(t *testing.T) {
	p := testProvider()
	p.CreateUser(context.Background(), "admin", "password123", []string{"admin"}, nil)

	_, err := p.Authenticate(context.Background(), Credentials{
		Username: "admin",
		Password: "wrongpass",
	})
	if err == nil {
		t.Fatal("expected error for wrong password")
	}
}

func TestLocalProvider_UnknownUser(t *testing.T) {
	p := testProvider()

	_, err := p.Authenticate(context.Background(), Credentials{
		Username: "nobody",
		Password: "password123",
	})
	if err == nil {
		t.Fatal("expected error for unknown user")
	}
}

func TestLocalProvider_DuplicateUser(t *testing.T) {
	p := testProvider()
	p.CreateUser(context.Background(), "admin", "password123", []string{"admin"}, nil)

	_, err := p.CreateUser(context.Background(), "admin", "otherpass", []string{"admin"}, nil)
	if err == nil {
		t.Fatal("expected error for duplicate user")
	}
}

func TestLocalProvider_UserCount(t *testing.T) {
	p := testProvider()

	if p.UserCount() != 0 {
		t.Errorf("expected 0 users, got %d", p.UserCount())
	}

	p.CreateUser(context.Background(), "user1", "password123", []string{"viewer"}, nil)
	if p.UserCount() != 1 {
		t.Errorf("expected 1 user, got %d", p.UserCount())
	}

	p.CreateUser(context.Background(), "user2", "password123", []string{"viewer"}, nil)
	if p.UserCount() != 2 {
		t.Errorf("expected 2 users, got %d", p.UserCount())
	}
}

func TestLocalProvider_GetUserByID(t *testing.T) {
	p := testProvider()
	created, _ := p.CreateUser(context.Background(), "admin", "password123", []string{"admin"}, nil)

	found, err := p.GetUserByID(created.ID)
	if err != nil {
		t.Fatalf("GetUserByID failed: %v", err)
	}
	if found.Username != "admin" {
		t.Errorf("expected username admin, got %s", found.Username)
	}

	_, err = p.GetUserByID("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent ID")
	}
}

func TestLocalProvider_Type(t *testing.T) {
	p := testProvider()
	if p.Type() != "local" {
		t.Errorf("expected type 'local', got %s", p.Type())
	}
}

func TestLocalProvider_CreateFirstUser(t *testing.T) {
	p := testProvider()

	user, err := p.CreateFirstUser(context.Background(), "admin", "password123", []string{"admin"})
	if err != nil {
		t.Fatalf("CreateFirstUser failed: %v", err)
	}
	if user.Username != "admin" {
		t.Errorf("expected username admin, got %s", user.Username)
	}

	_, err = p.CreateFirstUser(context.Background(), "admin2", "password456", []string{"admin"})
	if err != ErrSetupCompleted {
		t.Errorf("expected ErrSetupCompleted, got %v", err)
	}
}

// An account with no password (passkey-only or awaiting enrollment) and one
// whose stored hash cannot be read both refuse every password with the same
// error as a wrong one, and spend comparable Argon2id work, so neither the
// error nor the timing tells them apart from a wrong password (R5).
func TestLocalProvider_UnusablePasswordFailsLikeWrongPassword(t *testing.T) {
	store := NewMemoryUserStore()
	p := NewLocalProvider(store, testLogger())
	ctx := context.Background()
	if _, err := p.CreateUser(ctx, "pw", "password123", nil, nil); err != nil {
		t.Fatal(err)
	}
	sentinel := "!locked:passkey-only-account-rolled-back"
	for _, u := range []UserRecord{
		{ID: "id-nopw", Username: "nopw", K8sUsername: "nopw"},
		{ID: "id-locked", Username: "locked", K8sUsername: "locked", PasswordPHC: &sentinel},
	} {
		if err := store.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// fastest returns the quickest of three attempts, so one slow run on a
	// busy machine cannot make a cheap path look expensive.
	fastest := func(username string) time.Duration {
		best := time.Duration(1<<63 - 1)
		for range 3 {
			start := time.Now()
			_, err := p.Authenticate(ctx, Credentials{Username: username, Password: "password123x"})
			if !errors.Is(err, ErrInvalidCredentials) {
				t.Fatalf("Authenticate(%s) = %v, want ErrInvalidCredentials", username, err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	wrong := fastest("pw")
	for _, username := range []string{"nopw", "locked", "nobody"} {
		// An Argon2id pass takes tens of milliseconds; skipping it takes
		// microseconds. A quarter of the wrong-password time separates the
		// two by orders of magnitude without being sensitive to noise.
		if got := fastest(username); got < wrong/4 {
			t.Errorf("Authenticate(%s) took %v against %v for a wrong password: the dummy hash was skipped", username, got, wrong)
		}
	}
	if _, err := p.Authenticate(ctx, Credentials{Username: "nopw", Password: ""}); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("empty password on a passwordless account = %v, want ErrInvalidCredentials", err)
	}
}

// Setting a password on a passwordless account makes it a password account.
func TestLocalProvider_UpdatePasswordOnPasswordlessAccount(t *testing.T) {
	store := NewMemoryUserStore()
	p := NewLocalProvider(store, testLogger())
	ctx := context.Background()
	if err := store.Create(ctx, UserRecord{ID: "id-nopw", Username: "nopw", K8sUsername: "nopw"}); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdatePassword(ctx, "id-nopw", "password123"); err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}
	if _, err := p.Authenticate(ctx, Credentials{Username: "nopw", Password: "password123"}); err != nil {
		t.Errorf("signing in after setting a password: %v", err)
	}
}

// A user created without a password has none stored, cannot sign in with
// any password, and takes the same identity overrides and duplicate check
// as CreateUser.
func TestLocalProvider_CreateUserWithoutPassword(t *testing.T) {
	ctx := context.Background()
	p := testProvider()
	user, err := p.CreateUserWithoutPassword(ctx, "carol", []string{"viewer"}, &CreateUserOpts{K8sUsername: "carol@corp", K8sGroups: []string{"team-a"}})
	if err != nil {
		t.Fatalf("CreateUserWithoutPassword: %v", err)
	}
	if user.ID == "" || user.Username != "carol" || user.KubernetesUsername != "carol@corp" ||
		len(user.KubernetesGroups) != 1 || user.KubernetesGroups[0] != "team-a" || len(user.Roles) != 1 || user.Roles[0] != "viewer" {
		t.Errorf("user = %+v; want carol as carol@corp in team-a, a viewer", user)
	}
	rec, err := p.Store().GetByID(ctx, user.ID)
	if err != nil || rec.PasswordPHC != nil {
		t.Fatalf("stored record = %+v, %v; want no password", rec, err)
	}
	for _, password := range []string{"", "password123"} {
		if _, err := p.Authenticate(ctx, Credentials{Username: "carol", Password: password}); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("sign-in with %q = %v; want ErrInvalidCredentials", password, err)
		}
	}
	if _, err := p.CreateUserWithoutPassword(ctx, "carol", nil, nil); !errors.Is(err, ErrDuplicateUser) {
		t.Errorf("duplicate = %v; want ErrDuplicateUser", err)
	}
	plain, err := p.CreateUserWithoutPassword(ctx, "dave", nil, nil)
	if err != nil || plain.KubernetesUsername != "dave" || len(plain.KubernetesGroups) != 1 || plain.KubernetesGroups[0] != "k8scenter:users" {
		t.Errorf("without overrides = %+v, %v; want the default identity", plain, err)
	}
}

// The first admin can be created without a password, once only, and then
// cannot sign in with any password.
func TestLocalProvider_CreateFirstUserWithoutPassword(t *testing.T) {
	ctx := context.Background()
	p := testProvider()
	user, err := p.CreateFirstUserWithoutPassword(ctx, "root", []string{"admin"})
	if err != nil || user.Username != "root" || len(user.Roles) != 1 || user.Roles[0] != "admin" {
		t.Fatalf("first admin = %+v, %v; want root, an admin", user, err)
	}
	if rec, err := p.Store().GetByID(ctx, user.ID); err != nil || rec.PasswordPHC != nil {
		t.Errorf("stored = %+v, %v; want no password", rec, err)
	}
	if _, err := p.Authenticate(ctx, Credentials{Username: "root", Password: ""}); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("sign-in with no password = %v; want ErrInvalidCredentials", err)
	}
	if _, err := p.CreateFirstUserWithoutPassword(ctx, "second", []string{"admin"}); !errors.Is(err, ErrSetupCompleted) {
		t.Errorf("second first admin = %v; want ErrSetupCompleted", err)
	}
	if _, err := p.CreateFirstUser(ctx, "third", "password1234", []string{"admin"}); !errors.Is(err, ErrSetupCompleted) {
		t.Errorf("a password admin after it = %v; want ErrSetupCompleted", err)
	}
}

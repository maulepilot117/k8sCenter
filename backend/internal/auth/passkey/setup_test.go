package passkey

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

// setupFixture is a service over an install with no accounts yet.
type setupFixture struct {
	svc    *Service
	store  *passkeytest.Store
	users  *auth.MemoryUserStore
	local  *auth.LocalProvider
	signer *passkeytest.Authenticator
	// created counts createAdmin calls.
	created int
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	users := auth.NewMemoryUserStore()
	store := passkeytest.NewStore(users)
	svc, err := New(Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, store, users)
	if err != nil {
		t.Fatal(err)
	}
	return &setupFixture{svc: svc, store: store, users: users, local: auth.NewLocalProvider(users, slog.New(slog.DiscardHandler)),
		signer: passkeytest.NewAuthenticator(t, testRPID, testOrigin)}
}

// createAdmin creates the first admin without a password, as setup does.
func (f *setupFixture) createAdmin(ctx context.Context, username string) (string, error) {
	f.created++
	u, err := f.local.CreateFirstUserWithoutPassword(ctx, username, []string{"admin"})
	if err != nil {
		return "", err
	}
	return u.ID, nil
}

// begin starts a setup registration for username and returns the ceremony
// id and the signer's response to it.
func (f *setupFixture) begin(t *testing.T, username string) (string, []byte) {
	t.Helper()
	creation, id, err := f.svc.BeginSetupRegistration(context.Background(), username)
	if err != nil {
		t.Fatalf("BeginSetupRegistration: %v", err)
	}
	if creation.Response.User.Name != username {
		t.Errorf("the passkey is registered under %q; want %q", creation.Response.User.Name, username)
	}
	if sel := creation.Response.AuthenticatorSelection; sel.ResidentKey != protocol.ResidentKeyRequirementRequired {
		t.Errorf("resident key = %q; want required, so the passkey signs in without a username", sel.ResidentKey)
	}
	return id, f.signer.Create(t, creation)
}

// Covers R13 and KTD19 in the service: the first admin is created only
// once their passkey verifies, with no password, holding that passkey, and
// signs in with it.
func TestSetupRegistration_CreatesAdmin(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	id, response := f.begin(t, "root")
	if n, _ := f.users.Count(ctx); n != 0 {
		t.Fatalf("begin created %d accounts; want none", n)
	}

	cred, err := f.svc.FinishSetupRegistration(ctx, id, response, "Laptop", f.createAdmin)
	if err != nil {
		t.Fatalf("FinishSetupRegistration: %v", err)
	}
	rec, err := f.users.GetByID(ctx, cred.UserID)
	if err != nil || rec.Username != "root" || rec.PasswordPHC != nil || len(rec.Roles) != 1 || rec.Roles[0] != "admin" {
		t.Fatalf("admin = %+v, %v; want root, an admin with no password", rec, err)
	}
	if list, _ := f.store.ListPasskeys(ctx, cred.UserID); len(list) != 1 || list[0].Name != "Laptop" {
		t.Errorf("passkeys = %+v; want Laptop", list)
	}
	if owner, err := f.store.UserIDByHandle(ctx, f.signer.UserHandle); err != nil || owner != cred.UserID {
		t.Errorf("the passkey's user handle maps to %q, %v; want the new admin", owner, err)
	}
	assertion, loginID, err := f.svc.BeginLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := f.svc.FinishLogin(ctx, loginID, f.signer.Get(t, assertion)); err != nil || res.UserID != cred.UserID {
		t.Errorf("sign-in with the setup passkey = %+v, %v; want the new admin", res, err)
	}
}

// Once an account exists, setup creates nothing and stores no passkey.
func TestSetupRegistration_SetupCompleted(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()
	id, response := f.begin(t, "root")
	if _, err := f.local.CreateFirstUser(ctx, "earlier", "password1234", []string{"admin"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.FinishSetupRegistration(ctx, id, response, "Laptop", f.createAdmin); !errors.Is(err, auth.ErrSetupCompleted) {
		t.Errorf("finish after setup = %v; want ErrSetupCompleted", err)
	}
	if n, _ := f.users.Count(ctx); n != 1 {
		t.Errorf("accounts = %d; want only the earlier one", n)
	}
	if _, err := f.store.UserIDByHandle(ctx, f.signer.UserHandle); err == nil {
		t.Error("the refused passkey's handle was stored")
	}
}

// Only a setup ceremony finishes setup, and a setup ceremony finishes
// nothing else. A response that does not verify, or a bad name, creates no
// account; a bad name leaves the ceremony usable.
func TestSetupRegistration_CeremonyChecks(t *testing.T) {
	f := newSetupFixture(t)
	ctx := context.Background()

	if _, _, err := f.svc.BeginSetupRegistration(ctx, ""); err == nil {
		t.Error("began a setup registration with no username")
	}
	for name, finish := range map[string]func(id string, response []byte) error{
		"FinishRegistration": func(id string, r []byte) error {
			_, _, err := f.svc.FinishRegistration(ctx, id, r, "Laptop")
			return err
		},
		"FinishOwnRegistration": func(id string, r []byte) error {
			_, _, err := f.svc.FinishOwnRegistration(ctx, id, "", "", 0, r, "Laptop")
			return err
		},
	} {
		id, response := f.begin(t, "root")
		if err := finish(id, response); !errors.Is(err, ErrVerification) {
			t.Errorf("%s on a setup ceremony = %v; want ErrVerification", name, err)
		}
	}

	if err := f.users.Create(ctx, auth.UserRecord{ID: "u1", Username: "alice"}); err != nil {
		t.Fatal(err)
	}
	creation, bound, err := f.svc.BeginRegistration(ctx, "u1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.FinishSetupRegistration(ctx, bound, f.signer.Create(t, creation), "Laptop", f.createAdmin); !errors.Is(err, ErrVerification) {
		t.Errorf("a ceremony begun for an account = %v; want ErrVerification", err)
	}
	if err := f.users.Delete(ctx, "u1"); err != nil {
		t.Fatal(err)
	}

	id, _ := f.begin(t, "root")
	if _, err := f.svc.FinishSetupRegistration(ctx, id, []byte(`{"id":"x"}`), "Laptop", f.createAdmin); !errors.Is(err, ErrVerification) {
		t.Errorf("a response that does not parse = %v; want ErrVerification", err)
	}
	f.signer.Origin = "https://evil.example"
	id, forged := f.begin(t, "root")
	f.signer.Origin = testOrigin
	if _, err := f.svc.FinishSetupRegistration(ctx, id, forged, "Laptop", f.createAdmin); !errors.Is(err, ErrVerification) {
		t.Errorf("a response from another origin = %v; want ErrVerification", err)
	}

	id, response := f.begin(t, "root")
	if _, err := f.svc.FinishSetupRegistration(ctx, id, response, " ", f.createAdmin); !errors.Is(err, auth.ErrPasskeyNameInvalid) {
		t.Errorf("blank name = %v; want ErrPasskeyNameInvalid", err)
	}
	if f.created != 0 {
		t.Errorf("createAdmin ran %d times for refused finishes; want 0", f.created)
	}
	if _, err := f.svc.FinishSetupRegistration(ctx, id, response, "Laptop", f.createAdmin); err != nil {
		t.Errorf("the same ceremony after a bad name: %v", err)
	}
}

// failingAdd is a store that cannot store a passkey.
type failingAdd struct{ *passkeytest.Store }

func (failingAdd) AddPasskey(context.Context, auth.PasskeyCredential) (auth.PasskeyCredential, int64, error) {
	return auth.PasskeyCredential{}, 0, errors.New("database unavailable")
}

// When the passkey cannot be stored, or the new account turns out to hold
// another user handle, the account is removed again so setup can be
// retried, and the error is returned.
func TestSetupRegistration_UndoesAdminWhenPasskeyFails(t *testing.T) {
	ctx := context.Background()
	f := newSetupFixture(t)
	svc, err := New(Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, failingAdd{f.store}, f.users)
	if err != nil {
		t.Fatal(err)
	}
	creation, id, err := svc.BeginSetupRegistration(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FinishSetupRegistration(ctx, id, f.signer.Create(t, creation), "Laptop", f.createAdmin); err == nil || err.Error() != "database unavailable" {
		t.Errorf("finish with a failing store = %v; want its error", err)
	}
	if n, _ := f.users.Count(ctx); n != 0 || f.created != 1 {
		t.Errorf("accounts = %d after %d creations; want the admin removed again", n, f.created)
	}

	// An account that already has a handle is not given the passkey.
	id, response := f.begin(t, "root")
	other := func(ctx context.Context, username string) (string, error) {
		u, err := f.local.CreateFirstUserWithoutPassword(ctx, username, []string{"admin"})
		if err != nil {
			return "", err
		}
		_, err = f.store.EnsureUserHandle(ctx, u.ID, make([]byte, UserHandleLen))
		return u.ID, err
	}
	if _, err := f.svc.FinishSetupRegistration(ctx, id, response, "Laptop", other); err == nil {
		t.Error("stored a passkey on an account with another user handle")
	}
	if n, _ := f.users.Count(ctx); n != 0 {
		t.Errorf("accounts = %d; want the admin removed again", n)
	}

	// After both failures setup still works.
	id, response = f.begin(t, "root")
	if _, err := f.svc.FinishSetupRegistration(ctx, id, response, "Laptop", f.createAdmin); err != nil {
		t.Errorf("setup after failed attempts: %v", err)
	}
}

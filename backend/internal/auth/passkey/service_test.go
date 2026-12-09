package passkey

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

const (
	testRPID   = "localhost"
	testOrigin = "http://localhost:5173"
)

type fixture struct {
	svc    *Service
	store  *passkeytest.Store
	users  *auth.MemoryUserStore
	userID string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	users := auth.NewMemoryUserStore()
	ctx := context.Background()
	if err := users.Create(ctx, auth.UserRecord{ID: "u1", Username: "alice", K8sUsername: "alice"}); err != nil {
		t.Fatal(err)
	}
	if err := users.Create(ctx, auth.UserRecord{ID: "u2", Username: "bob", K8sUsername: "bob"}); err != nil {
		t.Fatal(err)
	}
	store := passkeytest.NewStore(users)
	svc, err := New(Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, store, users)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &fixture{svc: svc, store: store, users: users, userID: "u1"}
}

// register runs a full registration for userID with authenticator a.
func (f *fixture) register(t *testing.T, userID string, a *passkeytest.Authenticator) auth.PasskeyCredential {
	t.Helper()
	ctx := context.Background()
	creation, ceremony, err := f.svc.BeginRegistration(ctx, userID, nil)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, a.Create(t, creation), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	return cred
}

func TestRegistrationStoresCredential(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	copy(a.AAGUID, []byte{0xea, 0x9b, 0x8d, 0x66, 0x4d, 0x01, 0x1d, 0x21, 0x3c, 0xe4, 0xb6, 0xb4, 0x8c, 0xb5, 0x75, 0xd4})

	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	opts := creation.Response
	if opts.AuthenticatorSelection.ResidentKey != "required" || opts.AuthenticatorSelection.UserVerification != "required" {
		t.Errorf("authenticator selection = %+v; want a required resident key and user verification", opts.AuthenticatorSelection)
	}
	if opts.RelyingParty.ID != testRPID {
		t.Errorf("RP ID = %q, want %q", opts.RelyingParty.ID, testRPID)
	}

	cred, epoch, err := f.svc.FinishRegistration(ctx, ceremony, a.Create(t, creation), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if cred.UserID != f.userID || string(cred.CredentialID) != string(a.CredID) || cred.Name != "Laptop" {
		t.Errorf("stored credential = %+v", cred)
	}
	if !cred.BackupEligible || !cred.BackupState || !cred.UserVerified {
		t.Errorf("flags = BE %v BS %v UV %v; want all true", cred.BackupEligible, cred.BackupState, cred.UserVerified)
	}
	if string(cred.AAGUID) != string(a.AAGUID) || cred.RPID != testRPID {
		t.Errorf("AAGUID = %x, RP ID = %q", cred.AAGUID, cred.RPID)
	}
	if epoch != 1 {
		t.Errorf("epoch after the first passkey = %d, want 1", epoch)
	}

	// The second registration excludes the first passkey.
	again, _, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ex := again.Response.CredentialExcludeList; len(ex) != 1 || string(ex[0].CredentialID) != string(a.CredID) {
		t.Errorf("exclude list = %+v; want the existing passkey", ex)
	}
}

func TestRegistrationReplayAndBadInput(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp := a.Create(t, creation)

	// A bad name is refused before the ceremony is used up.
	if _, _, err := f.svc.FinishRegistration(ctx, ceremony, resp, ""); !errors.Is(err, auth.ErrPasskeyNameInvalid) {
		t.Fatalf("empty name = %v, want ErrPasskeyNameInvalid", err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, ceremony, resp, "Laptop"); err != nil {
		t.Fatalf("finishing after a refused name: %v", err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, ceremony, resp, "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("replayed registration = %v, want ErrVerification", err)
	}

	_, second, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, second, []byte(`{"id":"x"}`), "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("malformed response = %v, want ErrVerification", err)
	}
}

// Under "none" attestation the browser reports the credential ID and the
// transports. A credential ID under 16 bytes is a failed verification, not a
// database constraint error, and transports keep only known values, once.
func TestRegistrationBrowserReportedFields(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	short := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	short.CredID = short.CredID[:MinCredentialIDLen-1]
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, ceremony, short.Create(t, creation), "Short"); !errors.Is(err, ErrVerification) {
		t.Errorf("credential ID of %d bytes = %v; want ErrVerification", len(short.CredID), err)
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 0 {
		t.Errorf("a refused registration stored %d passkeys", len(list))
	}

	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err = f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(a.Create(t, creation), &resp); err != nil {
		t.Fatal(err)
	}
	reported := []string{"usb", "carrier-pigeon", "usb", "internal"}
	for range 20 {
		reported = append(reported, "x")
	}
	resp["response"].(map[string]any)["transports"] = reported
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, passkeytest.MustJSON(t, resp), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if got := strings.Join(cred.Transports, ","); got != "usb,internal" {
		t.Errorf("stored transports = %q; want usb,internal", got)
	}
}

// A registration begun from an enrollment link redeems the link.
func TestRegistrationRedeemsLink(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	hash := make([]byte, 32)
	hash[0] = 7
	if _, err := f.store.IssueEnrollmentLink(ctx, f.userID, hash, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, hash)
	if err != nil {
		t.Fatal(err)
	}
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, a.Create(t, creation), "Phone")
	if err != nil {
		t.Fatalf("FinishRegistration via link: %v", err)
	}
	if cred.UserID != f.userID {
		t.Errorf("owner = %q, want %q", cred.UserID, f.userID)
	}
	if _, err := f.store.ActiveEnrollmentLink(ctx, hash); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("link after redemption = %v, want it used", err)
	}
}

func TestDiscoverableLogin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)
	b := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	f.register(t, "u2", b)

	assertion, ceremony, err := f.svc.BeginLogin(ctx)
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	if len(assertion.Response.AllowedCredentials) != 0 || assertion.Response.UserVerification != "required" {
		t.Errorf("assertion options = %+v; want discoverable with user verification required", assertion.Response)
	}
	a.Counter = 1
	res, err := f.svc.FinishLogin(ctx, ceremony, a.Get(t, assertion))
	if err != nil {
		t.Fatalf("FinishLogin: %v", err)
	}
	if res.UserID != f.userID || res.CloneWarning {
		t.Errorf("login result = %+v; want alice without a clone warning", res)
	}
	if use, ok := f.store.Use(a.CredID); !ok || use.SignCount != 1 {
		t.Errorf("recorded use = %+v, %v; want sign count 1", use, ok)
	}

	// The other account's passkey signs in as that account.
	assertion, ceremony, _ = f.svc.BeginLogin(ctx)
	if res, err := f.svc.FinishLogin(ctx, ceremony, b.Get(t, assertion)); err != nil || res.UserID != "u2" {
		t.Errorf("bob's login = %+v, %v", res, err)
	}
}

func TestLoginRejections(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	t.Run("wrong origin", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		evil := *a
		evil.Origin = "https://evil.example"
		if _, err := f.svc.FinishLogin(ctx, ceremony, evil.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("assertion from https://evil.example = %v, want ErrVerification", err)
		}
	})
	t.Run("wrong RP ID", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		other := *a
		other.RPID = "evil.example"
		if _, err := f.svc.FinishLogin(ctx, ceremony, other.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("assertion for another RP ID = %v, want ErrVerification", err)
		}
	})
	t.Run("unknown credential", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		stranger := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
		stranger.UserHandle = []byte("no-such-handle-0123456789")
		if _, err := f.svc.FinishLogin(ctx, ceremony, stranger.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("unregistered passkey = %v, want ErrVerification", err)
		}
	})
	t.Run("replayed ceremony", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		a.Counter++
		resp := a.Get(t, assertion)
		if _, err := f.svc.FinishLogin(ctx, ceremony, resp); err != nil {
			t.Fatalf("first finish: %v", err)
		}
		if _, err := f.svc.FinishLogin(ctx, ceremony, resp); !errors.Is(err, ErrVerification) {
			t.Errorf("replay = %v, want ErrVerification", err)
		}
	})
	t.Run("tampered signature", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		a.Counter++
		forged := *a
		forged.Key = passkeytest.NewAuthenticator(t, testRPID, testOrigin).Key
		if _, err := f.svc.FinishLogin(ctx, ceremony, forged.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("signature from another key = %v, want ErrVerification", err)
		}
	})
}

// A counter that goes backwards is rejected on a device-bound passkey and
// accepted with a warning on a synced one (KTD16).
func TestCounterRegression(t *testing.T) {
	for _, tc := range []struct {
		name        string
		synced      bool
		wantErr     error
		wantWarning bool
	}{
		{"device-bound passkey is rejected", false, ErrCloneDetected, true},
		{"synced passkey is accepted with a warning", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
			a.BackupEligible, a.BackupState = tc.synced, tc.synced
			a.Counter = 10
			f.register(t, f.userID, a)

			assertion, ceremony, _ := f.svc.BeginLogin(ctx)
			a.Counter = 5
			res, err := f.svc.FinishLogin(ctx, ceremony, a.Get(t, assertion))
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("FinishLogin = %v, want %v", err, tc.wantErr)
			}
			if res.CloneWarning != tc.wantWarning {
				t.Errorf("CloneWarning = %v, want %v", res.CloneWarning, tc.wantWarning)
			}
			_, recorded := f.store.Use(a.CredID)
			if recorded != (tc.wantErr == nil) {
				t.Errorf("use recorded = %v; a rejected assertion must not be written back", recorded)
			}
			if errors.Is(err, ErrCloneDetected) && !errors.Is(err, ErrVerification) {
				t.Error("ErrCloneDetected must also be an ErrVerification")
			}
		})
	}
}

func TestStepUp(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	assertion, ceremony, err := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
	if err != nil {
		t.Fatalf("BeginStepUp: %v", err)
	}
	if allowed := assertion.Response.AllowedCredentials; len(allowed) != 1 || string(allowed[0].CredentialID) != string(a.CredID) {
		t.Errorf("allowed credentials = %+v; want only the account's passkey", allowed)
	}
	a.Counter = 1
	if res, err := f.svc.FinishStepUp(ctx, ceremony, f.userID, "sid-1", a.Get(t, assertion)); err != nil || res.UserID != f.userID {
		t.Fatalf("FinishStepUp = %+v, %v", res, err)
	}

	// Finishing from another session or account is refused.
	for _, tc := range []struct{ name, user, session string }{
		{"another session", f.userID, "sid-2"},
		{"another account", "u2", "sid-1"},
	} {
		assertion, ceremony, _ := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
		a.Counter++
		if _, err := f.svc.FinishStepUp(ctx, ceremony, tc.user, tc.session, a.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("step-up finished from %s = %v, want ErrVerification", tc.name, err)
		}
	}

	if _, _, err := f.svc.BeginStepUp(ctx, "u2", "sid-9"); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("step-up for an account without passkeys = %v, want ErrPasskeyNotFound", err)
	}
}

// A step-up assertion that fails verification itself (wrong origin, or a
// signature from another key) is ErrVerification like every other failure.
func TestStepUpVerificationFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	evil := *a
	evil.Origin = "https://evil.example"
	forged := *a
	forged.Key = passkeytest.NewAuthenticator(t, testRPID, testOrigin).Key

	for name, signer := range map[string]*passkeytest.Authenticator{"wrong origin": &evil, "another key": &forged} {
		assertion, ceremony, err := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.FinishStepUp(ctx, ceremony, f.userID, "sid-1", signer.Get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("%s = %v, want ErrVerification", name, err)
		}
	}
}

// FinishOwnRegistration accepts only a ceremony begun for the same account
// without an enrollment link: another account's ceremony, or a link
// ceremony, is refused, spent, and leaves the link unredeemed.
func TestFinishOwnRegistration(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)

	creation, bobs, err := f.svc.BeginRegistration(ctx, "u2", nil)
	if err != nil {
		t.Fatal(err)
	}
	response := a.Create(t, creation)
	if _, _, err := f.svc.FinishOwnRegistration(ctx, bobs, f.userID, "s1", 0, response, "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("another account's ceremony = %v; want ErrVerification", err)
	}
	if _, _, err := f.svc.FinishOwnRegistration(ctx, bobs, "u2", "s1", 0, response, "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("the refused ceremony again = %v; want it spent", err)
	}

	hash := make([]byte, 32)
	hash[0] = 9
	if _, err := f.store.IssueEnrollmentLink(ctx, f.userID, hash, auth.LinkPurposeEnroll, "admin"); err != nil {
		t.Fatal(err)
	}
	creation, linked, err := f.svc.BeginRegistration(ctx, f.userID, hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishOwnRegistration(ctx, linked, f.userID, "s1", 0, a.Create(t, creation), "Laptop"); !errors.Is(err, ErrVerification) {
		t.Errorf("a link ceremony = %v; want ErrVerification", err)
	}
	if _, err := f.store.ActiveEnrollmentLink(ctx, hash); err != nil {
		t.Errorf("the link after a refused own registration = %v; want it still active", err)
	}

	epoch, err := f.store.SessionEpoch(ctx, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	creation, ended, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishOwnRegistration(ctx, ended, f.userID, "s1", epoch-1, a.Create(t, creation), "Laptop"); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("an ended session's own ceremony = %v; want ErrSessionRevoked", err)
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 0 {
		t.Errorf("an ended session stored %d passkeys; want 0", len(list))
	}

	creation, own, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	cred, session, err := f.svc.FinishOwnRegistration(ctx, own, f.userID, "s1", epoch, a.Create(t, creation), "Laptop")
	if err != nil || cred.UserID != f.userID || cred.Name != "Laptop" {
		t.Fatalf("own ceremony = %+v, %v; want Laptop on %s", cred, err, f.userID)
	}
	if list, _ := f.store.ListPasskeys(ctx, "u2"); len(list) != 0 {
		t.Errorf("bob holds %d passkeys; want 0", len(list))
	}

	// An admin revokes every passkey while another registration from the
	// same session is in flight: it finishes refused, storing nothing.
	creation, inFlight, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RevokePasskeys(ctx, auth.PasskeyRevocation{UserID: f.userID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishOwnRegistration(ctx, inFlight, f.userID, "s1", session, a.Create(t, creation), "Phone"); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("registration finishing after a revoke-all = %v; want ErrSessionRevoked", err)
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 0 {
		t.Errorf("passkeys after the refused registration = %d; want 0", len(list))
	}
}

// RenamePasskey and RemovePasskey act only on the account's own passkeys;
// removal returns the removed passkey and the moved epoch, never takes the
// last one, and refuses a session the account has moved past.
func TestRenameAndRemovePasskey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	laptop := f.register(t, f.userID, passkeytest.NewAuthenticator(t, testRPID, testOrigin))
	phone := f.register(t, f.userID, passkeytest.NewAuthenticator(t, testRPID, testOrigin))
	bobs := f.register(t, "u2", passkeytest.NewAuthenticator(t, testRPID, testOrigin))

	if err := f.svc.RenamePasskey(ctx, f.userID, phone.ID, "Phone"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := f.svc.RenamePasskey(ctx, f.userID, bobs.ID, "Mine"); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("renaming bob's passkey = %v; want ErrPasskeyNotFound", err)
	}
	before, _ := f.store.SessionEpoch(ctx, f.userID)
	if _, _, err := f.svc.RemovePasskey(ctx, f.userID, bobs.ID, "s1", before); !errors.Is(err, auth.ErrPasskeyNotFound) {
		t.Errorf("removing bob's passkey = %v; want ErrPasskeyNotFound", err)
	}
	if _, _, err := f.svc.RemovePasskey(ctx, f.userID, phone.ID, "s1", before-1); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("an ended session's removal = %v; want ErrSessionRevoked", err)
	}
	removed, epoch, err := f.svc.RemovePasskey(ctx, f.userID, phone.ID, "s1", before)
	if err != nil || removed.ID != phone.ID || removed.Name != "Phone" || epoch != before+1 {
		t.Fatalf("remove = %+v, epoch %d, %v; want Phone at epoch %d", removed, epoch, err, before+1)
	}
	if _, _, err := f.svc.RemovePasskey(ctx, f.userID, laptop.ID, "s1", epoch); !errors.Is(err, auth.ErrLastPasskey) {
		t.Errorf("removing the last passkey = %v; want ErrLastPasskey", err)
	}
	if list, _ := f.svc.Passkeys(ctx, "u2"); len(list) != 1 || list[0].Name != "Laptop" {
		t.Errorf("bob's passkeys = %+v; want his Laptop untouched", list)
	}
}

// staleList is a store whose passkey list is fixed: a list read before a
// concurrent change, or one that cannot be read.
type staleList struct {
	*passkeytest.Store
	list []auth.PasskeyCredential
	err  error
}

func (s staleList) ListPasskeys(context.Context, string) ([]auth.PasskeyCredential, error) {
	return s.list, s.err
}

// RemovePasskey removes only a passkey it read on the account, and reports
// a list it cannot read.
func TestRemovePasskey_ReadsBeforeDeleting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	laptop := f.register(t, f.userID, passkeytest.NewAuthenticator(t, testRPID, testOrigin))
	phone := f.register(t, f.userID, passkeytest.NewAuthenticator(t, testRPID, testOrigin))

	for name, store := range map[string]staleList{
		"stale list": {Store: f.store, list: []auth.PasskeyCredential{laptop}},
		"unreadable": {Store: f.store, err: errors.New("database unavailable")},
	} {
		svc, err := New(Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, store, f.users)
		if err != nil {
			t.Fatal(err)
		}
		epoch, _ := f.store.SessionEpoch(ctx, f.userID)
		_, _, err = svc.RemovePasskey(ctx, f.userID, phone.ID, "s1", epoch)
		want := error(auth.ErrPasskeyNotFound)
		if store.err != nil {
			want = store.err
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: remove = %v; want %v", name, err, want)
		}
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 2 {
		t.Errorf("passkeys = %d; want both kept", len(list))
	}
}

// With no hostname in force every ceremony is ErrNotConfigured. Saving one
// puts passkeys to work without a new service, and a passkey registered on
// it signs in; once the hostname changes, that passkey no longer verifies.
func TestServiceFollowsTheSavedHostname(t *testing.T) {
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	if err := users.Create(ctx, auth.UserRecord{ID: "u1", Username: "alice", K8sUsername: "alice"}); err != nil {
		t.Fatal(err)
	}
	hosts := NewHostnames(Config{DisplayName: "k8sCenter"}, &fakeHostnameStore{})
	svc := NewWithHostnames(hosts, passkeytest.NewStore(users), users)

	if _, _, err := svc.BeginLogin(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("BeginLogin before a hostname = %v; want ErrNotConfigured", err)
	}
	if _, _, err := svc.BeginRegistration(ctx, "u1", nil); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("BeginRegistration before a hostname = %v; want ErrNotConfigured", err)
	}
	if _, _, err := svc.BeginSetupRegistration(ctx, "admin"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("BeginSetupRegistration before a hostname = %v; want ErrNotConfigured", err)
	}
	if _, err := svc.AcceptedCredentials(ctx, "u1"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("AcceptedCredentials before a hostname = %v; want ErrNotConfigured", err)
	}

	if _, err := hosts.Save(ctx, testRPID, []string{testOrigin}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	a := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := svc.BeginRegistration(ctx, "u1", nil)
	if err != nil {
		t.Fatalf("BeginRegistration after a save: %v", err)
	}
	if creation.Response.RelyingParty.ID != testRPID {
		t.Errorf("RP ID = %q; want the saved hostname %q", creation.Response.RelyingParty.ID, testRPID)
	}
	cred, _, err := svc.FinishRegistration(ctx, ceremony, a.Create(t, creation), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if cred.RPID != testRPID {
		t.Errorf("stored RP ID = %q; want %q", cred.RPID, testRPID)
	}
	assertion, ceremony, err := svc.BeginLogin(ctx)
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	if res, err := svc.FinishLogin(ctx, ceremony, a.Get(t, assertion)); err != nil || res.UserID != "u1" {
		t.Fatalf("FinishLogin = %+v, %v; want u1", res, err)
	}

	// The browser keeps answering for the old hostname; the server now
	// expects the new one.
	if _, err := hosts.Save(ctx, "k8s.example.com", []string{"https://k8s.example.com"}); err != nil {
		t.Fatalf("Save of a new hostname: %v", err)
	}
	assertion, ceremony, err = svc.BeginLogin(ctx)
	if err != nil {
		t.Fatalf("BeginLogin after the change: %v", err)
	}
	if assertion.Response.RelyingPartyID != "k8s.example.com" {
		t.Errorf("RP ID after the change = %q; want k8s.example.com", assertion.Response.RelyingPartyID)
	}
	if _, err := svc.FinishLogin(ctx, ceremony, a.Get(t, assertion)); !errors.Is(err, ErrVerification) {
		t.Errorf("FinishLogin with a passkey for the old hostname = %v; want ErrVerification", err)
	}
}

// A failed verification's reason carries go-webauthn's debug information,
// which its Error method leaves out: here, the origin it expected and the
// one the browser reported. An error without it is reported as it is.
func TestVerificationReasonNamesTheFailedCheck(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := passkeytest.NewAuthenticator(t, testRPID, "https://elsewhere.example.com")
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.svc.FinishRegistration(ctx, ceremony, a.Create(t, creation), "Laptop")
	if !errors.Is(err, ErrVerification) {
		t.Fatalf("FinishRegistration from another origin = %v; want ErrVerification", err)
	}
	reason := VerificationReason(err)
	if !strings.HasPrefix(reason, err.Error()) || !strings.Contains(reason, testOrigin) || !strings.Contains(reason, "https://elsewhere.example.com") {
		t.Errorf("reason = %q; want %q followed by both origins", reason, err.Error())
	}
	if got := VerificationReason(ErrVerification); got != ErrVerification.Error() {
		t.Errorf("reason for a bare ErrVerification = %q; want %q", got, ErrVerification.Error())
	}
}

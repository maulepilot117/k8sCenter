package passkey

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

const (
	testRPID   = "localhost"
	testOrigin = "http://localhost:5173"
)

type fixture struct {
	svc    *Service
	store  *memStore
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
	store := newMemStore(users)
	svc, err := New(Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, store, users)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &fixture{svc: svc, store: store, users: users, userID: "u1"}
}

// register runs a full registration for userID with authenticator a.
func (f *fixture) register(t *testing.T, userID string, a *softAuthenticator) auth.PasskeyCredential {
	t.Helper()
	ctx := context.Background()
	creation, ceremony, err := f.svc.BeginRegistration(ctx, userID, nil)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, a.create(t, creation), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	return cred
}

func TestRegistrationStoresCredential(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	copy(a.aaguid, []byte{0xea, 0x9b, 0x8d, 0x66, 0x4d, 0x01, 0x1d, 0x21, 0x3c, 0xe4, 0xb6, 0xb4, 0x8c, 0xb5, 0x75, 0xd4})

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

	cred, epoch, err := f.svc.FinishRegistration(ctx, ceremony, a.create(t, creation), "Laptop")
	if err != nil {
		t.Fatalf("FinishRegistration: %v", err)
	}
	if cred.UserID != f.userID || string(cred.CredentialID) != string(a.credID) || cred.Name != "Laptop" {
		t.Errorf("stored credential = %+v", cred)
	}
	if !cred.BackupEligible || !cred.BackupState || !cred.UserVerified {
		t.Errorf("flags = BE %v BS %v UV %v; want all true", cred.BackupEligible, cred.BackupState, cred.UserVerified)
	}
	if string(cred.AAGUID) != string(a.aaguid) || cred.RPID != testRPID {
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
	if ex := again.Response.CredentialExcludeList; len(ex) != 1 || string(ex[0].CredentialID) != string(a.credID) {
		t.Errorf("exclude list = %+v; want the existing passkey", ex)
	}
}

func TestRegistrationReplayAndBadInput(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp := a.create(t, creation)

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

	short := newSoftAuthenticator(t, testRPID, testOrigin)
	short.credID = short.credID[:MinCredentialIDLen-1]
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, ceremony, short.create(t, creation), "Short"); !errors.Is(err, ErrVerification) {
		t.Errorf("credential ID of %d bytes = %v; want ErrVerification", len(short.credID), err)
	}
	if list, _ := f.store.ListPasskeys(ctx, f.userID); len(list) != 0 {
		t.Errorf("a refused registration stored %d passkeys", len(list))
	}

	a := newSoftAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err = f.svc.BeginRegistration(ctx, f.userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(a.create(t, creation), &resp); err != nil {
		t.Fatal(err)
	}
	reported := []string{"usb", "carrier-pigeon", "usb", "internal"}
	for range 20 {
		reported = append(reported, "x")
	}
	resp["response"].(map[string]any)["transports"] = reported
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, mustJSON(t, resp), "Laptop")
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
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	creation, ceremony, err := f.svc.BeginRegistration(ctx, f.userID, hash)
	if err != nil {
		t.Fatal(err)
	}
	cred, _, err := f.svc.FinishRegistration(ctx, ceremony, a.create(t, creation), "Phone")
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
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)
	b := newSoftAuthenticator(t, testRPID, testOrigin)
	f.register(t, "u2", b)

	assertion, ceremony, err := f.svc.BeginLogin(ctx)
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	if len(assertion.Response.AllowedCredentials) != 0 || assertion.Response.UserVerification != "required" {
		t.Errorf("assertion options = %+v; want discoverable with user verification required", assertion.Response)
	}
	a.counter = 1
	res, err := f.svc.FinishLogin(ctx, ceremony, a.get(t, assertion))
	if err != nil {
		t.Fatalf("FinishLogin: %v", err)
	}
	if res.UserID != f.userID || res.CloneWarning {
		t.Errorf("login result = %+v; want alice without a clone warning", res)
	}
	if use, ok := f.store.uses[string(a.credID)]; !ok || use.SignCount != 1 {
		t.Errorf("recorded use = %+v, %v; want sign count 1", use, ok)
	}

	// The other account's passkey signs in as that account.
	assertion, ceremony, _ = f.svc.BeginLogin(ctx)
	if res, err := f.svc.FinishLogin(ctx, ceremony, b.get(t, assertion)); err != nil || res.UserID != "u2" {
		t.Errorf("bob's login = %+v, %v", res, err)
	}
}

func TestLoginRejections(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	t.Run("wrong origin", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		evil := *a
		evil.origin = "https://evil.example"
		if _, err := f.svc.FinishLogin(ctx, ceremony, evil.get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("assertion from https://evil.example = %v, want ErrVerification", err)
		}
	})
	t.Run("wrong RP ID", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		other := *a
		other.rpID = "evil.example"
		if _, err := f.svc.FinishLogin(ctx, ceremony, other.get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("assertion for another RP ID = %v, want ErrVerification", err)
		}
	})
	t.Run("unknown credential", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		stranger := newSoftAuthenticator(t, testRPID, testOrigin)
		stranger.userHandle = []byte("no-such-handle-0123456789")
		if _, err := f.svc.FinishLogin(ctx, ceremony, stranger.get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("unregistered passkey = %v, want ErrVerification", err)
		}
	})
	t.Run("replayed ceremony", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		a.counter++
		resp := a.get(t, assertion)
		if _, err := f.svc.FinishLogin(ctx, ceremony, resp); err != nil {
			t.Fatalf("first finish: %v", err)
		}
		if _, err := f.svc.FinishLogin(ctx, ceremony, resp); !errors.Is(err, ErrVerification) {
			t.Errorf("replay = %v, want ErrVerification", err)
		}
	})
	t.Run("tampered signature", func(t *testing.T) {
		assertion, ceremony, _ := f.svc.BeginLogin(ctx)
		a.counter++
		forged := *a
		forged.key = newSoftAuthenticator(t, testRPID, testOrigin).key
		if _, err := f.svc.FinishLogin(ctx, ceremony, forged.get(t, assertion)); !errors.Is(err, ErrVerification) {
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
			a := newSoftAuthenticator(t, testRPID, testOrigin)
			a.backupEligible, a.backupState = tc.synced, tc.synced
			a.counter = 10
			f.register(t, f.userID, a)

			assertion, ceremony, _ := f.svc.BeginLogin(ctx)
			a.counter = 5
			res, err := f.svc.FinishLogin(ctx, ceremony, a.get(t, assertion))
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("FinishLogin = %v, want %v", err, tc.wantErr)
			}
			if res.CloneWarning != tc.wantWarning {
				t.Errorf("CloneWarning = %v, want %v", res.CloneWarning, tc.wantWarning)
			}
			_, recorded := f.store.uses[string(a.credID)]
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
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	assertion, ceremony, err := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
	if err != nil {
		t.Fatalf("BeginStepUp: %v", err)
	}
	if allowed := assertion.Response.AllowedCredentials; len(allowed) != 1 || string(allowed[0].CredentialID) != string(a.credID) {
		t.Errorf("allowed credentials = %+v; want only the account's passkey", allowed)
	}
	a.counter = 1
	if res, err := f.svc.FinishStepUp(ctx, ceremony, f.userID, "sid-1", a.get(t, assertion)); err != nil || res.UserID != f.userID {
		t.Fatalf("FinishStepUp = %+v, %v", res, err)
	}

	// Finishing from another session or account is refused.
	for _, tc := range []struct{ name, user, session string }{
		{"another session", f.userID, "sid-2"},
		{"another account", "u2", "sid-1"},
	} {
		assertion, ceremony, _ := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
		a.counter++
		if _, err := f.svc.FinishStepUp(ctx, ceremony, tc.user, tc.session, a.get(t, assertion)); !errors.Is(err, ErrVerification) {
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
	a := newSoftAuthenticator(t, testRPID, testOrigin)
	f.register(t, f.userID, a)

	evil := *a
	evil.origin = "https://evil.example"
	forged := *a
	forged.key = newSoftAuthenticator(t, testRPID, testOrigin).key

	for name, signer := range map[string]*softAuthenticator{"wrong origin": &evil, "another key": &forged} {
		assertion, ceremony, err := f.svc.BeginStepUp(ctx, f.userID, "sid-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.FinishStepUp(ctx, ceremony, f.userID, "sid-1", signer.get(t, assertion)); !errors.Is(err, ErrVerification) {
			t.Errorf("%s = %v, want ErrVerification", name, err)
		}
	}
}

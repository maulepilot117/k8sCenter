package passkey

// service_fuzz_test.go — FuzzFinishCeremonies (passkey plan U9 step 7).
// The browser's registration and sign-in responses are the passkey service's
// attacker-controlled input. Each run begins a real ceremony and either
// replaces the response with the fuzz bytes (the parse seam) or splices them
// into a freshly signed, valid response (the verification seam), so
// mutations reach origin, challenge, RP ID and signature checks rather than
// stopping at JSON decoding.
//
// Oracles (docs/solutions/backend-resilience-conventions.md):
//   - A: no response makes Finish* panic.
//   - C: every failure is ErrVerification, so callers cannot tell reasons
//     apart; an unmodified response always succeeds (the harness reaches
//     real verification); a successful sign-in or step-up always resolves to
//     the account and passkey that signed it; a successful registration
//     belongs to the account that began it and stores only a credential the
//     table accepts (ID of 16 bytes or more, a public key, known transports
//     at most once each).
//   - D: no error text carries the account's stored public key or its user
//     handle, in any common encoding.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

const (
	fuzzRegister = iota
	fuzzLogin
	fuzzStepUp
	fuzzModes
)

func FuzzFinishCeremonies(f *testing.F) {
	for mode := range uint8(2 * fuzzModes) {
		f.Add(mode, uint16(0), []byte(nil)) // unmodified (spliced modes) or empty (raw modes)
	}
	for _, seed := range []struct {
		mode   uint8
		offset uint16
		patch  string
	}{
		{fuzzLogin, 40, `"`},
		{fuzzStepUp, 120, `AAAA`},
		{fuzzRegister, 200, `{}`},
		{fuzzModes + fuzzRegister, 0, `{"id":"x","rawId":"x","type":"public-key","response":{"clientDataJSON":"e30","attestationObject":"oA"}}`},
		{fuzzModes + fuzzLogin, 0, `{"id":"AA","rawId":"AA","type":"public-key","response":{"clientDataJSON":"e30","authenticatorData":"","signature":"","userHandle":"AA"}}`},
		{fuzzModes + fuzzStepUp, 0, `[]`},
		{fuzzModes + fuzzLogin, 0, `null`},
	} {
		f.Add(seed.mode, seed.offset, []byte(seed.patch))
	}

	f.Fuzz(func(t *testing.T, mode uint8, offset uint16, patch []byte) {
		if len(patch) > 4096 {
			return
		}
		raw := mode >= fuzzModes
		kind := int(mode % fuzzModes)
		ctx := context.Background()

		fx := newFixture(t)
		signer := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
		owned := fx.register(t, fx.userID, signer)
		handle := signer.UserHandle

		var (
			valid  []byte
			finish func(response []byte) (userID string, credID []byte, stored *auth.PasskeyCredential, err error)
		)
		switch kind {
		case fuzzRegister:
			fresh := passkeytest.NewAuthenticator(t, testRPID, testOrigin)
			creation, ceremony, err := fx.svc.BeginRegistration(ctx, fx.userID, nil)
			if err != nil {
				t.Fatal(err)
			}
			valid = fresh.Create(t, creation)
			finish = func(response []byte) (string, []byte, *auth.PasskeyCredential, error) {
				cred, _, err := fx.svc.FinishRegistration(ctx, ceremony, response, "Fuzzed")
				return cred.UserID, cred.CredentialID, &cred, err
			}
		case fuzzLogin:
			assertion, ceremony, err := fx.svc.BeginLogin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			valid = signer.Get(t, assertion)
			finish = func(response []byte) (string, []byte, *auth.PasskeyCredential, error) {
				res, err := fx.svc.FinishLogin(ctx, ceremony, response)
				return res.UserID, res.Credential.CredentialID, nil, err
			}
		case fuzzStepUp:
			assertion, ceremony, err := fx.svc.BeginStepUp(ctx, fx.userID, "session-1")
			if err != nil {
				t.Fatal(err)
			}
			valid = signer.Get(t, assertion)
			finish = func(response []byte) (string, []byte, *auth.PasskeyCredential, error) {
				res, err := fx.svc.FinishStepUp(ctx, ceremony, fx.userID, "session-1", response)
				return res.UserID, res.Credential.CredentialID, nil, err
			}
		}

		response := patch
		if !raw {
			response = splice(valid, int(offset), patch)
		}
		userID, credID, stored, err := finish(response)

		if err != nil {
			if !errors.Is(err, ErrVerification) {
				t.Fatalf("failure is not ErrVerification: %v", err)
			}
			if !raw && bytes.Equal(response, valid) {
				t.Fatalf("an unmodified response failed: %v", err)
			}
			for _, secret := range [][]byte{owned.PublicKey, handle} {
				for _, enc := range encodings(secret) {
					if strings.Contains(err.Error(), enc) {
						t.Fatalf("error text carries key material (%q): %v", enc, err)
					}
				}
			}
			return
		}

		if userID != fx.userID {
			t.Fatalf("succeeded for account %q; the ceremony belongs to %q", userID, fx.userID)
		}
		if kind != fuzzRegister {
			if !bytes.Equal(credID, signer.CredID) {
				t.Fatalf("sign-in resolved to credential %x; only %x is registered", credID, signer.CredID)
			}
			return
		}
		if len(stored.CredentialID) < MinCredentialIDLen || len(stored.CredentialID) > 1023 || len(stored.PublicKey) == 0 {
			t.Fatalf("stored a credential the table refuses: ID %d bytes, public key %d bytes",
				len(stored.CredentialID), len(stored.PublicKey))
		}
		for i, tr := range stored.Transports {
			if !slices.Contains(knownTransports, protocol.AuthenticatorTransport(tr)) || slices.Contains(stored.Transports[:i], tr) {
				t.Fatalf("stored transports %q carry an unknown or repeated entry", stored.Transports)
			}
		}
	})
}

// splice overwrites len(patch) bytes of valid at offset (wrapped), growing it
// when the patch runs past the end.
func splice(valid []byte, offset int, patch []byte) []byte {
	out := append([]byte(nil), valid...)
	if len(patch) == 0 {
		return out
	}
	at := offset % (len(out) + 1)
	end := min(at+len(patch), len(out))
	return append(append(out[:at:at], patch...), valid[end:]...)
}

func encodings(b []byte) []string {
	return []string{
		base64.RawURLEncoding.EncodeToString(b),
		base64.URLEncoding.EncodeToString(b),
		base64.StdEncoding.EncodeToString(b),
		base64.RawStdEncoding.EncodeToString(b),
		hex.EncodeToString(b),
	}
}

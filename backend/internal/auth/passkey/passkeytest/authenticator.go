// Package passkeytest holds test doubles for the passkey service: a
// software authenticator that produces real, signed WebAuthn responses, and
// an in-memory passkey store. It is imported only by tests, so the service
// and the HTTP handlers are tested end to end without a browser or a
// database. The PostgreSQL store's own semantics (locks, races) are tested in
// internal/store.
package passkeytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
)

var b64 = base64.RawURLEncoding

// Authenticator is a single-credential software platform authenticator. It
// answers navigator.credentials.create with a "none" attestation and
// navigator.credentials.get with a real ECDSA P-256 signature, so tests
// drive the passkey service end to end without a browser. Tests may change
// its fields to forge a bad response (another origin, key or counter).
type Authenticator struct {
	Key            *ecdsa.PrivateKey
	CredID         []byte
	AAGUID         []byte
	UserHandle     []byte
	Origin         string
	RPID           string
	Counter        uint32
	BackupEligible bool
	BackupState    bool
}

// NewAuthenticator returns an authenticator with a fresh key and a random
// 32-byte credential ID, backup-eligible and backed up (a synced passkey).
func NewAuthenticator(t testing.TB, rpID, origin string) *Authenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		t.Fatal(err)
	}
	return &Authenticator{
		Key: key, CredID: credID, AAGUID: make([]byte, 16),
		Origin: origin, RPID: rpID, BackupEligible: true, BackupState: true,
	}
}

const (
	flagUP = 0x01
	flagUV = 0x04
	flagBE = 0x08
	flagBS = 0x10
	flagAT = 0x40
)

func (a *Authenticator) flags() byte {
	f := byte(flagUP | flagUV)
	if a.BackupEligible {
		f |= flagBE
	}
	if a.BackupState {
		f |= flagBS
	}
	return f
}

func (a *Authenticator) authData(extra byte, tail []byte) []byte {
	rpHash := sha256.Sum256([]byte(a.RPID))
	out := append([]byte{}, rpHash[:]...)
	out = append(out, a.flags()|extra)
	out = binary.BigEndian.AppendUint32(out, a.Counter)
	return append(out, tail...)
}

func clientData(typ string, challenge []byte, origin string) []byte {
	data, _ := json.Marshal(map[string]any{"type": typ, "challenge": b64.EncodeToString(challenge), "origin": origin})
	return data
}

// create answers navigator.credentials.create with a "none" attestation.
func (a *Authenticator) Create(t testing.TB, creation *protocol.CredentialCreation) []byte {
	t.Helper()
	opts := creation.Response
	switch id := opts.User.ID.(type) {
	case protocol.URLEncodedBase64:
		a.UserHandle = id
	case []byte:
		a.UserHandle = id
	default:
		t.Fatalf("unexpected user id type %T", opts.User.ID)
	}
	pub, err := a.Key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	raw := pub.Bytes() // 0x04 || X || Y
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: raw[1:33], -3: raw[33:65]})
	if err != nil {
		t.Fatal(err)
	}
	attested := append([]byte{}, a.AAGUID...)
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(a.CredID)))
	attested = append(attested, a.CredID...)
	attested = append(attested, cose...)
	attObj, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(flagAT, attested)})
	if err != nil {
		t.Fatal(err)
	}
	return MustJSON(t, map[string]any{
		"id": b64.EncodeToString(a.CredID), "rawId": b64.EncodeToString(a.CredID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(clientData("webauthn.create", opts.Challenge, a.Origin)),
			"attestationObject": b64.EncodeToString(attObj),
			"transports":        []string{"internal", "hybrid"},
		},
		"clientExtensionResults": map[string]any{},
	})
}

// get answers navigator.credentials.get with a signed assertion.
func (a *Authenticator) Get(t testing.TB, assertion *protocol.CredentialAssertion) []byte {
	t.Helper()
	cd := clientData("webauthn.get", assertion.Response.Challenge, a.Origin)
	authData := a.authData(0, nil)
	cdHash := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, authData...), cdHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.Key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return MustJSON(t, map[string]any{
		"id": b64.EncodeToString(a.CredID), "rawId": b64.EncodeToString(a.CredID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(authData),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(a.UserHandle),
		},
		"clientExtensionResults": map[string]any{},
	})
}

func MustJSON(t testing.TB, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

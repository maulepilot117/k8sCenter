package passkey

// testutil_test.go — a software authenticator that produces real, signed
// WebAuthn responses, and an in-memory passkey store, so the service is
// tested end to end without a browser or a database. The PostgreSQL store's
// own semantics (locks, races) are tested in internal/store.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/auth"
)

var b64 = base64.RawURLEncoding

// softAuthenticator is a single-credential platform authenticator.
type softAuthenticator struct {
	key            *ecdsa.PrivateKey
	credID         []byte
	aaguid         []byte
	userHandle     []byte
	origin         string
	rpID           string
	counter        uint32
	backupEligible bool
	backupState    bool
}

func newSoftAuthenticator(t *testing.T, rpID, origin string) *softAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		t.Fatal(err)
	}
	return &softAuthenticator{
		key: key, credID: credID, aaguid: make([]byte, 16),
		origin: origin, rpID: rpID, backupEligible: true, backupState: true,
	}
}

const (
	flagUP = 0x01
	flagUV = 0x04
	flagBE = 0x08
	flagBS = 0x10
	flagAT = 0x40
)

func (a *softAuthenticator) flags() byte {
	f := byte(flagUP | flagUV)
	if a.backupEligible {
		f |= flagBE
	}
	if a.backupState {
		f |= flagBS
	}
	return f
}

func (a *softAuthenticator) authData(extra byte, tail []byte) []byte {
	rpHash := sha256.Sum256([]byte(a.rpID))
	out := append([]byte{}, rpHash[:]...)
	out = append(out, a.flags()|extra)
	out = binary.BigEndian.AppendUint32(out, a.counter)
	return append(out, tail...)
}

func clientData(typ string, challenge []byte, origin string) []byte {
	data, _ := json.Marshal(map[string]any{"type": typ, "challenge": b64.EncodeToString(challenge), "origin": origin})
	return data
}

// create answers navigator.credentials.create with a "none" attestation.
func (a *softAuthenticator) create(t *testing.T, creation *protocol.CredentialCreation) []byte {
	t.Helper()
	opts := creation.Response
	switch id := opts.User.ID.(type) {
	case protocol.URLEncodedBase64:
		a.userHandle = id
	case []byte:
		a.userHandle = id
	default:
		t.Fatalf("unexpected user id type %T", opts.User.ID)
	}
	pub, err := a.key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	raw := pub.Bytes() // 0x04 || X || Y
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: raw[1:33], -3: raw[33:65]})
	if err != nil {
		t.Fatal(err)
	}
	attested := append([]byte{}, a.aaguid...)
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(a.credID)))
	attested = append(attested, a.credID...)
	attested = append(attested, cose...)
	attObj, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(flagAT, attested)})
	if err != nil {
		t.Fatal(err)
	}
	return mustJSON(t, map[string]any{
		"id": b64.EncodeToString(a.credID), "rawId": b64.EncodeToString(a.credID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(clientData("webauthn.create", opts.Challenge, a.origin)),
			"attestationObject": b64.EncodeToString(attObj),
			"transports":        []string{"internal", "hybrid"},
		},
		"clientExtensionResults": map[string]any{},
	})
}

// get answers navigator.credentials.get with a signed assertion.
func (a *softAuthenticator) get(t *testing.T, assertion *protocol.CredentialAssertion) []byte {
	t.Helper()
	cd := clientData("webauthn.get", assertion.Response.Challenge, a.origin)
	authData := a.authData(0, nil)
	cdHash := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, authData...), cdHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return mustJSON(t, map[string]any{
		"id": b64.EncodeToString(a.credID), "rawId": b64.EncodeToString(a.credID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(authData),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(a.userHandle),
		},
		"clientExtensionResults": map[string]any{},
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// memStore is an in-memory auth.PasskeyStore and auth.EnrollmentLinkStore
// with the same visible rules as the PostgreSQL store (first passkey removes
// the password and bumps the epoch; ceremonies are consumed once).
type memStore struct {
	mu         sync.Mutex
	users      *auth.MemoryUserStore
	handles    map[string][]byte
	passkeys   map[string][]auth.PasskeyCredential
	ceremonies map[string]auth.PasskeyCeremony
	links      map[string]auth.EnrollmentLink // by string(hash); deleted when redeemed
	epochs     map[string]int64
	uses       map[string]auth.PasskeyUse
	seq        int
}

func newMemStore(users *auth.MemoryUserStore) *memStore {
	return &memStore{
		users: users, handles: map[string][]byte{}, passkeys: map[string][]auth.PasskeyCredential{},
		ceremonies: map[string]auth.PasskeyCeremony{}, links: map[string]auth.EnrollmentLink{},
		epochs: map[string]int64{}, uses: map[string]auth.PasskeyUse{},
	}
}

func (m *memStore) EnsureUserHandle(_ context.Context, userID string, candidate []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.handles[userID]; ok {
		return h, nil
	}
	m.handles[userID] = candidate
	return candidate, nil
}

func (m *memStore) UserIDByHandle(_ context.Context, handle []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, h := range m.handles {
		if string(h) == string(handle) {
			return id, nil
		}
	}
	return "", auth.ErrUserNotFound
}

func (m *memStore) ListPasskeys(_ context.Context, userID string) ([]auth.PasskeyCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]auth.PasskeyCredential{}, m.passkeys[userID]...), nil
}

func (m *memStore) PasskeyByCredentialID(_ context.Context, credentialID []byte) (auth.PasskeyCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, list := range m.passkeys {
		for _, c := range list {
			if string(c.CredentialID) == string(credentialID) {
				return c, nil
			}
		}
	}
	return auth.PasskeyCredential{}, auth.ErrPasskeyNotFound
}

func (m *memStore) AddPasskey(ctx context.Context, cred auth.PasskeyCredential) (auth.PasskeyCredential, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, list := range m.passkeys {
		for _, c := range list {
			if string(c.CredentialID) == string(cred.CredentialID) {
				return auth.PasskeyCredential{}, 0, auth.ErrDuplicatePasskey
			}
		}
	}
	m.seq++
	cred.ID = fmt.Sprintf("00000000-0000-0000-0000-%012d", m.seq)
	cred.CreatedAt = time.Now()
	first := len(m.passkeys[cred.UserID]) == 0
	m.passkeys[cred.UserID] = append(m.passkeys[cred.UserID], cred)
	if first {
		m.epochs[cred.UserID]++
	}
	return cred, m.epochs[cred.UserID], nil
}

func (m *memStore) RenamePasskey(context.Context, string, string, string) error { return nil }

func (m *memStore) RecordPasskeyUse(_ context.Context, credentialID []byte, use auth.PasskeyUse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for uid, list := range m.passkeys {
		for i, c := range list {
			if string(c.CredentialID) == string(credentialID) {
				c.SignCount, c.BackupState, c.UserVerified = use.SignCount, use.BackupState, use.UserVerified
				m.passkeys[uid][i] = c
				m.uses[string(credentialID)] = use
				return nil
			}
		}
	}
	return auth.ErrPasskeyNotFound
}

func (m *memStore) DeletePasskey(context.Context, string, string) (int64, error) { return 0, nil }

func (m *memStore) CreateCeremony(_ context.Context, c auth.PasskeyCeremony) (string, error) {
	if err := auth.ValidateCeremony(c); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	c.ID = fmt.Sprintf("ceremony-%d", m.seq)
	c.ExpiresAt = time.Now().Add(auth.CeremonyTTL)
	m.ceremonies[c.ID] = c
	return c.ID, nil
}

func (m *memStore) ConsumeCeremony(_ context.Context, id string, kind auth.CeremonyKind) (auth.PasskeyCeremony, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.ceremonies[id]
	if !ok || c.Kind != kind || time.Now().After(c.ExpiresAt) {
		return auth.PasskeyCeremony{}, auth.ErrCeremonyNotFound
	}
	delete(m.ceremonies, id)
	return c, nil
}

func (m *memStore) IssueEnrollmentLink(_ context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) (auth.EnrollmentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := auth.EnrollmentLink{TokenHash: tokenHash, UserID: userID, Purpose: purpose, IssuedBy: issuedBy, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(purpose.TTL())}
	m.links[string(tokenHash)] = l
	return l, nil
}

func (m *memStore) ActiveEnrollmentLink(_ context.Context, tokenHash []byte) (auth.EnrollmentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.links[string(tokenHash)]; ok {
		return l, nil
	}
	return auth.EnrollmentLink{}, auth.ErrEnrollmentLinkInvalid
}

func (m *memStore) RedeemEnrollmentLink(ctx context.Context, tokenHash []byte, cred auth.PasskeyCredential) (auth.PasskeyCredential, auth.EnrollmentLink, int64, error) {
	m.mu.Lock()
	l, ok := m.links[string(tokenHash)]
	if ok {
		delete(m.links, string(tokenHash))
	}
	m.mu.Unlock()
	if !ok {
		return auth.PasskeyCredential{}, auth.EnrollmentLink{}, 0, auth.ErrEnrollmentLinkInvalid
	}
	cred.UserID = l.UserID
	m.mu.Lock()
	first := len(m.passkeys[l.UserID]) == 0
	m.mu.Unlock()
	stored, epoch, err := m.AddPasskey(ctx, cred)
	if err != nil {
		return auth.PasskeyCredential{}, auth.EnrollmentLink{}, 0, err
	}
	if !first { // redemption bumps the epoch exactly once either way
		m.mu.Lock()
		m.epochs[l.UserID]++
		epoch = m.epochs[l.UserID]
		m.mu.Unlock()
	}
	return stored, l, epoch, nil
}

package passkeytest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// Store is an in-memory auth.PasskeyStore and auth.EnrollmentLinkStore
// with the same visible rules as the PostgreSQL store (first passkey removes
// the password and bumps the epoch; ceremonies are consumed once).
type Store struct {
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

// NewStore returns an empty store over users.
func NewStore(users *auth.MemoryUserStore) *Store {
	return &Store{
		users: users, handles: map[string][]byte{}, passkeys: map[string][]auth.PasskeyCredential{},
		ceremonies: map[string]auth.PasskeyCeremony{}, links: map[string]auth.EnrollmentLink{},
		epochs: map[string]int64{}, uses: map[string]auth.PasskeyUse{},
	}
}

func (m *Store) EnsureUserHandle(_ context.Context, userID string, candidate []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.handles[userID]; ok {
		return h, nil
	}
	m.handles[userID] = candidate
	return candidate, nil
}

func (m *Store) UserIDByHandle(_ context.Context, handle []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, h := range m.handles {
		if string(h) == string(handle) {
			return id, nil
		}
	}
	return "", auth.ErrUserNotFound
}

func (m *Store) ListPasskeys(_ context.Context, userID string) ([]auth.PasskeyCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]auth.PasskeyCredential{}, m.passkeys[userID]...), nil
}

func (m *Store) PasskeyByCredentialID(_ context.Context, credentialID []byte) (auth.PasskeyCredential, error) {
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

func (m *Store) AddPasskey(ctx context.Context, cred auth.PasskeyCredential) (auth.PasskeyCredential, int64, error) {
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

func (m *Store) RenamePasskey(context.Context, string, string, string) error { return nil }

func (m *Store) RecordPasskeyUse(_ context.Context, credentialID []byte, use auth.PasskeyUse) error {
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

func (m *Store) DeletePasskey(context.Context, string, string) (int64, error) { return 0, nil }

func (m *Store) CreateCeremony(_ context.Context, c auth.PasskeyCeremony) (string, error) {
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

func (m *Store) ConsumeCeremony(_ context.Context, id string, kind auth.CeremonyKind) (auth.PasskeyCeremony, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.ceremonies[id]
	if !ok || c.Kind != kind || time.Now().After(c.ExpiresAt) {
		return auth.PasskeyCeremony{}, auth.ErrCeremonyNotFound
	}
	delete(m.ceremonies, id)
	return c, nil
}

func (m *Store) IssueEnrollmentLink(_ context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) (auth.EnrollmentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := auth.EnrollmentLink{TokenHash: tokenHash, UserID: userID, Purpose: purpose, IssuedBy: issuedBy, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(purpose.TTL())}
	m.links[string(tokenHash)] = l
	return l, nil
}

func (m *Store) ActiveEnrollmentLink(_ context.Context, tokenHash []byte) (auth.EnrollmentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.links[string(tokenHash)]; ok {
		return l, nil
	}
	return auth.EnrollmentLink{}, auth.ErrEnrollmentLinkInvalid
}

func (m *Store) RedeemEnrollmentLink(ctx context.Context, tokenHash []byte, cred auth.PasskeyCredential) (auth.PasskeyCredential, auth.EnrollmentLink, int64, error) {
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

// Use returns the last use recorded for a credential.
func (m *Store) Use(credentialID []byte) (auth.PasskeyUse, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uses[string(credentialID)]
	return u, ok
}

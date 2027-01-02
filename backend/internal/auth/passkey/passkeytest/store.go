package passkeytest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// Store is an in-memory auth.PasskeyStore and auth.EnrollmentLinkStore
// with the same visible rules as the PostgreSQL store: the first passkey
// removes the password and bumps the epoch; removing a passkey bumps it and
// refuses the last one; ceremonies are consumed once; issuing a link
// supersedes the account's earlier one, links expire, and a redemption whose
// insert fails leaves its link usable; an own change from a session whose
// epoch is not the account's is refused. It holds no step-up grants, so the
// grants an epoch bump ends in PostgreSQL are the store package's to test.
// It is also an auth.SessionEpochSource.
type Store struct {
	// Now is the store's clock for link expiry; tests move it forward.
	Now func() time.Time

	mu         sync.Mutex
	users      *auth.MemoryUserStore
	handles    map[string][]byte
	passkeys   map[string][]auth.PasskeyCredential
	ceremonies map[string]auth.PasskeyCeremony
	links      map[string]auth.EnrollmentLink // by string(hash); only active links, deleted when used or superseded
	epochs     map[string]int64
	uses       map[string]auth.PasskeyUse
	seq        int
}

// NewStore returns an empty store over users.
func NewStore(users *auth.MemoryUserStore) *Store {
	return &Store{
		Now:   time.Now,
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
	return m.addPasskey(ctx, cred, nil)
}

// AddOwnPasskey refuses with ErrSessionRevoked when sessionEpoch is not the
// account's, as the PostgreSQL store does under its row lock.
func (m *Store) AddOwnPasskey(ctx context.Context, cred auth.PasskeyCredential, _ string, sessionEpoch int64) (auth.PasskeyCredential, int64, error) {
	return m.addPasskey(ctx, cred, &sessionEpoch)
}

func (m *Store) addPasskey(ctx context.Context, cred auth.PasskeyCredential, sessionEpoch *int64) (auth.PasskeyCredential, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessionEpoch != nil && *sessionEpoch != m.epochs[cred.UserID] {
		return auth.PasskeyCredential{}, 0, auth.ErrSessionRevoked
	}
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
	if first {
		// The account becomes passkey-only and every earlier session ends
		// (KTD4, KTD6), as in the PostgreSQL store's transaction.
		if err := m.removePassword(ctx, cred.UserID); err != nil {
			return auth.PasskeyCredential{}, 0, err
		}
		m.epochs[cred.UserID]++
	}
	m.passkeys[cred.UserID] = append(m.passkeys[cred.UserID], cred)
	return cred, m.epochs[cred.UserID], nil
}

// removePassword clears the account's password in the user store. The
// memory user store has no method for it, so the record is written back
// without one. Called with m.mu held; the user store has its own lock.
func (m *Store) removePassword(ctx context.Context, userID string) error {
	if m.users == nil {
		return nil
	}
	rec, err := m.users.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	rec.PasswordPHC = nil
	if err := m.users.Delete(ctx, userID); err != nil {
		return err
	}
	return m.users.Create(ctx, *rec)
}

// SessionEpoch is the account's session epoch, so the store can stand in
// for the user store as a TokenValidator's epoch source. An account the
// user store no longer has is ErrUserNotFound, as in PostgreSQL.
func (m *Store) SessionEpoch(ctx context.Context, userID string) (int64, error) {
	if m.users != nil {
		if _, err := m.users.GetByID(ctx, userID); err != nil {
			return 0, auth.ErrUserNotFound
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epochs[userID], nil
}

// BumpSessionEpoch ends every session the account has, as the user
// store's does in PostgreSQL.
func (m *Store) BumpSessionEpoch(ctx context.Context, userID string) (int64, error) {
	if m.users != nil {
		if _, err := m.users.GetByID(ctx, userID); err != nil {
			return 0, auth.ErrUserNotFound
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.epochs[userID]++
	return m.epochs[userID], nil
}

func (m *Store) RenamePasskey(_ context.Context, userID, id, name string) error {
	if err := auth.ValidatePasskeyName(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, c := range m.passkeys[userID] {
		if c.ID == id {
			m.passkeys[userID][i].Name = name
			return nil
		}
	}
	return auth.ErrPasskeyNotFound
}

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

// DeletePasskey removes the account's passkey unless it is the last one
// (ErrLastPasskey) and bumps the epoch, as in PostgreSQL. A passkey the
// account does not hold is ErrPasskeyNotFound.
func (m *Store) DeletePasskey(_ context.Context, userID, id string) (int64, error) {
	return m.deletePasskey(userID, id, nil)
}

// DeleteOwnPasskey refuses with ErrSessionRevoked when sessionEpoch is not
// the account's, as the PostgreSQL store does under its row lock.
func (m *Store) DeleteOwnPasskey(_ context.Context, userID, id, _ string, sessionEpoch int64) (int64, error) {
	return m.deletePasskey(userID, id, &sessionEpoch)
}

func (m *Store) deletePasskey(userID, id string, sessionEpoch *int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessionEpoch != nil && *sessionEpoch != m.epochs[userID] {
		return 0, auth.ErrSessionRevoked
	}
	list := m.passkeys[userID]
	at := slices.IndexFunc(list, func(c auth.PasskeyCredential) bool { return c.ID == id })
	switch {
	case at < 0:
		return 0, auth.ErrPasskeyNotFound
	case len(list) <= 1:
		return 0, auth.ErrLastPasskey
	}
	m.passkeys[userID] = slices.Delete(slices.Clone(list), at, at+1)
	m.epochs[userID]++
	return m.epochs[userID], nil
}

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

// RevokePasskeys removes one or all of the account's passkeys, bumps the
// epoch and issues rev.Link, as in PostgreSQL: it may take the last passkey,
// but not the only admin's last way to sign in unless a link is issued
// (ErrLastAdminPasskeys).
func (m *Store) RevokePasskeys(ctx context.Context, rev auth.PasskeyRevocation) (auth.PasskeyRevocationResult, error) {
	var res auth.PasskeyRevocationResult
	if m.users == nil {
		return res, errors.New("passkeytest: RevokePasskeys needs a user store")
	}
	if rev.Link != nil {
		if err := auth.ValidateEnrollmentLinkHash(rev.Link.TokenHash); err != nil {
			return res, err
		}
		if rev.Link.Purpose.TTL() == 0 || rev.Link.IssuedBy == "" {
			return res, errors.New("passkeytest: invalid enrollment link request")
		}
	}
	rec, err := m.users.GetByID(ctx, rev.UserID)
	if err != nil {
		return res, auth.ErrUserNotFound
	}
	all, err := m.users.List(ctx)
	if err != nil {
		return res, err
	}
	m.mu.Lock()
	// Another admin counts only while they can sign in.
	otherAdmins := 0
	for _, u := range all {
		signsIn := (u.PasswordPHC != nil && *u.PasswordPHC != "") || len(m.passkeys[u.ID]) > 0
		if u.ID != rev.UserID && slices.Contains(u.Roles, "admin") && signsIn {
			otherAdmins++
		}
	}
	list := slices.Clone(m.passkeys[rev.UserID])
	var keep []auth.PasskeyCredential
	if rev.PasskeyID == "" {
		res.Revoked = list
	} else {
		at := slices.IndexFunc(list, func(c auth.PasskeyCredential) bool { return c.ID == rev.PasskeyID })
		if at < 0 {
			m.mu.Unlock()
			return res, auth.ErrPasskeyNotFound
		}
		res.Revoked = []auth.PasskeyCredential{list[at]}
		keep = slices.Delete(list, at, at+1)
	}
	noPassword := rec.PasswordPHC == nil || *rec.PasswordPHC == ""
	if len(keep) == 0 && noPassword && slices.Contains(rec.Roles, "admin") && rev.Link == nil && otherAdmins == 0 {
		m.mu.Unlock()
		return res, auth.ErrLastAdminPasskeys
	}
	m.passkeys[rev.UserID] = keep
	m.epochs[rev.UserID]++
	res.Epoch = m.epochs[rev.UserID]
	m.mu.Unlock()

	if rev.Link != nil {
		link, err := m.IssueEnrollmentLink(ctx, rev.UserID, rev.Link.TokenHash, rev.Link.Purpose, rev.Link.IssuedBy)
		if err != nil {
			return res, err
		}
		res.Link = &link
	}
	return res, nil
}

func (m *Store) IssueEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string) (auth.EnrollmentLink, error) {
	return m.issueLink(ctx, userID, tokenHash, purpose, issuedBy, false)
}

func (m *Store) IssuePendingEnrollmentLink(ctx context.Context, userID string, tokenHash []byte, issuedBy string) (auth.EnrollmentLink, error) {
	return m.issueLink(ctx, userID, tokenHash, auth.LinkPurposeEnroll, issuedBy, true)
}

func (m *Store) issueLink(ctx context.Context, userID string, tokenHash []byte, purpose auth.EnrollmentLinkPurpose, issuedBy string, pendingOnly bool) (auth.EnrollmentLink, error) {
	if err := auth.ValidateEnrollmentLinkHash(tokenHash); err != nil {
		return auth.EnrollmentLink{}, err
	}
	if purpose.TTL() == 0 {
		return auth.EnrollmentLink{}, fmt.Errorf("unknown enrollment link purpose %q", purpose)
	}
	if issuedBy == "" {
		return auth.EnrollmentLink{}, errors.New("enrollment link has no issuer")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.users != nil {
		user, err := m.users.GetByID(ctx, userID)
		if err != nil {
			return auth.EnrollmentLink{}, auth.ErrUserNotFound
		}
		if pendingOnly && user.PasswordPHC != nil {
			return auth.EnrollmentLink{}, auth.ErrEnrollmentComplete
		}
	}
	if pendingOnly && len(m.passkeys[userID]) != 0 {
		return auth.EnrollmentLink{}, auth.ErrEnrollmentComplete
	}
	for hash, l := range m.links {
		if l.UserID == userID {
			delete(m.links, hash) // superseded
		}
	}
	now := m.Now()
	l := auth.EnrollmentLink{TokenHash: tokenHash, UserID: userID, Purpose: purpose, IssuedBy: issuedBy, CreatedAt: now, ExpiresAt: now.Add(purpose.TTL())}
	m.links[string(tokenHash)] = l
	return l, nil
}

// SupersedeEnrollmentLinks ends the account's open links, as the
// PostgreSQL store does, and returns how many it ended.
func (m *Store) SupersedeEnrollmentLinks(ctx context.Context, userID string) (int64, error) {
	if m.users != nil {
		if _, err := m.users.GetByID(ctx, userID); err != nil {
			return 0, auth.ErrUserNotFound
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for hash, l := range m.links {
		if l.UserID == userID {
			delete(m.links, hash)
			n++
		}
	}
	return n, nil
}

// activeLink returns the link while it can be redeemed. Called with m.mu
// held.
func (m *Store) activeLink(tokenHash []byte) (auth.EnrollmentLink, bool) {
	l, ok := m.links[string(tokenHash)]
	if !ok || !m.Now().Before(l.ExpiresAt) {
		return auth.EnrollmentLink{}, false
	}
	return l, true
}

func (m *Store) ActiveEnrollmentLink(_ context.Context, tokenHash []byte) (auth.EnrollmentLink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.activeLink(tokenHash); ok {
		return l, nil
	}
	return auth.EnrollmentLink{}, auth.ErrEnrollmentLinkInvalid
}

// RedeemEnrollmentLink takes the link out while it registers the passkey,
// so a concurrent redemption finds it gone, and puts it back if the
// passkey cannot be stored. (PostgreSQL also keeps a link issued meanwhile
// from being overridden by that put-back; tests do not race the two.)
func (m *Store) RedeemEnrollmentLink(ctx context.Context, tokenHash []byte, cred auth.PasskeyCredential) (auth.PasskeyCredential, auth.EnrollmentLink, int64, error) {
	m.mu.Lock()
	l, ok := m.activeLink(tokenHash)
	if ok {
		delete(m.links, string(tokenHash))
	}
	first := len(m.passkeys[l.UserID]) == 0
	m.mu.Unlock()
	if !ok {
		return auth.PasskeyCredential{}, auth.EnrollmentLink{}, 0, auth.ErrEnrollmentLinkInvalid
	}
	cred.UserID = l.UserID
	stored, epoch, err := m.AddPasskey(ctx, cred)
	if err != nil {
		m.mu.Lock()
		m.links[string(tokenHash)] = l
		m.mu.Unlock()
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

// Users returns the user store this store was built over, with the password
// rules the PostgreSQL user store keeps for an account with passkeys
// (KTD4): UpdatePassword refuses it with auth.ErrHasPasskeys, and
// ResetPasswordRemovingPasskeys deletes its passkeys with the password
// change, bumping the epoch when any were removed.
func (m *Store) Users() auth.UserStore { return passwordRules{m.users, m} }

type passwordRules struct {
	*auth.MemoryUserStore
	passkeys *Store
}

// GetByUsername carries the account's session epoch, as the PostgreSQL
// user store reads it with the password hash.
func (p passwordRules) GetByUsername(ctx context.Context, username string) (*auth.UserRecord, error) {
	rec, err := p.MemoryUserStore.GetByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	p.passkeys.mu.Lock()
	defer p.passkeys.mu.Unlock()
	rec.SessionEpoch = p.passkeys.epochs[rec.ID]
	return rec, nil
}

func (p passwordRules) UpdatePassword(ctx context.Context, id, passwordPHC string) error {
	p.passkeys.mu.Lock()
	defer p.passkeys.mu.Unlock()
	if len(p.passkeys.passkeys[id]) > 0 {
		return auth.ErrHasPasskeys
	}
	return p.MemoryUserStore.UpdatePassword(ctx, id, passwordPHC)
}

// DeleteLeavingAnAdmin counts an account able to sign in when it holds a
// password or a passkey, as PostgreSQL does, and takes the passkeys lock
// RevokePasskeys takes, so the two decide in turn. The account's passkeys
// go with it, as PostgreSQL's foreign-key cascade removes them.
func (p passwordRules) DeleteLeavingAnAdmin(_ context.Context, id string) error {
	p.passkeys.mu.Lock()
	defer p.passkeys.mu.Unlock()
	err := p.DeleteLeavingAnAdminWith(id, func(u auth.UserRecord) bool {
		return u.PasswordPHC != nil || len(p.passkeys.passkeys[u.ID]) > 0
	})
	if err != nil {
		return err
	}
	delete(p.passkeys.passkeys, id)
	return nil
}

func (p passwordRules) ResetPasswordRemovingPasskeys(ctx context.Context, id, passwordPHC string) (int, error) {
	p.passkeys.mu.Lock()
	defer p.passkeys.mu.Unlock()
	if err := p.MemoryUserStore.UpdatePassword(ctx, id, passwordPHC); err != nil {
		return 0, err
	}
	removed := len(p.passkeys.passkeys[id])
	if removed > 0 {
		delete(p.passkeys.passkeys, id)
		p.passkeys.epochs[id]++
	}
	return removed, nil
}

package auth

import (
	"context"
	"slices"
	"sync"
)

// MemoryUserStore is an in-memory UserStore implementation for testing.
type MemoryUserStore struct {
	mu    sync.RWMutex
	users map[string]UserRecord // keyed by username
	byID  map[string]UserRecord // keyed by ID
}

// NewMemoryUserStore creates an empty in-memory user store for tests.
func NewMemoryUserStore() *MemoryUserStore {
	return &MemoryUserStore{
		users: make(map[string]UserRecord),
		byID:  make(map[string]UserRecord),
	}
}

func (m *MemoryUserStore) Create(_ context.Context, u UserRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.users[u.Username]; exists {
		return ErrDuplicateUser
	}
	m.users[u.Username] = u
	m.byID[u.ID] = u
	return nil
}

func (m *MemoryUserStore) CreateFirstUser(_ context.Context, u UserRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.users) > 0 {
		return false, nil
	}
	m.users[u.Username] = u
	m.byID[u.ID] = u
	return true, nil
}

func (m *MemoryUserStore) GetByUsername(_ context.Context, username string) (*UserRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.users[username]
	if !ok {
		return nil, ErrUserNotFound
	}
	return &u, nil
}

func (m *MemoryUserStore) GetByID(_ context.Context, id string) (*UserRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	u, ok := m.byID[id]
	if !ok {
		return nil, ErrUserNotFound
	}
	return &u, nil
}

func (m *MemoryUserStore) Count(_ context.Context) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.users), nil
}

func (m *MemoryUserStore) List(_ context.Context) ([]UserRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]UserRecord, 0, len(m.users))
	for _, u := range m.users {
		result = append(result, u)
	}
	return result, nil
}

func (m *MemoryUserStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[id]
	if !ok {
		return ErrUserNotFound
	}
	delete(m.users, u.Username)
	delete(m.byID, id)
	return nil
}

// DeleteLeavingAnAdmin implements UserStore. The in-memory store knows no
// passkeys, so an account can sign in when it holds a password.
func (m *MemoryUserStore) DeleteLeavingAnAdmin(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleteLeavingAnAdminLocked(id, func(u UserRecord) bool { return u.PasswordPHC != nil })
}

// deleteLeavingAnAdminLocked deletes id unless LeavesNoAdmin refuses it,
// with canSignIn deciding who can sign in; m.mu is held.
func (m *MemoryUserStore) deleteLeavingAnAdminLocked(id string, canSignIn func(UserRecord) bool) error {
	target, ok := m.byID[id]
	if !ok {
		return ErrUserNotFound
	}
	var others []UserRecord
	for _, u := range m.byID {
		if u.ID != id {
			others = append(others, u)
		}
	}
	if LeavesNoAdmin(target, others, canSignIn) {
		return ErrLastAdmin
	}
	delete(m.users, target.Username)
	delete(m.byID, id)
	return nil
}

// DeleteLeavingAnAdminWith is DeleteLeavingAnAdmin with canSignIn deciding
// who can sign in, for a store that also knows the accounts' passkeys.
func (m *MemoryUserStore) DeleteLeavingAnAdminWith(id string, canSignIn func(UserRecord) bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleteLeavingAnAdminLocked(id, canSignIn)
}

// LeavesNoAdmin reports whether deleting target would leave no local admin
// among others, or none able to sign in when target can (the UserStore
// DeleteLeavingAnAdmin rule).
func LeavesNoAdmin(target UserRecord, others []UserRecord, canSignIn func(UserRecord) bool) bool {
	if !slices.Contains(target.Roles, "admin") {
		return false
	}
	admins, able := 0, 0
	for _, u := range others {
		if slices.Contains(u.Roles, "admin") {
			admins++
			if canSignIn(u) {
				able++
			}
		}
	}
	return admins == 0 || (canSignIn(target) && able == 0)
}

func (m *MemoryUserStore) UpdatePassword(_ context.Context, id, passwordPHC string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byID[id]
	if !ok {
		return ErrUserNotFound
	}
	u.PasswordPHC = &passwordPHC
	m.byID[id] = u
	m.users[u.Username] = u
	return nil
}

// ResetPasswordRemovingPasskeys sets the password. The memory store holds no
// passkeys (they need PostgreSQL), so there are none to remove.
func (m *MemoryUserStore) ResetPasswordRemovingPasskeys(ctx context.Context, id, passwordPHC string) (int, error) {
	return 0, m.UpdatePassword(ctx, id, passwordPHC)
}

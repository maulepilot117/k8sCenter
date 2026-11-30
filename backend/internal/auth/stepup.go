package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Step-up re-verification (passkey plan KTD5): a short window, opened by
// re-proving identity, during which a sign-in session may perform guarded
// actions. The window is a server-side grant keyed by the session id
// ([User.SessionID]), never a token claim, so it can be ended early and
// survives token refresh without crossing into another session.

// Step-up methods, strongest first. A grant records which one opened it.
const (
	StepUpMethodPasskey  = "passkey"
	StepUpMethodPassword = "password"
	StepUpMethodOIDC     = "oidc"
)

// StepUpWindow is how long a step-up grant lasts.
const StepUpWindow = 10 * time.Minute

// stepUpMaxIDBytes bounds a grant's session id and subject. Session ids are
// 32 hex characters and subjects are user ids; the bound only stops a
// malformed value reaching storage.
const stepUpMaxIDBytes = 512

// ErrStepUpInvalid is returned when a grant's fields are malformed, or when a
// session id is already granted to a different subject.
var ErrStepUpInvalid = errors.New("invalid step-up grant")

// StepUpGrant is an open step-up window for one sign-in session.
type StepUpGrant struct {
	SessionID string
	Subject   string // the user id ([User.ID]) the session belongs to
	Method    string
	GrantedAt time.Time
	ExpiresAt time.Time
}

// StepUpStore persists step-up grants. The PostgreSQL implementation lives
// in the store package; [MemoryStepUpStore] serves deployments without a
// database, whose sign-in sessions are in memory too.
//
// Contract shared by every implementation:
//   - An empty session id never matches a grant (tokens minted before the
//     "sid" claim existed carry none).
//   - Active requires both the session id and the subject to match, and
//     treats an expired grant as absent.
//   - Grant replaces the session's existing grant (a fresh window), but
//     refuses with [ErrStepUpInvalid] if that grant belongs to another
//     subject.
type StepUpStore interface {
	Grant(ctx context.Context, sessionID, subject, method string, window time.Duration) (StepUpGrant, error)
	Active(ctx context.Context, sessionID, subject string) (StepUpGrant, bool, error)
	// Revoke ends a session's window (end elevation, logout).
	Revoke(ctx context.Context, sessionID string) error
	// RevokeSubject ends every window a user holds (user delete).
	RevokeSubject(ctx context.Context, subject string) error
	// PurgeExpired deletes expired grants and returns how many it removed.
	PurgeExpired(ctx context.Context) (int64, error)
}

// ValidStepUpMethod reports whether m is a known step-up method.
func ValidStepUpMethod(m string) bool {
	switch m {
	case StepUpMethodPasskey, StepUpMethodPassword, StepUpMethodOIDC:
		return true
	}
	return false
}

// ValidateStepUpGrant checks the fields of a grant about to be written.
func ValidateStepUpGrant(sessionID, subject, method string, window time.Duration) error {
	switch {
	case sessionID == "" || len(sessionID) > stepUpMaxIDBytes:
		return fmt.Errorf("%w: session id", ErrStepUpInvalid)
	case subject == "" || len(subject) > stepUpMaxIDBytes:
		return fmt.Errorf("%w: subject", ErrStepUpInvalid)
	case !ValidStepUpMethod(method):
		return fmt.Errorf("%w: method %q", ErrStepUpInvalid, method)
	case window <= 0:
		return fmt.Errorf("%w: window", ErrStepUpInvalid)
	}
	return nil
}

// MemoryStepUpStore is an in-process [StepUpStore].
type MemoryStepUpStore struct {
	mu     sync.Mutex
	grants map[string]StepUpGrant // keyed by session id
	now    func() time.Time
}

// NewMemoryStepUpStore returns an empty in-process grant store.
func NewMemoryStepUpStore() *MemoryStepUpStore {
	return &MemoryStepUpStore{grants: make(map[string]StepUpGrant), now: time.Now}
}

func (m *MemoryStepUpStore) Grant(_ context.Context, sessionID, subject, method string, window time.Duration) (StepUpGrant, error) {
	if err := ValidateStepUpGrant(sessionID, subject, method, window); err != nil {
		return StepUpGrant{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.grants[sessionID]; ok && existing.Subject != subject {
		return StepUpGrant{}, fmt.Errorf("%w: session belongs to another subject", ErrStepUpInvalid)
	}
	now := m.now()
	g := StepUpGrant{SessionID: sessionID, Subject: subject, Method: method, GrantedAt: now, ExpiresAt: now.Add(window)}
	m.grants[sessionID] = g
	return g, nil
}

func (m *MemoryStepUpStore) Active(_ context.Context, sessionID, subject string) (StepUpGrant, bool, error) {
	if sessionID == "" {
		return StepUpGrant{}, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[sessionID]
	if !ok || g.Subject != subject || !m.now().Before(g.ExpiresAt) {
		return StepUpGrant{}, false, nil
	}
	return g, true, nil
}

func (m *MemoryStepUpStore) Revoke(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.grants, sessionID)
	return nil
}

func (m *MemoryStepUpStore) RevokeSubject(_ context.Context, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for sid, g := range m.grants {
		if g.Subject == subject {
			delete(m.grants, sid)
		}
	}
	return nil
}

func (m *MemoryStepUpStore) PurgeExpired(_ context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var n int64
	for sid, g := range m.grants {
		if !now.Before(g.ExpiresAt) {
			delete(m.grants, sid)
			n++
		}
	}
	return n, nil
}

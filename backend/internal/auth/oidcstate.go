package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// OIDCStateTTL is how long OIDC flow state (state, nonce, PKCE) is valid.
	OIDCStateTTL = 5 * time.Minute
)

// OIDCFlowKind says what a flow's callback does with a verified ID token.
type OIDCFlowKind string

const (
	// OIDCFlowLogin signs the user in. It is the zero value, so every flow
	// built before kinds existed is a sign-in.
	OIDCFlowLogin OIDCFlowKind = ""
	// OIDCFlowStepUp opens a step-up window for an existing sign-in session
	// and never mints a session (passkey plan KTD9).
	OIDCFlowStepUp OIDCFlowKind = "step-up"
)

// OIDCFlowState holds server-side state for an in-progress OIDC authorization flow.
type OIDCFlowState struct {
	State        string    // random state parameter (also the lookup key)
	Nonce        string    // random nonce for ID token validation
	PKCEVerifier string    // PKCE code_verifier (never sent to browser)
	ProviderID   string    // which OIDC provider this flow is for
	CreatedAt    time.Time // for TTL-based expiry; a step-up's start time
	Kind         OIDCFlowKind

	// Step-up flows only.
	SessionID string // the sign-in session the window is for
	Subject   string // the user id ([User.ID]) the IdP must sign in again
	// ReturnPath is where a full-redirect step-up sends the browser after
	// the callback; empty means the flow runs in a popup that closes itself.
	ReturnPath string
	// BinderHash is the hex SHA-256 of the random binder set as a cookie on
	// the browser that started the flow; the callback must present it.
	BinderHash string
}

// SharedOIDCState persists the short-lived data for both callback kinds.
// Take must be atomic across all clients of the backing store.
type SharedOIDCState interface {
	Put(ctx context.Context, state OIDCFlowState) error
	Peek(ctx context.Context, key string) (*OIDCFlowState, error)
	Take(ctx context.Context, key string) (*OIDCFlowState, error)
	Prune(ctx context.Context) error
}

// OIDCStateStore manages server-side OIDC authorization flow state.
// State is keyed by the random state parameter and consumed (single-use) on callback.
type OIDCStateStore struct {
	states sync.Map // map[stateParam]OIDCFlowState
	shared SharedOIDCState
}

// NewOIDCStateStore creates a new state store.
func NewOIDCStateStore() *OIDCStateStore {
	return &OIDCStateStore{}
}

// NewSharedOIDCStateStore selects durable storage for the entire lifecycle.
// A missing or failed backend must never create process-local callback state.
func NewSharedOIDCStateStore(shared SharedOIDCState) *OIDCStateStore {
	if shared == nil {
		panic("shared OIDC state backend required")
	}
	return &OIDCStateStore{shared: shared}
}

// The OIDC redirect APIs have no request context. Bound database waits,
// including callback routing, even when the connection pool is unavailable.
const oidcStateTimeout = 3 * time.Second

// Store saves an OIDC flow state entry.
func (s *OIDCStateStore) Store(state OIDCFlowState) error {
	if s.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), oidcStateTimeout)
		defer cancel()
		if err := s.shared.Put(ctx, state); err != nil {
			return errors.New("could not persist OIDC state")
		}
		return nil
	}
	s.states.Store(state.State, state)
	return nil
}

// PeekKind reports the kind of the flow stateParam names, without consuming
// it, so the callback can route a flow before spending it. ok is false for
// an unknown state. Consume independently verifies expiry and spends the flow.
func (s *OIDCStateStore) PeekKind(stateParam string) (kind OIDCFlowKind, ok bool) {
	if s.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), oidcStateTimeout)
		defer cancel()
		state, err := s.shared.Peek(ctx, stateParam)
		if err != nil {
			return "", false
		}
		return state.Kind, true
	}
	val, ok := s.states.Load(stateParam)
	if !ok {
		return "", false
	}
	return val.(OIDCFlowState).Kind, true
}

// Consume retrieves and deletes an OIDC flow state entry (single-use).
// Returns an error if the state is not found or has expired.
func (s *OIDCStateStore) Consume(stateParam string) (*OIDCFlowState, error) {
	if s.shared != nil {
		ctx, cancel := context.WithTimeout(context.Background(), oidcStateTimeout)
		defer cancel()
		state, err := s.shared.Take(ctx, stateParam)
		if err != nil {
			return nil, errors.New("unknown or expired OIDC state")
		}
		return state, nil
	}
	val, ok := s.states.LoadAndDelete(stateParam)
	if !ok {
		return nil, fmt.Errorf("unknown or expired OIDC state")
	}

	state := val.(OIDCFlowState)
	if time.Since(state.CreatedAt) > OIDCStateTTL {
		return nil, fmt.Errorf("OIDC state expired")
	}

	return &state, nil
}

// StartCleanup runs a background goroutine to evict expired state entries.
func (s *OIDCStateStore) StartCleanup(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s.shared != nil {
					cleanup, cancel := context.WithTimeout(ctx, oidcStateTimeout)
					_ = s.shared.Prune(cleanup)
					cancel()
					continue
				}
				now := time.Now()
				s.states.Range(func(key, val any) bool {
					state := val.(OIDCFlowState)
					if now.Sub(state.CreatedAt) > OIDCStateTTL {
						s.states.Delete(key)
					}
					return true
				})
			}
		}
	}()
}

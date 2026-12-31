package auth

// token_validator.go — the one check every path that accepts an access token
// runs (passkey plan KTD21): the bearer middleware, the Grafana proxy's
// cookie-or-bearer middleware, and WebSocket sign-in. Beyond the JWT
// signature and expiry it applies the session epoch (KTD6): a local user's
// token minted at an epoch below the account's current one, or for an
// account that no longer exists, is refused. It also applies the session
// scope (KTD14): Validate refuses an enroll-only token, so every path that
// accepts a token is closed to one unless it opts in through
// ValidateAllowingEnrollment, which only the bearer middleware does, for
// the few routes enrollment needs. Epochs are cached per user for
// EpochCacheTTL; writes in this process call InvalidateEpoch, and a write
// from another process (the recovery command) takes effect within the TTL.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// EpochCacheTTL bounds how long a cached session epoch is trusted.
const EpochCacheTTL = 15 * time.Second

// epochLookupTimeout bounds one epoch read on a cache miss.
const epochLookupTimeout = 5 * time.Second

// maxEpochCacheEntries bounds the cache; past it, expired entries are swept
// before a new one is added.
const maxEpochCacheEntries = 10000

var (
	// ErrSessionRevoked is a well-formed token whose sign-in session ended:
	// its epoch is below the account's current one, or the local account
	// is gone. Callers answer it as an invalid token (401).
	ErrSessionRevoked = errors.New("session has been signed out")
	// ErrSessionCheckUnavailable means the epoch could not be read (the
	// database is unreachable). Callers answer it as a temporary failure
	// (503), not 401, so a database blip does not sign every user out.
	ErrSessionCheckUnavailable = errors.New("session check unavailable")
	// ErrEnrollmentRequired is a valid enroll-only token (KTD14) presented
	// where a full session is needed. Callers answer it as 403, so the
	// client knows to send the user to passkey enrollment rather than to
	// sign in again.
	ErrEnrollmentRequired = errors.New("passkey enrollment required")
)

// SessionEpochSource reads a local account's current session epoch;
// *store.UserStore implements it. A missing account is ErrUserNotFound.
type SessionEpochSource interface {
	SessionEpoch(ctx context.Context, userID string) (int64, error)
}

// TokenValidator validates access tokens for every path that accepts one.
type TokenValidator struct {
	tokens *TokenManager
	epochs SessionEpochSource // nil: no epoch check (no local store)
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]epochEntry
	// gen counts InvalidateEpoch calls. A lookup that overlapped one may
	// have read the value from before the write, so it is not cached.
	gen   uint64
	reads singleflight.Group
}

type epochEntry struct {
	epoch   int64
	gone    bool // the account does not exist
	fetched time.Time
}

// NewTokenValidator returns a validator over tokens. epochs may be nil, in
// which case only the signature and expiry are checked.
func NewTokenValidator(tokens *TokenManager, epochs SessionEpochSource) *TokenValidator {
	return &TokenValidator{tokens: tokens, epochs: epochs, now: time.Now, cache: map[string]epochEntry{}}
}

// Validate checks a token for a full session and returns its claims and
// user. It fails with the TokenManager's parse error, ErrSessionRevoked,
// ErrSessionCheckUnavailable or, for an enroll-only token,
// ErrEnrollmentRequired.
func (v *TokenValidator) Validate(ctx context.Context, token string) (*TokenClaims, *User, error) {
	claims, user, err := v.ValidateAllowingEnrollment(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	if claims.Scope != "" {
		return nil, nil, ErrEnrollmentRequired
	}
	return claims, user, nil
}

// ValidateAllowingEnrollment is Validate that also accepts an enroll-only
// token, for the routes an enroll-only session may use; the caller decides
// which those are. A scope this server does not know is refused.
func (v *TokenValidator) ValidateAllowingEnrollment(ctx context.Context, token string) (*TokenClaims, *User, error) {
	claims, err := v.tokens.ValidateAccessToken(token)
	if err != nil {
		return nil, nil, err
	}
	if claims.Scope != "" && claims.Scope != ScopeEnroll {
		return nil, nil, fmt.Errorf("unknown token scope %q", claims.Scope)
	}
	if err := v.CheckEpoch(ctx, claims.Provider, claims.Subject, claims.SessionEpoch); err != nil {
		return nil, nil, err
	}
	return claims, UserFromClaims(claims), nil
}

// ValidateAccessToken is Validate for callers without a request context
// (the resource WebSocket client); it satisfies that package's
// TokenValidator interface.
func (v *TokenValidator) ValidateAccessToken(token string) (*TokenClaims, error) {
	claims, _, err := v.Validate(context.Background(), token)
	return claims, err
}

// CheckEpoch reports whether a session minted at epoch for userID is still
// current. Only local accounts carry an epoch; other providers always pass.
// Long-lived connections call it again to notice a sign-out (KTD21).
func (v *TokenValidator) CheckEpoch(ctx context.Context, provider, userID string, epoch int64) error {
	if v.epochs == nil || provider != "local" {
		return nil
	}
	current, gone, err := v.currentEpoch(ctx, userID)
	if err != nil {
		return err
	}
	if gone || epoch < current {
		return ErrSessionRevoked
	}
	return nil
}

// CurrentEpoch returns the account's session epoch, for minting tokens. A
// missing account is ErrUserNotFound.
func (v *TokenValidator) CurrentEpoch(ctx context.Context, userID string) (int64, error) {
	if v.epochs == nil {
		return 0, nil
	}
	current, gone, err := v.currentEpoch(ctx, userID)
	if err != nil {
		return 0, err
	}
	if gone {
		return 0, ErrUserNotFound
	}
	return current, nil
}

// InvalidateEpoch drops userID's cached epoch, so a bump or delete made by
// this process applies to the very next request.
func (v *TokenValidator) InvalidateEpoch(userID string) {
	v.mu.Lock()
	delete(v.cache, userID)
	v.gen++
	v.mu.Unlock()
}

func (v *TokenValidator) currentEpoch(ctx context.Context, userID string) (epoch int64, gone bool, err error) {
	now := v.now()
	v.mu.Lock()
	e, ok := v.cache[userID]
	startGen := v.gen
	v.mu.Unlock()
	if ok && now.Sub(e.fetched) < EpochCacheTTL {
		return e.epoch, e.gone, nil
	}

	// Invalidation changes the flight key under the cache lock. A request
	// starting after sign-out must never join a pre-sign-out read. Only
	// the account read is shared; each caller checks its own token.
	key := fmt.Sprintf("%d:%s", startGen, userID)
	result, err, _ := v.reads.Do(key, func() (any, error) {
		return v.lookupEpoch(ctx, userID, startGen, now)
	})
	if err != nil {
		return 0, false, err
	}
	entry := result.(epochEntry)
	return entry.epoch, entry.gone, nil
}

func (v *TokenValidator) lookupEpoch(ctx context.Context, userID string, startGen uint64, now time.Time) (epochEntry, error) {
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), epochLookupTimeout)
	defer cancel()
	epoch, err := v.epochs.SessionEpoch(lookupCtx, userID)
	entry := epochEntry{epoch: epoch, fetched: now}
	switch {
	case errors.Is(err, ErrUserNotFound):
		entry.gone = true
	case err != nil:
		return epochEntry{}, fmt.Errorf("%w: %w", ErrSessionCheckUnavailable, err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gen != startGen {
		return entry, nil
	}
	if len(v.cache) >= maxEpochCacheEntries {
		for id, old := range v.cache {
			if now.Sub(old.fetched) >= EpochCacheTTL {
				delete(v.cache, id)
			}
		}
	}
	v.cache[userID] = entry
	return entry, nil
}

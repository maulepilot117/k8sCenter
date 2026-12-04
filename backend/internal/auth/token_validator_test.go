package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEpochs is a SessionEpochSource that counts lookups. block, when set,
// holds the next lookup until it is closed.
type fakeEpochs struct {
	mu      sync.Mutex
	epochs  map[string]int64
	err     error
	lookups int
	block   chan struct{}
	entered chan struct{}
}

func (f *fakeEpochs) SessionEpoch(_ context.Context, id string) (int64, error) {
	f.mu.Lock()
	f.lookups++
	block, entered := f.block, f.entered
	f.block = nil
	epoch, ok := f.epochs[id]
	err := f.err
	f.mu.Unlock()
	if block != nil {
		close(entered)
		<-block
	}
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrUserNotFound
	}
	return epoch, nil
}

func (f *fakeEpochs) set(id string, epoch int64) {
	f.mu.Lock()
	f.epochs[id] = epoch
	f.mu.Unlock()
}

func (f *fakeEpochs) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

type validatorFixture struct {
	tm     *TokenManager
	src    *fakeEpochs
	v      *TokenValidator
	clock  time.Time
	clockM sync.Mutex
}

func newValidatorFixture() *validatorFixture {
	f := &validatorFixture{
		tm:    NewTokenManager([]byte("0123456789abcdef0123456789abcdef")),
		src:   &fakeEpochs{epochs: map[string]int64{"u1": 3}},
		clock: time.Unix(1_700_000_000, 0),
	}
	f.v = NewTokenValidator(f.tm, f.src)
	f.v.now = func() time.Time {
		f.clockM.Lock()
		defer f.clockM.Unlock()
		return f.clock
	}
	return f
}

func (f *validatorFixture) advance(d time.Duration) {
	f.clockM.Lock()
	f.clock = f.clock.Add(d)
	f.clockM.Unlock()
}

func (f *validatorFixture) token(t *testing.T, provider, id string, epoch int64) string {
	t.Helper()
	tok, err := f.tm.IssueAccessToken(&User{ID: id, Username: id, Provider: provider, SessionID: "sid", SessionEpoch: epoch})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestTokenValidator_EpochClaimRoundTrip(t *testing.T) {
	f := newValidatorFixture()
	claims, user, err := f.v.Validate(t.Context(), f.token(t, "local", "u1", 3))
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if claims.SessionEpoch != 3 || user.SessionEpoch != 3 || user.SessionID != "sid" {
		t.Errorf("claims epoch %d, user epoch %d, sid %q; want 3, 3, sid", claims.SessionEpoch, user.SessionEpoch, user.SessionID)
	}

	// A token at epoch 0 leaves the claim out, so tokens keep their old
	// shape until an account's first bump.
	payload := strings.Split(f.token(t, "local", "u0", 0), ".")[1]
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"ep"`) {
		t.Errorf("epoch-0 token payload %s carries an ep claim", raw)
	}
}

// Covers AE10 at the validator: a token from an older epoch, or for a
// deleted account, is refused; other providers are never looked up.
func TestTokenValidator_Epochs(t *testing.T) {
	f := newValidatorFixture()
	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		provider string
		id       string
		epoch    int64
		want     error
	}{
		{"current epoch", "local", "u1", 3, nil},
		{"newer than stored (minted after a bump elsewhere)", "local", "u1", 4, nil},
		{"older epoch", "local", "u1", 2, ErrSessionRevoked},
		{"token from before the claim existed", "local", "u1", 0, ErrSessionRevoked},
		{"deleted account", "local", "gone", 0, ErrSessionRevoked},
		{"oidc is not epoch-checked", "oidc", "gone", 0, nil},
		{"ldap is not epoch-checked", "ldap", "gone", 0, nil},
	} {
		_, _, err := f.v.Validate(ctx, f.token(t, tc.provider, tc.id, tc.epoch))
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: Validate = %v; want %v", tc.name, err, tc.want)
		}
	}
	if n := f.src.count(); n != 2 {
		t.Errorf("%d epoch lookups; want 2 (u1 once, gone once; never for oidc or ldap)", n)
	}
}

func TestTokenValidator_RejectsBadTokens(t *testing.T) {
	f := newValidatorFixture()
	other := NewTokenManager([]byte("another-key-another-key-another!!"))
	forged, err := other.IssueAccessToken(&User{ID: "u1", Provider: "local", SessionEpoch: 3})
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"garbage": "not-a-jwt", "wrong key": forged, "empty": ""} {
		if _, _, err := f.v.Validate(t.Context(), tok); err == nil || errors.Is(err, ErrSessionRevoked) {
			t.Errorf("%s: Validate = %v; want a parse error", name, err)
		}
	}
	if n := f.src.count(); n != 0 {
		t.Errorf("%d epoch lookups for invalid tokens; want 0", n)
	}
}

// Epochs are cached for EpochCacheTTL; InvalidateEpoch applies a local
// write to the next request.
func TestTokenValidator_Cache(t *testing.T) {
	f := newValidatorFixture()
	ctx := t.Context()
	tok := f.token(t, "local", "u1", 3)

	for range 3 {
		if _, _, err := f.v.Validate(ctx, tok); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.src.count(); n != 1 {
		t.Fatalf("%d lookups for three requests inside the TTL; want 1", n)
	}

	// A bump by another process is not seen until the TTL runs out.
	f.src.set("u1", 4)
	f.advance(EpochCacheTTL - time.Second)
	if _, _, err := f.v.Validate(ctx, tok); err != nil {
		t.Errorf("inside the TTL = %v; want the cached epoch to apply", err)
	}
	f.advance(time.Second)
	if _, _, err := f.v.Validate(ctx, tok); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("after the TTL = %v; want ErrSessionRevoked", err)
	}

	// A bump in this process applies at once.
	tok = f.token(t, "local", "u1", 4)
	if _, _, err := f.v.Validate(ctx, tok); err != nil {
		t.Fatal(err)
	}
	f.src.set("u1", 5)
	f.v.InvalidateEpoch("u1")
	if _, _, err := f.v.Validate(ctx, tok); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("after InvalidateEpoch = %v; want ErrSessionRevoked", err)
	}
}

// A lookup that overlapped an InvalidateEpoch may have read the value from
// before the write; it must not be cached.
func TestTokenValidator_InvalidateDuringLookup(t *testing.T) {
	f := newValidatorFixture()
	ctx := t.Context()
	tok := f.token(t, "local", "u1", 3)

	f.src.mu.Lock()
	f.src.block, f.src.entered = make(chan struct{}), make(chan struct{})
	block, entered := f.src.block, f.src.entered
	f.src.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		_, _, err := f.v.Validate(ctx, tok)
		done <- err
	}()
	<-entered // the lookup has read epoch 3
	f.src.set("u1", 4)
	f.v.InvalidateEpoch("u1")
	close(block)
	if err := <-done; err != nil {
		t.Fatalf("the overlapping request = %v; it read the old epoch, so it passes", err)
	}

	if _, _, err := f.v.Validate(ctx, tok); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("after the overlapping lookup = %v; want ErrSessionRevoked (the stale read was cached)", err)
	}
}

// A database failure is a temporary error, never a sign-out, and is not
// cached.
func TestTokenValidator_SourceFailure(t *testing.T) {
	f := newValidatorFixture()
	ctx := t.Context()
	tok := f.token(t, "local", "u1", 3)
	f.src.err = errors.New("connection refused")

	for range 2 {
		_, _, err := f.v.Validate(ctx, tok)
		if !errors.Is(err, ErrSessionCheckUnavailable) || errors.Is(err, ErrSessionRevoked) {
			t.Errorf("Validate with the database down = %v; want ErrSessionCheckUnavailable", err)
		}
	}
	if n := f.src.count(); n != 2 {
		t.Errorf("%d lookups; want 2 (a failure is not cached)", n)
	}
	f.src.err = nil
	if _, _, err := f.v.Validate(ctx, tok); err != nil {
		t.Errorf("after the database recovers = %v", err)
	}
}

func TestTokenValidator_CurrentEpochAndNoSource(t *testing.T) {
	f := newValidatorFixture()
	if got, err := f.v.CurrentEpoch(t.Context(), "u1"); err != nil || got != 3 {
		t.Errorf("CurrentEpoch(u1) = %d, %v; want 3", got, err)
	}
	if _, err := f.v.CurrentEpoch(t.Context(), "gone"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("CurrentEpoch(gone) = %v; want ErrUserNotFound", err)
	}

	bare := NewTokenValidator(f.tm, nil)
	if _, _, err := bare.Validate(t.Context(), f.token(t, "local", "gone", 0)); err != nil {
		t.Errorf("without an epoch source = %v; want only signature and expiry checked", err)
	}
	if got, err := bare.CurrentEpoch(t.Context(), "anyone"); err != nil || got != 0 {
		t.Errorf("CurrentEpoch without a source = %d, %v; want 0", got, err)
	}
}

func (f *validatorFixture) scopedToken(t *testing.T, scope string, epoch int64) string {
	t.Helper()
	tok, err := f.tm.IssueAccessToken(&User{ID: "u1", Username: "u1", Provider: "local", SessionID: "sid", SessionEpoch: epoch, Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Covers KTD14 at the validator: an enroll-only token is accepted only by
// ValidateAllowingEnrollment, and refused by Validate and so by every path
// that has not opted in, the WebSocket client's ValidateAccessToken among
// them.
func TestTokenValidator_EnrollScope(t *testing.T) {
	f := newValidatorFixture()
	ctx := t.Context()
	enroll := f.scopedToken(t, ScopeEnroll, 3)

	claims, user, err := f.v.ValidateAllowingEnrollment(ctx, enroll)
	if err != nil {
		t.Fatalf("ValidateAllowingEnrollment(enroll) = %v; want accepted", err)
	}
	if claims.Scope != ScopeEnroll || user.Scope != ScopeEnroll || user.ID != "u1" {
		t.Errorf("claims scope %q, user scope %q, user %q; want enroll, enroll, u1", claims.Scope, user.Scope, user.ID)
	}
	if _, _, err := f.v.Validate(ctx, enroll); !errors.Is(err, ErrEnrollmentRequired) {
		t.Errorf("Validate(enroll) = %v; want ErrEnrollmentRequired", err)
	}
	if _, err := f.v.ValidateAccessToken(enroll); !errors.Is(err, ErrEnrollmentRequired) {
		t.Errorf("ValidateAccessToken(enroll) = %v; want ErrEnrollmentRequired", err)
	}

	// A full session passes both, with no scope.
	full := f.scopedToken(t, "", 3)
	for name, validate := range map[string]func(context.Context, string) (*TokenClaims, *User, error){
		"Validate": f.v.Validate, "ValidateAllowingEnrollment": f.v.ValidateAllowingEnrollment,
	} {
		_, user, err := validate(ctx, full)
		if err != nil || user.Scope != "" {
			t.Errorf("%s(full) = scope %v, %v; want an unscoped user", name, user, err)
		}
	}
}

// A signed-out enroll-only session is refused as signed out (401), not as
// needing enrollment (403): the epoch is checked before the scope.
func TestTokenValidator_EnrollScopeRevoked(t *testing.T) {
	f := newValidatorFixture()
	revoked := f.scopedToken(t, ScopeEnroll, 2)
	if _, _, err := f.v.Validate(t.Context(), revoked); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("Validate(revoked enroll) = %v; want ErrSessionRevoked", err)
	}
	if _, _, err := f.v.ValidateAllowingEnrollment(t.Context(), revoked); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("ValidateAllowingEnrollment(revoked enroll) = %v; want ErrSessionRevoked", err)
	}
}

// A scope this server does not know is refused by both, and never as a
// full session.
func TestTokenValidator_UnknownScope(t *testing.T) {
	f := newValidatorFixture()
	odd := f.scopedToken(t, "admin", 3)
	for name, validate := range map[string]func(context.Context, string) (*TokenClaims, *User, error){
		"Validate": f.v.Validate, "ValidateAllowingEnrollment": f.v.ValidateAllowingEnrollment,
	} {
		if _, _, err := validate(t.Context(), odd); err == nil || errors.Is(err, ErrEnrollmentRequired) {
			t.Errorf("%s(unknown scope) = %v; want a refusal that is not ErrEnrollmentRequired", name, err)
		}
	}
	if n := f.src.count(); n != 0 {
		t.Errorf("%d epoch lookups for an unknown scope; want 0", n)
	}
}

// A full session's token carries no scope claim, so tokens keep their old
// shape; an enroll-only one does.
func TestTokenValidator_ScopeClaimShape(t *testing.T) {
	f := newValidatorFixture()
	payload := func(tok string) string {
		raw, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[1])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if p := payload(f.scopedToken(t, "", 3)); strings.Contains(p, `"scope"`) {
		t.Errorf("full-session token payload %s carries a scope claim", p)
	}
	if p := payload(f.scopedToken(t, ScopeEnroll, 3)); !strings.Contains(p, `"scope":"enroll"`) {
		t.Errorf("enroll-only token payload %s; want a scope claim of enroll", p)
	}
}

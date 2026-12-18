package server

// handle_auth_epoch_test.go — the session epoch at sign-in and refresh
// (passkey plan KTD6, AE10): tokens carry the epoch their session was
// signed in at, and refresh ends a local session whose account's epoch has
// moved past it.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// stubEpochs is a SessionEpochSource for handler tests.
type stubEpochs struct {
	mu      sync.Mutex
	epochs  map[string]int64
	err     error
	lookups int
}

func (s *stubEpochs) SessionEpoch(_ context.Context, id string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if s.err != nil {
		return 0, s.err
	}
	e, ok := s.epochs[id]
	if !ok {
		return 0, auth.ErrUserNotFound
	}
	return e, nil
}

func (s *stubEpochs) set(id string, epoch int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epochs[id], s.err = epoch, err
}

// epochUsers is the epoch server's local user store. Like PostgreSQL's, it
// reads the account's session epoch in the same read as its password hash.
// afterRead, when set, runs once that read is done, standing in for a
// change that commits while a password sign-in is in flight.
type epochUsers struct {
	*auth.MemoryUserStore
	epochs    *stubEpochs
	afterRead func(id string)
}

func (u *epochUsers) GetByUsername(ctx context.Context, username string) (*auth.UserRecord, error) {
	rec, err := u.MemoryUserStore.GetByUsername(ctx, username)
	if err != nil {
		return nil, err
	}
	if rec.SessionEpoch, err = u.epochs.SessionEpoch(ctx, rec.ID); err != nil {
		return nil, err
	}
	if u.afterRead != nil {
		u.afterRead(rec.ID)
	}
	return rec, nil
}

// epochServer is testServer built, as in production, with an
// epoch-checking validator in Deps (routes capture it when registered) whose
// epochs the local user store reads too, and one local admin at epoch 2.
func epochServer(t *testing.T) (*Server, *stubEpochs, string) {
	srv, src, id, _ := epochServerWithUsers(t)
	return srv, src, id
}

// epochServerWithUsers is epochServer that also returns its user store.
func epochServerWithUsers(t *testing.T) (*Server, *stubEpochs, string, *epochUsers) {
	t.Helper()
	base := testServer(t)
	src := &stubEpochs{epochs: map[string]int64{}}
	users := &epochUsers{MemoryUserStore: auth.NewMemoryUserStore(), epochs: src}
	localAuth := auth.NewLocalProvider(users, base.Logger)
	registry := auth.NewProviderRegistry()
	registry.RegisterCredential("local", "Local Accounts", localAuth)
	srv := New(Deps{
		Config:         base.Config,
		Logger:         base.Logger,
		TokenManager:   base.TokenManager,
		TokenValidator: auth.NewTokenValidator(base.TokenManager, src),
		LocalAuth:      localAuth,
		AuthRegistry:   registry,
		OIDCStateStore: base.OIDCStateStore,
		Sessions:       base.Sessions,
		AuditLogger:    base.AuditLogger,
		RateLimiter:    middleware.NewRateLimiter(),
		ReadyFn:        func() bool { return true },
	})
	u, err := srv.LocalAuth.CreateUser(context.Background(), "admin", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	src.set(u.ID, 2, nil)
	return srv, src, u.ID, users
}

// get calls an authenticated route with a bearer token.
func get(t *testing.T, srv *Server, path, access string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+access)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	return w.Code
}

// Covers AE10 through the router: once the account's epoch moves, the old
// access token is refused on an authenticated route, and a fresh sign-in
// works.
func TestRoutes_EpochEndsOlderAccessTokens(t *testing.T) {
	srv, src, id := epochServer(t)
	access, _ := signIn(t, srv)
	if code := get(t, srv, "/api/v1/auth/stepup", access); code != http.StatusOK {
		t.Fatalf("/auth/stepup at the current epoch = %d; want 200", code)
	}
	src.set(id, 3, nil)
	srv.TokenValidator.InvalidateEpoch(id)
	if code := get(t, srv, "/api/v1/auth/stepup", access); code != http.StatusUnauthorized {
		t.Errorf("/auth/stepup with a token from the old epoch = %d; want 401", code)
	}
	fresh, _ := signIn(t, srv)
	if code := get(t, srv, "/api/v1/auth/stepup", fresh); code != http.StatusOK {
		t.Errorf("/auth/stepup after signing in again = %d; want 200", code)
	}
}

func signIn(t *testing.T, srv *Server) (string, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"password1234"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			return resp.Data.AccessToken, c.Value
		}
	}
	t.Fatal("login set no refresh_token cookie")
	return "", ""
}

// refresh posts refreshToken in body mode and returns the status, the new
// access token and the new refresh token.
func refresh(t *testing.T, srv *Server, refreshToken string) (int, string, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh",
		strings.NewReader(`{"refreshToken":"`+refreshToken+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	var resp struct {
		Data struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"data"`
	}
	_ = json.NewDecoder(w.Body).Decode(&resp)
	return w.Code, resp.Data.AccessToken, resp.Data.RefreshToken
}

func tokenEpoch(t *testing.T, srv *Server, access string) int64 {
	t.Helper()
	claims, err := srv.TokenManager.ValidateAccessToken(access)
	if err != nil {
		t.Fatalf("access token: %v", err)
	}
	return claims.SessionEpoch
}

// Covers AE10 on refresh: a session signed in before the account's epoch
// moved cannot refresh, and its refresh token is spent.
func TestRefresh_EpochEndsOlderSessions(t *testing.T) {
	srv, src, id := epochServer(t)
	access, rt := signIn(t, srv)
	if got := tokenEpoch(t, srv, access); got != 2 {
		t.Fatalf("sign-in token epoch = %d; want the account's 2", got)
	}

	code, access, rt := refresh(t, srv, rt)
	if code != http.StatusOK || tokenEpoch(t, srv, access) != 2 {
		t.Fatalf("refresh at the current epoch = %d, ep %d; want 200 at 2", code, tokenEpoch(t, srv, access))
	}

	src.set(id, 3, nil)
	srv.TokenValidator.InvalidateEpoch(id)
	if code, _, _ := refresh(t, srv, rt); code != http.StatusUnauthorized {
		t.Fatalf("refresh after the epoch moved = %d; want 401", code)
	}
	srv.Sessions.RangeSessions(func(sess auth.RefreshSession) bool {
		if sess.Token == rt {
			t.Error("the ended session is still stored")
		}
		return true
	})
	if code, _, _ := refresh(t, srv, rt); code != http.StatusUnauthorized {
		t.Errorf("retrying the ended session = %d; want 401 (it is not restored)", code)
	}

	// A new sign-in starts at the new epoch.
	access, _ = signIn(t, srv)
	if got := tokenEpoch(t, srv, access); got != 3 {
		t.Errorf("new sign-in token epoch = %d; want 3", got)
	}
}

// A refresh mints at its session's epoch, not at a newer one it might read,
// so a bump that races the refresh still ends the tokens it issues.
func TestRefresh_MintsAtTheSessionEpoch(t *testing.T) {
	srv, _, _ := epochServer(t)
	_, rt := signIn(t, srv)
	for range 2 {
		code, access, next := refresh(t, srv, rt)
		if code != http.StatusOK {
			t.Fatalf("refresh = %d", code)
		}
		if got := tokenEpoch(t, srv, access); got != 2 {
			t.Fatalf("refreshed token epoch = %d; want the session's 2", got)
		}
		rt = next
	}
}

// A password sign-in starts its session at the epoch it read with the
// password hash, so a change that ends the account's sessions after that
// read, while the sign-in is in flight, ends the new session too.
func TestSignIn_RacingChangeEndsNewSession(t *testing.T) {
	srv, src, id, users := epochServerWithUsers(t)
	users.afterRead = func(string) { src.set(id, 3, nil) }

	access, rt := signIn(t, srv)
	if got := tokenEpoch(t, srv, access); got != 2 {
		t.Errorf("raced sign-in token epoch = %d; want 2, the epoch read with the hash", got)
	}
	if code := get(t, srv, "/api/v1/auth/stepup", access); code != http.StatusUnauthorized {
		t.Errorf("/auth/stepup with the raced sign-in's token = %d; want 401", code)
	}
	if code, _, _ := refresh(t, srv, rt); code != http.StatusUnauthorized {
		t.Errorf("refreshing the raced sign-in's session = %d; want 401", code)
	}
}

// A new sign-in reads the epoch fresh, not from the cache, so a sign-out
// another replica just made is not missed.
func TestSignIn_ReadsTheEpochUncached(t *testing.T) {
	srv, src, id := epochServer(t)
	signIn(t, srv) // caches epoch 2
	src.set(id, 5, nil)
	access, _ := signIn(t, srv)
	if got := tokenEpoch(t, srv, access); got != 5 {
		t.Errorf("sign-in after a bump elsewhere minted epoch %d; want 5", got)
	}
}

// When the epoch cannot be read, refresh answers 503 and keeps the
// session, so a database blip signs nobody out.
func TestRefresh_EpochUnavailableKeepsTheSession(t *testing.T) {
	srv, src, id := epochServer(t)
	_, rt := signIn(t, srv)

	src.set(id, 2, errors.New("connection refused"))
	srv.TokenValidator.InvalidateEpoch(id)
	if code, _, _ := refresh(t, srv, rt); code != http.StatusServiceUnavailable {
		t.Fatalf("refresh with the database down = %d; want 503", code)
	}
	src.set(id, 2, nil)
	if code, _, _ := refresh(t, srv, rt); code != http.StatusOK {
		t.Errorf("refresh once the database is back = %d; want 200 (the session was kept)", code)
	}
}

// Only local sessions carry an epoch; an OIDC session is never looked up.
func TestRefresh_NonLocalSessionsSkipTheEpoch(t *testing.T) {
	srv, src, _ := epochServer(t)
	before := src.lookups
	user := &auth.User{ID: "oidc-sub", Username: "olivia", Provider: "oidc"}
	_, rt, err := srv.issueTokenPair(httptest.NewRecorder(), user, false)
	if err != nil {
		t.Fatal(err)
	}
	code, access, _ := refresh(t, srv, rt)
	if code != http.StatusOK || tokenEpoch(t, srv, access) != 0 {
		t.Errorf("OIDC refresh = %d, ep %d; want 200 at 0", code, tokenEpoch(t, srv, access))
	}
	if src.lookups != before {
		t.Errorf("an OIDC sign-in or refresh read a session epoch")
	}
}

// An OIDC refresh never asks the IdP, so its 1h cap counts from sign-in: a
// successor keeps the first session's expiry instead of sliding it forward.
func TestRefresh_OIDCCapIsAbsolute(t *testing.T) {
	srv, _, _ := epochServer(t)
	user := &auth.User{ID: "oidc-sub", Username: "olivia", Provider: "oidc"}
	_, rt, err := srv.issueTokenPair(httptest.NewRecorder(), user, false)
	if err != nil {
		t.Fatal(err)
	}
	expiryOf := func() time.Time {
		t.Helper()
		var got []time.Time
		srv.Sessions.RangeSessions(func(s auth.RefreshSession) bool {
			got = append(got, s.ExpiresAt)
			return true
		})
		if len(got) != 1 {
			t.Fatalf("stored sessions = %d; want 1", len(got))
		}
		return got[0]
	}
	first := expiryOf()
	for range 2 {
		time.Sleep(2 * time.Millisecond) // a sliding expiry would move
		code, _, next := refresh(t, srv, rt)
		if code != http.StatusOK || next == "" {
			t.Fatalf("OIDC refresh = %d, token %q; want 200 and a successor", code, next)
		}
		rt = next
		if got := expiryOf(); !got.Equal(first) {
			t.Fatalf("successor expiry = %v; want the sign-in expiry %v", got, first)
		}
	}
}

// An admin's delete or password reset drops the account's cached session
// epoch, so its older tokens stop on their next request rather than when
// the cache runs out.
func TestUsers_DeleteAndResetEndSessionsAtOnce(t *testing.T) {
	srv, src, _ := epochServer(t)
	admin, _ := signIn(t, srv)
	grantStepUp(t, srv, admin)

	newUser := func(name string) (string, string) {
		t.Helper()
		u, err := srv.LocalAuth.CreateUser(context.Background(), name, "password1234", []string{"viewer"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		src.set(u.ID, 0, nil)
		tok := localToken(t, srv, u.ID, 0)
		if code := get(t, srv, "/api/v1/auth/stepup", tok); code != http.StatusOK {
			t.Fatalf("%s before the change = %d; want 200 (and the epoch cached)", name, code)
		}
		return u.ID, tok
	}

	// Reset with passkeys unavailable removes passkeys and bumps the epoch.
	bob, bobTok := newUser("bob")
	src.set(bob, 1, nil)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, authedRequest(http.MethodPut, "/api/v1/users/"+bob+"/password", admin, `{"password":"new-password-5678"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("reset = %d %s", w.Code, w.Body.String())
	}
	if code := get(t, srv, "/api/v1/auth/stepup", bobTok); code != http.StatusUnauthorized {
		t.Errorf("bob's token after the reset = %d; want 401 at once", code)
	}

	carol, carolTok := newUser("carol")
	src.mu.Lock()
	delete(src.epochs, carol)
	src.mu.Unlock()
	w = httptest.NewRecorder()
	srv.Router.ServeHTTP(w, authedRequest(http.MethodDelete, "/api/v1/users/"+carol, admin, ""))
	if w.Code >= 300 {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	if code := get(t, srv, "/api/v1/auth/stepup", carolTok); code != http.StatusUnauthorized {
		t.Errorf("carol's token after the delete = %d; want 401 at once", code)
	}
}

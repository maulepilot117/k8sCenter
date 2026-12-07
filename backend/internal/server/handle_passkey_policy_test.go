package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

// fakePasskeyPolicy is a PasskeyPolicySource that counts reads.
type fakePasskeyPolicy struct {
	mu    sync.Mutex
	on    bool
	err   error
	reads int
}

func (f *fakePasskeyPolicy) RequirePasskeys(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.on, f.err
}

func (f *fakePasskeyPolicy) set(on bool, err error) {
	f.mu.Lock()
	f.on, f.err = on, err
	f.mu.Unlock()
}

// policyFixture is passkeyLogin with passkeys available, a require-passkeys
// policy the test controls, and a second local account, bob, who signs in
// with a password.
type policyFixture struct {
	*passkeyLogin
	policy *fakePasskeyPolicy
	bobID  string
	logins int
}

func newPolicyFixture(t *testing.T) *policyFixture {
	t.Helper()
	p := newPasskeyLogin(t, false)
	policy := &fakePasskeyPolicy{}
	p.srv.PasskeyPolicy = policy
	bob, err := p.srv.LocalAuth.CreateUser(context.Background(), "bob", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.epochs.set(bob.ID, 0, nil)
	return &policyFixture{passkeyLogin: p, policy: policy, bobID: bob.ID}
}

// loginBob signs bob in with his password, from a fresh client address so
// the login limiter never trips, and returns the response.
func (f *policyFixture) loginBob(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	f.logins++
	return postLogin(t, f.srv, map[string]string{"username": "bob", "password": "password1234"},
		fmt.Sprintf("203.0.113.%d:4000", f.logins))
}

// signedIn returns the access token and refresh cookie of a 200 response.
func signedIn(t *testing.T, w *httptest.ResponseRecorder) (access, refreshCookie string) {
	t.Helper()
	var resp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.AccessToken == "" {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			return resp.Data.AccessToken, c.Value
		}
	}
	t.Fatal("no refresh_token cookie")
	return "", ""
}

// refreshWithCookie refreshes the way the browser does, with the cookie.
func refreshWithCookie(t *testing.T, srv *Server, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: cookie})
	return serve(srv, req)
}

func tokenScope(t *testing.T, srv *Server, access string) string {
	t.Helper()
	claims, err := srv.TokenManager.ValidateAccessToken(access)
	if err != nil {
		t.Fatalf("access token: %v", err)
	}
	return claims.Scope
}

func expectEnrollmentRequired(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), middleware.ReasonPasskeyEnrollmentRequired) {
		t.Errorf("%s: %d %s; want 403 naming passkey enrollment", what, w.Code, w.Body.String())
	}
}

// Covers AE5 on the server: under the policy, a correct password signs in
// to an enroll-only session that can learn who it is and list passkeys,
// and nothing else.
func TestPasskeyPolicy_PasswordSignInIsEnrollOnly(t *testing.T) {
	f := newPolicyFixture(t)
	f.policy.set(true, nil)
	access, _ := signedIn(t, f.loginBob(t))
	if got := tokenScope(t, f.srv, access); got != auth.ScopeEnroll {
		t.Fatalf("password sign-in under the policy: scope %q; want enroll", got)
	}

	expectEnrollmentRequired(t, "GET /cluster/info", serve(f.srv, authedRequest(http.MethodGet, "/api/v1/cluster/info", access, "")))

	w := serve(f.srv, authedRequest(http.MethodGet, "/api/v1/auth/me", access, ""))
	var me struct {
		Data struct {
			User  auth.User       `json:"user"`
			RBAC  json.RawMessage `json:"rbac"`
			Scope string          `json:"scope"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &me) != nil {
		t.Fatalf("GET /auth/me: %d %s", w.Code, w.Body.String())
	}
	if me.Data.Scope != auth.ScopeEnroll || me.Data.User.Username != "bob" || string(me.Data.RBAC) != "null" {
		t.Errorf("GET /auth/me = %s; want bob, scope enroll and no RBAC summary", w.Body.String())
	}
	if w := serve(f.srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys", access, "")); w.Code != http.StatusOK {
		t.Errorf("GET /auth/me/passkeys: %d %s; want 200", w.Code, w.Body.String())
	}
}

// R2, R17: the policy changes nothing while it is off or passkeys are
// unavailable, and a passkey account is never enroll-only.
func TestPasskeyPolicy_FullSessionsOtherwise(t *testing.T) {
	f := newPolicyFixture(t)
	if access, _ := signedIn(t, f.loginBob(t)); tokenScope(t, f.srv, access) != "" {
		t.Error("password sign-in with the policy off is enroll-only")
	}

	f.policy.set(true, nil)
	if got := tokenScope(t, f.srv, passkeyAccessToken(t, f.passkeyLogin)); got != "" {
		t.Errorf("passkey sign-in under the policy: scope %q; want a full session", got)
	}

	f.srv.Passkeys = passkeysBoundTo("", nil, emptyStore())
	if access, _ := signedIn(t, f.loginBob(t)); tokenScope(t, f.srv, access) != "" {
		t.Error("password sign-in under the policy with passkeys unavailable is enroll-only")
	}
}

// KTD14: a refresh re-checks the policy, so a full session minted before it
// was turned on is downgraded; once an enroll-only user registers a
// passkey, the tokens re-minted in the same session, and their refresh,
// are a full session.
func TestPasskeyPolicy_RefreshDowngradesThenEnrollmentUpgrades(t *testing.T) {
	f := newPolicyFixture(t)
	access, cookie := signedIn(t, f.loginBob(t))
	if tokenScope(t, f.srv, access) != "" {
		t.Fatal("sign-in with the policy off is enroll-only")
	}

	f.policy.set(true, nil)
	access, cookie = signedIn(t, refreshWithCookie(t, f.srv, cookie))
	if got := tokenScope(t, f.srv, access); got != auth.ScopeEnroll {
		t.Fatalf("refresh after the policy was turned on: scope %q; want enroll", got)
	}

	// Bob registers a passkey; the server re-mints his session at the new
	// epoch, as handleAddPasskeyFinish does.
	ctx := context.Background()
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	creation, ceremony, err := f.srv.Passkeys.BeginRegistration(ctx, f.bobID, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, epoch, err := f.srv.Passkeys.FinishRegistration(ctx, ceremony, signer.Create(t, creation), "Phone")
	if err != nil {
		t.Fatal(err)
	}
	f.epochs.set(f.bobID, epoch, nil)
	claims, err := f.srv.TokenManager.ValidateAccessToken(access)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	tokens := f.srv.continueSession(w, auth.UserFromClaims(claims), epoch)
	if got := tokenScope(t, f.srv, tokens.AccessToken); got != "" {
		t.Errorf("tokens re-minted after the first passkey: scope %q; want a full session", got)
	}
	access, _ = signedIn(t, refreshWithCookie(t, f.srv, refreshCookie(w)))
	if got := tokenScope(t, f.srv, access); got != "" {
		t.Errorf("refresh after enrolling: scope %q; want a full session", got)
	}
	if w := f.loginBob(t); w.Code != http.StatusUnauthorized {
		t.Errorf("password sign-in after enrolling: %d; want 401", w.Code)
	}
}

// KTD14 on mobile: the app refreshes in body mode and cannot register a
// passkey, so under the policy its password session ends with the reason
// it shows as "enroll on the web", and is not restored.
func TestPasskeyPolicy_MobileRefreshIsRefused(t *testing.T) {
	f := newPolicyFixture(t)
	_, token := signedIn(t, f.loginBob(t))
	code, _, token := refresh(t, f.srv, token)
	if code != http.StatusOK {
		t.Fatalf("mobile refresh with the policy off: %d; want 200", code)
	}

	f.policy.set(true, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", strings.NewReader(`{"refreshToken":"`+token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	expectEnrollmentRequired(t, "mobile refresh under the policy", serve(f.srv, req))
	if code, _, _ := refresh(t, f.srv, token); code != http.StatusUnauthorized {
		t.Errorf("retrying the refused refresh token: %d; want 401 (the session ended)", code)
	}
}

// A policy that cannot be read never yields a full session: sign-in fails,
// and a mobile refresh is told to retry with its session kept.
func TestPasskeyPolicy_UnreadablePolicyFailsClosed(t *testing.T) {
	f := newPolicyFixture(t)
	_, token := signedIn(t, f.loginBob(t))

	f.policy.set(false, errors.New("connection refused"))
	if w := f.loginBob(t); w.Code != http.StatusInternalServerError {
		t.Errorf("sign-in with the policy unreadable: %d %s; want 500", w.Code, w.Body.String())
	}
	if code, _, _ := refresh(t, f.srv, token); code != http.StatusServiceUnavailable {
		t.Errorf("mobile refresh with the policy unreadable: %d; want 503", code)
	}

	f.policy.set(false, nil)
	if code, _, _ := refresh(t, f.srv, token); code != http.StatusOK {
		t.Errorf("retrying once the policy is readable: %d; want 200 (the session was kept)", code)
	}

	// The same holds with the policy on and the passkey hostname unreadable:
	// whether bob must enroll cannot be told, so no session is minted.
	_, token = signedIn(t, f.loginBob(t))
	f.policy.set(true, nil)
	f.srv.Passkeys = passkeysUnreadable(emptyStore())
	if w := f.loginBob(t); w.Code != http.StatusInternalServerError {
		t.Errorf("sign-in with the passkey hostname unreadable: %d %s; want 500", w.Code, w.Body.String())
	}
	if code, _, _ := refresh(t, f.srv, token); code != http.StatusServiceUnavailable {
		t.Errorf("mobile refresh with the passkey hostname unreadable: %d; want 503", code)
	}
}

// A saved hostname that fails validation (edited outside k8sCenter) is in
// force nowhere. Passkey ceremonies still refuse it with 503, but the policy
// has no effect, as with no hostname: a password sign-in (such as one with
// recover-admin's one-time password) gets a full session, and step-up
// offers the password, so an admin can reach Settings and correct it.
func TestPasskeyPolicy_InvalidSavedHostnameHasNoEffect(t *testing.T) {
	f := newPolicyFixture(t)
	f.policy.set(true, nil)
	pkStore := emptyStore()
	invalid := &memHostname{h: store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}}
	f.srv.Passkeys = passkey.NewWithHostnames(passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, invalid), pkStore, pkStore.Users())

	if w := f.post("/login/begin", nil, nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("passkey sign-in with an invalid saved hostname = %d %s; want 503", w.Code, w.Body.String())
	}
	access, _ := signedIn(t, f.loginBob(t))
	if got := tokenScope(t, f.srv, access); got != "" {
		t.Errorf("password sign-in under the policy with an invalid saved hostname: scope %q; want a full session", got)
	}
	// carol holds a passkey, so with a hostname in force she could step up
	// only with it.
	if err := pkStore.Users().Create(t.Context(), auth.UserRecord{ID: "carol-id", Username: "carol", Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pkStore.AddPasskey(t.Context(), auth.PasskeyCredential{UserID: "carol-id", CredentialID: []byte("carol"), RPID: "10.0.0.5"}); err != nil {
		t.Fatal(err)
	}
	carol := &auth.User{ID: "carol-id", Username: "carol", Provider: "local"}
	methods, err := f.srv.stepUpMethods(t.Context(), carol)
	if err != nil || len(methods) != 1 || methods[0] != auth.StepUpMethodPassword {
		t.Errorf("step-up methods for a passkey account with an invalid saved hostname = %v, %v; want the password", methods, err)
	}
}

// R17 is about local passwords: OIDC and LDAP accounts are never
// enroll-only, and the policy is not even read for them.
func TestSessionScope_OtherProvidersUnaffected(t *testing.T) {
	f := newPolicyFixture(t)
	f.policy.set(true, nil)
	for _, provider := range []string{"oidc", "ldap"} {
		scope, err := f.srv.sessionScope(t.Context(), &auth.User{ID: "x", Username: "x", Provider: provider})
		if err != nil || scope != "" {
			t.Errorf("%s user under the policy: scope %q, %v; want a full session", provider, scope, err)
		}
	}
	if f.policy.reads != 0 {
		t.Errorf("the policy was read %d times for non-local users; want 0", f.policy.reads)
	}
}

// New reads the policy from the settings service, and has no policy source
// without one: a nil service must not become a non-nil source, which would
// panic on the first sign-in of an install without a database.
func TestPasskeyPolicyDefault(t *testing.T) {
	base := testServer(t)
	deps := func(settings *store.SettingsService) Deps {
		return Deps{Config: base.Config, Logger: base.Logger, TokenManager: base.TokenManager,
			Sessions: base.Sessions, RateLimiter: base.RateLimiter, AuditLogger: &recordingAuditLogger{},
			SettingsService: settings, ReadyFn: func() bool { return true }}
	}
	settings := store.NewSettingsService(nil, "")
	if got := New(deps(settings)).PasskeyPolicy; got != PasskeyPolicySource(settings) {
		t.Errorf("PasskeyPolicy with a settings service = %v; want the service", got)
	}
	if got := New(deps(nil)).PasskeyPolicy; got != nil {
		t.Errorf("PasskeyPolicy without a settings service = %#v; want nil", got)
	}
}

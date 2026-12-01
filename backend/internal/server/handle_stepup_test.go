package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// grantStepUp opens a step-up window for the session the access token
// belongs to, as a successful re-verification would.
func grantStepUp(t *testing.T, srv *Server, token string) {
	t.Helper()
	claims, err := srv.TokenManager.ValidateAccessToken(token)
	if err != nil {
		t.Fatalf("ValidateAccessToken: %v", err)
	}
	if _, err := srv.StepUpGrants.Grant(context.Background(), claims.SessionID, claims.Subject, auth.StepUpMethodPassword, auth.StepUpWindow); err != nil {
		t.Fatalf("Grant: %v", err)
	}
}

// guardedRoutes are the PR1 routes that need a step-up window (R23), as
// mounted on the real router. Secret reveal is covered separately because
// testServer has no resource handler.
var guardedRoutes = []struct{ method, path, body string }{
	{http.MethodPost, "/api/v1/users", `{"username":"bob","password":"password1234","roles":["viewer"]}`},
	{http.MethodDelete, "/api/v1/users/some-id", ""},
	{http.MethodPut, "/api/v1/users/some-id/password", `{"password":"password5678"}`},
	{http.MethodPut, "/api/v1/settings", `{}`},
	{http.MethodPost, "/api/v1/clusters", `{}`},
	{http.MethodDelete, "/api/v1/clusters/some-cluster", ""},
}

// stepUpError decodes a 428 body.
type stepUpError struct {
	Error struct {
		Code   int    `json:"code"`
		Reason string `json:"reason"`
		Extra  struct {
			Methods       []string `json:"methods"`
			WindowSeconds int      `json:"windowSeconds"`
		} `json:"extra"`
	} `json:"error"`
}

func assertStepUpRequired(t *testing.T, w *httptest.ResponseRecorder, wantMethods ...string) {
	t.Helper()
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d, want 428; body %s", w.Code, w.Body.String())
	}
	var e stepUpError
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode 428 body: %v", err)
	}
	if e.Error.Reason != stepUpRequiredReason {
		t.Errorf("reason = %q, want %q", e.Error.Reason, stepUpRequiredReason)
	}
	if strings.Join(e.Error.Extra.Methods, ",") != strings.Join(wantMethods, ",") {
		t.Errorf("methods = %v, want %v", e.Error.Extra.Methods, wantMethods)
	}
	if e.Error.Extra.WindowSeconds != int(auth.StepUpWindow.Seconds()) {
		t.Errorf("windowSeconds = %d, want %d", e.Error.Extra.WindowSeconds, int(auth.StepUpWindow.Seconds()))
	}
}

func serve(srv *Server, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	return w
}

// Every guarded route refuses without a window, audits the refusal, and
// passes the guard once a window is open.
func TestRequireStepUp_GuardedRoutes(t *testing.T) {
	srv := testServer(t)
	rec := &captureAudit{}
	srv.AuditLogger = rec
	token, _ := loginAdmin(t, srv)

	for _, rt := range guardedRoutes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			before := len(rec.entries)
			w := serve(srv, authedRequest(rt.method, rt.path, token, rt.body))
			assertStepUpRequired(t, w, auth.StepUpMethodPassword)

			var denied bool
			for _, e := range rec.entries[before:] {
				if e.Action == audit.ActionStepUp && e.Result == audit.ResultDenied && strings.Contains(e.Detail, rt.path) {
					denied = true
				}
			}
			if !denied {
				t.Error("refusal not audited as a denied step_up")
			}
		})
	}

	// With a window the request reaches the handler, which here answers
	// that the user does not exist.
	grantStepUp(t, srv, token)
	if w := serve(srv, authedRequest(http.MethodDelete, "/api/v1/users/some-id", token, "")); w.Code == http.StatusPreconditionRequired {
		t.Errorf("with a window: status %d, want the handler's answer", w.Code)
	}
}

// Secret reveal carries the guard on the route the server registers.
func TestRequireStepUp_SecretReveal(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	srv.ResourceHandler = &resources.Handler{}
	r := chi.NewRouter()
	r.Use(middleware.Auth(srv.TokenValidator))
	srv.registerResourceRoutes(r)

	req := authedRequest(http.MethodGet, "/resources/secrets/default/db/reveal/password", token, "")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assertStepUpRequired(t, w, auth.StepUpMethodPassword)
}

// Covers AE7: ending the window makes the next guarded call ask again.
func TestStepUpEnd_ClosesWindow(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	if w := serve(srv, authedRequest(http.MethodDelete, "/api/v1/auth/stepup", token, "")); w.Code != http.StatusOK {
		t.Fatalf("DELETE /auth/stepup = %d: %s", w.Code, w.Body.String())
	}
	assertStepUpRequired(t, serve(srv, authedRequest(http.MethodPut, "/api/v1/settings", token, `{}`)), auth.StepUpMethodPassword)
}

func TestStepUpStatus(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)

	read := func() stepUpStatus {
		t.Helper()
		w := serve(srv, authedRequest(http.MethodGet, "/api/v1/auth/stepup", token, ""))
		if w.Code != http.StatusOK {
			t.Fatalf("GET /auth/stepup = %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data stepUpStatus `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp.Data
	}

	if st := read(); st.Active || st.ExpiresAt != nil || strings.Join(st.Methods, ",") != auth.StepUpMethodPassword {
		t.Errorf("before grant: %+v", st)
	}
	grantStepUp(t, srv, token)
	st := read()
	if !st.Active || st.Method != auth.StepUpMethodPassword || st.ExpiresAt == nil {
		t.Fatalf("after grant: %+v", st)
	}
	if st.RemainingSeconds <= 0 || st.RemainingSeconds > int(auth.StepUpWindow.Seconds()) {
		t.Errorf("remainingSeconds = %d", st.RemainingSeconds)
	}
}

// A window belongs to one sign-in session: a second session of the same
// user, or a token with no session id, does not inherit it.
func TestRequireStepUp_ScopedToSession(t *testing.T) {
	srv := testServer(t)
	tokenA, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, tokenA)

	loginB := postLogin(t, srv, map[string]string{"username": "admin", "password": "password1234"}, "192.0.2.9:1")
	var resp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(loginB.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	assertStepUpRequired(t, serve(srv, authedRequest(http.MethodPut, "/api/v1/settings", resp.Data.AccessToken, `{}`)), auth.StepUpMethodPassword)

	claims, _ := srv.TokenManager.ValidateAccessToken(tokenA)
	noSID, err := srv.TokenManager.IssueAccessToken(&auth.User{
		ID: claims.Subject, Username: claims.Username, Provider: claims.Provider, Roles: claims.Roles,
	})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	assertStepUpRequired(t, serve(srv, authedRequest(http.MethodPut, "/api/v1/settings", noSID, `{}`)), auth.StepUpMethodPassword)
}

// An expired window counts as none.
func TestRequireStepUp_ExpiredGrant(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	claims, _ := srv.TokenManager.ValidateAccessToken(token)
	if _, err := srv.StepUpGrants.Grant(context.Background(), claims.SessionID, claims.Subject, auth.StepUpMethodPassword, time.Nanosecond); err != nil {
		t.Fatalf("Grant: %v", err)
	}
	time.Sleep(time.Millisecond)
	assertStepUpRequired(t, serve(srv, authedRequest(http.MethodPut, "/api/v1/settings", token, `{}`)), auth.StepUpMethodPassword)
}

// Logout ends the session's window.
func TestLogout_EndsStepUpWindow(t *testing.T) {
	srv := testServer(t)
	token, cookies := loginAdmin(t, srv)
	grantStepUp(t, srv, token)
	claims, _ := srv.TokenManager.ValidateAccessToken(token)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	if w := serve(srv, req); w.Code != http.StatusOK {
		t.Fatalf("logout = %d", w.Code)
	}
	if _, ok, _ := srv.StepUpGrants.Active(context.Background(), claims.SessionID, claims.Subject); ok {
		t.Error("step-up window survived logout")
	}
}

// failingStepUpStore reports an error from every read.
type failingStepUpStore struct{ auth.StepUpStore }

func (failingStepUpStore) Active(context.Context, string, string) (auth.StepUpGrant, bool, error) {
	return auth.StepUpGrant{}, false, errors.New("database down")
}

// A grant store that cannot be read refuses the guarded action.
func TestRequireStepUp_FailsClosed(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	srv.StepUpGrants = failingStepUpStore{auth.NewMemoryStepUpStore()}
	w := serve(srv, authedRequest(http.MethodPut, "/api/v1/settings", token, `{}`))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestStepUpMethods(t *testing.T) {
	cases := map[string]string{"local": "password", "ldap": "password", "oidc": "oidc"}
	for provider, want := range cases {
		if got := strings.Join(stepUpMethods(&auth.User{Provider: provider}), ","); got != want {
			t.Errorf("%s: methods = %s, want %s", provider, got, want)
		}
	}
}

// --- U3: password and LDAP re-verification ---

func postStepUpPassword(srv *Server, token, body string) *httptest.ResponseRecorder {
	return serve(srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/password", token, body))
}

func activeGrant(t *testing.T, srv *Server, token string) (auth.StepUpGrant, bool) {
	t.Helper()
	claims, err := srv.TokenManager.ValidateAccessToken(token)
	if err != nil {
		t.Fatalf("ValidateAccessToken: %v", err)
	}
	g, ok, err := srv.StepUpGrants.Active(context.Background(), claims.SessionID, claims.Subject)
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	return g, ok
}

func TestStepUpPassword_LocalOpensWindow(t *testing.T) {
	srv := testServer(t)
	rec := &captureAudit{}
	srv.AuditLogger = rec
	token, _ := loginAdmin(t, srv)

	w := postStepUpPassword(srv, token, `{"password":"password1234"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	g, ok := activeGrant(t, srv, token)
	if !ok || g.Method != auth.StepUpMethodPassword {
		t.Fatalf("grant = %+v, active %v; want an active password grant", g, ok)
	}
	var audited bool
	for _, e := range rec.entries {
		if e.Action == audit.ActionStepUp && e.Result == audit.ResultSuccess {
			audited = true
		}
	}
	if !audited {
		t.Error("successful re-verification not audited")
	}
	if w := serve(srv, authedRequest(http.MethodDelete, "/api/v1/users/some-id", token, "")); w.Code == http.StatusPreconditionRequired {
		t.Error("guarded action still refused after re-verification")
	}
}

func TestStepUpPassword_WrongPassword(t *testing.T) {
	srv := testServer(t)
	rec := &captureAudit{}
	srv.AuditLogger = rec
	token, _ := loginAdmin(t, srv)

	if w := postStepUpPassword(srv, token, `{"password":"wrong-password"}`); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if _, ok := activeGrant(t, srv, token); ok {
		t.Error("wrong password opened a window")
	}
	var audited bool
	for _, e := range rec.entries {
		if e.Action == audit.ActionStepUp && e.Result == audit.ResultFailure {
			audited = true
		}
	}
	if !audited {
		t.Error("failed re-verification not audited")
	}
}

// The account is always the caller's: naming another user, with that
// user's password, verifies nothing.
func TestStepUpPassword_IgnoresUsernameInBody(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	if _, err := srv.LocalAuth.CreateUser(context.Background(), "bob", "bobs-password", []string{"viewer"}, nil); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if w := postStepUpPassword(srv, token, `{"username":"bob","password":"bobs-password"}`); w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if _, ok := activeGrant(t, srv, token); ok {
		t.Error("another user's password opened the caller's window")
	}
}

// Covers AE13: the step-up allowance runs out on its own, and signing in
// still works for the same user afterwards.
func TestStepUpPassword_ThrottleSeparateFromLogin(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)

	var last int
	for range 6 {
		last = postStepUpPassword(srv, token, `{"password":"wrong-password"}`).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("sixth attempt = %d, want 429", last)
	}
	if w := postLogin(t, srv, map[string]string{"username": "admin", "password": "password1234"}, "192.0.2.50:1"); w.Code != http.StatusOK {
		t.Fatalf("login after step-up throttle = %d, want 200: %s", w.Code, w.Body.String())
	}
}

func TestStepUpPassword_OIDCUserRefused(t *testing.T) {
	srv := testServer(t)
	sid, _ := auth.NewSessionID()
	token, err := srv.TokenManager.IssueAccessToken(&auth.User{ID: "oidc:idp:sub-1", Username: "o", Provider: "oidc", SessionID: sid})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	w := postStepUpPassword(srv, token, `{"password":"anything"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"oidc"`) {
		t.Fatalf("status = %d body %s; want 400 naming the oidc method", w.Code, w.Body.String())
	}
}

func TestStepUpPassword_TokenWithoutSessionRefused(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	claims, _ := srv.TokenManager.ValidateAccessToken(token)
	noSID, _ := srv.TokenManager.IssueAccessToken(&auth.User{ID: claims.Subject, Username: claims.Username, Provider: "local", Roles: claims.Roles})
	if w := postStepUpPassword(srv, noSID, `{"password":"password1234"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// fakeDirectory stands in for an LDAP provider. It verifies a password only
// by DN, as auth.LDAPProvider.VerifyPassword does: it accepts one password
// for one DN and returns the identity it was built with, or err when set.
// Signing in by name (Authenticate) always fails, so a handler that looked
// the user up by their display name would fail these tests.
type fakeDirectory struct {
	dn       string
	password string
	user     *auth.User
	err      error
}

func (fakeDirectory) Authenticate(context.Context, auth.Credentials) (*auth.User, error) {
	return nil, auth.ErrInvalidCredentials
}

func (f fakeDirectory) VerifyPassword(_ context.Context, dn, password string) (*auth.User, error) {
	if f.err != nil {
		return nil, f.err
	}
	if dn != f.dn || password != f.password {
		return nil, auth.ErrInvalidCredentials
	}
	return f.user, nil
}

func (fakeDirectory) Type() string { return "ldap" }

func TestStepUpPassword_LDAP(t *testing.T) {
	const dn = "uid=bob,dc=example,dc=com"
	const id = "ldap:corp:" + dn
	// The shape LDAPProvider.mapToUser produces: Username is the entry's cn
	// (a display name the login search would never match), the id carries
	// the DN.
	ldapUser := &auth.User{ID: id, Username: "Bob Smith", Provider: "ldap"}
	directoryDown := fmt.Errorf("%w: connect: refused", auth.ErrLDAPTransient)

	cases := []struct {
		name     string
		dirUser  *auth.User
		dirErr   error
		password string
		want     int
	}{
		{"same identity", ldapUser, nil, "right", http.StatusOK},
		{"wrong password", ldapUser, nil, "wrong", http.StatusForbidden},
		{"directory returns another identity", &auth.User{ID: "ldap:corp:uid=eve,dc=example,dc=com", Username: "Bob Smith", Provider: "ldap"}, nil, "right", http.StatusForbidden},
		{"directory unavailable", ldapUser, directoryDown, "right", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			srv.AuthRegistry.RegisterCredential("corp", "Corp LDAP", fakeDirectory{dn: dn, password: "right", user: tc.dirUser, err: tc.dirErr})
			sid, _ := auth.NewSessionID()
			u := *ldapUser
			u.SessionID = sid
			token, err := srv.TokenManager.IssueAccessToken(&u)
			if err != nil {
				t.Fatalf("IssueAccessToken: %v", err)
			}
			if w := postStepUpPassword(srv, token, `{"password":"`+tc.password+`"}`); w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			_, ok := activeGrant(t, srv, token)
			if ok != (tc.want == http.StatusOK) {
				t.Errorf("window open = %v, want %v", ok, tc.want == http.StatusOK)
			}
		})
	}
}

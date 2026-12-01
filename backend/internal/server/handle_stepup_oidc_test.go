package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/oidctest"
)

const oidcAlice = "oidc:corp:" + oidctest.DefaultSubject

// oidcStepUpServer is testServer with an OIDC provider "corp" backed by an
// in-process IdP, and audit entries captured.
func oidcStepUpServer(t *testing.T) (*Server, *oidctest.IdP, *captureAudit) {
	t.Helper()
	srv := testServer(t)
	rec := &captureAudit{}
	srv.AuditLogger = rec
	idp := oidctest.New(t, "k8scenter", "http://k8scenter.test/api/v1/auth/oidc/corp/callback")
	p, err := auth.NewOIDCProvider(context.Background(), auth.OIDCProviderConfig{
		ID:           "corp",
		IssuerURL:    idp.URL,
		ClientID:     "k8scenter",
		ClientSecret: "secret",
		RedirectURL:  "http://k8scenter.test/api/v1/auth/oidc/corp/callback",
	}, srv.OIDCStateStore, srv.Logger)
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}
	srv.AuthRegistry.RegisterOIDC("corp", p)
	return srv, idp, rec
}

// oidcToken issues an access token for an OIDC user with a sign-in session.
func oidcToken(t *testing.T, srv *Server, subject string) string {
	t.Helper()
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID: %v", err)
	}
	token, err := srv.TokenManager.IssueAccessToken(&auth.User{ID: subject, Username: "alice", Provider: "oidc", Roles: []string{"user"}, SessionID: sid})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	return token
}

// startOIDCStepUp calls the start endpoint and returns the authorization URL
// and the binder cookie it set.
func startOIDCStepUp(t *testing.T, srv *Server, token, body string) (string, *http.Cookie) {
	t.Helper()
	w := serve(srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/oidc/start", token, body))
	if w.Code != http.StatusOK {
		t.Fatalf("start: status %d body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			AuthorizationURL string `json:"authorizationUrl"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Data.AuthorizationURL == "" {
		t.Fatalf("start: bad body %s (%v)", w.Body.String(), err)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == stepUpBinderCookie {
			return resp.Data.AuthorizationURL, c
		}
	}
	t.Fatal("start set no binder cookie")
	return "", nil
}

// oidcCallback sends the IdP's redirect back to the callback, with cookie
// when it is not nil.
func oidcCallback(srv *Server, query url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/corp/callback?"+query.Encode(), nil)
	if cookie != nil {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	return serve(srv, req)
}

func codeQuery(code, state string) url.Values {
	return url.Values{"code": {code}, "state": {state}}
}

// stepUpAudits returns the step-up audit entries with the given result.
func stepUpAudits(rec *captureAudit, result audit.Result) []audit.Entry {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var out []audit.Entry
	for _, e := range rec.entries {
		if e.Action == audit.ActionStepUp && e.Result == result {
			out = append(out, e)
		}
	}
	return out
}

func TestStepUpOIDCStart(t *testing.T) {
	srv, _, _ := oidcStepUpServer(t)
	token := oidcToken(t, srv, oidcAlice)

	authURL, cookie := startOIDCStepUp(t, srv, token, "")
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if q := u.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
		t.Errorf("prompt=%q max_age=%q, want login and 0", q.Get("prompt"), q.Get("max_age"))
	}
	if kind, ok := srv.OIDCStateStore.PeekKind(u.Query().Get("state")); !ok || kind != auth.OIDCFlowStepUp {
		t.Errorf("stored flow kind = %q (found %v), want step-up", kind, ok)
	}
	// testServer runs in dev mode (plain HTTP); Secure follows !Dev like the
	// sign-in access-token cookie.
	if !cookie.HttpOnly || cookie.Secure != !srv.Config.Dev || cookie.SameSite != http.SameSiteLaxMode ||
		cookie.Path != "/api/v1/auth/oidc/corp/callback" || cookie.MaxAge != int(auth.OIDCStateTTL.Seconds()) {
		t.Errorf("binder cookie = %+v", cookie)
	}
}

func TestStepUpOIDCStart_Refusals(t *testing.T) {
	srv, _, _ := oidcStepUpServer(t)
	local, _ := loginAdmin(t, srv)
	noSID, err := srv.TokenManager.IssueAccessToken(&auth.User{ID: oidcAlice, Username: "alice", Provider: "oidc", Roles: []string{"user"}})
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	for name, tc := range map[string]struct {
		token  string
		status int
	}{
		"local user":            {local, http.StatusBadRequest},
		"unregistered provider": {oidcToken(t, srv, "oidc:gone:alice"), http.StatusBadRequest},
		"token without session": {noSID, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			w := serve(srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/oidc/start", tc.token, ""))
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %s", w.Code, tc.status, w.Body.String())
			}
		})
	}
}

// AE6: a fresh IdP sign-in in the popup opens the window for the session
// that started it, and mints no session.
func TestStepUpOIDCCallback_OpensWindow(t *testing.T) {
	srv, idp, rec := oidcStepUpServer(t)
	token := oidcToken(t, srv, oidcAlice)
	authURL, cookie := startOIDCStepUp(t, srv, token, "")
	code, state := idp.Authorize(t, authURL)

	w := oidcCallback(srv, codeQuery(code, state), cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "<script>"+stepUpCloseScript+"</script>") {
		t.Error("success page does not close itself")
	}
	if w.Header().Get("Content-Security-Policy") != stepUpPageCSP {
		t.Errorf("CSP = %q", w.Header().Get("Content-Security-Policy"))
	}
	for _, c := range w.Result().Cookies() {
		if c.Name != stepUpBinderCookie || c.MaxAge >= 0 {
			t.Errorf("callback set cookie %q (MaxAge %d); want only the binder cleared", c.Name, c.MaxAge)
		}
	}

	g, ok := activeGrant(t, srv, token)
	if !ok || g.Method != auth.StepUpMethodOIDC {
		t.Fatalf("grant = %+v active=%v, want an oidc window", g, ok)
	}
	if got := stepUpAudits(rec, audit.ResultSuccess); len(got) != 1 || got[0].Detail != "method: oidc" {
		t.Errorf("success audits = %+v", got)
	}
}

func TestStepUpOIDCCallback_Refused(t *testing.T) {
	cases := map[string]struct {
		claims map[string]any
		cookie func(real *http.Cookie) *http.Cookie
		detail string
	}{
		"different account": {
			claims: map[string]any{"sub": "mallory"},
			detail: "OIDC step-up signed in a different account",
		},
		"sign-in from before the request (silent SSO)": {
			claims: map[string]any{"auth_time": time.Now().Add(-time.Hour).Unix()},
			detail: "OIDC step-up was not a fresh sign-in",
		},
		"no auth_time": {
			claims: map[string]any{"auth_time": nil},
			detail: "OIDC step-up was not a fresh sign-in",
		},
		"no binder cookie": {
			cookie: func(*http.Cookie) *http.Cookie { return nil },
			detail: "OIDC step-up finished in a browser that did not start it",
		},
		"another browser's binder": {
			cookie: func(c *http.Cookie) *http.Cookie {
				return &http.Cookie{Name: c.Name, Value: strings.Repeat("ab", 32)}
			},
			detail: "OIDC step-up finished in a browser that did not start it",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv, idp, rec := oidcStepUpServer(t)
			token := oidcToken(t, srv, oidcAlice)
			authURL, cookie := startOIDCStepUp(t, srv, token, "")
			if tc.cookie != nil {
				cookie = tc.cookie(cookie)
			}
			idp.SetClaims(tc.claims)
			code, state := idp.Authorize(t, authURL)

			w := oidcCallback(srv, codeQuery(code, state), cookie)
			if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "<script>") {
				t.Errorf("status %d body %s; want a failure page that stays open", w.Code, w.Body.String())
			}
			if _, ok := activeGrant(t, srv, token); ok {
				t.Error("a refused step-up opened a window")
			}
			if got := stepUpAudits(rec, audit.ResultFailure); len(got) != 1 || got[0].Detail != tc.detail {
				t.Errorf("failure audits = %+v, want one with detail %q", got, tc.detail)
			}
		})
	}
}

func TestStepUpOIDCCallback_IdPError(t *testing.T) {
	srv, _, rec := oidcStepUpServer(t)
	token := oidcToken(t, srv, oidcAlice)
	authURL, cookie := startOIDCStepUp(t, srv, token, "")
	u, _ := url.Parse(authURL)

	w := oidcCallback(srv, url.Values{"error": {"access_denied"}, "state": {u.Query().Get("state")}}, cookie)
	// A step-up the user cancelled at the IdP must not land the popup on the
	// sign-in page.
	if w.Code != http.StatusOK || strings.Contains(w.Header().Get("Location"), "/login") {
		t.Fatalf("status %d location %q; want the step-up failure page", w.Code, w.Header().Get("Location"))
	}
	if got := stepUpAudits(rec, audit.ResultFailure); len(got) != 1 || got[0].Detail != "OIDC error: access_denied" {
		t.Errorf("failure audits = %+v", got)
	}
}

func TestStepUpOIDCCallback_StateReuseRejected(t *testing.T) {
	srv, idp, _ := oidcStepUpServer(t)
	token := oidcToken(t, srv, oidcAlice)
	authURL, cookie := startOIDCStepUp(t, srv, token, "")
	code, state := idp.Authorize(t, authURL)
	if w := oidcCallback(srv, codeQuery(code, state), cookie); w.Code != http.StatusOK {
		t.Fatalf("first callback: status %d", w.Code)
	}
	claims, _ := srv.TokenManager.ValidateAccessToken(token)
	if err := srv.StepUpGrants.Revoke(context.Background(), claims.SessionID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	w := oidcCallback(srv, codeQuery(code, state), cookie)
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "error=invalid_state") {
		t.Errorf("replay: status %d location %q; want the invalid-state redirect", w.Code, w.Header().Get("Location"))
	}
	if _, ok := activeGrant(t, srv, token); ok {
		t.Error("replaying a used state opened a window")
	}
}

// When the popup is blocked the flow runs as a full redirect and returns to
// the stored path, which must be a same-origin path.
func TestStepUpOIDCCallback_FullRedirect(t *testing.T) {
	for name, tc := range map[string]struct {
		returnPath string
		subject    string
		want       string
	}{
		"returns to the page":       {"/workloads/pods?ns=a", oidctest.DefaultSubject, "/workloads/pods?ns=a&stepup=done"},
		"absolute URL refused":      {"https://evil.example/x", oidctest.DefaultSubject, "/?stepup=done"},
		"protocol-relative refused": {"//evil.example", oidctest.DefaultSubject, "/?stepup=done"},
		"backslash form refused":    {`/\evil.example`, oidctest.DefaultSubject, "/?stepup=done"},
		"failure says so on return": {"/settings", "mallory", "/settings?stepup=failed"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, idp, _ := oidcStepUpServer(t)
			token := oidcToken(t, srv, oidcAlice)
			body, _ := json.Marshal(map[string]any{"redirect": true, "returnPath": tc.returnPath})
			authURL, cookie := startOIDCStepUp(t, srv, token, string(body))
			idp.SetClaims(map[string]any{"sub": tc.subject})
			code, state := idp.Authorize(t, authURL)

			w := oidcCallback(srv, codeQuery(code, state), cookie)
			if w.Code != http.StatusFound || w.Header().Get("Location") != tc.want {
				t.Errorf("status %d location %q, want 302 to %q", w.Code, w.Header().Get("Location"), tc.want)
			}
		})
	}
}

func TestSafeReturnPath(t *testing.T) {
	for in, want := range map[string]string{
		"/settings?tab=a":      "/settings?tab=a",
		"/":                    "/",
		"":                     "/",
		"settings":             "/",
		"https://evil.example": "/",
		"//evil.example":       "/",
		`/\evil.example`:       "/",
		"/\t/evil.example":     "/",
		"/\n/evil.example":     "/",
		"javascript:alert(1)":  "/",
		"/" + strings.Repeat("a", maxReturnPathLen): "/",
	} {
		if got := safeReturnPath(in); got != want {
			t.Errorf("safeReturnPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// R29: step-up callbacks do not spend the shared sign-in allowance, and the
// sign-in callback is still limited.
func TestStepUpOIDCCallback_SeparateFromLoginLimiter(t *testing.T) {
	srv, idp, _ := oidcStepUpServer(t)
	token := oidcToken(t, srv, oidcAlice)

	// Spend the per-IP sign-in allowance with bogus sign-in callbacks.
	for i := 0; i < 5; i++ {
		oidcCallback(srv, codeQuery("x", "unknown-state"), nil)
	}
	if w := oidcCallback(srv, codeQuery("x", "unknown-state"), nil); w.Code != http.StatusTooManyRequests {
		t.Fatalf("sign-in callback after the allowance: status %d, want 429", w.Code)
	}

	authURL, cookie := startOIDCStepUp(t, srv, token, "")
	code, state := idp.Authorize(t, authURL)
	if w := oidcCallback(srv, codeQuery(code, state), cookie); w.Code != http.StatusOK {
		t.Fatalf("step-up callback: status %d, want 200", w.Code)
	}
	if _, ok := activeGrant(t, srv, token); !ok {
		t.Error("step-up did not open a window while the sign-in limiter was exhausted")
	}
}

// The sign-in callback still signs users in through the kind-routed route.
func TestOIDCCallback_SignInStillWorks(t *testing.T) {
	srv, idp, _ := oidcStepUpServer(t)
	w := serve(srv, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/corp/login", nil))
	if w.Code != http.StatusFound {
		t.Fatalf("login: status %d", w.Code)
	}
	idp.SetClaims(map[string]any{"email": "alice@example.com", "email_verified": true})
	code, state := idp.Authorize(t, w.Header().Get("Location"))

	w = oidcCallback(srv, codeQuery(code, state), nil)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/auth/callback" {
		t.Fatalf("callback: status %d location %q; want the sign-in redirect", w.Code, w.Header().Get("Location"))
	}
	var gotAccess bool
	for _, c := range w.Result().Cookies() {
		gotAccess = gotAccess || c.Name == "oidc_access_token"
	}
	if !gotAccess {
		t.Error("sign-in issued no access token cookie")
	}
}

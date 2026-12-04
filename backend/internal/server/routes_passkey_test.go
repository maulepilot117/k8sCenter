package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// routeParam matches a chi URL parameter such as {id}.
var routeParam = regexp.MustCompile(`\{[^}]*\}`)

// passkeyRoute is a registered route a passkey rule applies to.
type passkeyRoute struct{ method, path string }

// walkPasskeyRoutes returns the server's public passkey routes (under
// /auth/passkey/) and its signed-in ones (the caller's passkeys and passkey
// step-up), with URL parameters filled in.
func walkPasskeyRoutes(t *testing.T, srv *Server) (public, signedIn []passkeyRoute) {
	t.Helper()
	err := chi.Walk(srv.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := routeParam.ReplaceAllString(strings.ReplaceAll(route, "/*/", "/"), "x")
		switch {
		case strings.HasPrefix(path, "/api/v1/auth/passkey/"):
			public = append(public, passkeyRoute{method, path})
		case strings.HasPrefix(path, "/api/v1/auth/me/passkeys"), strings.HasPrefix(path, "/api/v1/auth/stepup/passkey/"):
			signedIn = append(signedIn, passkeyRoute{method, path})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return public, signedIn
}

// Covers U10's route walk: every public passkey route refuses a request a
// cross-site form could send and sits behind the passkey limiter, and every
// signed-in passkey route sits in the authenticated group: it refuses a
// request without a token, sees the caller of a valid one (the handlers'
// own 401 for a missing user cannot stand in for the middleware), and
// enforces CSRF on state-changing methods. New passkey routes are covered as
// soon as they are registered.
func TestPasskeyRoutes_Walk(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	public, signedIn := walkPasskeyRoutes(t, p.srv)

	// The walk must see at least today's routes, or it proves nothing.
	for _, want := range []passkeyRoute{
		{http.MethodPost, "/api/v1/auth/passkey/login/begin"},
		{http.MethodPost, "/api/v1/auth/passkey/login/finish"},
	} {
		if !slices.Contains(public, want) {
			t.Errorf("public passkey routes %v lack %v", public, want)
		}
	}
	for _, want := range []passkeyRoute{
		{http.MethodGet, "/api/v1/auth/me/passkeys"},
		{http.MethodPost, "/api/v1/auth/stepup/passkey/begin"},
		{http.MethodPost, "/api/v1/auth/stepup/passkey/finish"},
	} {
		if !slices.Contains(signedIn, want) {
			t.Errorf("signed-in passkey routes %v lack %v", signedIn, want)
		}
	}

	for i, rt := range public {
		t.Run("public "+rt.method+" "+rt.path, func(t *testing.T) {
			// Each route gets its own client address, outside httptest's
			// default 192.0.2.1 that the sign-in above used, so its limiter
			// count starts at zero.
			addr := fmt.Sprintf("198.51.100.%d:4000", i+1)
			send := func(edit func(*http.Request)) int {
				req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
				req.RemoteAddr = addr
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Requested-With", "XMLHttpRequest")
				edit(req)
				return serve(p.srv, req).Code
			}
			if code := send(func(r *http.Request) { r.Header.Del("X-Requested-With") }); code != http.StatusForbidden {
				t.Errorf("without X-Requested-With = %d; want 403", code)
			}
			if code := send(func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }); code != http.StatusUnsupportedMediaType {
				t.Errorf("form encoded = %d; want 415", code)
			}
			// The passkey allowance, not a smaller one: every request up to
			// the rate is refused for its headers, never for its count.
			for i := 3; i <= PasskeyCeremonyRate; i++ {
				if code := send(func(r *http.Request) { r.Header.Del("X-Requested-With") }); code != http.StatusForbidden {
					t.Fatalf("request %d from one address = %d; want 403", i, code)
				}
			}
			if code := send(func(*http.Request) {}); code != http.StatusTooManyRequests {
				t.Errorf("request %d from one address = %d; want 429 from the passkey limiter", PasskeyCeremonyRate+1, code)
			}
		})
	}

	for _, rt := range signedIn {
		t.Run("signed-in "+rt.method+" "+rt.path, func(t *testing.T) {
			send := func(edit func(*http.Request)) int {
				req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Requested-With", "XMLHttpRequest")
				edit(req)
				return serve(p.srv, req).Code
			}
			if code := send(func(*http.Request) {}); code != http.StatusUnauthorized {
				t.Errorf("without a token = %d; want 401", code)
			}
			bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
			if code := send(bearer); code == http.StatusUnauthorized || code == http.StatusForbidden {
				t.Errorf("with a valid token = %d; want the handler's answer", code)
			}
			if rt.method != http.MethodGet && rt.method != http.MethodHead {
				code := send(func(r *http.Request) { bearer(r); r.Header.Del("X-Requested-With") })
				if code != http.StatusForbidden {
					t.Errorf("with a valid token but no X-Requested-With = %d; want 403", code)
				}
			}
		})
	}
}

// Covers KTD14's route list against the real router: every route an
// enroll-only session may use is registered as written, so renaming one
// cannot silently lock enroll-only users out; through the router, such a
// session reaches them and is refused elsewhere.
func TestEnrollRoutes_AreRegisteredAndServed(t *testing.T) {
	p := newPasskeyLogin(t, false)
	registered := map[string]bool{}
	err := chi.Walk(p.srv.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+strings.ReplaceAll(route, "/*/", "/")] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range middleware.EnrollRoutes() {
		if !registered[rt] {
			t.Errorf("enroll-only route %q is not registered", rt)
		}
	}

	token, err := p.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: p.userID, Username: "alice", Provider: "local", KubernetesUsername: "alice",
		Roles: []string{"admin"}, SessionEpoch: p.epoch, Scope: auth.ScopeEnroll,
	})
	if err != nil {
		t.Fatal(err)
	}
	// /auth/me is left to the registration check above: it reads the
	// cluster's informers, which this fixture does not run.
	for _, path := range []string{"/api/v1/auth/me/passkeys", "/api/v1/auth/stepup"} {
		if w := serve(p.srv, authedRequest(http.MethodGet, path, token, "")); w.Code != http.StatusOK {
			t.Errorf("enroll-only GET %s: %d %s; want 200", path, w.Code, w.Body.String())
		}
	}
	w := serve(p.srv, authedRequest(http.MethodGet, "/api/v1/cluster/info", token, ""))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), middleware.ReasonPasskeyEnrollmentRequired) {
		t.Errorf("enroll-only GET /api/v1/cluster/info: %d %s; want 403 naming enrollment", w.Code, w.Body.String())
	}
}

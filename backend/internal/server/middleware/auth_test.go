package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestAuth_RejectsNoToken(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))

	handler := Auth(auth.NewTokenValidator(tm, nil))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/cluster/info", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestAuth_RejectsInvalidToken(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))

	handler := Auth(auth.NewTokenValidator(tm, nil))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/cluster/info", nil)
	req.Header.Set("Authorization", "Bearer invalid-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestAuth_AcceptsValidToken(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))

	user := &auth.User{
		ID:                 "user-1",
		Username:           "admin",
		KubernetesUsername: "admin",
		KubernetesGroups:   []string{"system:masters"},
		Roles:              []string{"admin"},
	}

	token, err := tm.IssueAccessToken(user)
	if err != nil {
		t.Fatalf("IssueAccessToken failed: %v", err)
	}

	var gotUser *auth.User
	handler := Auth(auth.NewTokenValidator(tm, nil))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := auth.UserFromContext(r.Context())
		if ok {
			gotUser = u
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/cluster/info", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
	if gotUser == nil {
		t.Fatal("expected user in context")
	}
	if gotUser.Username != "admin" {
		t.Errorf("expected admin, got %s", gotUser.Username)
	}
}

func TestAuth_RejectsBadFormat(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))

	handler := Auth(auth.NewTokenValidator(tm, nil))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/cluster/info", nil)
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rec.Code)
	}
}

func TestAuthCookieOrBearer_AcceptsCookie(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	user := &auth.User{ID: "u1", Username: "admin", Roles: []string{"admin"}}
	token, err := tm.IssueAccessToken(user)
	if err != nil {
		t.Fatalf("IssueAccessToken failed: %v", err)
	}

	var gotUser *auth.User
	handler := AuthCookieOrBearer(auth.NewTokenValidator(tm, nil), "grafana_proxy_token")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := auth.UserFromContext(r.Context()); ok {
			gotUser = u
		}
		w.WriteHeader(http.StatusOK)
	}))

	// Browser navigation: no Authorization header, token in cookie only.
	req := httptest.NewRequest("GET", "/api/v1/monitoring/grafana/proxy/d/abc/x", nil)
	req.AddCookie(&http.Cookie{Name: "grafana_proxy_token", Value: token})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with cookie auth, got %d", rec.Code)
	}
	if gotUser == nil || gotUser.Username != "admin" {
		t.Fatalf("expected admin user in context, got %v", gotUser)
	}
}

func TestAuthCookieOrBearer_AcceptsBearer(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	user := &auth.User{ID: "u1", Username: "admin", Roles: []string{"admin"}}
	token, _ := tm.IssueAccessToken(user)

	handler := AuthCookieOrBearer(auth.NewTokenValidator(tm, nil), "grafana_proxy_token")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/monitoring/grafana/proxy/d/abc/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with bearer auth, got %d", rec.Code)
	}
}

func TestAuthCookieOrBearer_HeaderWinsOverInvalidCookie(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	user := &auth.User{ID: "u1", Username: "admin", Roles: []string{"admin"}}
	token, _ := tm.IssueAccessToken(user)

	var gotUser *auth.User
	handler := AuthCookieOrBearer(auth.NewTokenValidator(tm, nil), "grafana_proxy_token")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := auth.UserFromContext(r.Context()); ok {
			gotUser = u
		}
		w.WriteHeader(http.StatusOK)
	}))

	// Valid Bearer header AND a junk cookie: header wins, request succeeds.
	req := httptest.NewRequest("GET", "/api/v1/monitoring/grafana/proxy/d/abc/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.AddCookie(&http.Cookie{Name: "grafana_proxy_token", Value: "not-a-jwt"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 (header wins over invalid cookie), got %d", rec.Code)
	}
	if gotUser == nil || gotUser.Username != "admin" {
		t.Fatalf("expected admin from bearer token, got %v", gotUser)
	}
}

func TestAuthCookieOrBearer_RejectsNeither(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	handler := AuthCookieOrBearer(auth.NewTokenValidator(tm, nil), "grafana_proxy_token")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/monitoring/grafana/proxy/d/abc/x", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 with no credential, got %d", rec.Code)
	}
}

func TestAuthCookieOrBearer_RejectsInvalidCookie(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	handler := AuthCookieOrBearer(auth.NewTokenValidator(tm, nil), "grafana_proxy_token")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/monitoring/grafana/proxy/d/abc/x", nil)
	req.AddCookie(&http.Cookie{Name: "grafana_proxy_token", Value: "not-a-jwt"})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 with invalid cookie, got %d", rec.Code)
	}
}

func TestCSRF_BlocksStateChangingWithoutHeader(t *testing.T) {
	handler := CSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		req := httptest.NewRequest(method, "/api/v1/test", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403, got %d", method, rec.Code)
		}
	}
}

func TestCSRF_AllowsWithHeader(t *testing.T) {
	handler := CSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		req := httptest.NewRequest(method, "/api/v1/test", nil)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d", method, rec.Code)
		}
	}
}

func TestCSRF_AllowsGET(t *testing.T) {
	handler := CSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/test", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rec.Code)
	}
}

// epochSource is an auth.SessionEpochSource for middleware tests.
type epochSource struct {
	epochs map[string]int64
	err    error
}

func (e *epochSource) SessionEpoch(_ context.Context, id string) (int64, error) {
	if e.err != nil {
		return 0, e.err
	}
	if epoch, ok := e.epochs[id]; ok {
		return epoch, nil
	}
	return 0, auth.ErrUserNotFound
}

// Covers AE10 on every request path: a local token minted before the
// account's session epoch moved, or for a deleted account, is refused by
// the bearer middleware and by the Grafana cookie path; a token re-minted
// at the new epoch works; an unreadable epoch is a 503, not a sign-out.
func TestAuth_SessionEpoch(t *testing.T) {
	tm := auth.NewTokenManager([]byte("test-secret-key-32-bytes-long!!"))
	src := &epochSource{epochs: map[string]int64{"alice": 2}}
	v := auth.NewTokenValidator(tm, src)

	mint := func(id, provider string, epoch int64) string {
		t.Helper()
		tok, err := tm.IssueAccessToken(&auth.User{ID: id, Username: id, Provider: provider, SessionEpoch: epoch})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, found := auth.UserFromContext(r.Context()); !found || u.SessionEpoch == 0 && u.Provider == "local" {
			t.Errorf("handler reached without the token's user: %+v", u)
		}
		w.WriteHeader(http.StatusOK)
	})
	bearer := Auth(v)(ok)
	cookie := AuthCookieOrBearer(v, "grafana_proxy_token")(ok)

	for _, tc := range []struct {
		name  string
		token string
		dbErr error
		want  int
	}{
		{"current epoch", mint("alice", "local", 2), nil, http.StatusOK},
		{"older epoch", mint("alice", "local", 1), nil, http.StatusUnauthorized},
		{"deleted account", mint("bob", "local", 1), nil, http.StatusUnauthorized},
		{"oidc is not epoch-checked", mint("bob", "oidc", 0), nil, http.StatusOK},
		{"epoch unreadable", mint("carol", "local", 1), errors.New("connection refused"), http.StatusServiceUnavailable},
	} {
		src.err = tc.dbErr
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cluster/info", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		rec := httptest.NewRecorder()
		bearer.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("bearer, %s: %d; want %d", tc.name, rec.Code, tc.want)
		}

		req = httptest.NewRequest(http.MethodGet, "/api/v1/monitoring/grafana/proxy/d/x", nil)
		req.AddCookie(&http.Cookie{Name: "grafana_proxy_token", Value: tc.token})
		rec = httptest.NewRecorder()
		cookie.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("grafana cookie, %s: %d; want %d", tc.name, rec.Code, tc.want)
		}
	}

	// After an in-process bump, the old token stops at once and the token
	// re-minted at the new epoch works.
	src.err = nil
	old := mint("alice", "local", 2)
	src.epochs["alice"] = 3
	v.InvalidateEpoch("alice")
	for token, want := range map[string]int{old: http.StatusUnauthorized, mint("alice", "local", 3): http.StatusOK} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cluster/info", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		bearer.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("after the bump: %d; want %d", rec.Code, want)
		}
	}
}

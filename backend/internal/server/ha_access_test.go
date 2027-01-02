package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Each instance has independent auth, middleware, connection pool and in-memory state.
func TestManagedAccessHA(t *testing.T) {
	db := modelChoiceDB(t)
	newReplica := func() (*Server, func()) {
		cfg := db.Pool.Config()
		cfg.MaxConns = 4
		cfg.MinConns = 0
		pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		template := testServer(t)
		local := auth.NewLocalProvider(store.NewUserStore(pool), template.Logger)
		reg := auth.NewProviderRegistry()
		reg.RegisterCredential("local", "Local", local)
		return New(Deps{Config: template.Config, Logger: template.Logger, TokenManager: template.TokenManager,
			LocalAuth: local, AuthRegistry: reg, StepUpGrants: store.NewStepUpStore(pool),
			OIDCStateStore: store.NewAccessOIDCStateStore(pool, "test-issuer-state-key"),
			AuditLogger:    template.AuditLogger, Sessions: auth.NewSessionStore(), RateLimiter: middleware.NewRateLimiter(),
			Pilot: &ManagedAccess{Policy: store.NewAccessStore(pool), Hub: managedTestHub("https://unused.invalid")},
		}), pool.Close
	}
	a, stopA := newReplica()
	defer stopA()
	b, stopB := newReplica()
	defer stopB()
	accessToken, cookies := loginAdmin(t, a)
	var old string
	for _, c := range cookies {
		if c.Name == "refresh_token" {
			old = c.Value
		}
	}
	if old == "" {
		t.Fatal("missing refresh cookie")
	}
	get := func(s *Server, token string, code int) {
		t.Helper()
		w := serve(s, authedRequest("GET", "/api/v1/access/targets", token, ""))
		if w.Code != code {
			t.Fatalf("targets: got %d want %d", w.Code, code)
		}
	}
	post := func(s *Server, action, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/"+action, strings.NewReader(fmt.Sprintf(`{"refreshToken":%q}`, token)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("X-K8sCenter-Client", "mobile")
		return serve(s, req)
	}
	get(b, accessToken, 200)
	stopA()
	// Initial login replica has exited. Race rotations on its replacement and B.
	replacement, stopReplacement := newReplica()
	defer stopReplacement()
	attempts := make(chan *httptest.ResponseRecorder, 2)
	for _, s := range []*Server{replacement, b} {
		go func() { attempts <- post(s, "refresh", old) }()
	}
	first, second := <-attempts, <-attempts
	if second.Code == 200 {
		first, second = second, first
	}
	if first.Code != 200 || second.Code != 401 {
		t.Fatalf("rotation codes %d/%d", first.Code, second.Code)
	}
	var out struct {
		Data struct{ AccessToken, RefreshToken string }
	}
	if err := json.Unmarshal(first.Body.Bytes(), &out); err != nil || out.Data.RefreshToken == "" || out.Data.RefreshToken == old {
		t.Fatal("bad rotation")
	}
	stopB()
	get(replacement, out.Data.AccessToken, 200)
	next, stopNext := newReplica()
	defer stopNext()
	if w := post(next, "logout", out.Data.RefreshToken); w.Code != 200 {
		t.Fatalf("logout %d", w.Code)
	}
	get(replacement, out.Data.AccessToken, 401)
	get(replacement, accessToken, 401)
	for _, token := range []string{old, out.Data.RefreshToken} {
		if w := post(replacement, "refresh", token); w.Code != 401 {
			t.Fatalf("refresh after logout: %d", w.Code)
		}
	}
}

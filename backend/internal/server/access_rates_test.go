package server

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestManagedSharedAuthLimitsAndSetup(t *testing.T) {
	db := modelChoiceDB(t)
	ctx := t.Context()
	// No shared Go state between the two replicas, including connection pools.
	second, err := pgxpool.NewWithConfig(ctx, db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	replica := func(pool *pgxpool.Pool) *Server {
		template := testServer(t)
		template.Config.Auth.SetupToken = "test-setup-token"
		local := auth.NewLocalProvider(store.NewUserStore(pool), template.Logger)
		registry := auth.NewProviderRegistry()
		registry.RegisterCredential("local", "Local", local)
		rates := store.NewAccessRateStore(pool)
		return New(Deps{
			Config: template.Config, Logger: template.Logger, AuditLogger: template.AuditLogger,
			LocalAuth: local, AuthRegistry: registry, TokenManager: template.TokenManager,
			Pilot:              &ManagedAccess{Policy: store.NewAccessStore(pool)},
			FrontendPeers:      func(ip net.IP) bool { return ip.String() == "192.0.2.1" },
			RateLimiter:        middleware.NewSharedRateLimiter("login", 5, time.Minute, rates),
			PasskeyRateLimiter: middleware.NewSharedRateLimiter("passkey", PasskeyCeremonyRate, time.Minute, rates),
			RefreshRateLimiter: middleware.NewSharedRateLimiter("refresh", RefreshTokenRate, time.Minute, rates),
		})
	}
	servers := []*Server{replica(db.Pool), replica(second)}
	post := func(index int, path, body, clientIP string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/"+path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.1:3000"
		r.Header.Set("X-Real-IP", clientIP)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		servers[index%2].Router.ServeHTTP(w, r)
		return w
	}

	// Alternate replicas and frontend clients. Each IP has a separate budget,
	// while the case-folded account key shares one cap across all clients.
	for i := range 6 {
		name := []string{"person", "PERSON"}[i%2]
		body := fmt.Sprintf(`{"username":%q,"provider":"unknown","password":"placeholder"}`, name)
		w := post(i, "auth/login", body, fmt.Sprintf("192.0.2.%d", i+10))
		if i < 5 && w.Code != 400 || i == 5 && (w.Code != 429 || w.Header().Get("Retry-After") == "") {
			t.Fatalf("account attempt %d: %d, %s", i, w.Code, w.Body.String())
		}
	}
	for i := range 6 {
		w := post(i, "auth/login", "{}", "192.0.2.25")
		if i < 5 && w.Code != 400 || i == 5 && w.Code != 429 {
			t.Fatalf("IP attempt %d: %d", i, w.Code)
		}
	}
	// Restarts and a different route using the login bucket do not reset it.
	servers[0] = replica(db.Pool)
	if w := post(0, "setup/init", "{}", "192.0.2.25"); w.Code != 429 {
		t.Fatal("restart discarded shared IP cap", w.Code)
	}
	for _, tc := range []struct {
		limit int
		pick  func(*Server) *middleware.RateLimiter
	}{
		{PasskeyCeremonyRate, func(s *Server) *middleware.RateLimiter { return s.PasskeyRateLimiter }},
		{RefreshTokenRate, func(s *Server) *middleware.RateLimiter { return s.RefreshRateLimiter }},
	} {
		for i := range tc.limit + 1 {
			ok, retry, err := tc.pick(servers[i%2]).CheckKeyContext(ctx, "192.0.2.25")
			if err != nil || ok != (i < tc.limit) || !ok && retry < 1 {
				t.Fatalf("budget %d, attempt %d: %v, %d, %v", tc.limit, i, ok, retry, err)
			}
		}
	}

	start := make(chan struct{})
	results := make(chan int, 2)
	for i := range 2 {
		go func() {
			<-start
			body := fmt.Sprintf(`{"username":"admin%d","password":"password1234","setupToken":"test-setup-token"}`, i)
			results <- post(i, "setup/init", body, fmt.Sprintf("192.0.2.%d", i+30)).Code
		}()
	}
	close(start)
	a, b := <-results, <-results
	if !(a == 201 && b == 410 || a == 410 && b == 201) {
		t.Fatalf("setup must have exactly one winner: %d and %d", a, b)
	}
	if n, err := servers[1].LocalAuth.Store().Count(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestManagedSharedAuthConcurrencyAndExpiry(t *testing.T) {
	db := modelChoiceDB(t)
	ctx := t.Context()
	records := store.NewAccessRateStore(db.Pool)
	limit := middleware.NewSharedRateLimiter("login", 5, time.Minute, records)
	var wg sync.WaitGroup
	winners := make(chan bool, 24)
	for range cap(winners) {
		wg.Go(func() {
			ok, _, err := limit.CheckKeyContext(ctx, "shared")
			if err != nil {
				t.Error(err)
			}
			winners <- ok
		})
	}
	wg.Wait()
	close(winners)
	count := 0
	for ok := range winners {
		if ok {
			count++
		}
	}
	if count != 5 {
		t.Fatalf("concurrent winners: %d", count)
	}
	expire := func() {
		if _, err := db.Pool.Exec(ctx, "UPDATE access_rates SET expires_at=clock_timestamp()-interval '1 second'"); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	if ok, _, err := limit.CheckKeyContext(ctx, "shared"); err != nil || !ok {
		t.Fatal("expired window did not reset", err)
	}
	if err := records.CleanAccessRates(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, "SELECT count(*) FROM access_rates").Scan(&n); err != nil || n != 1 {
		t.Fatal("removed live budget", err)
	}
	expire()
	if err := records.CleanAccessRates(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, "SELECT count(*) FROM access_rates").Scan(&n); err != nil || n != 0 {
		t.Fatal("expired budget not removed", err)
	}
}

func TestManagedSharedAuthStoreUnavailable(t *testing.T) {
	limiter := middleware.NewSharedRateLimiter("login", 5, time.Minute, store.NewAccessRateStore(nil))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	w := httptest.NewRecorder()
	middleware.RateLimit(limiter)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unchecked request") })).ServeHTTP(w, req)
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
	s := testServer(t)
	s.RateLimiter = limiter
	w = httptest.NewRecorder()
	if !s.accountThrottle(w, req, "login", "member", audit.ActionLogin) || w.Code != 503 {
		t.Fatal("account lookup bypassed unavailable shared store", w.Code)
	}
}

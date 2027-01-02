package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const (
	defaultRate     = 5           // requests per window
	defaultWindow   = time.Minute // sliding window
	cleanupInterval = 5 * time.Minute
)

type bucket struct {
	tokens    int
	lastReset time.Time
}

// Keep a fixed number of locks so a sweep need only block one shard at a time.
type rateShard struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

// RateLimiter tracks request counts per IP using a fixed-window algorithm.
//
// Optional [audit.Logger] hook surfaces 429 rejections in the audit table.
// Set via [RateLimiter.SetAuditLogger] at server construction; nil logger
// means rate-limit hits are silent (the legacy behavior).
type RateLimiter struct {
	seed        maphash.Seed
	shards      [16]rateShard
	rate        int
	window      time.Duration
	auditLogger audit.Logger
	sharedCheck func(context.Context, string) (bool, int, error)
}

// SharedRateStore consumes one attempt in a database-clock fixed window.
type SharedRateStore interface {
	ConsumeAccessRate(ctx context.Context, scope, key string, rate int, window time.Duration) (bool, int, error)
}

// NewSharedRateLimiter preserves the existing 429 and audit paths while
// sharing the budget across all managed hub replicas. Failed checks never
// fall back to the process-local budget.
func NewSharedRateLimiter(scope string, rate int, window time.Duration, shared SharedRateStore) *RateLimiter {
	return &RateLimiter{sharedCheck: func(ctx context.Context, key string) (bool, int, error) {
		if shared == nil {
			return false, 0, errors.New("missing shared rate store")
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return shared.ConsumeAccessRate(ctx, scope, key, rate, window)
	}}
}

// CheckKeyContext lets HTTP callers distinguish a full bucket from a
// temporarily unavailable shared store.
func (rl *RateLimiter) CheckKeyContext(ctx context.Context, key string) (bool, int, error) {
	if rl.sharedCheck != nil {
		return rl.sharedCheck(ctx, key)
	}
	ok, retry := rl.CheckKey(key)
	return ok, retry, nil
}

// NewRateLimiter creates a rate limiter with default settings (5 req/min).
func NewRateLimiter() *RateLimiter {
	return NewRateLimiterWithRate(defaultRate, defaultWindow)
}

// NewRateLimiterWithRate creates a rate limiter with the specified rate and window.
func NewRateLimiterWithRate(rate int, window time.Duration) *RateLimiter {
	return &RateLimiter{
		seed:   maphash.MakeSeed(),
		rate:   rate,
		window: window,
	}
}

// SetAuditLogger attaches an audit logger so 429 rejections emit
// [audit.ActionRateLimited] entries. Issue #276 — without this, brute-force
// probing of rate-limited endpoints leaves no trace in the audit table.
// Safe to call once at startup; not safe to call concurrently with
// requests in flight (no lock — kept lock-free because typical wiring is
// "construct + SetAuditLogger + start serving").
func (rl *RateLimiter) SetAuditLogger(logger audit.Logger) {
	rl.auditLogger = logger
}

// CheckKey tests if the given key is within rate limits and returns the
// retry-after duration in seconds if rate-limited. Both values are
// computed under a single lock acquisition to avoid race conditions.
//
// The key is opaque — IP-based throttles pass the raw IP, account
// throttles pass a namespaced username like "login:alice" or
// "setup:bob" (audit finding P2-1 part 2, 2026-05-22). Callers are
// responsible for choosing non-colliding namespaces; the same limiter
// backs every keyspace, so a careless "alice"/"login:alice"/
// "10.0.0.1" mix would have shared accounting. The convention in this
// codebase is: bare IPs for IP throttles, "<purpose>:<account>" for
// account throttles.
func (rl *RateLimiter) CheckKey(key string) (allowed bool, retryAfterSec int) {
	if rl.sharedCheck != nil {
		ok, retry, err := rl.sharedCheck(context.Background(), key)
		if err != nil {
			return false, 1
		}
		return ok, retry
	}
	// The seeded hash selects a lock only. The full key identifies the budget.
	shard := &rl.shards[maphash.String(rl.seed, key)%uint64(len(rl.shards))]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.buckets == nil {
		shard.buckets = make(map[string]*bucket)
	}
	now := time.Now()
	b, ok := shard.buckets[key]
	if !ok {
		shard.buckets[key] = &bucket{tokens: 1, lastReset: now}
		return true, 0
	}
	elapsed := now.Sub(b.lastReset)
	if elapsed >= rl.window {
		*b = bucket{tokens: 1, lastReset: now}
		return true, 0
	}
	if b.tokens < rl.rate {
		b.tokens++
		return true, 0
	}
	// A denial does not consume a token or extend the fixed window.
	remaining := rl.window - elapsed
	return false, int(remaining.Seconds()) + 1
}

// StartCleanup removes stale entries periodically until the context is cancelled.
func (rl *RateLimiter) StartCleanup(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rl.cleanup()
			}
		}
	}()
}

func (rl *RateLimiter) cleanup() {
	now := time.Now()
	for i := range rl.shards {
		shard := &rl.shards[i]
		shard.mu.Lock()
		for key, b := range shard.buckets {
			if now.Sub(b.lastReset) >= rl.window*2 {
				delete(shard.buckets, key)
			}
		}
		shard.mu.Unlock()
	}
}

// extractIP parses the IP address from r.RemoteAddr, stripping the port.
// chi's RealIP middleware overwrites RemoteAddr with the client IP from
// X-Real-IP or X-Forwarded-For headers.
func extractIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// RemoteAddr may already be just an IP (no port)
		return r.RemoteAddr
	}
	return host
}

// RateLimit returns middleware that applies rate limiting per client IP.
// When the bucket is exhausted, the middleware emits an audit entry
// (if the limiter has an audit logger attached via [RateLimiter.SetAuditLogger])
// before returning 429. Audit-log writes do NOT block the response — they
// fail silently in the same request goroutine; a slow audit backend would
// only slow down already-rejected requests, never legitimate ones.
func RateLimit(limiter *RateLimiter) func(http.Handler) http.Handler {
	return rateLimitKeyed(limiter, extractIP)
}

// RateLimitByUser is [RateLimit] keyed on the authenticated user instead of the
// socket IP. In the default install every browser request reaches the backend
// through the frontend BFF, which does not forward the client address, so a
// per-IP bucket there is one bucket for the whole installation. Keying on the
// user gives each person their own budget.
//
// It must be mounted AFTER the Auth middleware so the user is in the request
// context. keyPrefix namespaces the key ("changes" gives "changes:user:..."),
// keeping it clear of bare-IP keys and other prefixes on a shared limiter. When
// no user is present (middleware mounted without Auth, a bug) it falls back to
// the IP so the route is never left unlimited.
func RateLimitByUser(limiter *RateLimiter, keyPrefix string) func(http.Handler) http.Handler {
	return rateLimitKeyed(limiter, func(r *http.Request) string {
		if u, ok := auth.UserFromContext(r.Context()); ok && u != nil {
			id := u.ID
			if id == "" {
				id = u.Username
			}
			if id != "" {
				return keyPrefix + ":user:" + u.Provider + ":" + id
			}
		}
		return extractIP(r)
	})
}

// rateLimitedUser names the authenticated user for the 429 audit entry, or ""
// on a route with no auth in front of it (the login and refresh limiters).
func rateLimitedUser(r *http.Request) string {
	if u, ok := auth.UserFromContext(r.Context()); ok && u != nil {
		return u.Username
	}
	return ""
}

// rateLimitKeyed is the shared 429 path. keyFn picks the bucket key; the audit
// entry's SourceIP is always the socket IP regardless of the key.
func rateLimitKeyed(limiter *RateLimiter, keyFn func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := extractIP(r)

			allowed, retryAfter, err := limiter.CheckKeyContext(r.Context(), keyFn(r))
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(api.Response{Error: &api.APIError{Code: 503, Message: "rate check unavailable, retry later"}})
				return
			}
			if !allowed {
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				json.NewEncoder(w).Encode(api.Response{
					Error: &api.APIError{
						Code:    429,
						Message: "rate limit exceeded",
						Detail:  fmt.Sprintf("try again in %d seconds", retryAfter),
					},
				})
				if logger := limiter.auditLogger; logger != nil {
					// Best-effort audit write. We deliberately ignore the
					// return value — if the audit backend is down, the
					// 429 response has already been sent and there's
					// nothing useful to do about a logging failure.
					_ = logger.Log(r.Context(), audit.Entry{
						Timestamp: time.Now(),
						User:      rateLimitedUser(r),
						SourceIP:  ip,
						Action:    audit.ActionRateLimited,
						Result:    audit.ResultDenied,
						Detail:    fmt.Sprintf("%s %s: rate limited (retry %ds)", r.Method, r.URL.Path, retryAfter),
					})
				}
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

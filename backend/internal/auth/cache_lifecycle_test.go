package auth

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func TestEpochInvalidationSplitsInFlightLookup(t *testing.T) {
	f := newValidatorFixture()
	f.src.mu.Lock()
	block, entered := make(chan struct{}), make(chan struct{})
	f.src.block, f.src.entered = block, entered
	f.src.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- f.v.CheckEpoch(t.Context(), "local", "u1", 3) }()
	defer func() { close(block); <-done }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no read")
	}
	f.src.mu.Lock()
	f.src.block = nil
	f.src.entered = nil
	f.src.mu.Unlock()
	f.src.set("u1", 4)
	f.v.InvalidateEpoch("u1")
	fresh := make(chan error, 1)
	go func() { fresh <- f.v.CheckEpoch(t.Context(), "local", "u1", 3) }()
	select {
	case err := <-fresh:
		if !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("revocation not observed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("joined invalidated flight")
	}
}
func TestSummaryEvictsOneAtCapacity(t *testing.T) {
	f := new(rulesFactory)
	c := NewRBACChecker(f, slog.Default())
	for i := range rbacCacheMaxSize + 3 {
		if _, err := c.GetSummary(t.Context(), &User{KubernetesUsername: fmt.Sprint(i)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.cache) != rbacCacheMaxSize {
		t.Fatalf("got %d keys", len(c.cache))
	}
	key := rbacCacheKey(fmt.Sprint(rbacCacheMaxSize+2), nil)
	if _, ok := c.cache[key]; !ok {
		t.Fatal("new insertion missing")
	}
	entry := c.cache[key]
	entry.expiresAt = time.Now().Add(-time.Second)
	c.cache[key] = entry
	before := len(f.asked)
	if _, err := c.GetSummary(t.Context(), &User{KubernetesUsername: fmt.Sprint(rbacCacheMaxSize + 2)}, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != before+1 || len(c.cache) != rbacCacheMaxSize {
		t.Fatal("expected fresh review and no extra eviction")
	}
}

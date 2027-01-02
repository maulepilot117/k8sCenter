package store

import (
	"errors"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"testing"
	"time"
)

func TestDurableAccessSession(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	s := NewAccessStore(pool)
	u := &auth.User{ID: "external", Provider: "oidc", SessionID: "family"}
	now := time.Now().Add(-time.Second)
	p, err := s.ObserveIdentity(ctx, access.Identity{Provider: "oidc", Instance: "test", Subject: "stable", ObservedAt: now, ExpiresAt: now.Add(15 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	create := func() {
		t.Helper()
		if err := s.LinkAccessSession(ctx, u.SessionID, p.ID, u.ID, u.Provider); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveAccessSession(ctx, auth.RefreshSession{SessionID: u.SessionID, Token: "first" + u.SessionID, UserID: u.ID, Provider: u.Provider, LastRevalidated: now, ExpiresAt: now.Add(time.Hour), CachedUser: u}, nil); err != nil {
			t.Fatal(err)
		}
	}
	create()
	restarted := NewAccessStore(pool)
	prev, err := restarted.ReadAccessSession(ctx, "firstfamily", false)
	if err != nil || prev.CachedUser == nil || prev.CachedUser.ID != u.ID {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, token := range []string{"second", "third"} {
		go func() {
			next := *prev
			next.Token = token
			next.ExpiresAt = now.Add(2 * time.Hour)
			results <- restarted.SaveAccessSession(ctx, next, prev)
		}()
	}
	a, b := <-results, <-results
	if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), auth.ErrSessionNotFound) {
		t.Fatal(a, b)
	}
	if id, admin, _, err := s.AccessPrincipal(ctx, u); err != nil || admin || id != p.ID {
		t.Fatal(id, admin, err)
	}
	if _, err := s.ReadAccessSession(ctx, prev.Token, false); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Fatal(err)
	}
	revoked, err := s.ReadAccessSession(ctx, prev.Token, true)
	if err != nil || !revoked.ExpiresAt.Equal(prev.ExpiresAt) {
		t.Fatal(err)
	}
	if _, _, _, err := restarted.AccessPrincipal(ctx, u); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Fatal(err)
	}
	u.SessionID = "another"
	create()
	for _, v := range []bool{true, false} {
		if _, err := pool.Exec(ctx, "UPDATE access_principals SET suspended=$1 WHERE id=$2", v, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := s.AccessPrincipal(ctx, u); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Fatal("session revived", err)
	}
}

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

type refreshLookupStore struct {
	auth.UserStore
	seen context.Context
	err  error
}

func (s *refreshLookupStore) GetByID(ctx context.Context, id string) (*auth.UserRecord, error) {
	s.seen = ctx
	if s.err != nil {
		return nil, s.err
	}
	return s.UserStore.GetByID(ctx, id)
}

func TestPilotRefreshProviderErrors(t *testing.T) {
	ctx := t.Context()
	db := modelChoiceDB(t)
	s := testServer(t)
	policy := store.NewAccessStore(db.Pool)
	s.Pilot = &ManagedAccess{Policy: policy}
	local := &refreshLookupStore{UserStore: store.NewUserStore(db.Pool)}
	s.LocalAuth = auth.NewLocalProvider(local, s.Logger)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().Add(-time.Minute)
	seed := func(id access.Identity, userID string) *auth.RefreshSession {
		t.Helper()
		p, err := policy.ObserveIdentity(ctx, id)
		must(err)
		session := &auth.RefreshSession{
			SessionID: "family-" + id.Provider, Token: "refresh-" + id.Provider, Provider: id.Provider,
			UserID: userID, LastRevalidated: at, ExpiresAt: at.Add(time.Hour),
		}
		must(policy.LinkAccessSession(ctx, session.SessionID, p.ID, userID, id.Provider))
		must(policy.SaveAccessSession(ctx, *session, nil))
		return session
	}

	t.Run("temporary local lookup failure permits retry", func(t *testing.T) {
		must(local.Create(ctx, auth.UserRecord{ID: "u", Username: "alice", K8sUsername: "alice", K8sGroups: []string{}, Roles: []string{"user"}}))
		session := seed(access.Identity{Provider: "local", Instance: "local", Subject: "u"}, "u")
		for _, tc := range []struct {
			err    error
			status int
		}{
			{context.DeadlineExceeded, http.StatusServiceUnavailable},
			{fmt.Errorf("lookup: %w", auth.ErrUserNotFound), http.StatusUnauthorized},
			{nil, http.StatusOK},
		} {
			local.err = tc.err
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/refresh", nil)
			r.AddCookie(&http.Cookie{Name: "refresh_token", Value: session.Token})
			w := httptest.NewRecorder()
			s.handleRefresh(w, r)
			if w.Code != tc.status || local.seen != r.Context() {
				t.Fatalf("lookup %v returned %d, want %d with request context", tc.err, w.Code, tc.status)
			}
		}
	})

	t.Run("LDAP evidence unavailable versus immutable subject changed", func(t *testing.T) {
		id := access.Identity{Provider: "ldap", Instance: "corp", Subject: "original", ObservedAt: at, ExpiresAt: at.Add(10 * time.Minute)}
		session := seed(id, "ldap:corp:uid=alice,dc=example")
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/refresh", nil)
		w := httptest.NewRecorder()
		// A failed group search returns the mapped user without directory evidence.
		user := &auth.User{ID: session.UserID, Username: "alice", Provider: "ldap"}
		got, _, _, err := s.finishLDAPRefresh(w, r, session, "alice", "corp", user, nil)
		if got != nil || !errors.Is(err, auth.ErrLDAPTransient) || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("missing evidence: %d, %v", w.Code, err)
		}
		_, err = policy.ReadAccessSession(ctx, session.Token, false)
		must(err)

		id.Subject = "different"
		err = policy.RenewDirectoryIdentity(ctx, session.SessionID, id)
		if !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("unexpected subject check: %v", err)
		}
		w = httptest.NewRecorder()
		_, _, _, err = s.finishLDAPRefresh(w, r, session, "alice", "corp", user, err)
		if !errors.Is(err, auth.ErrInvalidCredentials) || w.Code != http.StatusUnauthorized {
			t.Fatalf("changed subject: %d, %v", w.Code, err)
		}
		if _, err := policy.ReadAccessSession(ctx, session.Token, false); !errors.Is(err, auth.ErrSessionNotFound) {
			t.Fatal("changed subject preserved the session", err)
		}
	})
}

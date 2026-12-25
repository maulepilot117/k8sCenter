package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestAISessionResolver(t *testing.T) {
	f := newPolicyFixture(t)
	s := f.srv
	resolve := NewAISessionResolver(s.Sessions, s.AuthRegistry, f.epochs, s.Passkeys, f.policy, s.Logger)
	w := f.loginBob(t)
	_, cookie := signedIn(t, w)
	sid := storedSessionID(t, s, w)
	check := func(id, session string, want error) {
		t.Helper()
		u, end, err := resolve(t.Context(), id, session)
		if !errors.Is(err, want) {
			t.Fatalf("resolve error = %v, want %v", err, want)
		}
		if want == nil && (u == nil || u.ID != id || u.SessionID != session || u.Username != "bob" || !end.After(time.Now())) {
			t.Fatalf("unexpected live identity %v or expiry %v", u, end)
		}
		if want != nil && (u != nil || !end.IsZero()) {
			t.Fatal("identity leaked on failure")
		}
	}
	check(f.bobID, sid, nil)
	check("other", sid, contract.ErrDispatchDenied)
	check(f.bobID, "", contract.ErrDispatchDenied)
	check(f.bobID, "wrong", contract.ErrDispatchDenied)
	_, successor := signedIn(t, refreshWithCookie(t, s, cookie))
	check(f.bobID, sid, nil)
	f.policy.set(true, nil)
	check(f.bobID, sid, contract.ErrDispatchDenied)
	f.policy.set(false, nil)
	f.epochs.set(f.bobID, 0, errors.New("offline"))
	check(f.bobID, sid, contract.ErrDispatchUnavailable)
	f.epochs.set(f.bobID, 1, nil)
	check(f.bobID, sid, contract.ErrDispatchDenied)
	f.epochs.set(f.bobID, 0, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: "refresh_token", Value: successor})
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if got := serve(s, req).Code; got != http.StatusOK {
		t.Fatalf("logout status %d", got)
	}
	check(f.bobID, sid, contract.ErrDispatchDenied)
}

type aiDirectoryStub struct {
	fakeDirectory
	onRead func()
}

func (d aiDirectoryStub) RevalidateMembership(_ context.Context, dn, mappedName string) (*auth.User, error) {
	if dn != d.dn || mappedName != "bob" {
		return nil, auth.ErrInvalidCredentials
	}
	if d.onRead != nil {
		d.onRead()
	}
	return d.user, d.err
}

func TestAISessionExternal(t *testing.T) {
	s := testServer(t)
	resolve := NewAISessionResolver(s.Sessions, s.AuthRegistry, nil, nil, nil, s.Logger)
	const dn = "cn=test:ops,dc=org"
	id := "ldap:corp:" + dn
	now := time.Now()
	row := auth.RefreshSession{
		Token: "cookie", UserID: id, Provider: "ldap", SessionID: "sid",
		ExpiresAt: now.Add(time.Hour), LastRevalidated: now,
		CachedUser: &auth.User{ID: id, Provider: "ldap", Username: "Display Name", KubernetesUsername: "bob", KubernetesGroups: []string{"old"}},
	}
	s.Sessions.Store(row)
	d := &aiDirectoryStub{fakeDirectory: fakeDirectory{
		dn: dn, user: &auth.User{ID: id, Provider: "ldap", KubernetesUsername: "bob", KubernetesGroups: []string{"current"}},
	}}
	s.AuthRegistry.RegisterCredential("corp", "Corp", d)
	u, _, err := resolve(t.Context(), id, row.SessionID)
	if err != nil || u == nil || len(u.KubernetesGroups) != 1 || u.KubernetesGroups[0] != "current" || d.user.SessionID != "" {
		t.Fatalf("LDAP live lookup: %v %v", u, err)
	}
	d.user.KubernetesUsername = "renamed"
	if u, _, err = resolve(t.Context(), id, row.SessionID); u != nil || !errors.Is(err, contract.ErrDispatchDenied) {
		t.Errorf("changed LDAP identity accepted: %v %v", u, err)
	}
	d.user.KubernetesUsername = "bob"
	for cause, want := range map[error]error{auth.ErrLDAPTransient: contract.ErrDispatchUnavailable, auth.ErrInvalidCredentials: contract.ErrDispatchDenied} {
		d.err = cause
		if u, _, err = resolve(t.Context(), id, row.SessionID); u != nil || !errors.Is(err, want) {
			t.Fatalf("LDAP %v: got %v %v", cause, u, err)
		}
	}
	d.err = nil
	d.onRead = func() { s.Sessions.Revoke(row.Token) }
	if u, _, err = resolve(t.Context(), id, row.SessionID); u != nil || !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("session revoked during directory lookup: %v %v", u, err)
	}

	row.Provider, row.UserID = "oidc", "oidc:corp:bob"
	row.CachedUser = &auth.User{ID: row.UserID, Provider: "oidc", Username: "bob"}
	s.AuthRegistry.RegisterOIDC("corp", &auth.OIDCProvider{})
	s.Sessions.Store(row)
	u, end, err := resolve(t.Context(), row.UserID, row.SessionID)
	if err != nil || u == nil || row.CachedUser.SessionID != "" || end.After(now.Add(auth.AccessTokenLifetime)) {
		t.Fatalf("OIDC identity or freshness: %v %v %v", u, end, err)
	}
	row.LastRevalidated = now.Add(-auth.AccessTokenLifetime)
	s.Sessions.Store(row)
	if code, _, _ := refresh(t, s, row.Token); code != http.StatusOK {
		t.Fatalf("OIDC refresh status %d", code)
	}
	if _, _, err = resolve(t.Context(), row.UserID, row.SessionID); !errors.Is(err, contract.ErrDispatchUnavailable) {
		t.Fatalf("rotation renewed stale OIDC membership: %v", err)
	}
}

package server

import (
	"errors"
	"slices"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestMonitorOwner(t *testing.T) {
	f := newPolicyFixture(t)
	s := f.srv
	users := auth.NewMemoryUserStore()
	owner := NewMonitorOwner(users, s.Passkeys, f.policy, s.Logger)
	check := func(id, name string, groups []string, want error) {
		t.Helper()
		u, err := owner(t.Context(), id, name)
		if !errors.Is(err, want) || want != nil && u != nil {
			t.Fatalf("owner %q: %v, want %v", id, err, want)
		}
		if want == nil && (u == nil || u.ID != id || u.KubernetesUsername != name || u.SessionID != "" || !slices.Equal(u.KubernetesGroups, groups)) {
			t.Fatalf("unexpected identity for %q", id)
		}
	}
	denied := contract.ErrDispatchDenied
	check(f.bobID, "bob", nil, denied)
	record := auth.UserRecord{ID: f.bobID, Username: "bob", K8sUsername: "bob", K8sGroups: []string{"team"}}
	if err := users.Create(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	check(f.bobID, "bob", record.K8sGroups, nil)
	check(f.bobID, "renamed", nil, denied)
	f.policy.set(true, nil)
	check(f.bobID, "bob", nil, denied)
	f.policy.set(false, errors.New("offline"))
	check(f.bobID, "bob", nil, contract.ErrDispatchUnavailable)

	// Membership lookup alone does not prove that login is still enabled.
	check("ldap:corp:cn=ops,dc=org", "bob", nil, denied)
	check("oidc:corp:bob", "bob", nil, denied)
}

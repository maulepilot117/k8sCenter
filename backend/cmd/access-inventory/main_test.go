package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
)

func TestReview(t *testing.T) {
	now := time.Now()
	accounts := []account{{ID: "a", Username: "shared", Groups: []string{"k8scenter:users"}}, {ID: "b", Username: "shared"}, {ID: "c", Username: "shared"}}
	s := access.Snapshot{Principals: []access.Principal{
		{ID: "first", Provider: "local", Instance: "local", Subject: "a"},
		{ID: "second", Provider: "oidc", Instance: "example", Subject: "do-not-export", ExpiresAt: &now},
	}}
	r := review(now, accounts, nil, s)
	if !slices.Equal(r.Unobserved, []string{"b", "c"}) || !slices.Equal(r.AliasConflicts, []string{"shared"}) || !slices.Equal(r.SharedDefaultGroup, []string{"a"}) || r.Proposals[1].State != "needs-fresh-sign-in" {
		t.Fatalf("unexpected report: %+v", r)
	}
	body, err := json.Marshal(r)
	if err != nil || bytes.Contains(body, []byte("do-not-export")) {
		t.Fatal("exported external subject")
	}
}

func TestRunDoesNotEchoConnectionString(t *testing.T) {
	var b bytes.Buffer
	err := run(context.Background(), "postgres://sensitive@%xz", &b)
	if err == nil || strings.Contains(err.Error(), "sensitive") || b.Len() != 0 {
		t.Fatal("expected sanitized failure without partial output")
	}
}

func TestReviewCrossProviderAliasesAndMemberships(t *testing.T) {
	now := time.Now()
	expires := now.Add(time.Minute)
	accounts := []account{{ID: "a", Username: "shared"}, {ID: "b", Username: "single"}}
	s := access.Snapshot{
		Principals: []access.Principal{
			{ID: "first", Provider: "local", Instance: "local", Subject: "a", KubernetesUsername: "old"},
			{ID: "second", Provider: "local", Instance: "local", Subject: "b", KubernetesUsername: "single"},
			{ID: "third", Provider: "oidc", Instance: "corp", Subject: "never-print", KubernetesUsername: "shared", ExpiresAt: &expires},
			{ID: "fourth", Provider: "ldap", Instance: "directory", Subject: "private-guid", KubernetesUsername: "legacy", ExpiresAt: &expires},
			{ID: "fifth", Provider: "oidc", Instance: "partners", Subject: "never-print", KubernetesUsername: "legacy", ExpiresAt: &expires},
		},
		Groups: []access.Group{
			{ID: "g1", Provider: "oidc", Instance: "corp", Name: "team"},
			{ID: "g2", Provider: "oidc", Instance: "partners", Name: "team"},
		},
		Memberships: []access.Membership{{PrincipalID: "third", GroupID: "g1"}, {PrincipalID: "fifth", GroupID: "g2"}},
	}
	r := review(now, accounts, nil, s)
	if !slices.Equal(r.AliasConflicts, []string{"legacy", "shared"}) || r.LocalPrincipals["a"] != "first" ||
		r.LocalPrincipals["b"] != "second" || r.Proposals[0].Username != "shared" || len(r.Unobserved) != 0 {
		t.Fatalf("linked account counted twice or cross-provider conflict missing: %+v", r)
	}
	if len(r.Groups) != 2 || r.Groups[0].Name != "team" || r.Groups[1].Instance != "partners" ||
		r.Proposals[2].Instance != "corp" || !slices.Equal(r.Proposals[2].GroupIDs, []string{"g1"}) ||
		!slices.Equal(r.Proposals[4].GroupIDs, []string{"g2"}) {
		t.Fatalf("missing provider-scoped group mapping: %+v", r)
	}
}

func TestReviewSubjectFallback(t *testing.T) {
	const raw = "private-issuer-subject"
	users := []account{{ID: "a", Username: raw}}
	s := access.Snapshot{Principals: []access.Principal{{ID: "id", Provider: "oidc", Instance: "corp", Subject: raw, DisplayName: raw, KubernetesUsername: raw}}}
	r := review(time.Now(), users, nil, s)
	body, err := json.Marshal(r)
	if err != nil || bytes.Contains(body, []byte(raw)) {
		t.Fatal("subject escaped via alias or display name")
	}
	if len(r.AliasConflicts) != 1 || r.AliasConflicts[0] != r.Proposals[0].Username ||
		r.Accounts[0].Username != r.Proposals[0].Username || users[0].Username != raw {
		t.Fatal("redaction lost the conflict or mutated source data")
	}
}

package access

import (
	"errors"
	"testing"
	"time"
)

func TestPreviewShadowReplacement(t *testing.T) {
	at := time.Now()
	s := sampleShadow(at)
	deadline := at.Add(time.Minute)
	c := Change{Reason: "  reviewed  ", Revoke: []string{"a"}, Add: []Grant{{PrincipalID: "alice", EntryID: "entry", ExpiresAt: &deadline}}}
	r, err := PreviewShadow(s, "admin", c, at)
	if err != nil {
		t.Fatal(err)
	}
	if r.Revision != 1 || r.Actor != "admin" || r.ID == "" || !r.ExpiresAt.Equal(deadline) || r.Change.Reason != "reviewed" {
		t.Fatal(r)
	}
	if len(r.Effects) != 1 || len(r.Effects[0].Before) != 2 || len(r.Effects[0].After) != 2 || len(r.Targets) != 1 {
		t.Fatal(r)
	}
	if g := r.Change.Add[0]; g.ID == "" || g.ID == "a" || g.Version != 2 {
		t.Fatal(g)
	}
	if s.Grants[0].RevokedAt != nil || c.Add[0].ID != "" {
		t.Fatal("preview mutated input")
	}
}

func TestPreviewShadowRejectsInvalidBatch(t *testing.T) {
	at := time.Now()
	s := sampleShadow(at)
	for _, c := range []Change{
		{Reason: "empty"},
		{Reason: "foreign directory membership", Members: []MemberEdit{{PrincipalID: "alice", GroupID: "ops"}}},
		{Reason: "partial invalid", Revoke: []string{"a", "unknown"}},
		{Reason: "duplicate", Add: []Grant{{PrincipalID: "alice", EntryID: "entry"}}},
		{Reason: "old target", Add: []Grant{{PrincipalID: "alice", EntryID: "unknown"}}},
		{Reason: "two subjects", Add: []Grant{{PrincipalID: "alice", GroupID: "ops", EntryID: "entry"}}},
		{Reason: "empty subject", Add: []Grant{{EntryID: "entry"}}},
		{Reason: "no actor supplied ID", CreateGroups: []Group{{ID: "id", Provider: "local", Instance: "local", Name: "existing"}}},
	} {
		if _, err := PreviewShadow(s, "admin", c, at); !errors.Is(err, ErrInvalidChange) {
			t.Errorf("%s: %v", c.Reason, err)
		}
	}
}

func TestPreviewShadowReactivationNeedsFreshDirectoryEvidence(t *testing.T) {
	at := time.Now()
	s := sampleShadow(at)
	s.Principals[0].Suspended = true
	c := Change{Reason: "restore", Suspend: []Suspension{{PrincipalID: "alice"}}}
	for _, provider := range []string{"oidc", "ldap"} {
		s.Principals[0].Provider = provider
		s.Groups[0].Provider = provider
		s.Principals[0].ExpiresAt = &at
		if _, err := PreviewShadow(s, "admin", c, at); !errors.Is(err, ErrInvalidChange) {
			t.Fatalf("%s accepted stale evidence: %v", provider, err)
		}
		expiry := at.Add(time.Minute)
		s.Principals[0].ExpiresAt = &expiry
		r, err := PreviewShadow(s, "admin", c, at)
		if err != nil || !r.ExpiresAt.Equal(expiry) || len(r.Effects) != 1 || len(r.Effects[0].After) != 2 {
			t.Fatalf("%s fresh review: %+v, %v", provider, r, err)
		}
	}
}

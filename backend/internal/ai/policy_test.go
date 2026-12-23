package ai

import (
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestDecide(t *testing.T) {
	later := time.Now().UTC().Add(time.Hour)
	s := contract.Scope{
		ActorID: "u", Groups: []string{"ops"}, SessionID: "s",
		ClusterID: "local", Generation: "local", BindingID: "binding", PolicyRev: 2,
		RouteID: "route", RouteRev: 1, Model: "model", AgentID: "agent", AgentRev: 3, Profile: "balanced",
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/api/uid1"}, Fields: []string{"status"}, Tools: []string{"read"}, ExpiresAt: later,
	}
	r := contract.Policy{Effect: "allow", Groups: []string{"ops"}, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, Tools: s.Tools, Profile: "balanced", ExpiresAt: later}
	if got := Decide(s, []contract.Policy{r}); !got.Allowed || got.Level != 1 || got.Strict {
		t.Fatalf("default: %+v", got)
	}
	off, low, high := 0, 1, 3
	narrow := r
	narrow.ActorIDs = []string{"u"}
	narrow.Strict = true
	narrow.MaxLevel = &low
	narrow.ExpiresAt = later.Add(-time.Minute)
	r.MaxLevel = &high
	for _, rules := range [][]contract.Policy{{r, narrow}, {narrow, r}} {
		got := Decide(s, rules)
		if !got.Allowed || got.Level != 1 || !got.Strict || !got.Scope.ExpiresAt.Equal(narrow.ExpiresAt) {
			t.Fatalf("intersection: %+v", got)
		}
	}
	if Decide(s, nil).Allowed {
		t.Fatal("granted without rules")
	}
	if !Decide(s, []contract.Policy{r, {Effect: "deny", Groups: []string{"Platform Operators"}}}).Allowed {
		t.Fatal("an unrelated group with internal spaces must remain valid")
	}
	for _, invalid := range []contract.Policy{
		{Effect: "deny", ActorIDs: []string{"u"}, Targets: []string{"core/v1/pods/dev/api"}},
		{Effect: "deny", ActorIDs: []string{"other", ""}},
		{Effect: "deny", Groups: []string{" "}},
		{Effect: "deny", Namespaces: []string{""}},
		{Effect: "deny", Targets: []string{""}},
		{Effect: "deny", Fields: []string{""}},
		{Effect: "deny", Tools: []string{""}},
		{Effect: "deny", Profile: "unknown"},
		{Effect: "deny", Namespaces: []string{"dev "}},
		{Effect: "deny", Namespaces: []string{"*"}},
		{Effect: "deny", Namespaces: []string{"dev_team"}},
		{Effect: "deny", ActorIDs: []string{"u "}},
		{Effect: "deny", Groups: []string{" ops"}},
		{Effect: "deny", Fields: []string{"status "}},
		{Effect: "deny", Tools: []string{" read"}},
	} {
		if Decide(s, []contract.Policy{r, invalid}).Allowed {
			t.Errorf("accepted malformed deny %+v", invalid)
		}
	}
	for _, mutate := range []func(*contract.Policy){
		func(p *contract.Policy) { p.MaxLevel = &off },
		func(p *contract.Policy) { p.Effect = "deny" },
		func(p *contract.Policy) { p.Effect = "other" },
		func(p *contract.Policy) { p.Groups = []string{"finance"} },
		func(p *contract.Policy) { p.ActorIDs = []string{"other"} },
		func(p *contract.Policy) { p.Profile = "different" },
		func(p *contract.Policy) { p.Namespaces = []string{"other"} },
		func(p *contract.Policy) { p.Tools = []string{"other"} },
		func(p *contract.Policy) { p.Fields = []string{"other"} },
		func(p *contract.Policy) { p.Targets = []string{"core/v1/pods/dev/api/uid2"} },
		func(p *contract.Policy) { p.ExpiresAt = time.Now().Add(-time.Minute) },
	} {
		other := r
		mutate(&other)
		if Decide(s, []contract.Policy{r, other}).Allowed {
			t.Errorf("ignored restriction %+v", other)
		}
	}
}

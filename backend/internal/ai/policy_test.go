package ai

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	for _, mutate := range []func(*contract.Scope){
		func(s *contract.Scope) { s.AgentID += " " },
		func(s *contract.Scope) { s.RouteID += " " },
		func(s *contract.Scope) { s.Model += " " },
		func(s *contract.Scope) { s.AssignmentID = "invalid" },
	} {
		invalid := s
		mutate(&invalid)
		if Decide(invalid, []contract.Policy{r}).Allowed {
			t.Errorf("accepted noncanonical scope %+v", invalid)
		}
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
	past := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name    string
		deny    contract.Policy
		allowed bool
	}{
		{"expired wildcard", contract.Policy{Effect: "deny", ExpiresAt: past}, true},
		{"expired scoped", contract.Policy{Effect: "deny", ActorIDs: []string{"u"}, ExpiresAt: past}, true},
		{"permanent", contract.Policy{Effect: "deny"}, false},
		{"active", contract.Policy{Effect: "deny", ExpiresAt: later}, false},
		{"expired malformed", contract.Policy{Effect: "deny", Groups: []string{" ops"}, ExpiresAt: past}, false},
	} {
		for _, rules := range [][]contract.Policy{{r, tc.deny}, {tc.deny, r}} {
			if got := Decide(s, rules); got.Allowed != tc.allowed {
				t.Errorf("%s, first=%s: %+v", tc.name, rules[0].Effect, got)
			}
		}
	}
	if Decide(s, []contract.Policy{{Effect: "deny", ExpiresAt: past}}).Allowed {
		t.Fatal("expired deny granted access without an allow")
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

func TestSelectAssignment(t *testing.T) {
	first := contract.Assignment{ID: uuid.NewString(), AgentID: "agent", AgentRev: 1, Model: "model"}
	second := contract.Assignment{ID: uuid.NewString(), AgentID: "other-agent", AgentRev: 2, Model: "other-model"}
	shared := contract.ExportGrant{Assignments: []contract.Assignment{first, second}}
	for _, id := range []string{"", uuid.NewString(), " " + second.ID} {
		if _, ok := selectAssignment(shared, id); ok {
			t.Errorf("selected a shared assignment for %q", id)
		}
	}
	if a, ok := selectAssignment(shared, second.ID); !ok || a.ID != second.ID || a.AgentID != second.AgentID || a.AgentRev != second.AgentRev || a.Model != second.Model {
		t.Fatalf("wrong assignment: %+v", a)
	}
	legacy := contract.ExportGrant{AgentID: "agent", AgentRev: 3, Model: "model"}
	if _, ok := selectAssignment(legacy, first.ID); ok {
		t.Fatal("accepted an assignment on a legacy grant")
	}
	if a, ok := selectAssignment(legacy, ""); !ok || a.ID != "" || a.AgentID != legacy.AgentID || a.AgentRev != legacy.AgentRev || a.Model != legacy.Model {
		t.Fatalf("wrong legacy assignment: %+v", a)
	}
}

func TestValidPolicies(t *testing.T) {
	allow := contract.Policy{
		Effect: "allow", ActorIDs: []string{"u"}, Profile: "balanced", ExpiresAt: time.Now().Add(time.Hour),
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/api/uid1"}, Fields: []string{"status"},
	}
	route := contract.ExportGrant{ID: uuid.NewString(), RouteID: "gateway", RouteRev: 1, Rules: []contract.Policy{allow}}
	legacy := route
	legacy.AgentID, legacy.AgentRev, legacy.Model = "agent", 1, "model"
	first := contract.Assignment{ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", AgentID: "agent", AgentRev: 1, Model: "model"}
	second := contract.Assignment{ID: uuid.NewString(), AgentID: "agent", AgentRev: 1, Model: "other", Rules: []contract.Policy{{Effect: "deny"}}}
	valid := func(grants ...contract.ExportGrant) bool { return ValidPolicies(contract.PolicySet{Grants: grants}) }
	shared := route
	shared.Assignments = []contract.Assignment{first, second}
	if !valid(legacy) || !valid(shared) {
		t.Fatal("expected legacy and shared grants to validate")
	}
	duplicate := legacy
	duplicate.ID = uuid.NewString()
	if valid(shared, duplicate) {
		t.Fatal("two grants for the same route revision")
	}
	duplicate.RouteRev++
	if !valid(shared, duplicate) {
		t.Fatal("different route revisions must remain distinct")
	}
	for name, mutate := range map[string]func(*contract.ExportGrant){
		"missing assignment":                 func(g *contract.ExportGrant) { g.Assignments = nil },
		"empty assignments":                  func(g *contract.ExportGrant) { g.Assignments = []contract.Assignment{} },
		"mixed model":                        func(g *contract.ExportGrant) { g.Model = "model" },
		"mixed agent":                        func(g *contract.ExportGrant) { g.AgentID = "agent" },
		"mixed revision":                     func(g *contract.ExportGrant) { g.AgentRev = 1 },
		"empty with legacy":                  func(g *contract.ExportGrant) { *g = legacy; g.Assignments = []contract.Assignment{} },
		"route whitespace":                   func(g *contract.ExportGrant) { g.RouteID += " " },
		"legacy whitespace":                  func(g *contract.ExportGrant) { *g = legacy; g.Model += " " },
		"missing destination rules":          func(g *contract.ExportGrant) { g.Rules = nil; g.Assignments[0].Rules = legacy.Rules },
		"duplicate ID":                       func(g *contract.ExportGrant) { g.Assignments[1].ID = first.ID },
		"duplicate agent revision and model": func(g *contract.ExportGrant) { g.Assignments[1].Model = first.Model },
		"empty ID":                           func(g *contract.ExportGrant) { g.Assignments[0].ID = "" },
		"nil UUID":                           func(g *contract.ExportGrant) { g.Assignments[0].ID = uuid.Nil.String() },
		"noncanonical ID":                    func(g *contract.ExportGrant) { g.Assignments[0].ID = strings.ToUpper(first.ID) },
		"empty agent":                        func(g *contract.ExportGrant) { g.Assignments[0].AgentID = "" },
		"empty model":                        func(g *contract.ExportGrant) { g.Assignments[0].Model = "" },
		"agent whitespace":                   func(g *contract.ExportGrant) { g.Assignments[0].AgentID = " agent" },
		"model whitespace":                   func(g *contract.ExportGrant) { g.Assignments[0].Model = "model " },
		"missing revision":                   func(g *contract.ExportGrant) { g.Assignments[0].AgentRev = 0 },
		"malformed deny": func(g *contract.ExportGrant) {
			g.Assignments[0].Rules = []contract.Policy{{Effect: "deny", Groups: []string{" ops"}, ExpiresAt: time.Now().Add(-time.Hour)}}
		},
		"incomplete allow": func(g *contract.ExportGrant) { g.Assignments[0].Rules = []contract.Policy{{Effect: "allow"}} },
	} {
		g := route
		g.Assignments = []contract.Assignment{first, second}
		mutate(&g)
		if valid(g) {
			t.Errorf("accepted %s", name)
		}
	}
	for len(shared.Assignments) < 65 {
		a := first
		a.ID, a.AgentRev = uuid.NewString(), int64(len(shared.Assignments))
		shared.Assignments = append(shared.Assignments, a)
	}
	if valid(shared) {
		t.Fatal("accepted 65 assignments")
	}
	shared.Assignments = shared.Assignments[:64]
	for range 32 {
		shared.Assignments[0].Rules = append(shared.Assignments[0].Rules, allow)
	}
	if !valid(shared) {
		t.Fatal("rejected 64 assignments with 32 rules on one assignment")
	}
	shared.Assignments[0].Rules = append(shared.Assignments[0].Rules, allow)
	if valid(shared) {
		t.Fatal("accepted 33 assignment rules")
	}
}

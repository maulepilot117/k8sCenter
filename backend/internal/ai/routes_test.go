package ai

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type routeFixture struct {
	ConnectionStore
	PolicyStore
	row    contract.Connection
	policy contract.PolicySet
	reads  int
}

func (f *routeFixture) Policies(context.Context, string) (contract.PolicySet, error) {
	return f.policy, nil
}
func (f *routeFixture) Connection(context.Context, string, string, int64) (contract.Connection, error) {
	return f.row, nil
}
func (f *routeFixture) ConnectionCredential(context.Context, string, contract.Connection) ([]byte, error) {
	f.reads++
	return []byte("test"), nil
}

func TestAIRouteAuthorization(t *testing.T) {
	s := contract.Scope{ActorID: "alice", SessionID: "session", ClusterID: "local", Generation: "local", BindingID: "binding", PolicyRev: 2,
		RouteID: uuid.NewString(), RouteRev: 3, AssignmentID: uuid.NewString(), AgentID: "review", AgentRev: 1, Model: "m", Profile: "balanced",
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid"}, Fields: []string{"status"}, ExpiresAt: time.Now().Add(time.Hour)}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{"alice"}, Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, ExpiresAt: s.ExpiresAt}
	a := contract.Assignment{ID: s.AssignmentID, AgentID: s.AgentID, AgentRev: s.AgentRev, Model: s.Model}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: s.RouteID, RouteRev: s.RouteRev, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{a}}
	f := &routeFixture{policy: contract.PolicySet{ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, Revision: s.PolicyRev, Grants: []contract.ExportGrant{g}},
		row: contract.Connection{ID: s.RouteID, Revision: s.RouteRev, OwnerID: "alice", TemplateID: uuid.NewString(), TemplateRev: 1, Kind: "litellm", Endpoint: "https://gateway.example/api", HasCredential: true}}
	p := &DestinationPolicy{}
	r := &Router{Store: f, Policies: f, Destinations: p, GatewayOnly: true, Gateways: map[string]bool{f.row.Endpoint: true}}
	got, err := r.Resolve(t.Context(), s)
	if err != nil || got.Origin != "https://gateway.example" || got.FixedPath != "/api" || f.reads != 0 {
		t.Fatalf("resolve: %+v %v", got, err)
	}
	for _, mutate := range []func(*contract.Scope){
		func(v *contract.Scope) { v.ActorID = "bob" }, func(v *contract.Scope) { v.PolicyRev++ }, func(v *contract.Scope) { v.BindingID = "new" },
		func(v *contract.Scope) { v.Generation = "old" }, func(v *contract.Scope) { v.RouteRev++ }, func(v *contract.Scope) { v.AssignmentID = "" },
		func(v *contract.Scope) { v.AgentRev++ }, func(v *contract.Scope) { v.Model = "other" }, func(v *contract.Scope) { v.Fields = []string{"content"} },
		func(v *contract.Scope) { v.ExpiresAt = v.ExpiresAt.Add(time.Hour) }, func(v *contract.Scope) { v.ExpiresAt = time.Now() },
	} {
		v := s
		mutate(&v)
		if _, err := r.Resolve(t.Context(), v); err == nil {
			t.Errorf("accepted %+v", v)
		}
	}
	original := f.row
	for _, mutate := range []func(*contract.Connection){
		func(c *contract.Connection) { c.OwnerID = "bob" }, func(c *contract.Connection) { c.Revision++ }, func(c *contract.Connection) { c.Revoked = true },
		func(c *contract.Connection) { c.HasCredential = false }, func(c *contract.Connection) { c.Kind = "openai" }, func(c *contract.Connection) { c.Kind = "custom" },
		func(c *contract.Connection) { c.Endpoint = "https://direct.example/api" },
	} {
		f.row = original
		mutate(&f.row)
		if _, err := r.Resolve(t.Context(), s); err == nil {
			t.Errorf("accepted %+v", f.row)
		}
	}
	f.row = original
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		// Connection changes while the request is waiting for DNS.
		f.row.Revision++
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	if _, _, err := r.bind(t.Context(), s); err == nil || f.reads != 0 {
		t.Fatal("credential read after invalidation")
	}
	f.row = original
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	if tr, key, err := r.bind(t.Context(), s); err != nil || tr == nil || string(key) != "test" || f.reads != 1 {
		t.Fatalf("bind: %v", err)
	}
}

package ai

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestGatewayBinding(t *testing.T) {
	s := contract.Scope{ActorID: "alice", SessionID: "session", ClusterID: "local", Generation: "local", BindingID: "binding", PolicyRev: 1,
		RouteID: uuid.NewString(), RouteRev: 2, AssignmentID: uuid.NewString(), AgentID: "review", AgentRev: 1, Model: "approved", Profile: "balanced",
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid"}, Fields: []string{"status"}, ExpiresAt: time.Now().Add(time.Hour)}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{s.ActorID}, Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, ExpiresAt: s.ExpiresAt}
	assignment := contract.Assignment{ID: s.AssignmentID, AgentID: s.AgentID, AgentRev: s.AgentRev, Model: s.Model}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: s.RouteID, RouteRev: s.RouteRev, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{assignment}}
	f := &routeFixture{policy: contract.PolicySet{ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, Revision: s.PolicyRev, Grants: []contract.ExportGrant{grant}},
		row: contract.Connection{ID: s.RouteID, Revision: s.RouteRev, Shared: true, HasCredential: true, Kind: "litellm", Endpoint: "https://gateway.example/team/v1"}}
	var calls atomic.Int32
	dest := &DestinationPolicy{
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
		dial: func(context.Context, string, string) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("stop before network")
		},
	}
	router := &Router{Store: f, Policies: f, Destinations: dest, GatewayOnly: true, Gateways: map[string]bool{f.row.Endpoint: true}}
	r, err := router.Resolve(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	policy := GatewayPolicy{RouteID: r.ID, Revision: r.Revision, Endpoint: f.row.Endpoint, Kind: r.Kind, Model: s.Model, Auth: "virtual", Tenant: "a", CredentialSHA256: sha256.Sum256([]byte("test"))}
	binding := &ApprovedGateway{Router: router, Policy: policy}
	for _, change := range []func(*GatewayPolicy){
		func(p *GatewayPolicy) { p.Tenant = "other" },
		func(p *GatewayPolicy) { p.Upstream = "other" },
		func(p *GatewayPolicy) { p.Model = "other" },
		func(p *GatewayPolicy) { p.Endpoint = "https://gateway.example/other/v1" },
		func(p *GatewayPolicy) { p.Auth = "master" },
	} {
		p := policy
		change(&p)
		if _, _, err := binding.BindGateway(t.Context(), s, r, p, false); err == nil {
			t.Fatal("unapproved route")
		}
	}
	router.Gateways[policy.Endpoint] = false
	if _, _, err := binding.BindGateway(t.Context(), s, r, policy, true); err == nil {
		t.Fatal("revoked gateway")
	}
	router.Gateways[policy.Endpoint] = true
	original := f.row
	f.row.Kind = "custom"
	direct := *binding
	direct.Policy.Kind = "custom"
	direct.Policy.Tenant = ""
	direct.Policy.Auth = "bearer"
	directRoute := r
	directRoute.Kind = "custom"
	directRoute.connection = f.row
	if _, _, err := direct.BindGateway(t.Context(), s, directRoute, direct.Policy, false); err == nil {
		t.Fatal("direct bypass")
	}
	if calls.Load() != 0 || f.reads != 0 {
		t.Fatal("denied requests reached key or transport")
	}
	f.row = original
	mismatch := *binding
	mismatch.Policy.CredentialSHA256 = sha256.Sum256([]byte("different"))
	if _, key, err := mismatch.BindGateway(t.Context(), s, r, mismatch.Policy, false); err == nil || key != nil {
		t.Fatal("wrong key")
	}
	for _, tc := range []struct {
		list         bool
		method, path string
		want         int32
	}{
		{true, "POST", "/models", 0}, {false, "GET", "/chat/completions", 0}, {true, "GET", "/models/extra", 0}, {true, "GET", "/models", 1}, {false, "POST", "/chat/completions", 2},
	} {
		tr, key, err := binding.BindGateway(t.Context(), s, r, policy, tc.list)
		if err != nil {
			t.Fatal(err)
		}
		clear(key)
		for range 2 {
			req, _ := http.NewRequestWithContext(t.Context(), tc.method, policy.Endpoint+tc.path, nil)
			if _, err := tr.RoundTrip(req); err == nil || calls.Load() != tc.want {
				t.Fatalf("unexpected dial for %+v", tc)
			}
		}
	}
}

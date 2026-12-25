package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type setupBindingFixture struct {
	ai.ThreadStore
	ai.PolicyStore
	ai.ConnectionStore
	policy contract.PolicySet
	row    contract.Connection
	key    []byte
}

func (f *setupBindingFixture) Policies(context.Context, string) (contract.PolicySet, error) {
	return f.policy, nil
}
func (f *setupBindingFixture) Connection(context.Context, string, string, int64) (contract.Connection, error) {
	return f.row, nil
}
func (f *setupBindingFixture) ConnectionCredential(context.Context, string, contract.Connection) ([]byte, error) {
	return f.key, nil
}

func TestInvestigationSetupBound(t *testing.T) {
	ctx := t.Context()
	s := contract.Scope{RouteID: uuid.NewString(), RouteRev: 1, AgentID: "sre", AgentRev: 1, Model: "alias", ClusterID: "local", Generation: "local", BindingID: uuid.NewString(), PolicyRev: 1, ActorID: "admin", SessionID: "session", Profile: "restricted", Fields: []string{"prompt", "output"}, Namespaces: []string{"dev"}, Targets: []string{"apps/v1/deployments/dev/web/uid1"}, ExpiresAt: time.Now().Add(time.Hour)}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{s.ActorID}, Profile: s.Profile, Fields: s.Fields, Namespaces: s.Namespaces, Targets: s.Targets, ExpiresAt: s.ExpiresAt}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: s.RouteID, RouteRev: s.RouteRev, Model: s.Model, AgentID: s.AgentID, AgentRev: s.AgentRev, Rules: []contract.Policy{rule}}
	f := &setupBindingFixture{policy: contract.PolicySet{ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, Revision: s.PolicyRev, Grants: []contract.ExportGrant{g}}, row: contract.Connection{ID: s.RouteID, Revision: 1, Kind: "litellm", Endpoint: "https://gateway.example/v1", HasCredential: true, Shared: true}}
	router := &ai.Router{Store: f, Policies: f, Destinations: &ai.DestinationPolicy{ControlPlanes: func(context.Context) ([]string, error) { t.Fatal("unexpected DNS resolution"); return nil, nil }}}
	i := ai.NewInvestigations(&ai.Service{Router: router}, f)
	configure := func(path string) {
		t.Helper()
		if err := configureInvestigationProviders(i, router, path); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "synthetic-key"
	check := func(key string, want bool) {
		t.Helper()
		f.key = []byte(key)
		route, got := i.SetupBound(ctx, s)
		if got != want {
			t.Fatalf("%s binding %v, want %v", f.row.Kind, got, want)
		}
		if got {
			m := contract.ModelSnapshot{RouteID: s.RouteID, RouteRev: s.RouteRev, Model: s.Model, Streaming: new(true), ContextLimit: new(int64(8192))}
			agent, _ := contract.BuiltinAgent("sre")
			d := contract.Decision{Allowed: true, Scope: s}
			size := i.MinimumRequestBytes(route, d, m, agent.Config)
			if size <= int64(len(agent.Config.Instructions)) {
				t.Fatalf("%s size %d ignores mandatory framing", route.Kind, size)
			}
			agent.Config.MaxBytes = size - 1
			if i.MinimumRequestBytes(route, d, m, agent.Config) != 0 {
				t.Fatal("request over agent limit accepted")
			}
		}
		for _, ch := range f.key {
			if ch != 0 {
				t.Fatal("credential retained")
			}
		}
	}
	configure("")
	check(secret, false)
	path := filepath.Join(t.TempDir(), "bindings.json")
	data := fmt.Sprintf(`{"routes":[{"routeId":%q,"revision":1,"credentialSHA256":"%x","kind":"litellm","endpoint":"https://gateway.example/v1","model":"alias","auth":"virtual","tenant":"team"}]}`, s.RouteID, sha256.Sum256([]byte(secret)))
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	configure(path)
	check(secret, true)
	check("changed", false)
	f.row.Endpoint = "https://other.example/v1"
	check(secret, false)
	configure("")
	f.row.Endpoint, f.row.Kind = "https://api.anthropic.com", "anthropic"
	check(secret, true)
	check("bad key", false)
	f.row.Endpoint, f.row.Kind = "https://team.openai.azure.com", "azure-openai"
	check("entra:unbound", false)
	check("api-key:key", true)
	f.row.Endpoint, f.row.Kind = "https://bedrock-runtime.us-east-1.amazonaws.com", "bedrock"
	check(secret, false)
}

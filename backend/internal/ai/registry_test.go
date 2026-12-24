package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIRegistryLifecycle(t *testing.T) {
	ctx := t.Context()
	seed, _ := contract.BuiltinAgent("general")
	store := agentRunStore{"general": {seed}}
	allowed := true
	r := Registry{Store: store, Tools: NativeTools(), ActorID: "admin", Validate: func(context.Context, AgentRevision) (contract.Scope, error) {
		if !allowed {
			return contract.Scope{}, contract.ErrDispatchDenied
		}
		return contract.Scope{}, nil
	}}
	id := uuid.NewString()
	newOp := func() AgentRevision { return AgentRevision{ID: id, OperationID: uuid.NewString()} }
	clone := newOp()
	clone.SourceID = "general"
	clone.SourceRev = 1
	a, err := r.Clone(ctx, clone)
	if err != nil || a.ActiveRev != 0 || a.OwnerID != "admin" || a.State != "draft" {
		t.Fatal(a, err)
	}
	if _, err = r.Pinned(ctx, id, 1); err == nil {
		t.Fatal("draft is usable")
	}
	draft := newOp()
	draft.Config = contract.AgentConfig{Name: "Review", Description: "Scoped review", Instructions: "Explain status", ActorIDs: []string{"alice"}, ClusterID: "local", BindingID: "binding", Namespaces: []string{"dev"}, Fields: []string{"status"}, RouteID: uuid.NewString(), RouteRev: 1, Model: "review", Profile: "balanced", MaxLevel: 1, MaxCalls: 2, MaxSeconds: 30, MaxBytes: 4096}
	if _, err = r.Draft(ctx, draft, 1); err != nil {
		t.Fatal(err)
	}
	draft.OperationID = uuid.NewString()
	published, err := r.Publish(ctx, draft, 2)
	if err != nil || published.ActiveRev != 3 || len(published.Changed) != 1 || published.Changed[0] != "state" {
		t.Fatal(published, err)
	}
	if _, err = r.Disable(ctx, newOp(), 3); err != nil {
		t.Fatal(err)
	}
	rollback := newOp()
	rollback.SourceID = id
	rollback.SourceRev = 3
	allowed = false
	if _, err = r.Rollback(ctx, rollback, 4); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("rollback bypassed policy")
	}
	allowed = true
	restored, err := r.Rollback(ctx, rollback, 4)
	if err != nil || restored.Revision != 5 || restored.DisableEpoch != 1 || restored.ActiveRev != 5 {
		t.Fatal(restored, err)
	}
	if _, err = r.Pinned(ctx, id, 3); err == nil {
		t.Fatal("old approvals revived")
	}
	if _, err = r.Pinned(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
}

type agentPolicyFixture struct {
	*routeFixture
	compatible bool
}

func (f *agentPolicyFixture) AgentModel(context.Context, string, int64, string, bool) (bool, error) {
	return f.compatible, nil
}

func TestAIRegistryPolicy(t *testing.T) {
	ctx := t.Context()
	c := contract.AgentConfig{Name: "Payments", Description: "Review payments", Instructions: "Explain status", ClusterID: "local", BindingID: "binding", Namespaces: []string{"payments"}, Groups: []string{"ops"}, RouteID: uuid.NewString(), RouteRev: 1, Model: "review", Fields: []string{"status"}, Profile: "balanced", MaxLevel: 1, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 4096}
	a := AgentRevision{ID: uuid.NewString(), Revision: 2, Config: c}
	rule := contract.Policy{Effect: "allow", Groups: c.Groups, Namespaces: c.Namespaces, Profile: c.Profile, Targets: []string{"apps/v1/deployments/payments/api/uid"}, Fields: c.Fields, ExpiresAt: time.Now().Add(time.Hour)}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.RouteID, RouteRev: 1, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{{ID: uuid.NewString(), Model: c.Model, AgentID: a.ID, AgentRev: 2}}}
	f := &agentPolicyFixture{routeFixture: &routeFixture{policy: contract.PolicySet{ClusterID: "local", Generation: "local", BindingID: c.BindingID, Revision: 1, Grants: []contract.ExportGrant{g}}, row: contract.Connection{ID: c.RouteID, Revision: 1, Shared: true, HasCredential: true, Kind: "litellm", Endpoint: "https://gateway.example"}}, compatible: true}
	svc := Service{Store: f, Agents: &Registry{Tools: NativeTools()}, Router: &Router{Policies: f, Store: f, Destinations: &DestinationPolicy{}}}
	if _, err := svc.ValidateAgentPublication(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*AgentRevision){
		func(a *AgentRevision) { a.Revision++ },
		func(a *AgentRevision) { a.Config.BindingID = "another" },
		func(a *AgentRevision) { a.Config.Groups = []string{"other"} },
		func(a *AgentRevision) { a.Config.MaxLevel = 3 },
		func(a *AgentRevision) { a.Config.Model = "other" },
		func(a *AgentRevision) { a.Config.Fields = []string{"logs"} },
		func(a *AgentRevision) { a.Config.Tools = []ToolRef{{ID: "deployment-status", Version: 2}} },
	} {
		b := a
		mutate(&b)
		if _, err := svc.ValidateAgentPublication(ctx, b); err == nil {
			t.Fatal("incompatible publication", b)
		}
	}
	f.compatible = false
	if _, err := svc.ValidateAgentPublication(ctx, a); err == nil {
		t.Fatal("unknown model")
	}
	f.compatible = true
	g.Rules = append(g.Rules, contract.Policy{Effect: "deny", Groups: c.Groups})
	f.policy.Grants[0] = g
	if _, err := svc.ValidateAgentPublication(ctx, a); err == nil || f.reads != 0 {
		t.Fatal("deny bypassed or secret used")
	}
}

package ai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestWorkloadAgentDefault(t *testing.T) {
	ctx := t.Context()
	const pod = "core/v1/pods/dev/web/uid1"
	const deployment = "apps/v1/deployments/dev/web/uid2"
	u := &auth.User{ID: "alice", SessionID: "session", KubernetesUsername: "alice"}
	route := &routeFixture{row: contract.Connection{ID: uuid.NewString(), Revision: 1, HasCredential: true, Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}}
	sre, _ := contract.BuiltinAgent("sre")
	custom := sre
	custom.ID = uuid.NewString()
	cfg := &custom.Config
	cfg.Name, cfg.Model, cfg.Profile = "Local SRE", "m", "restricted"
	cfg.RouteID, cfg.RouteRev, cfg.ClusterID, cfg.BindingID = route.row.ID, 1, "local", "binding"
	cfg.ActorIDs, cfg.Namespaces = []string{u.ID}, []string{"dev"}
	cfg.Fields = []string{"prompt", "instructions", "output", "graph", "status"}
	cfg.Tools = []ToolRef{{ID: "dependency-graph", Version: 1}, {ID: "deployment-status", Version: 1}}
	agents := agentRunStore{sre.ID: {sre}, custom.ID: {custom}}
	obj := func(kind, version, uid string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"kind": kind, "apiVersion": version, "metadata": map[string]any{"namespace": "dev", "name": "web", "uid": uid}}}
	}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj("Pod", "v1", "uid1"), obj("Deployment", "apps/v1", "uid2"))
	s := &Service{Store: route, Router: &Router{Store: route, Policies: route, Destinations: &DestinationPolicy{}}, Clients: dispatchClients{dyn: dyn}, Agents: &Registry{Store: agents, Tools: NativeTools()}}
	rule := contract.Policy{Effect: "allow", ActorIDs: cfg.ActorIDs, Profile: cfg.Profile, Namespaces: cfg.Namespaces, Targets: []string{pod, deployment}, Fields: cfg.Fields, Tools: agentToolIDs(*cfg), Strict: true, ExpiresAt: time.Now().Add(time.Hour)}
	choice := contract.Assignment{ID: uuid.NewString(), AgentID: custom.ID, AgentRev: 1, Model: "m", DefaultFor: []string{"workload"}, AutoReadWorkload: true}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: route.row.ID, RouteRev: 1, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{{ID: uuid.NewString(), AgentID: "sre", AgentRev: 1, Model: "m"}, choice}}
	p := contract.PolicySet{ClusterID: "local", Generation: "local", BindingID: "binding", Revision: 4, Grants: []contract.ExportGrant{g}}
	route.policy.Revision = p.Revision
	if !ValidPolicies(p) || s.CheckAgentDefaults(ctx, p) != nil {
		t.Fatal("valid published workload default rejected")
	}
	for _, mutate := range []func(*contract.Assignment){
		func(a *contract.Assignment) { a.AgentRev++ },
		func(a *contract.Assignment) { a.Model = "other" },
		func(a *contract.Assignment) { a.AgentID = uuid.NewString() },
	} {
		mutate(&g.Assignments[1])
		if s.CheckAgentDefaults(ctx, p) == nil {
			t.Error("accepted an unpinned publication")
		}
		g.Assignments[1] = choice
	}
	for _, mutate := range []func(*contract.Assignment){
		func(a *contract.Assignment) { a.DefaultFor = []string{"workload", "workload"} },
		func(a *contract.Assignment) { a.DefaultFor = []string{"nonexistent"} },
		func(a *contract.Assignment) { a.AgentID = "deployment" },
		func(a *contract.Assignment) { a.DefaultFor = []string{"review-change"} },
		func(a *contract.Assignment) {
			r := rule
			r.Fields = []string{"prompt", "instructions", "output"}
			a.Rules = []contract.Policy{r}
		},
		func(a *contract.Assignment) {
			r := rule
			r.Tools = []string{"deployment-status"}
			a.Rules = []contract.Policy{r}
		},
		func(a *contract.Assignment) {
			r := rule
			r.Targets = []string{"core/v1/pods/dev/other/uid3"}
			a.Rules = []contract.Policy{r}
		},
	} {
		g.Assignments[1].AutoReadWorkload = false
		mutate(&g.Assignments[1])
		if ValidPolicies(p) {
			t.Error("accepted incompatible default", g.Assignments[1])
		}
		g.Assignments[1] = choice
	}
	g.Assignments[0].DefaultFor = []string{"workload"}
	if ValidPolicies(p) {
		t.Fatal("accepted two defaults")
	}
	g.Assignments[0].DefaultFor = nil
	route.policy = p
	settings, err := s.SettingsForTarget(ctx, u, "local", "local", deployment)
	if err != nil || len(settings.Models) != 2 || len(settings.Models[0].DefaultFor) != 0 || settings.Models[1].AgentName != "Local SRE" || settings.Models[1].PolicyRev != p.Revision || !settings.Models[1].AutoReadWorkload || !slices.Equal(settings.Models[1].DefaultFor, choice.DefaultFor) {
		t.Fatalf("catalog: %+v %v", settings, err)
	}
	if raw, _ := json.Marshal(settings); strings.Contains(string(raw), "uid2") {
		t.Fatal("settings disclosed grant pins")
	}
	if out, err := s.SettingsForTarget(ctx, u, "local", "local", deployment+"-recreated"); err != nil || len(out.Models) > 0 {
		t.Fatal("wrong UID offered", err)
	}
	if out, err := s.SettingsForTarget(ctx, u, "local", "replaced", deployment); !errors.Is(err, contract.ErrConflict) || len(out.Models) > 0 {
		t.Fatal("wrong registration offered", err)
	}
	engine := &Investigations{svc: s, Session: func(context.Context, string, string) (*auth.User, time.Time, error) {
		return u, time.Now().Add(time.Hour), nil
	}}
	input := InvestigationInput{GrantID: g.ID, AssignmentID: choice.ID, PolicyRev: p.Revision, Generation: "local", Intent: "investigate", Target: deployment, Tool: "dependency-graph"}
	launch := func(in InvestigationInput) (contract.Scope, error) {
		return engine.launch(ctx, u, "local", uuid.NewString(), in)
	}
	for _, target := range []string{pod, deployment} {
		input.Target = target
		scope, err := launch(input)
		if err != nil || scope.ContextTarget != target || scope.AgentID != choice.AgentID || scope.AssignmentID != choice.ID || slices.Contains(scope.Tools, "deployment-status") != (target == deployment) {
			t.Fatalf("launch: %+v %v", scope, err)
		}
	}
	for _, rev := range []int64{0, 3, 5} {
		stale := input
		stale.PolicyRev = rev
		if _, err := launch(stale); !errors.Is(err, contract.ErrConflict) {
			t.Fatal("stale picker authorized", rev, err)
		}
	}
	g.Assignments[1].AutoReadWorkload = false
	g.Assignments[1].DefaultFor = []string{"general"}
	if _, err := launch(input); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("unapproved graph authorized", err)
	}
	g.Assignments[1] = choice
	g.Assignments[1].Rules = []contract.Policy{{Effect: "deny", ActorIDs: []string{u.ID}}}
	if out, err := s.SettingsForTarget(ctx, u, "local", "local", deployment); err != nil || len(out.Models) != 1 || out.Models[0].AgentID != "sre" {
		t.Fatal("denied agent shown", err)
	}
	if _, err := launch(input); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("denied grant authorized", err)
	}
}

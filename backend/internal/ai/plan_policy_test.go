package ai

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestDeploymentBuiltin(t *testing.T) {
	a, ok := contract.BuiltinAgent("deployment")
	if !ok || a.ID != "deployment" || a.Revision != 1 || a.ActiveRev != 1 || a.State != "published" || a.Config.MaxLevel != 2 {
		t.Fatalf("Deployment must be published for advice only: %+v", a)
	}
	for _, ref := range []ToolRef{{ID: "deployment-status", Version: 1}, {ID: "events", Version: 2}, {ID: "dependency-graph", Version: 1}} {
		if !slices.Contains(a.Config.Tools, ref) {
			t.Errorf("missing read tool %+v", ref)
		}
	}
	if len(a.Config.ActorIDs)+len(a.Config.Groups)+len(a.Config.Namespaces) != 0 || a.Config.Model != "" || a.Config.RouteID != "" {
		t.Fatal("built-in supplies an implicit audience or destination")
	}
}

func TestDeploymentPlanDecision(t *testing.T) {
	ctx := t.Context()
	const deployment = "apps/v1/deployments/dev/web/"
	const service = "core/v1/services/dev/web/absent"
	for _, name := range []string{
		"create", "advice", "update", "read only", "different actor", "stale generation", "wrong assignment",
		"denied", "other agent", "disabled", "revoked", "no constraints", "invalid constraints", "wrong namespace", "unapproved deployment",
		"restored", "stale after restore", "ambiguous pins", "ambiguous service", "registration changed",
	} {
		t.Run(name, func(t *testing.T) {
			user := &auth.User{ID: "alice", SessionID: "session", KubernetesUsername: "alice"}
			seed, _ := contract.BuiltinAgent("deployment")
			ceiling, limit := 3, 3
			constraints := &contract.WorkloadConstraints{
				Namespace: "dev", Deployment: "web", Service: "web", ServiceAccount: "app",
				Images: []string{"example.com/web:1"}, MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 1 << 28, Ports: []int32{8080},
			}
			allow := contract.Policy{Effect: "allow", ActorIDs: []string{"alice"}, Namespaces: []string{"dev"},
				Targets: []string{deployment + "absent", service}, Fields: []string{"status"}, Tools: []string{"deployment-status", "logs"},
				Profile: "balanced", ExpiresAt: time.Now().Add(time.Hour), MaxLevel: &ceiling}
			narrow := allow
			narrow.MaxLevel = &limit
			id, generation := uuid.NewString(), "local"
			assignment := contract.Assignment{ID: id, Model: "m", AgentID: seed.ID, AgentRev: 1, Rules: []contract.Policy{narrow}}
			f := &routeFixture{row: contract.Connection{ID: uuid.NewString(), Revision: 1, HasCredential: true, Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}}
			var revisions []AgentRevision
			want := 0
			switch name {
			case "create":
				want = 3
			case "advice":
				want, limit = 2, 2
			case "update":
				want = 3
				allow.Targets, assignment.Rules[0].Targets = []string{deployment + "uid"}, []string{deployment + "uid"}
			case "read only":
				ceiling = 1
			case "different actor":
				user.ID = "eve"
			case "stale generation":
				generation = "old"
			case "wrong assignment":
				id = uuid.NewString()
			case "denied":
				assignment.Rules = append(assignment.Rules, contract.Policy{Effect: "deny"})
			case "other agent":
				seed, _ = contract.BuiltinAgent("general")
				assignment.AgentID = seed.ID
			case "disabled":
				seed.ActiveRev = 0
			case "revoked":
				f.row.Revoked = true
			case "no constraints":
				constraints = nil
			case "invalid constraints":
				constraints.MaxReplicas = 0
			case "wrong namespace":
				constraints.Namespace = "other"
			case "unapproved deployment":
				assignment.Rules[0].Targets = []string{service}
			case "ambiguous pins", "ambiguous service":
				extra := deployment + "uid"
				if name == "ambiguous service" {
					extra = "core/v1/services/dev/web/uid"
				}
				allow.Targets = append(allow.Targets, extra)
				assignment.Rules[0].Targets = allow.Targets
			case "registration changed":
				generation = "replacement"
			case "restored", "stale after restore":
				disabled, restored := seed, seed
				disabled.State, disabled.Revision, disabled.ActiveRev, disabled.DisableEpoch = "disabled", 2, 0, 1
				restored.Action, restored.Revision, restored.ActiveRev, restored.DisableEpoch = "rollback", 3, 3, 1
				revisions = []AgentRevision{seed, disabled, restored}
				if name == "restored" {
					assignment.AgentRev, want = 3, 3
				}
			}
			g := contract.ExportGrant{ID: uuid.NewString(), RouteID: f.row.ID, RouteRev: 1, Rules: []contract.Policy{allow}, Assignments: []contract.Assignment{assignment}, Workload: constraints}
			f.policy = contract.PolicySet{ClusterID: "local", Generation: "local", Revision: 2, BindingID: "binding", Grants: []contract.ExportGrant{g}}
			if name == "registration changed" {
				f.policy.Generation = generation
			}
			if revisions == nil {
				revisions = []AgentRevision{seed}
			}
			obj := &unstructured.Unstructured{Object: map[string]any{"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"namespace": "dev", "name": "web", "uid": "uid"}}}
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
			s := &Service{Store: f, Router: &Router{Store: f, Policies: f, Destinations: &DestinationPolicy{}}, Clients: dispatchClients{dyn: dyn},
				Agents: &Registry{Store: agentRunStore{seed.ID: revisions}, Tools: NativeTools()}}
			d, c, err := s.PlanDecision(ctx, user, "local", generation, g.ID, id)
			if len(dyn.Actions()) != 0 || f.reads != 0 {
				t.Fatal("policy decision read a target or credential")
			}
			if want == 0 {
				if d.Allowed || ValidWorkloadConstraints(c) {
					t.Fatalf("unexpected plan access: %+v", d)
				}
				return
			}
			if err != nil || !d.Allowed || d.Level != want || !ValidWorkloadConstraints(c) || d.Scope.ActorID != user.ID || d.Scope.SessionID != user.SessionID ||
				d.Scope.AssignmentID != id || !slices.Equal(d.Scope.Tools, []string{"deployment-status"}) || !slices.Equal(d.Scope.Targets, allow.Targets) {
				t.Fatalf("plan: %+v %+v %v", d, c, err)
			}
			read, err := s.Eligible(ctx, user, "local", g.ID, id)
			if name == "update" {
				if err != nil || !read.Allowed || read.Level != 2 || len(dyn.Actions()) != 1 {
					t.Fatalf("ordinary investigation: %+v %v", read, err)
				}
			} else if read.Allowed || len(dyn.Actions()) != 0 {
				t.Fatal("absence pin authorized an investigation read")
			}
		})
	}
}

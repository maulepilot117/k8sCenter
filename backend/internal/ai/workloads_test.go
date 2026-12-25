package ai

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestWorkloadChoices(t *testing.T) {
	f := &routeFixture{row: contract.Connection{ID: uuid.NewString(), Revision: 1, HasCredential: true, Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}}
	seed, _ := contract.BuiltinAgent("deployment")
	c := &contract.WorkloadConstraints{Namespace: "dev", Deployment: "web", Service: "not-in-scope", ServiceAccount: "runner", Images: []string{"web:1"}, MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 1 << 27, Ports: []int32{8080}}
	level := 3
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{"alice"}, Namespaces: []string{"dev"}, Targets: []string{"apps/v1/deployments/dev/web/absent"}, Fields: []string{"status"}, Tools: []string{"deployment-status"}, Profile: "balanced", MaxLevel: &level, ExpiresAt: time.Now().Add(time.Hour)}
	assignment := contract.Assignment{ID: uuid.NewString(), AgentID: seed.ID, AgentRev: 1, Model: "model", Rules: []contract.Policy{rule}}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: f.row.ID, RouteRev: 1, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{assignment}, Workload: c}
	f.policy = contract.PolicySet{ClusterID: "local", Generation: "local", Revision: 1, BindingID: "binding", Grants: []contract.ExportGrant{grant}}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	svc := Service{Store: f, Router: &Router{Store: f, Policies: f, Destinations: &DestinationPolicy{}}, Clients: dispatchClients{dyn: dyn}, Agents: &Registry{Store: agentRunStore{seed.ID: {seed}}, Tools: NativeTools()}}
	user := &auth.User{ID: "bob", SessionID: "session", KubernetesUsername: "bob"}
	got, err := svc.Workloads(t.Context(), user, "local")
	if err != nil || len(got.Choices) != 0 || len(dyn.Actions()) != 0 {
		t.Fatalf("unscoped read: %+v %v", got, err)
	}
	user.ID, user.KubernetesUsername = "alice", "alice"
	got, err = svc.Workloads(t.Context(), user, "local")
	if err != nil || len(got.Choices) != 1 || got.Choices[0].AssignmentID != assignment.ID || got.Choices[0].Workload.Service != "" || !slices.Equal(got.Choices[0].Workload.Images, c.Images) {
		t.Fatalf("missing or overbroad choice: %+v %v", got, err)
	}
	rule.Targets[0] = "apps/v1/deployments/dev/web/old-uid"
	got, err = svc.Workloads(t.Context(), user, "local")
	if err != nil || len(got.Choices) != 0 {
		t.Fatalf("stale target: %+v %v", got, err)
	}
}

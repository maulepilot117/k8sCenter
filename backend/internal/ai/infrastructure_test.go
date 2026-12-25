package ai

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestInfrastructureSpecialists(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ agent, tool, target string }{
		{"networking", "connectivity", "core/v1/services/dev/web/s"},
		{"networking", "connectivity", "discovery.k8s.io/v1/endpointslices/dev/web/e"},
		{"networking", "network-policy", "networking.k8s.io/v1/networkpolicies/dev/web/n"},
		{"storage", "volume", "core/v1/persistentvolumeclaims/dev/web/c"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			seed, _ := contract.BuiltinAgent(tc.agent)
			registry := Registry{Store: agentRunStore{tc.agent: {seed}}, Tools: NativeTools()}
			q := contract.Scope{
				ActorID: "alice", SessionID: "session", ClusterID: "remote", Generation: "g1", BindingID: "registration",
				PolicyRev: 2, RouteID: "route", RouteRev: 3, AgentID: tc.agent, AgentRev: 1, Model: "m", Profile: "restricted",
				Namespaces: []string{"dev"}, Targets: []string{tc.target, "core/v1/pods/dev/other/p"}, Tools: []string{tc.tool},
				Fields: []string{"prompt", "output", "instructions", "check"}, Since: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
			}
			decision, err := registry.Constrain(t.Context(), contract.Decision{Scope: q, Allowed: true, Level: 3})
			if err != nil || !decision.Allowed || decision.Level != 1 {
				t.Fatalf("specialist ceiling missing: %v", err)
			}
			input := InvestigationInput{Generation: q.Generation, Intent: "investigate", Tool: tc.tool, Target: tc.target}
			narrowed, err := contextualScope(decision.Scope, input, 1, now)
			if err != nil || !slices.Equal(narrowed.Targets, []string{tc.target}) || !slices.Equal(narrowed.Tools, []string{tc.tool}) {
				t.Fatalf("could not narrow to one reviewed object: %v", err)
			}
			q.Tools = []string{"metadata"}
			q.Fields = append(q.Fields, "metadata")
			if _, err := registry.Constrain(t.Context(), contract.Decision{Scope: q, Allowed: true, Level: 3}); err == nil {
				t.Fatal("accepted unrelated tool")
			}
		})
	}
}

func TestInfrastructureProjectionRejectsDrift(t *testing.T) {
	const target = "core/v1/persistentvolumeclaims/dev/web/c"
	src := Source{Scope: contract.Scope{Tools: []string{"volume"}, Fields: []string{"check"}, Profile: "restricted"}, Target: target, Kind: "check"}
	for _, body := range []string{
		`"phase":"Bound","requestedBytes":1`,
		`"phase":"Pending","requestedBytes":1,"volumeName":"private"`,
		`"phase":"private","requestedBytes":1`,
		`"phase":"Pending","requestedBytes":-1`,
		`"phase":"Pending","requestedBytes":0`,
	} {
		src.Raw = fmt.Appendf(nil, `{"target":%q,"name":"volume",%s}`, target, body)
		if _, err := projectStructured(src); err == nil {
			t.Errorf("projected malformed volume summary %s", body)
		}
	}
}

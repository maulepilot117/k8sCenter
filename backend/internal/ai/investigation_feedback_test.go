package ai

import (
	"slices"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestInvestigationOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		kind                      string
		configured, context, want int64
	}{
		{"lm-studio", 0, 32768, 4096},
		{"litellm", 0, 32768, 1024},
		{"lm-studio", 1000, 32768, 1000},
		{"openai", 16384, 32768, 16384},
		{"lm-studio", 0, 4096, 2048},
		{"openai", 8192, 4097, 2048},
	} {
		cfg := contract.AgentConfig{Instructions: "Investigate", MaxOutputTokens: tc.configured}
		m := contract.ModelSnapshot{ContextLimit: &tc.context, Streaming: new(true)}
		_, maximum, request, err := investigationEnvelope(contract.Scope{MaxBytes: 1024}, m, cfg, tc.kind)
		if err != nil || request.MaxOutputTokens != tc.want || maximum.OutputTokens != tc.want || maximum.InputTokens != tc.context-tc.want || !maximum.ValidMaximum() {
			t.Fatalf("unexpected output or reservation for %+v: %+v %v", tc, maximum, err)
		}
	}
	for _, invalid := range []int64{-1, 16385} {
		cfg := contract.AgentConfig{Instructions: "Investigate", MaxOutputTokens: invalid}
		m := contract.ModelSnapshot{ContextLimit: new(int64(32768)), Streaming: new(true)}
		if _, _, _, err := investigationEnvelope(contract.Scope{}, m, cfg, "lm-studio"); err == nil {
			t.Fatalf("invalid limit %d allowed", invalid)
		}
	}
	prev := AgentRevision{Config: contract.AgentConfig{MaxOutputTokens: 500}}
	if !slices.Contains(agentChanges(prev, AgentRevision{}), "maxOutputTokens") {
		t.Fatal("reset missing from audit diff")
	}
}

func TestInvestigationToolScopePerTurn(t *testing.T) {
	r := &investigation{}
	const root = "apps/v1/deployments/dev/web/id"
	const child = "core/v1/pods/dev/web-pod/id"
	s := contract.Scope{Targets: []string{root, child}, ContextTarget: root, Namespaces: []string{"dev"},
		Tools: []string{"dependency-graph", "deployment-status"}, Fields: []string{"graph", "status"}}
	tool := Tool{ID: "dependency-graph", Field: "graph"}
	status := Tool{ID: "deployment-status", Field: "status"}
	if !r.canCollect(s, tool) {
		t.Fatal("initial read unavailable")
	}
	r.collected = map[toolRead]bool{{tool.ID, root}: true}
	if r.canCollect(s, tool) || !r.canCollect(s, status) {
		t.Fatal("offered duplicate tool or suppressed fresh status")
	}
	s.ContextTarget = ""
	r.collected[toolRead{status.ID, root}] = true
	if !r.canCollect(s, tool) || r.canCollect(s, status) {
		t.Fatal("Pod should keep graph available but cannot supply deployment status")
	}
	r.collected[toolRead{tool.ID, child}] = true
	if r.canCollect(s, tool) {
		t.Fatal("all targets already collected")
	}
	s.Targets = append(s.Targets, "apps/v1/deployments/dev/api/id")
	if !r.canCollect(s, status) {
		t.Fatal("unread Deployment lost")
	}
}

func TestNativeToolTarget(t *testing.T) {
	const deployment = "apps/v1/deployments/dev/web/id"
	const pod = "core/v1/pods/dev/web/id"
	const backup = "velero.io/v1/backups/dev/snapshot/id"
	for _, tc := range []struct{ name, allowed, denied string }{
		{"rollout", deployment, pod},
		{"logs", pod, deployment},
		{"metrics", pod, deployment},
		{"checks", pod, "core/v1/services/dev/web/id"},
		{"connectivity", "core/v1/services/dev/web/id", deployment},
		{"volume", "core/v1/persistentvolumeclaims/dev/web/id", pod},
		{"network-policy", "networking.k8s.io/v1/networkpolicies/dev/web/id", pod},
		{"resource-requests", pod, deployment},
		{"backup", backup, pod},
		{"metadata", pod, backup},
	} {
		tool := Tool{ID: tc.name, Field: "field"}
		s := contract.Scope{Profile: "balanced", Namespaces: []string{"dev"}, Tools: []string{tc.name},
			Targets: []string{tc.allowed, tc.denied}, Fields: []string{tool.Field}}
		if !NativeToolTarget(s, tool, tc.allowed) || NativeToolTarget(s, tool, tc.denied) {
			t.Errorf("incorrect target eligibility for %s", tc.name)
		}
	}
}

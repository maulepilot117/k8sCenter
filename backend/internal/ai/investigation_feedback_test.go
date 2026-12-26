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
	s := contract.Scope{Targets: []string{"root", "child"}, ContextTarget: "root"}
	const tool = "dependency-graph"
	if !r.canCollect(s, tool) {
		t.Fatal("initial read unavailable")
	}
	r.collected = map[toolRead]bool{{tool, "root"}: true}
	if r.canCollect(s, tool) || !r.canCollect(s, "deployment-status") {
		t.Fatal("offered duplicate tool or suppressed fresh status")
	}
	s.ContextTarget = ""
	if !r.canCollect(s, tool) {
		t.Fatal("other target lost")
	}
	r.collected[toolRead{tool, "child"}] = true
	if r.canCollect(s, tool) {
		t.Fatal("all targets already collected")
	}
}

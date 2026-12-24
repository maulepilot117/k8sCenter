package ai

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestContextualScope(t *testing.T) {
	now := time.Now().UTC()
	const pod = "core/v1/pods/dev/web/uid1"
	const deployment = "apps/v1/deployments/dev/web/uid2"
	const rs = "apps/v1/replicasets/dev/web/uid3"
	const service = "core/v1/services/dev/web/uid4"
	q := contract.Scope{
		Generation: "generation", AgentID: "custom", Profile: "balanced",
		Namespaces: []string{"dev", "other"}, Targets: []string{pod, deployment, rs, service, "core/v1/pods/other/web/uid5"},
		Tools:  []string{"logs", "deployment-status", "metadata", "dependency-graph"},
		Fields: []string{"prompt", "instructions", "output", "logs", "status", "metadata", "graph"},
		Since:  now.Add(-time.Hour), Until: now.Add(time.Minute), ExpiresAt: now.Add(time.Minute),
	}
	start := now.Truncate(time.Second).Add(-time.Minute + 123456789*time.Nanosecond)
	in := InvestigationInput{Generation: q.Generation, Intent: "explain-selection", Tool: "logs", Target: pod, Since: start.Format(time.RFC3339Nano), Until: start.Add(1).Format(time.RFC3339Nano)}
	narrowed, err := contextualScope(q, in, 1, now)
	if err != nil || !slices.Equal(narrowed.Tools, []string{"logs"}) || !slices.Equal(narrowed.Targets, []string{pod}) ||
		!slices.Equal(narrowed.Namespaces, []string{"dev"}) || len(narrowed.Fields) != 4 || !narrowed.Since.Equal(start) ||
		!narrowed.LogUntil.Equal(start.Add(1)) || narrowed.Until != q.Until || narrowed.ExpiresAt != q.ExpiresAt {
		t.Fatal("unbounded logs or altered execution deadline", err)
	}
	var persisted contract.Scope
	b, err := json.Marshal(narrowed)
	if err != nil || json.Unmarshal(b, &persisted) != nil || !contract.SameScope(persisted, narrowed) {
		t.Fatal("selection lost on snapshot reload")
	}
	persisted.LogUntil = persisted.LogUntil.Add(1)
	if contract.SameScope(persisted, narrowed) {
		t.Fatal("consent covered an extra nanosecond")
	}
	follow := InvestigationInput{Message: "Check the same lines again", Tool: "logs", Target: pod}
	if err := validateQuestion(narrowed, follow); err != nil {
		t.Fatal("same-scope follow-up denied", err)
	}
	follow.Tool, follow.Target = "deployment-status", deployment
	if err := validateQuestion(narrowed, follow); err == nil {
		t.Fatal("follow-up expanded the scope")
	}
	for name, change := range map[string]func(*InvestigationInput){
		"missing generation":  func(i *InvestigationInput) { i.Generation = "" },
		"wrong generation":    func(i *InvestigationInput) { i.Generation = "stale" },
		"missing intent":      func(i *InvestigationInput) { i.Intent = "" },
		"other intent":        func(i *InvestigationInput) { i.Intent = "review-change" },
		"wrong kind":          func(i *InvestigationInput) { i.Target = deployment },
		"recreated":           func(i *InvestigationInput) { i.Target = "core/v1/pods/dev/web/recreated" },
		"unknown tool":        func(i *InvestigationInput) { i.Tool = "events" },
		"missing start":       func(i *InvestigationInput) { i.Since = "" },
		"missing end":         func(i *InvestigationInput) { i.Until = "" },
		"ambiguous precision": func(i *InvestigationInput) { i.Since = in.Since[:len(in.Since)-1] + "1Z" },
		"reversed":            func(i *InvestigationInput) { i.Since, i.Until = i.Until, i.Since },
		"outside lookback":    func(i *InvestigationInput) { i.Since = q.Since.Add(-1).Format(time.RFC3339Nano) },
		"future":              func(i *InvestigationInput) { i.Until = now.Add(1).Format(time.RFC3339Nano) },
	} {
		bad := in
		change(&bad)
		if _, err := contextualScope(q, bad, 2, now); err == nil {
			t.Error(name)
		}
	}
	in.Until = in.Since
	if _, err := contextualScope(q, in, 1, now); err != nil {
		t.Error("single timestamp rejected")
	}
	review := InvestigationInput{Generation: q.Generation, Intent: "review-change", Tool: "metadata", Target: service}
	if _, err := contextualScope(q, review, 1, now); err == nil {
		t.Error("level 1 change review")
	}
	if _, err := contextualScope(q, review, 2, now); err != nil {
		t.Error(err)
	}
	review.Target = pod
	if _, err := contextualScope(q, review, 2, now); err == nil {
		t.Error("admitted unsupported YAML target")
	}
	review.Tool, review.Target = "deployment-status", deployment
	if _, err := contextualScope(q, review, 2, now); err != nil {
		t.Error(err)
	}
	graph := InvestigationInput{Generation: q.Generation, Intent: "investigate", Tool: "dependency-graph", Target: deployment}
	if _, err := contextualScope(q, graph, 1, now); err == nil {
		t.Error("unexpected SRE replacement")
	}
	q.AgentID = "sre"
	narrowed, err = contextualScope(q, graph, 1, now)
	if err != nil || !slices.Equal(narrowed.Targets, []string{deployment, pod, rs}) {
		t.Error("wrong graph dependencies")
	}
	if err := validateQuestion(narrowed, InvestigationInput{Message: "Switch roots", Tool: graph.Tool, Target: pod}); err == nil {
		t.Error("follow-up promoted a related graph pin to the root")
	}
	for _, missing := range []string{"tool", "field", "deployment"} {
		scope, input := q, graph
		switch missing {
		case "tool":
			scope.Tools = []string{"dependency-graph"}
		case "field":
			scope.Fields = []string{"prompt", "instructions", "output", "graph"}
		case "deployment":
			input.Target = pod
		}
		got, err := contextualScope(scope, input, 1, now)
		if err != nil || !slices.Equal(got.Tools, []string{"dependency-graph"}) || slices.Contains(got.Fields, "status") {
			t.Error("graph-only scope widened or denied without", missing)
		}
	}
}

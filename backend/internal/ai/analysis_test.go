package ai

import (
	"fmt"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"slices"
	"testing"
	"time"
)

func TestAIAnalysisSpecialists(t *testing.T) {
	for _, tc := range []struct{ agent, tool, target string }{
		{"security", "findings", "aquasecurity.github.io/v1alpha1/vulnerabilityreports/dev/web/v"},
		{"compliance", "helm-summary", "helm.toolkit.fluxcd.io/v2/helmreleases/dev/web/h"},
		{"compliance", "backup", "velero.io/v1/backups/dev/web/b"},
		{"security", "change-history", "apps/v1/deployments/dev/web/d"},
		{"cost-optimization", "resource-requests", "core/v1/pods/dev/web/p"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			seed, ok := contract.BuiltinAgent(tc.agent)
			if !ok || !slices.Contains(seed.Config.Tools, ToolRef{ID: tc.tool, Version: 1}) {
				t.Fatal("missing specialist")
			}
			registry := Registry{Store: agentRunStore{tc.agent: {seed}}, Tools: NativeTools()}
			now := time.Now()
			q := contract.Scope{ActorID: "alice", SessionID: "session", ClusterID: "remote", Generation: "g1", BindingID: "registration",
				PolicyRev: 2, RouteID: "route", RouteRev: 3, AgentID: tc.agent, AgentRev: 1, Model: "m", Profile: "restricted", Namespaces: []string{"dev"},
				Targets: []string{tc.target, "core/v1/pods/dev/other/p"}, Tools: []string{tc.tool}, Fields: []string{"prompt", "output", "instructions", "check"}, Since: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
			d, err := registry.Constrain(t.Context(), contract.Decision{Scope: q, Allowed: true, Level: 3})
			if err != nil || !d.Allowed || d.Level != 1 {
				t.Fatal("missing read-only ceiling", err)
			}
			in := InvestigationInput{Generation: q.Generation, Intent: "investigate", Tool: tc.tool, Target: tc.target}
			scope, err := contextualScope(d.Scope, in, 1, now)
			if err != nil || !slices.Equal(scope.Targets, []string{tc.target}) || !slices.Equal(scope.Tools, []string{tc.tool}) {
				t.Fatal("target narrowing", err)
			}
			q.Tools = []string{"metadata"}
			q.Fields = append(q.Fields, "metadata")
			if _, err := registry.Constrain(t.Context(), contract.Decision{Scope: q, Allowed: true, Level: 3}); err == nil {
				t.Fatal("unrelated tool allowed")
			}
		})
	}
}

func TestAnalysisProjectionRejectsDrift(t *testing.T) {
	const target = "velero.io/v1/backups/dev/web/b"
	src := Source{Scope: contract.Scope{Tools: []string{"backup"}, Fields: []string{"check"}, Profile: "restricted"}, Target: target, Kind: "check"}
	for _, body := range []string{
		`"phase":"Completed","errors":0,"warnings":0,"location":"private"`,
		`"phase":"private","errors":0,"warnings":0`,
		`"phase":"Completed","errors":-1,"warnings":0`,
		`"status":"pass"`,
	} {
		src.Raw = fmt.Appendf(nil, `{"target":%q,"name":"backup",%s}`, target, body)
		if _, err := projectStructured(src); err == nil {
			t.Fatal("invalid backup summary exposed", body)
		}
	}
}

func TestAnalysisLimitedTargets(t *testing.T) {
	for _, target := range []string{"velero.io/v1/backups/dev/web/b", "helm.toolkit.fluxcd.io/v2/helmreleases/dev/web/h", "aquasecurity.github.io/v1alpha1/vulnerabilityreports/dev/web/v"} {
		for _, tool := range []string{"metadata", "events", "dependency-graph", "checks"} {
			if AnalysisTarget(tool, target) {
				t.Fatalf("generic %s allowed on %s", tool, target)
			}
		}
	}
	for _, target := range []string{"core/v1/secrets/dev/web/b", "velero.io/v1/backups/dev/web/absent", "other.io/v1/backups/dev/web/b"} {
		if AnalysisTarget("backup", target) {
			t.Fatal("non-pinned or unrelated backup", target)
		}
	}
}

package native

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

func TestAIAnalysisEvidence(t *testing.T) {
	for _, tc := range []struct{ tool, agent, gvr, version, kind, extra, body, want string }{
		{"findings", "security", "aquasecurity.github.io/v1alpha1/vulnerabilityreports", "aquasecurity.github.io/v1alpha1", "VulnerabilityReport", "",
			`"report":{"summary":{"criticalCount":1,"highCount":2,"mediumCount":3,"lowCount":4,"unknownCount":5},"artifact":{"repository":"canary"}}`,
			`{"criticalCount":1,"highCount":2,"lowCount":4,"mediumCount":3,"name":"findings","unknownCount":5}`},
		{"findings", "security", "aquasecurity.github.io/v1alpha1/vulnerabilityreports", "aquasecurity.github.io/v1alpha1", "VulnerabilityReport", "",
			`"report":{"summary":{"criticalCount":0,"highCount":1,"mediumCount":2,"lowCount":3}}`,
			`{"criticalCount":0,"highCount":1,"lowCount":3,"mediumCount":2,"name":"findings"}`},
		{"backup", "compliance", "velero.io/v1/backups", "velero.io/v1", "Backup", "",
			`"spec":{"storageLocation":"canary"},"status":{"phase":"Completed","errors":1,"warnings":2,"failureReason":"canary"}`,
			`{"errors":1,"name":"backup","phase":"Completed","warnings":2}`},
		{"helm-summary", "compliance", "helm.toolkit.fluxcd.io/v2/helmreleases", "helm.toolkit.fluxcd.io/v2", "HelmRelease", "",
			`"spec":{"values":{"token":"canary"}},"status":{"conditions":[{"type":"Ready","status":"False","message":"canary"}]}`,
			`{"name":"helm-summary","ready":"False","suspended":false}`},
		{"helm-summary", "compliance", "apps/v1/deployments", "apps/v1", "Deployment",
			`,"labels":{"app.kubernetes.io/managed-by":"Helm","helm.sh/chart":"canary"},"annotations":{"meta.helm.sh/release-name":"canary","meta.helm.sh/release-namespace":"dev"}`,
			`"spec":{"replicas":3},"status":{"readyReplicas":2}`,
			`{"desiredReplicas":3,"name":"helm-summary","readyReplicas":2}`},
		{"change-history", "security", "apps/v1/deployments", "apps/v1", "Deployment",
			`,"managedFields":[{"operation":"Apply","manager":"canary","time":"2024-01-01T00:00:00Z"},{"operation":"Update","manager":"canary","time":"2024-01-02T00:00:00Z"}]`,
			`"spec":{"template":{"data":"canary"}}`,
			`{"applyEntries":1,"lastChangeUnix":1704153600,"name":"change-history","updateEntries":1}`},
		{"resource-requests", "cost-optimization", "core/v1/pods", "v1", "Pod", "",
			`"spec":{"containers":[{"name":"canary","resources":{"requests":{"cpu":"150m","memory":"1Mi"}}},{"name":"other","resources":{}}]}`,
			`{"containers":2,"cpuMilli":150,"memoryBytes":1048576,"missingCpu":1,"missingMemory":1,"name":"resource-requests","rates":"unavailable"}`},
	} {
		t.Run(tc.tool+"/"+tc.kind, func(t *testing.T) {
			target := tc.gvr + "/dev/web/id"
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" || r.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"metadata":{"name":"web","namespace":"dev","uid":"id"%s},%s}`, tc.version, tc.kind, tc.extra, tc.body)
			}))
			defer api.Close()
			q := contract.Scope{
				ActorID: "alice", SessionID: "session", ClusterID: "remote", Generation: "g1", BindingID: "registration",
				PolicyRev: 2, RouteID: "gateway", RouteRev: 3, AgentID: tc.agent, AgentRev: 1, Model: "m", Profile: "restricted",
				Namespaces: []string{"dev"}, Targets: []string{target}, Tools: []string{tc.tool}, Fields: []string{"check"},
				Since: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Hour),
			}
			u := auth.User{ID: q.ActorID, SessionID: q.SessionID, KubernetesUsername: "alice@example.org", KubernetesGroups: []string{"readers", "devs"}}
			remaining := 2
			clients := &scopedEvidenceClients{t: t, remote: api.URL, schema: k8s.TargetSchema{ClusterID: "remote", Generation: "g1"}}
			c := Collector{Clients: clients, Authorize: func(_ context.Context, s contract.Scope, ref ai.ToolRef) (*auth.User, contract.Decision, error) {
				remaining--
				return &u, contract.Decision{Allowed: remaining >= 0, Level: 1, Scope: s}, nil
			}}
			args := fmt.Appendf(nil, `{"target":%q}`, target)
			got, err := c.Collect(t.Context(), q, tc.tool, args)
			if err != nil || len(got) != 1 || string(got[0].Sanitized) != tc.want || reads.Load() != 2 {
				t.Fatalf("want bounded projection %s got %v error=%v reads=%d", tc.want, got, err, reads.Load())
			}
			remaining = 1
			if got, err = c.Collect(t.Context(), q, tc.tool, args); err == nil || len(got) != 0 || reads.Load() != 4 {
				t.Fatal("released evidence after revocation")
			}
			remaining = 2
			wrong := "backup"
			if wrong == tc.tool {
				wrong = "findings"
			}
			q.Tools = []string{wrong}
			if _, err = c.Collect(t.Context(), q, wrong, args); err == nil || reads.Load() != 4 {
				t.Fatal("read wrong kind")
			}
			q.Tools = []string{tc.tool}
			q.Fields = nil
			if _, err = c.Collect(t.Context(), q, tc.tool, args); err == nil || reads.Load() != 4 {
				t.Fatal("read without approved field")
			}
		})
	}
}

package native

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

func TestInfrastructureStorageBytes(t *testing.T) {
	for _, raw := range []string{"0", "-1Gi", "0.1", "8Ei", "1e99999999", "private"} {
		if _, ok := storageBytes(raw); ok {
			t.Errorf("unexpected size %q", raw)
		}
	}
	if size, ok := storageBytes("1.5Gi"); !ok || size != 1536<<20 {
		t.Fatal("lost exact capacity")
	}
}

func TestInfrastructureEvidence(t *testing.T) {
	for _, tc := range []struct{ agent, tool, resource, version, kind, body, want string }{
		{"networking", "connectivity", "core/v1/services", "v1", "Service", `"spec":{"type":"LoadBalancer","ports":[{"port":443}],"selector":{"private":"canary"}},"status":{"loadBalancer":{"ingress":[{"ip":"192.0.2.1"}]}}`, `{"ingressPoints":1,"name":"connectivity","ports":1,"selectorKeys":1,"type":"LoadBalancer"}`},
		{"networking", "connectivity", "discovery.k8s.io/v1/endpointslices", "discovery.k8s.io/v1", "EndpointSlice", `"endpoints":[{"addresses":["192.0.2.1"],"conditions":{"ready":true}},{"conditions":{"ready":false}},{}]`, `{"endpoints":3,"name":"connectivity","ready":1,"unknown":1}`},
		{"networking", "network-policy", "networking.k8s.io/v1/networkpolicies", "networking.k8s.io/v1", "NetworkPolicy", `"spec":{"podSelector":{},"policyTypes":["Ingress","Egress"],"ingress":[{"from":[{"ipBlock":{"cidr":"192.0.2.0/24"}}]}]}`, `{"egress":true,"egressRules":0,"ingress":true,"ingressRules":1,"name":"network-policy"}`},
		{"storage", "volume", "core/v1/persistentvolumeclaims", "v1", "PersistentVolumeClaim", `"spec":{"volumeName":"private","resources":{"requests":{"storage":"8Gi"}}},"status":{"phase":"Bound","capacity":{"storage":"10Gi"}}`, `{"capacityBytes":10737418240,"name":"volume","phase":"Bound","requestedBytes":8589934592}`},
		{"storage", "volume", "core/v1/persistentvolumeclaims", "v1", "PersistentVolumeClaim", `"spec":{"resources":{"requests":{"storage":"1Gi"}}},"status":{"phase":"Pending"}`, `{"name":"volume","phase":"Pending","requestedBytes":1073741824}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			target := tc.resource + "/dev/web/id"
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Method != "GET" || r.URL.RawQuery != "" {
					t.Errorf("unexpected read %v %v", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"apiVersion":%q,"kind":%q,"metadata":{"name":"web","namespace":"dev","uid":"id","annotations":{"private":"canary"}},%s}`, tc.version, tc.kind, tc.body)
			}))
			defer api.Close()
			q := contract.Scope{
				ActorID: "alice", SessionID: "session", ClusterID: "remote", Generation: "g1", BindingID: "registration",
				PolicyRev: 2, RouteID: "gateway", RouteRev: 3, AgentID: tc.agent, AgentRev: 1, Model: "m", Profile: "restricted",
				Namespaces: []string{"dev"}, Targets: []string{target}, Tools: []string{tc.tool}, Fields: []string{"check"},
				Since: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Hour),
			}
			user := auth.User{ID: q.ActorID, SessionID: q.SessionID, KubernetesUsername: "alice@example.org", KubernetesGroups: []string{"readers", "devs"}}
			grants := 2
			clients := &scopedEvidenceClients{t: t, remote: api.URL, schema: k8s.TargetSchema{ClusterID: "remote", Generation: "g1"}}
			c := Collector{Clients: clients, Authorize: func(_ context.Context, s contract.Scope, ref ai.ToolRef) (*auth.User, contract.Decision, error) {
				grants--
				return &user, contract.Decision{Allowed: grants >= 0, Level: 1, Scope: s}, nil
			}}
			args := fmt.Appendf(nil, `{"target":%q}`, target)
			got, err := c.Collect(t.Context(), q, tc.tool, args)
			if err != nil || len(got) != 1 || string(got[0].Sanitized) != tc.want || reads.Load() != 2 {
				t.Fatalf("evidence=%v error=%v reads=%d", got, err, reads.Load())
			}
			seed, ok := contract.BuiltinAgent(tc.agent)
			if !ok || seed.Config.MaxLevel != 1 || !slices.Contains(seed.Config.Tools, ai.ToolRef{ID: tc.tool, Version: 1}) {
				t.Fatal("missing read-only specialist")
			}
			wrong := "volume"
			if tc.tool == wrong {
				wrong = "connectivity"
			}
			q.Tools = []string{wrong}
			grants = 2
			if _, err = c.Collect(t.Context(), q, wrong, args); err == nil || reads.Load() != 2 {
				t.Fatal("read mismatched kind")
			}
			q.Tools = []string{tc.tool}
			grants = 0
			if _, err = c.Collect(t.Context(), q, tc.tool, args); err == nil || reads.Load() != 2 {
				t.Fatal("read without authority")
			}
			grants = 1
			if got, err = c.Collect(t.Context(), q, tc.tool, args); err == nil || len(got) != 0 || reads.Load() != 4 {
				t.Fatal("released evidence after authorization was revoked")
			}
		})
	}
}

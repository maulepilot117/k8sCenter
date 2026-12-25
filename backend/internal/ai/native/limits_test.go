package native

import (
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

func TestCollectionLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		root    int
		child   int
		allowed bool
	}{
		{"small", 100, 100, true},
		{"decompressed", 1 << 20, 0, false},
		{"aggregate", 600 << 10, 0, false},
		{"error body", 100, 1 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				z := gzip.NewWriter(w)
				defer z.Close()
				if strings.HasSuffix(r.URL.Path, "/pods/web") {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(z, strings.Repeat("x", tc.child))
					return
				}
				fmt.Fprintf(z, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"dev","uid":"d","annotations":{"data":%q}}}`, strings.Repeat("a", tc.root))
			}))
			defer api.Close()
			_, src := sourcePod("graph")
			s := src.Scope
			s.Until = s.ExpiresAt
			s.Targets = append(s.Targets, "apps/v1/deployments/dev/web/d")
			s.Tools = []string{"dependency-graph"}
			user := &auth.User{ID: s.ActorID, SessionID: s.SessionID, KubernetesUsername: "alice@example.org", KubernetesGroups: []string{"readers", "devs"}}
			c := Collector{Clients: &scopedEvidenceClients{t: t, remote: api.URL, schema: k8s.TargetSchema{ClusterID: s.ClusterID, Generation: s.Generation}}, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
				return user, contract.Decision{Allowed: true, Scope: s, Level: 1}, nil
			}}
			out, err := c.Collect(t.Context(), s, "dependency-graph", []byte(`{"target":"apps/v1/deployments/dev/web/d"}`))
			if (err == nil) != tc.allowed || (len(out) == 1) != tc.allowed {
				t.Fatalf("unexpected collection count %d, error %v", len(out), err)
			}
		})
	}
}

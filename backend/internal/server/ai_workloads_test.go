package server

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ktest "k8s.io/client-go/testing"
)

func TestAIWorkloadAccess(t *testing.T) {
	for _, scenario := range []string{"allowed", "registration", "session", "policy", "agent", "attempt", "outcome", "forbidden"} {
		t.Run(scenario, func(t *testing.T) {
			srv, db, clients, _, user := planReadFixture(t)
			audit := srv.AI.Audit.(*aiAuditFixture)
			if scenario == "attempt" || scenario == "outcome" {
				audit.fail = scenario
			}
			clients.dyn.PrependReactor("get", "deployments", func(a ktest.Action) (bool, runtime.Object, error) {
				switch scenario {
				case "session":
					db.live.SessionEpoch++
				case "registration":
					clients.generation = "replacement"
				case "policy":
					db.p.Revision++
				case "agent":
					db.rows["deployment"][0].ActiveRev = 0
				case "forbidden":
					return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "web", nil)
				}
				return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "web")
			})
			rec := aiRequest(t, srv, user, "GET", "/api/v1/ai/workloads", "")
			want := 503
			switch scenario {
			case "allowed", "forbidden":
				want = 200
			case "session", "agent":
				want = 403
			}
			body := rec.Body.String()
			if rec.Code != want || strings.Contains(body, "private/web") != (scenario == "allowed") || (scenario == "attempt" && len(clients.dyn.Actions()) != 0) {
				t.Fatalf("workload access returned %d, want %d: %s", rec.Code, want, body)
			}
			if scenario == "allowed" && (len(audit.events) != 2 || audit.events[1].Tool != "workload-preview" || audit.events[1].Outcome != "success" || rec.Header().Get("Cache-Control") != "no-store") {
				t.Fatal("workload discovery must be audited and uncached")
			}
		})
	}
}

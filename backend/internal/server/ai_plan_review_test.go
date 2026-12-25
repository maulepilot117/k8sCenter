package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ktest "k8s.io/client-go/testing"
)

type reviewStoreFixture struct {
	*settingsStore
	plan     contract.Plan
	rejected bool
	live     auth.User
	reads    int
}

func (f *reviewStoreFixture) ReviewPlan(_ context.Context, owner, session, cluster, id string) (contract.Plan, error) {
	f.reads++
	p := f.plan
	if f.rejected || p.ID != id || p.Initiator != owner || p.Scope.SessionID != session || p.Scope.ClusterID != cluster {
		return contract.Plan{}, contract.ErrConflict
	}
	return p, nil
}

func (f *reviewStoreFixture) RejectPlan(ctx context.Context, owner, session, cluster, id, digest string) error {
	p, err := f.ReviewPlan(ctx, owner, session, cluster, id)
	if err != nil || p.Digest != digest {
		return contract.ErrConflict
	}
	f.rejected = true
	return nil
}

func planReadFixture(t *testing.T) (*Server, *reviewStoreFixture, *aiClients, *auth.User, *auth.User) {
	t.Helper()
	svc, store, clients := settingsFixture(t)
	seed, _ := contract.BuiltinAgent("deployment")
	store.rows["deployment"] = []contract.AgentRevision{seed}
	g := &store.p.Grants[0]
	g.AgentID = "deployment"
	const target = "apps/v1/deployments/dev/web"
	g.Rules[0].Targets = []string{target + "/absent"}
	g.Rules[0].Tools = []string{"deployment-status"}
	g.Rules[0].MaxLevel = new(3)
	g.Workload = &contract.WorkloadConstraints{Namespace: "dev", Deployment: "web", Images: []string{"private/web:1"}, MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 128 << 20, Ports: []int32{8080}, ServiceAccount: "runner"}
	db := &reviewStoreFixture{settingsStore: store}
	svc.Store = db
	srv, admin, user := aiAuditServer(t, svc)
	db.live = *user
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return &db.live, time.Now().Add(time.Hour), nil
	}
	d, _, err := svc.PlanDecision(auth.ContextWithUser(t.Context(), user), user, "local", "local", g.ID, "")
	if err != nil || !d.Allowed {
		t.Fatal("plan denied", err)
	}
	db.plan = contract.Plan{ID: uuid.NewString(), OperationID: uuid.NewString(), Revision: 1, Initiator: user.ID, GrantID: g.ID, Scope: d.Scope, Advisory: true, Digest: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Minute),
		Items: []contract.PlanItem{{Target: target, Verb: "create", ExpectedAbsence: true, Request: json.RawMessage(`{"image":"private/web:1"}`)}}}
	return srv, db, clients, admin, user
}

func TestAIPlanReadRevocation(t *testing.T) {
	for _, reason := range []string{"rejected", "logout", "group", "policy", "registration"} {
		t.Run(reason, func(t *testing.T) {
			srv, db, clients, _, user := planReadFixture(t)
			clients.dyn.PrependReactor("get", "deployments", func(a ktest.Action) (bool, runtime.Object, error) {
				switch reason {
				case "rejected":
					if err := db.RejectPlan(t.Context(), user.ID, user.SessionID, "local", db.plan.ID, db.plan.Digest); err != nil {
						t.Fatal(err)
					}
				case "logout":
					db.live.SessionID = ""
				case "group":
					db.live.KubernetesGroups = nil
				case "policy":
					db.p.Revision++
				case "registration":
					clients.generation = "replacement"
				}
				return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "web")
			})
			rec := aiRequest(t, srv, user, "GET", "/api/v1/ai/plans/"+db.plan.ID, "")
			if rec.Code != 404 || strings.Contains(rec.Body.String(), "private/web") || len(clients.dyn.Actions()) != 1 {
				t.Fatalf("review exposed after %s during GET: %d %s", reason, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAIPlanReadAudit(t *testing.T) {
	srv, db, clients, _, user := planReadFixture(t)
	audit := srv.AI.Audit.(*aiAuditFixture)
	path := "/api/v1/ai/plans/" + db.plan.ID
	for _, phase := range []string{"attempt", "outcome"} {
		audit.fail = phase
		rec := aiRequest(t, srv, user, "GET", path, "")
		if rec.Code != 503 || strings.Contains(rec.Body.String(), "private/web") || phase == "attempt" && (db.reads != 0 || len(clients.dyn.Actions()) != 0) {
			t.Fatalf("review proceeded after audit %s failed: %d %s", phase, rec.Code, rec.Body.String())
		}
	}
	audit.fail = ""
	audit.events = nil
	if rec := aiRequest(t, srv, user, "GET", path, ""); rec.Code != 200 || len(audit.events) != 2 || audit.events[1].Outcome != "success" {
		t.Fatalf("review audit: %d %+v", rec.Code, audit.events)
	}
	for _, event := range audit.events {
		if event.Action != "eligibility.check" || event.Tool != "plan.read" || event.Target != db.plan.ID || event.ActorID != user.ID || event.ClusterID != "local" {
			t.Fatalf("review audit metadata: %+v", event)
		}
	}
}

func TestAIPlanReadAndReject(t *testing.T) {
	srv, db, clients, admin, user := planReadFixture(t)
	store := db.settingsStore
	g := &store.p.Grants[0]
	path := "/api/v1/ai/plans/" + db.plan.ID
	body := `{"digest":"` + db.plan.Digest + `"}`
	get := func(who *auth.User, want int) {
		t.Helper()
		rec := aiRequest(t, srv, who, "GET", path, "")
		response := rec.Body.String()
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(response, "session") || strings.Contains(response, g.ID) || strings.Contains(response, "private/web") != (want == 200) {
			t.Fatalf("got %d want %d: %s", rec.Code, want, response)
		}
	}
	reject := func(payload string, want int) {
		t.Helper()
		rec := aiRequest(t, srv, user, "POST", path+"/reject", payload)
		if rec.Code != want || strings.Contains(rec.Body.String(), "private/web") || db.rejected != (want == 200) {
			t.Fatalf("reject %d want %d: %s", rec.Code, want, rec.Body.String())
		}
	}
	get(user, 200)
	db.plan.Advisory, db.plan.ApprovalEligible = false, true
	db.plan.Items[0].DryRun = json.RawMessage(`{"image":"private/web:1"}`)
	get(user, 200)
	get(admin, 404)
	other := *user
	other.SessionID = "other"
	get(&other, 404)
	db.live.SessionID = "logged-out"
	get(user, 404)
	reject(body, 403)
	db.live = *user
	clients.generation = "replacement"
	get(user, 404)
	clients.generation = "local"
	store.p.Revision++
	get(user, 404)
	store.p.Revision--
	clients.dyn.PrependReactor("get", "deployments", func(a ktest.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "web", contract.ErrDispatchDenied)
	})
	get(user, 404)
	reject(strings.TrimSuffix(body, "}")+`,"force":true}`, 400)
	reject(`{"digest":"invalid"}`, 400)
	reject(`{"digest":"`+strings.Repeat("b", 64)+`"}`, 409)
	store.p.Grants = nil
	before := len(clients.dyn.Actions())
	reject(body, 200)
	events := srv.AI.Audit.(*aiAuditFixture).events
	last := events[len(events)-1]
	get(user, 404)
	if len(clients.dyn.Actions()) != before || last.Action != "plan.preview" || last.Tool != "reject" || last.Outcome != "success" || last.Target != db.plan.ID {
		t.Fatalf("rejection reached cluster or audit lost: %+v", last)
	}
}

package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/store"
)

type verificationStore struct {
	operationFixture
	plan  contract.Plan
	reads *int
}

func (s verificationStore) ApprovalPlan(_ context.Context, owner, cluster, planID, digest string) (contract.Plan, error) {
	if s.reads != nil {
		(*s.reads)++
	}
	if s.plan.ID == planID && owner == s.plan.Initiator && cluster == s.plan.Scope.ClusterID && digest == "" {
		return s.plan, nil
	}
	// A consumed plan may have expired and lost its encrypted snapshot.
	return contract.Plan{}, contract.ErrConflict
}

func TestAIVerification(t *testing.T) {
	svc, clients := aiFixture(t)
	op := contract.Operation{ID: uuid.NewString(), PlanID: uuid.NewString(), ClusterID: "local", Generation: "local", Items: []contract.OperationItem{{OperationID: uuid.NewString(), Status: "succeeded", UID: "private-uid"}}}
	svc.Store = verificationStore{operationFixture: operationFixture{aiMemoryStore: svc.Store.(*aiMemoryStore), op: op}}
	srv, admin, user := aiAuditServer(t, svc)
	path := "/api/v1/ai/operations/" + op.ID + "/verify"
	if rec := aiRequest(t, srv, nil, "GET", path, ""); rec.Code != 401 {
		t.Fatal("missing auth", rec.Code)
	}
	if rec := aiRequest(t, srv, user, "GET", path, ""); rec.Code != 503 {
		t.Fatal("missing receipts", rec.Code)
	}
	srv.ChangesService = changes.NewService(store.NewChangeReceiptStore(nil), nil)
	if rec := aiRequest(t, srv, user, "GET", path+"?force=true", ""); rec.Code != 400 {
		t.Fatal("unexpected query", rec.Code)
	}
	if rec := aiRequest(t, srv, user, "GET", path, "{}"); rec.Code != 400 {
		t.Fatal("unexpected body", rec.Code)
	}
	a := aiRequest(t, srv, admin, "GET", path, "")
	b := aiRequest(t, srv, user, "GET", path, "")
	if a.Code != 404 || b.Code != 404 || a.Header().Get("Cache-Control") != "no-store" || a.Body.String() != b.Body.String() || !strings.Contains(b.Body.String(), "operation_not_found") || strings.Contains(b.Body.String(), "private-") || len(clients.dyn.Actions()) != 0 {
		t.Fatalf("foreign or expired operation disclosed: %d %s / %d %s", a.Code, a.Body.String(), b.Code, b.Body.String())
	}
}

func TestAIVerificationResult(t *testing.T) {
	svc, db, clients := settingsFixture(t)
	seed, _ := contract.BuiltinAgent("deployment")
	db.rows["deployment"] = []contract.AgentRevision{seed}
	grant := &db.p.Grants[0]
	grant.AgentID = "deployment"
	grant.Rules[0].Targets = []string{"apps/v1/deployments/dev/web/absent"}
	grant.Rules[0].Tools = []string{"deployment-status"}
	grant.Rules[0].MaxLevel = new(3)
	grant.Workload = &contract.WorkloadConstraints{Namespace: "dev", Deployment: "web", Images: []string{"private/web:1"}, MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 128 << 20, Ports: []int32{8080}, ServiceAccount: "runner"}
	srv, _, user := aiAuditServer(t, svc)
	srv.ChangesService = changes.NewService(store.NewChangeReceiptStore(nil), nil)
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return user, time.Now().Add(time.Hour), nil
	}
	d, _, err := svc.PlanDecision(t.Context(), user, "local", "local", grant.ID, "")
	if err != nil || !d.Allowed || d.Level != 3 {
		t.Fatalf("missing grant: %+v %v", d, err)
	}
	item := uuid.NewString()
	op := contract.Operation{ID: uuid.NewString(), PlanID: uuid.NewString(), ClusterID: "local", Generation: "local", Items: []contract.OperationItem{{OperationID: item, Status: "failed"}}}
	plan := contract.Plan{ID: op.PlanID, Revision: 1, Initiator: user.ID, GrantID: grant.ID, Scope: d.Scope, ExpiresAt: time.Now().Add(time.Minute), ApprovalEligible: true, Items: []contract.PlanItem{{OperationID: item}}}
	var reads int
	svc.Store = verificationStore{operationFixture: operationFixture{aiMemoryStore: db.aiMemoryStore, op: op}, plan: plan, reads: &reads}
	path := "/api/v1/ai/operations/" + op.ID + "/verify"
	audit := svc.Audit.(*aiAuditFixture)
	for _, phase := range []string{"attempt", "outcome"} {
		audit.fail = phase
		got := aiRequest(t, srv, user, "GET", path, "")
		if got.Code != 503 || strings.Contains(got.Body.String(), item) || phase == "attempt" && reads != 0 {
			t.Fatalf("verification proceeded after audit %s failed: %d %s", phase, got.Code, got.Body.String())
		}
	}
	audit.fail = ""
	audit.events = nil
	rec := aiRequest(t, srv, user, "GET", path, "")
	if len(audit.events) != 2 || audit.events[1].Outcome != "success" {
		t.Fatalf("verification audit: %+v", audit.events)
	}
	for _, event := range audit.events {
		if event.Action != "eligibility.check" || event.Tool != "operation.verify" || event.Target != op.ID || event.ActorID != user.ID || event.ClusterID != "local" {
			t.Fatalf("verification audit metadata: %+v", event)
		}
	}
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":{"operationId":"`+op.ID+`","items":[{"operationId":"`+item+`","status":"failed"}]}`) || len(clients.dyn.Actions()) != 0 {
		t.Fatalf("unsuccessful writes require no cluster reads: %d %s", rec.Code, rec.Body.String())
	}
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	if got := aiRequest(t, srv, user, "GET", path, ""); got.Code != 404 || strings.Contains(got.Body.String(), item) {
		t.Fatalf("logout: %d %s", got.Code, got.Body.String())
	}
}

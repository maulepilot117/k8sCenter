package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/k8s"
	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"
)

type planStoreFixture struct {
	*settingsStore
	saved []contract.Plan
}

func (f *planStoreFixture) SavePlan(_ context.Context, p contract.Plan) (contract.Plan, error) {
	f.saved = append(f.saved, p)
	return p, nil
}

type planClientFixture struct{ *aiClients }

func (f planClientFixture) TargetSchemaFor(ctx context.Context, id, user string, groups []string) (*k8s.TargetSchema, error) {
	out, err := f.aiClients.TargetSchemaFor(ctx, id, user, groups)
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	out.Mapper = mapper
	return out, err
}
func (f planClientFixture) ClientForCluster(context.Context, string, string, []string) (kubernetes.Interface, error) {
	// No write permission. An advisory plan is still useful.
	typed := fake.NewClientset()
	typed.PrependReactor("create", "selfsubjectaccessreviews", func(ktest.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Denied: true}}, nil
	})
	return typed, nil
}

func TestAIPlanRoute(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	seed, _ := contract.BuiltinAgent("deployment")
	store.rows["deployment"] = []contract.AgentRevision{seed}
	g := &store.p.Grants[0]
	g.AgentID = "deployment"
	g.Rules[0].Targets = []string{"apps/v1/deployments/dev/web/absent"}
	g.Rules[0].Tools = []string{"deployment-status"}
	g.Rules[0].MaxLevel = new(3)
	g.Workload = &contract.WorkloadConstraints{Namespace: "dev", Deployment: "web", Images: []string{"private/web:1"}, MaxReplicas: 2, MaxCPUMillis: 200, MaxMemoryBytes: 128 << 20, Ports: []int32{8080}, ServiceAccount: "runner"}
	db := &planStoreFixture{settingsStore: store}
	svc.Store = db
	svc.Clients = planClientFixture{clients}
	srv, _, user := aiAuditServer(t, svc)
	const path = "/api/v1/ai/plans"
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: dev}
spec:
  replicas: 1
  selector:
    matchLabels: {app.kubernetes.io/name: web}
  template:
    metadata:
      labels: {app.kubernetes.io/name: web}
    spec:
      serviceAccountName: runner
      automountServiceAccountToken: false
      containers:
      - name: web
        image: private/web:1
        ports: [{containerPort: 8080}]
        resources:
          requests: {cpu: 100m, memory: 64Mi}
          limits: {cpu: 200m, memory: 128Mi}
`
	op := uuid.NewString()
	b, _ := json.Marshal(map[string]string{"operationId": op, "generation": "local", "grantId": g.ID, "yaml": manifest})
	if rec := aiRequest(t, testServer(t), user, "POST", path, string(b)); rec.Code != 404 {
		t.Fatal("route not disabled", rec.Code)
	}
	if rec := aiRequest(t, srv, nil, "POST", path, string(b)); rec.Code != 401 {
		t.Fatal("missing auth", rec.Code)
	}
	res := aiRequest(t, srv, user, "POST", path, string(b))
	if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "no-store" || !strings.Contains(res.Body.String(), `"advisory":true`) || !strings.Contains(res.Body.String(), `"approvalEligible":false`) || strings.Contains(res.Body.String(), "session") || len(db.saved) != 1 {
		t.Fatalf("preview = %d %s, audit: %+v, actions: %v", res.Code, res.Body.String(), svc.Audit.(*aiAuditFixture).events, clients.dyn.Actions())
	}
	p := db.saved[0]
	if p.Scope.ActorID != user.ID || p.Initiator != user.ID || p.Scope.SessionID != user.SessionID || p.Scope.ClusterID != "local" || p.OperationID != op || p.GrantID != g.ID {
		t.Fatal("preview not bound to the initiating user")
	}
	entries := svc.Audit.(*aiAuditFixture).events
	audit, _ := json.Marshal(entries)
	if len(entries) != 2 || entries[1].OperationID != op || entries[1].Action != "plan.preview" || entries[1].Verdict != "allow" || strings.Contains(string(audit), "private/web") ||
		entries[1].Target != "apps/v1/deployments/dev/web" || entries[1].RouteID == "" || entries[1].Model == "" || entries[1].RouteRev != 1 {
		t.Fatal("incorrect preview audit")
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{strings.Replace(string(b), `{`, `{"actorId":"admin",`, 1), 400},
		{strings.Replace(string(b), `"local"`, `"replaced"`, 1), 409},
		{strings.Replace(string(b), "private/web:1", "unapproved", 1), 400},
		{strings.Replace(string(b), "private/web:1", strings.Repeat("a", 1<<20), 1), 400},
	} {
		if got := aiRequest(t, srv, user, "POST", path, tc.body); got.Code != tc.status {
			t.Errorf("got %d want %d: %s", got.Code, tc.status, got.Body.String())
		}
	}
	if len(db.saved) != 1 {
		t.Fatal("invalid request saved")
	}
}

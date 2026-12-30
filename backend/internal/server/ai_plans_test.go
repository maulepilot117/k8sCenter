package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	apps "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	autoscaling "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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

	t.Run("conversation target must survive grant and plan checks", func(t *testing.T) {
		srv, _, user := aiAuditServer(t, svc)
		const deployment = "apps/v1/deployments/dev/web/"
		const service = "core/v1/services/dev/web-svc/uid-s"
		g.Workload.Service = "web-svc"
		g.Rules[0].Targets = []string{deployment + "uid-b", service}
		live := &unstructured.Unstructured{}
		if err := live.UnmarshalJSON(p.Items[0].Request); err != nil {
			t.Fatal(err)
		}
		live.SetUID("uid-b")
		live.SetResourceVersion("7")
		clients.dyn = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), live)
		preview := func(expected any, want int) {
			t.Helper()
			raw, _ := json.Marshal(map[string]any{"operationId": uuid.NewString(), "generation": "local", "grantId": g.ID, "yaml": manifest, "expectedTarget": expected})
			if got := aiRequest(t, srv, user, "POST", path, string(raw)); got.Code != want {
				t.Fatalf("expected target %v: got %d want %d: %s", expected, got.Code, want, got.Body)
			}
		}
		preview(nil, 400)
		preview("", 400)
		preview(deployment+"uid-a", 409)
		if len(clients.dyn.Actions()) != 0 {
			t.Fatal("stale conversation reached the planner")
		}
		preview(service, 409) // The grant covers the Service, but the manifest omits it.
		if len(db.saved) != 1 {
			t.Fatal("saved a plan without the conversation target")
		}
		preview(deployment+"uid-b", 200)
		if len(db.saved) != 2 || db.saved[1].Items[0].UID != "uid-b" {
			t.Fatal("matching conversation preview missing")
		}
	})
}

func TestScalePreviewInput(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	path := "/api/v1/ai/investigations/" + uuid.NewString() + "/scale-preview"
	prefix := `{"operationId":"` + uuid.NewString() + `","threadRevision":1,"jobId":"` + uuid.NewString() + `"`
	for _, body := range []string{prefix + "}", prefix + `,"draft":null}`, prefix + `,"draft":{}}`, prefix + `,"draft":{"replicas":-1}}`, prefix + `,"draft":{"replicas":0,"replicas":4}}`, prefix + `,"draft":{"replicas":2,"target":"other"}}`, prefix + `,"draft":{"replicas":2},"yaml":"kind: Secret"}`, prefix + `,"draft":{"replicas":2},"grantId":"forged"}`, `{"message":"yes"}`} {
		// Each negative case gets its own rate limiter.
		isolated, _, who := aiAuditServer(t, svc)
		if res := aiRequest(t, isolated, who, "POST", path, body); res.Code != 400 {
			t.Fatalf("accepted %s: %d", body, res.Code)
		}
	}
	if res := aiRequest(t, srv, user, "POST", path, prefix+`,"draft":{"replicas":0}}`); res.Code != 503 {
		t.Fatalf("zero should reach unavailable history: %d", res.Code)
	}
}

type scaleHistory struct {
	*store.AIStore
	data     []byte
	revision int64
}

func (h *scaleHistory) LoadThread(context.Context, string, string, string) (contract.Thread, error) {
	return contract.Thread{Data: h.data, Revision: h.revision}, nil
}

type scaleClients struct {
	planClientFixture
	client *fake.Clientset
}

func (c scaleClients) ClientForCluster(_ context.Context, cluster, username string, groups []string) (kubernetes.Interface, error) {
	if cluster != "local" || username != "alice" || len(groups) != 1 || groups[0] != "ops" {
		return nil, contract.ErrDispatchDenied
	}
	return c.client, nil
}

func scaleAPI(t *testing.T) (*Server, *auth.User, *aiClients, *scaleHistory, contract.ModelAccess, *store.DB) {
	ctx := t.Context()
	db := modelChoiceDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	sql := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	svc, clients := aiFixture(t)
	svc.Store, svc.Audit = sql, sql
	svc.Router = &ai.Router{Store: sql, Policies: sql, Destinations: &ai.DestinationPolicy{}}
	svc.Agents = &ai.Registry{Store: sql, Tools: ai.NativeTools()}
	threads := &scaleHistory{AIStore: sql, revision: 1}
	svc.Investigations = ai.NewInvestigations(svc, threads)
	srv, admin, user := aiAuditServer(t, svc)
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id != user.ID || sid != user.SessionID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return user, time.Now().Add(time.Hour), nil
	}
	svc.Investigations.Session = svc.Session
	c, err := sql.SaveConnection(ctx, admin.ID, contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("key-canary"))
	must(err)
	a, err := sql.SaveModelChoice(ctx, admin, "local", contract.ModelAccess{RouteID: c.ID, RouteRev: c.Revision, Model: "meta/model", DataScope: contract.ModelSummaries, Billing: contract.SharedCredential, Audience: []string{user.ID}})
	must(err)
	return srv, user, clients, threads, a, db
}

func TestScalePreviewAPI(t *testing.T) {
	ctx := t.Context()
	srv, user, clients, threads, a, _ := scaleAPI(t)
	svc, sql := srv.AI, threads.AIStore
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	meta := metav1.ObjectMeta{Name: "web", Namespace: "dev", UID: "uid", ResourceVersion: "7"}
	dep := &apps.Deployment{ObjectMeta: meta, Spec: apps.DeploymentSpec{Replicas: new(int32(1))}}
	live := &autoscaling.Scale{ObjectMeta: meta, Spec: autoscaling.ScaleSpec{Replicas: 1}}
	root := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "web", "namespace": "dev", "uid": "uid", "resourceVersion": "7"}}}
	clients.dyn = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), root)
	client := fake.NewClientset(dep)
	svc.Clients = scaleClients{planClientFixture{clients}, client}
	allowed := true
	runs := 0
	client.PrependReactor("*", "*", func(action ktest.Action) (bool, runtime.Object, error) {
		switch {
		case action.Matches("create", "selfsubjectaccessreviews"):
			return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
		case action.GetSubresource() == "scale" && action.GetVerb() == "get":
			return true, live.DeepCopy(), nil
		case action.GetSubresource() == "scale" && action.GetVerb() == "update":
			update := action.(ktest.UpdateActionImpl)
			dry := update.GetUpdateOptions().DryRun
			if len(dry) != 1 || dry[0] != "All" {
				t.Fatal("persistent write")
			}
			runs++
			return true, update.GetObject(), nil
		case action.GetVerb() != "get" && action.GetVerb() != "list":
			t.Fatalf("unexpected action: %v", action)
		}
		return false, nil, nil
	})
	const target = "apps/v1/deployments/dev/web/uid"
	d, err := svc.ResolveRead(ctx, user, "local", ai.InvestigationInput{Intent: "investigate", Target: target, Generation: "local", AccessID: a.ID, AccessRev: a.Revision})
	must(err)
	if !d.Allowed {
		t.Fatal("fixture not eligible")
	}
	id, job := uuid.NewString(), uuid.NewString()
	d.Scope.InvestigationID, d.Scope.AgentPin = id, uuid.NewString()
	threads.data, err = json.Marshal(map[string]any{"ID": id, "JobID": job, "State": "complete", "KubernetesUsername": "alice", "Level": 1, "Sources": []any{map[string]any{"Scope": d.Scope}}, "Messages": []any{map[string]string{"role": "assistant", "content": "kind: Secret\nreplicas: 999"}, map[string]string{"role": "user", "content": "yes"}}})
	must(err)
	const path = "/api/v1/ai/"
	operation := uuid.NewString()
	preview := func(job string, want int) map[string]any {
		t.Helper()
		raw := `{"operationId":"` + operation + `","threadRevision":1,"jobId":"` + job + `","draft":{"replicas":2}}`
		rec := aiRequest(t, srv, user, "POST", path+"investigations/"+id+"/scale-preview", raw)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("preview %d %s", rec.Code, rec.Body)
		}
		if want != 200 {
			return nil
		}
		if strings.Contains(rec.Body.String(), "canary") || strings.Contains(rec.Body.String(), "Secret") || strings.Contains(rec.Body.String(), user.SessionID) {
			t.Fatalf("unsafe response %s", rec.Body)
		}
		var result struct{ Data map[string]any }
		must(json.Unmarshal(rec.Body.Bytes(), &result))
		return result.Data
	}
	preview(uuid.NewString(), 403)
	denied := *user
	denied.SessionID = "other"
	if res := aiRequest(t, srv, &denied, "GET", path+"investigations/"+id, ""); res.Code == 200 {
		t.Fatal("wrong session")
	}
	if runs != 0 {
		t.Fatal("chat text or stale job initiated a preview")
	}
	v := preview(job, 200)
	planID, digest := v["id"].(string), v["digest"].(string)
	if !d.Scope.ExpiresAt.After(time.Now().Add(5 * time.Minute)) {
		t.Fatal("fixture requires a long-lived scope")
	}
	retry := preview(job, 200)
	if retry["id"] != planID || retry["digest"] != digest || retry["expiresAt"] != v["expiresAt"] {
		t.Fatal("retry replaced preview or extended deadline")
	}
	plan, err := sql.ReviewPlan(ctx, user.ID, user.SessionID, "local", planID)
	must(err)
	if plan.ApprovalEligible || plan.Scope.AccessID != a.ID || plan.ConversationJobID != job || plan.ConversationRevision != 1 || plan.Items[0].Scale.Desired != 2 || plan.Items[0].Scale.Current != 1 || plan.Items[0].UID != "uid" || plan.Items[0].ResourceVersion != "7" {
		t.Fatal("incorrect stored plan")
	}
	if _, err := sql.ApprovalPlan(ctx, user.ID, "local", planID, digest); err == nil {
		t.Fatal("executable preview")
	}
	planPath := path + "plans/" + planID
	if rec := aiRequest(t, srv, user, "POST", planPath+"/approve", `{"operationId":"`+uuid.NewString()+`","digest":"`+digest+`"}`); rec.Code < 400 {
		t.Fatal("approved a scale")
	}
	read := func(who *auth.User, want int) {
		t.Helper()
		rec := aiRequest(t, srv, who, "GET", planPath, "")
		if rec.Code != want {
			t.Fatalf("read %d %s", rec.Code, rec.Body)
		}
	}
	read(user, 200)
	read(&denied, 404)
	threads.revision++
	read(user, 404)
	preview(job, 403)
	threads.revision--
	live.ResourceVersion = "8"
	read(user, 404)
	live.ResourceVersion = "7"
	allowed = false
	read(user, 404)
	preview(job, 403)
	allowed = true
	if res := aiRequest(t, srv, user, "POST", planPath+"/reject", `{"digest":"`+digest+`"}`); res.Code != 200 {
		t.Fatalf("cancel: %d %s", res.Code, res.Body)
	}
	read(user, 404)
	if runs != 2 {
		t.Fatal("unexpected extra dry run", runs)
	}
}

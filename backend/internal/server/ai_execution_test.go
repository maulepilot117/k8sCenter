package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	autoscaling "k8s.io/api/autoscaling/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestAIConsumedApprovalAudit(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	id := uuid.NewString()
	rec := httptest.NewRecorder()
	ctx := auth.ContextWithUser(t.Context(), user)
	r := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(`{"operationId":"`+id+`"}`))
	srv.aiAudited(rec, r, "plan.approve", &aiExecutionRequest{}, func(_ *auth.User, e *contract.AuditEntry) (any, error) {
		// Approval was consumed and the first write succeeded before
		// permission for the second object was revoked.
		e.Verdict, e.Outcome = "allow", "uncertain"
		return nil, contract.ErrDispatchDenied
	})
	events := svc.Audit.(*aiAuditFixture).events
	if len(events) != 2 || events[1].Verdict != "allow" || events[1].Outcome != "uncertain" || rec.Code != 409 || !strings.Contains(rec.Body.String(), id) {
		t.Fatalf("partial execution lost: %s %+v", rec.Body.String(), events)
	}
}

func TestAIApprovalLogout(t *testing.T) {
	f := newPolicyFixture(t)
	s := f.srv
	token, cookie := signedIn(t, f.loginBob(t))
	_, u, err := s.TokenValidator.Validate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	s.AI = &ai.Service{Session: NewAISessionResolver(s.Sessions, s.AuthRegistry, f.epochs, s.Passkeys, f.policy, s.Logger)}
	s.Sessions.Revoke(cookie)
	if _, _, err = s.TokenValidator.Validate(t.Context(), token); err != nil {
		t.Fatal("test requires a still valid bearer token", err)
	}
	p := executionPolicy{s, token}
	if _, _, err := p.PlanDecision(t.Context(), u, "local", "local", uuid.NewString(), ""); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("logout was not enforced: %v", err)
	}
}

type operationFixture struct {
	*aiMemoryStore
	change.ApprovalStore
	op contract.Operation
}

func (f operationFixture) ApprovalOperation(_ context.Context, owner, cluster, id string) (contract.Operation, error) {
	if owner != "user" || cluster != f.op.ClusterID || id != f.op.ID {
		return contract.Operation{}, contract.ErrConflict
	}
	return f.op, nil
}

func TestAIOperationRead(t *testing.T) {
	svc, clients := aiFixture(t)
	op := contract.Operation{ID: uuid.NewString(), PlanID: uuid.NewString(), ClusterID: "local", Generation: "local", Items: []contract.OperationItem{{OperationID: uuid.NewString(), Status: "succeeded", UID: "private-uid"}, {OperationID: uuid.NewString(), Status: "failed"}}}
	svc.Store = operationFixture{aiMemoryStore: svc.Store.(*aiMemoryStore), op: op}
	srv, admin, user := aiAuditServer(t, svc)
	// Terminal status is served from the operation alone. A receipt query
	// would require a database connection and fail this test.
	srv.ChangesService = changes.NewService(store.NewChangeReceiptStore(nil), nil)
	path := "/api/v1/ai/operations/" + op.ID
	rec := aiRequest(t, srv, user, "GET", path, "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "private-uid") || !strings.Contains(rec.Body.String(), op.Items[1].OperationID) {
		t.Fatalf("operation: %d %s", rec.Code, rec.Body.String())
	}
	if got := aiRequest(t, srv, admin, "GET", path, ""); got.Code != 404 {
		t.Fatal("admin read another actor's results", got.Code)
	}
	clients.generation = "replacement"
	if got := aiRequest(t, srv, user, "GET", path, ""); got.Code != 404 {
		t.Fatal("registration changed", got.Code)
	}
}

func TestAIExecutionAudit(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	a := svc.Audit.(*aiAuditFixture)
	item := contract.OperationItem{OperationID: uuid.NewString(), Status: "running"}
	plan := contract.Plan{Scope: contract.Scope{ClusterID: "local", RouteID: "private-route", Model: "private-model"}, Items: []contract.PlanItem{{OperationID: item.OperationID, Target: "apps/v1/deployments/team/web", Request: json.RawMessage(`"private-body"`)}}}
	run := func() error { item.Status = "diverged"; return contract.ErrConflict }
	a.fail = "attempt"
	if err := srv.auditAIItem(t.Context(), user, plan, &item, run); err == nil || item.Status != "running" {
		t.Fatal("failed audit allowed execution")
	}
	a.fail = ""
	if err := srv.auditAIItem(t.Context(), user, plan, &item, run); !errors.Is(err, contract.ErrConflict) {
		t.Fatal(err)
	}
	b, _ := json.Marshal(a.events)
	if len(a.events) != 2 || a.events[0].Action != "plan.execute" || a.events[1].ApproverID != user.ID || a.events[1].Outcome != "conflict" || a.events[1].OperationID != item.OperationID || strings.Contains(string(b), "private-") {
		t.Fatalf("unsafe audit: %s", b)
	}
}

func TestAIExecutionBoundary(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	id := uuid.NewString()
	path := "/api/v1/ai/plans/" + uuid.NewString() + "/approve"
	payload := `{"operationId":"` + id + `","digest":"` + strings.Repeat("b", 64) + `"}`
	for _, action := range []string{"plan.approve", "plan.execute"} {
		if rec := aiRequest(t, srv, admin, "GET", aiAuditPath+"?action="+action, ""); rec.Code != 200 {
			t.Errorf("audit action %s: %d", action, rec.Code)
		}
	}
	if rec := aiRequest(t, testServer(t), user, "POST", path, payload); rec.Code != 404 {
		t.Fatal("AI disabled", rec.Code)
	}
	if rec := aiRequest(t, srv, nil, "POST", path, payload); rec.Code != 401 {
		t.Fatal("unauthenticated", rec.Code)
	}
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{path, strings.TrimSuffix(payload, "}") + `,"yaml":"attacker"}`, 400},
		{path, strings.Replace(payload, strings.Repeat("b", 64), "no", 1), 400},
		{path + "?force=true", payload, 400},
		{path, payload, 503},
	} {
		rec := aiRequest(t, srv, user, http.MethodPost, tc.path, tc.body)
		if rec.Code != tc.code || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("got %d want %d: %s", rec.Code, tc.code, rec.Body.String())
		}
	}
	events := svc.Audit.(*aiAuditFixture).events
	if len(events) != 8 || events[7].OperationID != id || events[7].Action != "plan.approve" || events[7].Outcome != "failure" {
		t.Fatalf("approval audit: %+v", events)
	}
	if rec := aiRequest(t, srv, user, "GET", "/api/v1/ai/operations/"+id, ""); rec.Code != 503 {
		t.Errorf("no receipt dependency: %d", rec.Code)
	}
}

// Use the same authenticated handler, encrypted plan, single-write transport
// and durable receipt service that the browser uses. Only Kubernetes is fake.
type approvalClients struct {
	planClientFixture
	config *rest.Config
}

func (c approvalClients) RESTConfigForCluster(_ context.Context, cluster, user string, groups []string) (*rest.Config, error) {
	if cluster != "local" || user != "alice" || !slices.Equal(groups, []string{"ops"}) {
		return nil, contract.ErrDispatchDenied
	}
	cfg := rest.CopyConfig(c.config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	return cfg, nil
}
func (c approvalClients) ClientForCluster(ctx context.Context, cluster, user string, groups []string) (kubernetes.Interface, error) {
	cfg, err := c.RESTConfigForCluster(ctx, cluster, user, groups)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}
func (c approvalClients) DynamicClientForCluster(ctx context.Context, cluster, user string, groups []string) (dynamic.Interface, error) {
	cfg, err := c.RESTConfigForCluster(ctx, cluster, user, groups)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(cfg)
}

func TestScaleApprovalAPI(t *testing.T) {
	var writes, dryRuns atomic.Int32
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Impersonate-User") != "alice" || r.Header.Get("Impersonate-Group") != "ops" {
			t.Error("wrong impersonation")
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		const base = "/apis/apps/v1/namespaces/dev/deployments/web"
		switch {
		case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews" && r.Method == "POST":
			io.WriteString(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
		case r.Method == "GET" && r.URL.Path == "/apis/autoscaling/v2/namespaces/dev/horizontalpodautoscalers":
			io.WriteString(w, `{"apiVersion":"autoscaling/v2","kind":"HorizontalPodAutoscalerList","items":[]}`)
		case r.Method == "GET" && r.URL.Path == base:
			io.WriteString(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"uid","resourceVersion":"7"},"spec":{"replicas":1}}`)
		case r.Method == "GET" && r.URL.Path == base+"/scale":
			io.WriteString(w, `{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"namespace":"dev","name":"web","uid":"uid","resourceVersion":"7"},"spec":{"replicas":1}}`)
		case r.Method == "PUT" && r.URL.Path == base+"/scale":
			if r.URL.Query().Get("dryRun") == "All" {
				dryRuns.Add(1)
			} else {
				writes.Add(1)
				var obj autoscaling.Scale
				if json.NewDecoder(r.Body).Decode(&obj) != nil || obj.ResourceVersion != "7" || obj.UID != "uid" || obj.Spec.Replicas != 2 {
					t.Error("unpinned scale")
				}
			}
			io.WriteString(w, `{"apiVersion":"autoscaling/v1","kind":"Scale","metadata":{"namespace":"dev","name":"web","uid":"uid","resourceVersion":"8"},"spec":{"replicas":2}}`)
		default:
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer kube.Close()
	testScaleApproval(t, &rest.Config{Host: kube.URL}, "uid")
	if writes.Load() != 1 || dryRuns.Load() < 2 {
		t.Fatalf("%d writes and %d dry runs", writes.Load(), dryRuns.Load())
	}
}

func testScaleApproval(t *testing.T, cfg *rest.Config, uid string) {
	t.Helper()
	srv, user, clients, threads, a, db := scaleAPI(t)
	srv.ChangesService = changes.NewService(store.NewChangeReceiptStore(db.Pool), nil)
	srv.AI.Clients = approvalClients{planClientFixture{clients}, cfg}
	target := "apps/v1/deployments/dev/web/" + uid
	d, err := srv.AI.ResolveRead(t.Context(), user, "local", ai.InvestigationInput{Intent: "investigate", Target: target, Generation: "local", AccessID: a.ID, AccessRev: a.Revision})
	if err != nil || !d.Allowed {
		t.Fatal("fixture not eligible", err)
	}
	id, job := uuid.NewString(), uuid.NewString()
	d.Scope.InvestigationID, d.Scope.AgentPin = id, uuid.NewString()
	threads.data, err = json.Marshal(map[string]any{"ID": id, "JobID": job, "State": "complete", "KubernetesUsername": "alice", "Level": 1, "Sources": []any{map[string]any{"Scope": d.Scope}}})
	if err != nil {
		t.Fatal(err)
	}
	const base = "/api/v1/ai/"
	post := func(who *auth.User, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		res := aiRequest(t, srv, who, "POST", base+path, body)
		if res.Code != want {
			t.Fatalf("POST %s: %d want %d %s", path, res.Code, want, res.Body)
		}
		return res
	}
	preview := func(eligible bool) (string, string) {
		t.Helper()
		res := post(user, "investigations/"+id+"/scale-preview", `{"operationId":"`+uuid.NewString()+`","jobId":"`+job+`","threadRevision":1,"draft":{"replicas":2}}`, 200)
		var out struct {
			Data struct {
				ID, Digest       string
				ApprovalEligible bool
			}
		}
		if json.Unmarshal(res.Body.Bytes(), &out) != nil || out.Data.ID == "" || out.Data.ApprovalEligible != eligible {
			t.Fatalf("eligibility expected %t: %s", eligible, res.Body)
		}
		return "plans/" + out.Data.ID, out.Data.Digest
	}
	path, digest := preview(true)
	if res := aiRequest(t, srv, user, "GET", base+path, ""); res.Code != 200 {
		t.Fatal("read approval", res.Body)
	}
	op := uuid.NewString()
	body := `{"operationId":"` + op + `","digest":"` + digest + `"}`
	reject := func(who *auth.User, payload string) {
		t.Helper()
		rec := aiRequest(t, srv, who, "POST", base+path+"/approve", payload)
		if rec.Code < 400 || rec.Code == 429 {
			t.Fatal("expected rejection", rec.Code, rec.Body)
		}
	}
	other := *user
	other.SessionID = "other"
	reject(&other, body)
	reject(user, strings.Replace(body, "{", `{"replicas":3,`, 1))
	srv.Config.AI.DisableScaleApproval = true
	preview(false)
	reject(user, body)
	srv.Config.AI.DisableScaleApproval = false
	post(user, path+"/approve", body, 200)
	reject(user, body)
	if res := aiRequest(t, srv, &other, "GET", base+"operations/"+op, ""); res.Code != http.StatusNotFound || strings.Contains(res.Body.String(), op) {
		t.Fatal("other session could locate receipt", res.Code)
	}
	// The tracked change has its own ID and is also served by the Changes
	// routes. Knowing this ID must not be enough to cross sessions.
	record, err := threads.ApprovalOperation(auth.ContextWithUser(t.Context(), user), user.ID, "local", op)
	if err != nil || len(record.Items) != 1 || record.Items[0].ReceiptID == "" {
		t.Fatal("missing tracked change", err)
	}
	receipt := record.Items[0].ReceiptID
	handler := changes.NewHandler(srv.ChangesService, store.NewChangeReceiptStore(db.Pool), nil, nil, nil, nil)
	history, _ := changesFullServer(t, handler, nil, nil)
	const list = "/api/v1/changes"
	for _, url := range []string{list, list + "/" + receipt, list + "/" + receipt + "/verification"} {
		res := aiRequest(t, history, &other, "GET", url, "")
		if url == list {
			if res.Code != 200 || strings.Contains(res.Body.String(), receipt) || !strings.Contains(res.Body.String(), `"data":[]`) {
				t.Errorf("receipt visible in another session's list: %d %s", res.Code, res.Body)
			}
		} else if res.Code != 404 {
			t.Errorf("other session accessed %s: %d", url, res.Code)
		}
	}
	for _, url := range []string{list, list + "/" + receipt} {
		res := aiRequest(t, history, user, "GET", url, "")
		if res.Code != 200 || !strings.Contains(res.Body.String(), receipt) {
			t.Errorf("approving session cannot find change: %d %s", res.Code, res.Body)
		}
	}
	srv.Config.AI.DisableScaleApproval = true
	for range 2 {
		res := aiRequest(t, srv, user, "GET", base+"operations/"+op, "")
		if res.Code != 200 || !strings.Contains(res.Body.String(), `"status":"succeeded"`) || !strings.Contains(res.Body.String(), op) {
			t.Fatal("missing receipt", res.Code, res.Body)
		}
	}
}

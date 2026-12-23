package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

const grantRequest = `{"grantId":"854350b1-3e87-4c3f-9ced-1b325e261dc0"}`
const capsPath = "/api/v1/ai/capabilities"
const adminPath = "/api/v1/ai/admin/policies"

type denyOutbound struct{ calls atomic.Int32 }

func (d *denyOutbound) RoundTrip(*http.Request) (*http.Response, error) {
	d.calls.Add(1)
	return nil, errors.New("unexpected outbound request")
}

func aiRequest(t *testing.T, s *Server, user *auth.User, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if user != nil {
		tok, err := s.TokenManager.IssueAccessToken(user)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	s.Router.ServeHTTP(rec, req)
	return rec
}

func TestAIExportGuard(t *testing.T) {
	transport := &denyOutbound{}
	old := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = old })
	user := &auth.User{ID: "user", Username: "user", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session", Provider: "local"}
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	s := testServer(t)
	check := func() int { return aiRequest(t, s, user, "POST", capsPath, grantRequest).Code }
	statuses := []int{check()}
	t.Setenv("KUBECENTER_AI_ENABLED", "true")
	t.Setenv("KUBECENTER_AI_ENCRYPTIONKEY", strings.Repeat("k", 32))
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	svc, c := aiFixture(t)
	s, _ = changesFullServer(t, nil, nil, nil, func(d *Deps) { d.Config = cfg; d.AI = svc })
	// The selected personal connection alone cannot authorize export.
	statuses = append(statuses, check())
	put := aiRequest(t, s, admin, "PUT", adminPath, grantBody)
	if put.Code != 200 {
		t.Errorf("grant = %d, want 200", put.Code)
	}
	statuses = append(statuses, check())
	// Re-register, then restore the original fixture to isolate the membership check.
	c.generation = "different"
	statuses = append(statuses, check())
	c.generation = "local"
	user.KubernetesGroups = nil
	statuses = append(statuses, check())
	if n := len(c.dyn.Actions()); n != 1 {
		t.Errorf("live target checks = %d, want 1", n)
	}
	if !slices.Equal(statuses, []int{404, 403, 200, 403, 403}) || transport.calls.Load() != 0 {
		t.Fatalf("statuses = %v, outbound = %d", statuses, transport.calls.Load())
	}
}

const grantBody = `{"clusterId":"local","generation":"local","bindingId":"binding","revision":0,"grants":[
 {"id":"854350b1-3e87-4c3f-9ced-1b325e261dc0","routeId":"personal","routeRev":1,"model":"m","agentId":"agent","agentRev":1,"rules":[
 {"effect":"allow","groups":["ops"],"profile":"balanced","namespaces":["dev"],"targets":["core/v1/pods/dev/api/uid1"],"fields":["status"],"tools":["read"],"expiresAt":"2099-01-01T00:00:00Z"}
 ]}]}`

type aiMemoryStore struct{ p contract.PolicySet }

func (m *aiMemoryStore) Policies(_ context.Context, cluster string) (contract.PolicySet, error) {
	if cluster != m.p.ClusterID {
		return contract.PolicySet{}, errors.New("wrong cluster")
	}
	return m.p, nil
}
func (m *aiMemoryStore) PutPolicies(_ context.Context, owner string, p contract.PolicySet) error {
	if owner != "admin" || p.Revision != m.p.Revision || p.Generation != m.p.Generation || p.BindingID != m.p.BindingID {
		return contract.ErrConflict
	}
	p.Revision++
	m.p = p
	return nil
}

type aiClients struct {
	k8s.ClusterClients
	generation string
	dyn        *dynamicfake.FakeDynamicClient
}

func (c *aiClients) TargetSchemaFor(_ context.Context, cluster, username string, groups []string) (*k8s.TargetSchema, error) {
	return &k8s.TargetSchema{ClusterID: cluster, Generation: c.generation}, nil
}
func (c *aiClients) DynamicClientForCluster(_ context.Context, cluster, username string, groups []string) (dynamic.Interface, error) {
	if cluster != "local" || username != "alice" || !slices.Equal(groups, []string{"ops"}) {
		return nil, errors.New("wrong identity")
	}
	return c.dyn, nil
}
func aiFixture(t *testing.T) (*ai.Service, *aiClients) {
	t.Helper()
	pod := &unstructured.Unstructured{Object: map[string]any{"kind": "Pod", "apiVersion": "v1", "metadata": map[string]any{"name": "api", "namespace": "dev", "uid": "uid1"}}}
	c := &aiClients{generation: "local", dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pod)}
	return &ai.Service{Audit: &aiAuditFixture{retention: contract.Retention{Days: 90, Revision: 1}}, Store: &aiMemoryStore{p: contract.PolicySet{ClusterID: "local", BindingID: "binding", Generation: "local"}}, Clients: c}, c
}

func TestAIRouteBoundaries(t *testing.T) {
	user := &auth.User{ID: "user", Username: "user", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session", Provider: "local"}
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	svc, c := aiFixture(t)
	for _, tc := range []struct {
		enabled bool
		key     string
		svc     *ai.Service
		status  int
	}{
		{false, "", nil, 404}, {true, "", svc, 503}, {true, strings.Repeat("k", 32), nil, 503}, {true, strings.Repeat("k", 32), svc, 403},
	} {
		srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
			d.Config.AI = config.AIConfig{Enabled: tc.enabled, EncryptionKey: tc.key}
			d.AI = tc.svc
		})
		if got := aiRequest(t, srv, user, "POST", capsPath, grantRequest).Code; got != tc.status {
			t.Fatalf("capabilities = %d, want %d", got, tc.status)
		}
		if got := aiRequest(t, srv, user, "GET", "/api/v1/auth/stepup", "").Code; got != 200 {
			t.Fatalf("core = %d", got)
		}
		if tc.status != 403 {
			continue
		}
		for _, r := range []struct {
			who                *auth.User
			method, path, body string
			status             int
		}{
			{nil, "POST", capsPath, grantRequest, 401},
			{user, "GET", adminPath, "", 403},
			{user, "PUT", adminPath, grantBody, 403},
			{admin, "GET", adminPath, "", 200},
			{admin, "PUT", adminPath, strings.Replace(grantBody, "local", "remote", 1), 409},
			{admin, "PUT", adminPath, strings.Replace(grantBody, "allow", "unexpected", 1), 400},
			{admin, "PUT", adminPath, strings.Replace(grantBody, "pods", "secrets", 1), 400},
			{admin, "PUT", adminPath, strings.Replace(grantBody, "balanced", "unknown", 1), 400},
			{admin, "PUT", adminPath, grantBody, 200},
			{admin, "PUT", adminPath, grantBody, 409},
			{user, "POST", capsPath, strings.Replace(grantRequest, "}", `,"actorId":"admin"}`, 1), 400},
			{user, "POST", "/api/v1/ai/worker/v1/claim", "{}", 404},
			{user, "POST", capsPath, grantRequest, 200},
		} {
			rec := aiRequest(t, srv, r.who, r.method, r.path, r.body)
			if rec.Code != r.status {
				t.Fatalf("%s %s = %d, want %d, %s", r.method, r.path, rec.Code, r.status, rec.Body.String())
			}
			if r.path == capsPath && strings.Contains(rec.Body.String(), "personal") {
				t.Fatal("exposed admin policy")
			}
		}
		tok := changesTokenFor(t, srv, "admin", true)
		if got := changesSend(srv, tok, "PUT", adminPath, false); got != 403 {
			t.Fatalf("missing CSRF = %d", got)
		}
		// The second check must read the actual object again, even within a cache TTL.
		if err := c.dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("dev").Delete(t.Context(), "api", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := aiRequest(t, srv, user, "POST", capsPath, grantRequest).Code; got != 403 {
			t.Fatalf("missing target = %d", got)
		}
	}
}
func TestAISharedGateway(t *testing.T) {
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	user := &auth.User{ID: "alice", Username: "alice", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session", Provider: "local"}
	svc, c := aiFixture(t)
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	const triage = "10a303a1-eb92-4266-afb2-ba66e5392941"
	const deploy = "fbfa1a8a-c597-4d83-8d3c-a1d5d754b8d5"
	const shared = `"assignments":[
		{"id":"` + triage + `","model":"small","agentId":"triage","agentRev":2,"rules":[
			{"effect":"allow","actorIds":["alice"],"profile":"balanced","namespaces":["dev"],"targets":["core/v1/pods/dev/api/uid1"],"fields":["status","spec"],"tools":["read"],"maxLevel":3,"strict":true,"expiresAt":"2098-01-01T00:00:00Z"}]},
		{"id":"` + deploy + `","model":"large","agentId":"deploy","agentRev":1,"rules":[
			{"effect":"deny","actorIds":["alice"]}]}
	]`
	body := strings.Replace(grantBody, `"model":"m","agentId":"agent","agentRev":1`, shared, 1)
	if rec := aiRequest(t, srv, admin, "PUT", adminPath, body); rec.Code != 200 {
		t.Fatalf("shared gateway PUT = %d, %s", rec.Code, rec.Body.String())
	}
	request := func(id string) string {
		return strings.TrimSuffix(grantRequest, "}") + `,"assignmentId":"` + id + `"}`
	}
	next := strings.Replace(body, `"revision":0`, `"revision":1`, 1)
	legacy := strings.Replace(grantBody, `"revision":0`, `"revision":1`, 1)
	const deny = `{"effect":"deny","actorIds":["alice"]}]`
	for name, invalid := range map[string]string{
		"overridden deny":           strings.Replace(next, deny, deny+`,"Rules":[]`, 1),
		"escaped duplicate":         strings.Replace(next, deny, deny+`,"r\u0075les":[]`, 1),
		"duplicate rule field":      strings.Replace(next, `"effect":"deny"`, `"effect":"deny","effect":"deny"`, 1),
		"duplicate revision":        strings.Replace(next, `"revision":1`, `"revision":0,"revision":1`, 1),
		"unknown inside assignment": strings.Replace(next, deny, deny+`,"extra":true`, 1),
		"legacy with null":          strings.Replace(legacy, `"model"`, `"assignments":null,"model"`, 1),
		"shared with null agent":    strings.Replace(next, shared, shared+`,"agentId":null`, 1),
		"shared with empty model":   strings.Replace(next, shared, `"model":"",`+shared, 1),
		"shared with zero revision": strings.Replace(next, shared, shared+`,"agentRev":0`, 1),
		"trailing object":           next + "{}",
		"oversize":                  next + strings.Repeat(" ", 128<<10),
	} {
		if rec := aiRequest(t, srv, admin, "PUT", adminPath, invalid); rec.Code != 400 {
			t.Fatalf("%s PUT = %d, want 400", name, rec.Code)
		}
		if svc.Store.(*aiMemoryStore).p.Revision != 1 || aiRequest(t, srv, user, "POST", capsPath, request(deploy)).Code != 403 {
			t.Fatalf("%s changed the active revision or denial", name)
		}
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{grantRequest, 403},
		{request("d93ff5e7-f285-4af1-8262-6ed5dd867402"), 403},
		{request(deploy), 403},
		{strings.Replace(request(triage), "{", `{"grantId":"",`, 1), 400},
		{strings.Replace(request(triage), "{", `{"AssignmentId":"`+deploy+`",`, 1), 400},
		{strings.Replace(request(triage), "}", `,"model":"large"}`, 1), 400},
		{request(triage), 200},
	} {
		rec := aiRequest(t, srv, user, "POST", capsPath, tc.body)
		if rec.Code != tc.want || strings.Contains(rec.Body.String(), "small") {
			t.Errorf("%s = %d, want %d, %s", tc.body, rec.Code, tc.want, rec.Body.String())
		}
	}
	if len(c.dyn.Actions()) != 1 {
		t.Fatalf("expected only the authorized assignment to read Kubernetes, got %d reads", len(c.dyn.Actions()))
	}
	p := &svc.Store.(*aiMemoryStore).p
	check := func(id string, allowed bool) contract.Decision {
		t.Helper()
		d, err := svc.Eligible(t.Context(), user, "local", p.Grants[0].ID, id)
		if err != nil || d.Allowed != allowed {
			t.Fatalf("assignment %s: want allowed=%v, got %+v, %v", id, allowed, d, err)
		}
		return d
	}
	d := check(triage, true)
	if d.Scope.AssignmentID != triage || d.Scope.Model != "small" || d.Scope.AgentID != "triage" || d.Scope.AgentRev != 2 ||
		d.Level != 1 || !d.Strict || d.Scope.ExpiresAt.Year() != 2098 || !slices.Equal(d.Scope.Fields, []string{"status"}) {
		t.Fatalf("incorrect assignment or effective restrictions: %+v", d)
	}
	// Let the second assignment inherit the route unchanged. An active
	// destination denial must still block both agents, even with local allows.
	g := &p.Grants[0]
	g.Assignments[1].Rules = nil
	if d := check(deploy, true); d.Scope.Model != "large" || d.Scope.AgentID != "deploy" || d.Strict {
		t.Fatalf("sibling assignment leaked into decision: %+v", d)
	}
	g.Rules = append(g.Rules, contract.Policy{Effect: "deny", Groups: []string{"ops"}})
	check(triage, false)
	check(deploy, false)
	// A nonmatching destination deny alone grants nobody access, even
	// when the assignment itself explicitly allows this actor.
	g.Rules = []contract.Policy{{Effect: "deny", Groups: []string{"other"}}}
	check(triage, false)
}

func TestAIGrantIntersection(t *testing.T) {
	user := &auth.User{ID: "user", Username: "user", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session", Provider: "local"}
	var p contract.PolicySet
	if err := json.Unmarshal([]byte(grantBody), &p); err != nil {
		t.Fatal(err)
	}
	p.Revision = 1
	narrow := p.Grants[0].Rules[0]
	broad := narrow
	broad.Namespaces = []string{"dev", "prod"}
	broad.Tools = []string{"read", "metrics"}
	broad.Fields = []string{"status", "labels"}
	broad.Targets = []string{"core/v1/pods/prod/web/uid2", "core/v1/pods/dev/api/uid1"}
	for _, rules := range [][]contract.Policy{{broad, narrow}, {narrow, broad}} {
		svc, c := aiFixture(t)
		p.Grants[0].Rules = rules
		svc.Store = &aiMemoryStore{p: p}
		d, err := svc.Eligible(t.Context(), user, "local", p.Grants[0].ID, "")
		if err != nil || !d.Allowed || !slices.Equal(d.Scope.Targets, narrow.Targets) ||
			!slices.Equal(d.Scope.Namespaces, narrow.Namespaces) || !slices.Equal(d.Scope.Tools, narrow.Tools) ||
			!slices.Equal(d.Scope.Fields, narrow.Fields) || len(c.dyn.Actions()) != 1 {
			t.Errorf("intersection: %+v, %v", d, err)
		}
	}
	svc, c := aiFixture(t)
	off := 0
	narrow.MaxLevel = &off
	p.Grants[0].Rules = []contract.Policy{broad, narrow}
	svc.Store = &aiMemoryStore{p: p}
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	if rec := aiRequest(t, srv, user, "POST", capsPath, grantRequest); rec.Code != 403 || len(c.dyn.Actions()) != 0 {
		t.Fatalf("level zero: %d, %d reads", rec.Code, len(c.dyn.Actions()))
	}
}

func TestAIScopedDeny(t *testing.T) {
	var p contract.PolicySet
	if err := json.Unmarshal([]byte(grantBody), &p); err != nil {
		t.Fatal(err)
	}
	p.Revision = 1
	allow := p.Grants[0].Rules[0]
	full := allow
	full.Effect = "deny"
	full.ActorIDs = []string{"bob"}
	for _, tc := range []struct {
		deny  contract.Policy
		alice bool
	}{
		{contract.Policy{Effect: "deny", ActorIDs: []string{"bob"}}, true},
		{full, true},
		{contract.Policy{Effect: "deny"}, false},
	} {
		for _, rules := range [][]contract.Policy{{allow, tc.deny}, {tc.deny, allow}} {
			svc, c := aiFixture(t)
			p.Grants[0].Rules = rules
			svc.Store = &aiMemoryStore{p: p}
			for _, actor := range []string{"alice", "bob"} {
				u := &auth.User{ID: actor, KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session"}
				d, err := svc.Eligible(t.Context(), u, "local", p.Grants[0].ID, "")
				if err != nil || d.Allowed != (actor == "alice" && tc.alice) {
					t.Errorf("actor=%s first=%s allowed=%v err=%v", actor, rules[0].Effect, d.Allowed, err)
				}
			}
			if !tc.alice && len(c.dyn.Actions()) != 0 {
				t.Fatal("unscoped deny reached target")
			}
		}
	}
}

func TestAIRejectMalformedDeny(t *testing.T) {
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	svc, _ := aiFixture(t)
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	if got := aiRequest(t, srv, admin, "PUT", adminPath, grantBody).Code; got != 200 {
		t.Fatalf("initial policy = %d", got)
	}
	before := aiRequest(t, srv, admin, "GET", adminPath, "")
	for _, deny := range []string{
		`{"effect":"deny","actorIds":["bob"],"targets":["core/v1/pods/dev/api"]}`,
		`{"effect":"deny","actorIds":["bob",""]}`,
		`{"effect":"deny","namespaces":["dev "]}`,
		`{"effect":"deny","namespaces":["*"]}`,
		`{"effect":"deny","namespaces":["dev","NotValid"]}`,
		`{"effect":"deny","groups":[" ops"]}`,
		`{"effect":"deny","fields":["status "]}`,
		`{"effect":"deny","tools":[" read"]}`,
		`{"effect":"deny","actorIds":["bob "]}`,
	} {
		body := strings.Replace(grantBody, `"revision":0`, `"revision":1`, 1)
		body = strings.Replace(body, `"rules":[`, `"rules":[`+deny+",", 1)
		if got := aiRequest(t, srv, admin, "PUT", adminPath, body).Code; got != 400 {
			t.Errorf("malformed deny PUT = %d, want 400", got)
		}
		after := aiRequest(t, srv, admin, "GET", adminPath, "")
		if before.Code != 200 || after.Code != 200 || before.Body.String() != after.Body.String() {
			t.Fatal("malformed deny replaced the active policy")
		}
	}
}

func TestAIPolicyExpiryUTC(t *testing.T) {
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	svc, _ := aiFixture(t)
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	body := strings.Replace(grantBody, "2099-01-01T00:00:00Z", "2099-01-01T00:30:00+05:30", 1)
	body = strings.Replace(body, `"groups":["ops"]`, `"groups":["Platform Operators"]`, 1)
	unknown := strings.Replace(body, `"groups":`, `"unknown":true,"groups":`, 1)
	if got := aiRequest(t, srv, admin, "PUT", adminPath, unknown).Code; got != 400 {
		t.Fatalf("unknown rule field = %d", got)
	}
	for _, method := range []string{"PUT", "GET"} {
		rec := aiRequest(t, srv, admin, method, adminPath, body)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"expiresAt":"2098-12-31T19:00:00Z"`) ||
			!strings.Contains(rec.Body.String(), `"groups":["Platform Operators"]`) {
			t.Errorf("%s policy did not preserve group and emit UTC expiry: %s", method, rec.Body.String())
		}
		body = ""
	}
}

func TestAIRevokedDuringRead(t *testing.T) {
	for _, change := range []string{"binding", "revision"} {
		svc, c := aiFixture(t)
		m := svc.Store.(*aiMemoryStore)
		if err := json.Unmarshal([]byte(grantBody), &m.p); err != nil {
			t.Fatal(err)
		}
		m.p.Revision = 1
		c.dyn.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if change == "binding" {
				m.p.BindingID = "new-binding"
			} else {
				m.p.Revision++
			}
			return false, nil, nil
		})
		u := &auth.User{ID: "alice", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: "session"}
		d, err := svc.Eligible(t.Context(), u, "local", m.p.Grants[0].ID, "")
		if err != nil || d.Allowed || len(c.dyn.Actions()) != 1 {
			t.Fatalf("%s changed during GET: allowed=%v reads=%d err=%v", change, d.Allowed, len(c.dyn.Actions()), err)
		}
	}
}

func TestAIPolicyOperationID(t *testing.T) {
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	for _, tc := range []struct {
		id     string
		status int
	}{
		{`"35c5b5ad-506f-4054-b1a2-0305b7e5f320"`, 200},
		{`"35C5B5AD-506F-4054-B1A2-0305B7E5F320"`, 400},
		{`"00000000-0000-0000-0000-000000000000"`, 400},
		{`"bad"`, 400}, {`""`, 400}, {`null`, 400},
	} {
		svc, _ := aiFixture(t)
		srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
			d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
			d.AI = svc
		})
		body := strings.Replace(grantBody, "{", `{"operationId":`+tc.id+",", 1)
		rec := aiRequest(t, srv, admin, "PUT", adminPath, body)
		if rec.Code != tc.status {
			t.Errorf("operationId %s: %d, want %d", tc.id, rec.Code, tc.status)
		}
	}
}

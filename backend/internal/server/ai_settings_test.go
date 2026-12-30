package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const settingsPath = "/api/v1/ai/me/settings"
const budgetsPath = "/api/v1/ai/admin/budgets"
const modelsPath = "/api/v1/ai/admin/models"

type settingsStore struct {
	*agentAPIStore
	personal contract.Connection
	windows  []contract.Budget
}

func (s *settingsStore) SharedModels(context.Context) ([]contract.ModelSnapshot, error) {
	return []contract.ModelSnapshot{{RouteID: templateID, RouteRev: 1, Model: "admin-only", Tools: new(false)}}, nil
}

func (s *settingsStore) Connection(ctx context.Context, actor, id string, rev int64) (contract.Connection, error) {
	if id == connectionID {
		return s.personal, nil
	}
	if id == templateID && rev != 1 {
		return contract.Connection{}, contract.ErrConflict
	}
	return s.agentAPIStore.Connection(ctx, actor, id, rev)
}
func (s *settingsStore) Connections(_ context.Context, _ string, shared bool) ([]contract.Connection, error) {
	if shared {
		return nil, contract.ErrDispatchDenied
	}
	return []contract.Connection{s.personal}, nil
}

func TestAISettingsPreflightHidesSharedRevisions(t *testing.T) {
	svc, _, _ := settingsFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	for _, rev := range []int{1, 2} {
		body := fmt.Sprintf(`{"revision":%d,"operationId":%q}`, rev, uuid.NewString())
		if got := aiRequest(t, srv, user, "POST", personalConnections+"/"+templateID+"/test", body).Code; got != 404 {
			t.Fatalf("shared revision %d returned %d", rev, got)
		}
	}
}

func (s *settingsStore) CreateBudget(_ context.Context, b contract.Budget) error {
	s.windows = append(s.windows, b)
	return nil
}
func (s *settingsStore) ClusterBudgets(_ context.Context, binding string) ([]contract.Budget, error) {
	if binding != "binding" {
		return nil, contract.ErrConflict
	}
	return s.windows, nil
}

func settingsFixture(t *testing.T) (*ai.Service, *settingsStore, *aiClients) {
	t.Helper()
	svc, clients := aiFixture(t)
	seed, _ := contract.BuiltinAgent("general")
	store := &settingsStore{agentAPIStore: &agentAPIStore{aiMemoryStore: svc.Store.(*aiMemoryStore), rows: map[string][]contract.AgentRevision{"general": {seed}}}}
	if err := json.Unmarshal([]byte(grantBody), &store.p); err != nil {
		t.Fatal(err)
	}
	store.p.Revision = 1
	grant := &store.p.Grants[0]
	grant.RouteID, grant.AgentID = templateID, "general"
	grant.Rules[0].Strict = true
	svc.Store = store
	svc.Router = &ai.Router{Store: store, Policies: store, Destinations: &ai.DestinationPolicy{}}
	svc.Agents = &ai.Registry{Store: store, Tools: ai.NativeTools()}
	return svc, store, clients
}

func TestAIOptionalGovernance(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	disabled := testServer(t)
	// Direct requests bypass navigation. A missing optional service must not
	// expose input validation or availability to a non-administrator.
	for _, route := range []struct{ method, path string }{
		{"GET", "operations"}, {"GET", "audit"}, {"GET", "policies"},
		{"PUT", "policies"}, {"POST", "budgets"}, {"GET", "agents"},
		{"POST", "workflows"}, {"POST", "tools/mcp"}, {"POST", "monitors/id/events"},
		{"PUT", "model-access"}, {"POST", "model-access/preview"}, {"POST", "model-access/apply"},
	} {
		path := "/api/v1/ai/admin/" + route.path
		if got := aiRequest(t, srv, user, route.method, path, "").Code; got != 403 {
			t.Errorf("%s %s as user = %d, want 403", route.method, path, got)
		}
		if got := aiRequest(t, disabled, admin, route.method, path, "").Code; got != 404 {
			t.Errorf("%s %s with AI disabled = %d, want 404", route.method, path, got)
		}
	}
	for _, path := range []string{"memory", "monitors", "tools/mcp", "workflows"} {
		if got := aiRequest(t, srv, user, "GET", "/api/v1/ai/"+path, "").Code; got != 503 {
			t.Errorf("GET %s without its backing service = %d, want 503", path, got)
		}
		if got := aiRequest(t, disabled, user, "GET", "/api/v1/ai/"+path, "").Code; got != 404 {
			t.Errorf("GET %s with AI disabled = %d, want 404", path, got)
		}
	}

	// Fail a policy read after a successful lookup in this same session.
	if got := aiRequest(t, srv, user, "GET", settingsPath, ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"agentId":"general"`) {
		t.Fatal("expected a visible governed model before the policy failure")
	}
	before := len(clients.dyn.Actions())
	store.p.ClusterID = "other" // aiMemoryStore.Policies returns an error for local
	for _, rec := range []*httptest.ResponseRecorder{
		aiRequest(t, srv, user, "GET", settingsPath, ""),
		aiRequest(t, srv, admin, "GET", adminPath, ""),
	} {
		if rec.Code != 503 || !strings.Contains(rec.Body.String(), "ai_unavailable") || strings.Contains(rec.Body.String(), "general") {
			t.Errorf("policy failure returned %d %s", rec.Code, rec.Body)
		}
	}
	if len(clients.dyn.Actions()) != before {
		t.Error("target read despite policy failure")
	}
}

func TestAISettingsVisibility(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	rec := aiRequest(t, srv, user, "GET", settingsPath, "")
	out := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(out, `"agentId":"general"`) || !strings.Contains(out, `"strict":true`) || !strings.Contains(out, `"tools":[]`) || len(clients.dyn.Actions()) != 1 {
		t.Fatalf("settings = %d %s", rec.Code, out)
	}
	for _, hidden := range []string{"uid1", "ops", "actorId", "session", "binding", "instructions", "ownerId", "gateway.example"} {
		if strings.Contains(out, hidden) {
			t.Fatalf("settings leaked %s", hidden)
		}
	}
	empty := func() {
		t.Helper()
		rec := aiRequest(t, srv, user, "GET", settingsPath, "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"models":[]`) {
			t.Fatalf("denied model visible %d %s", rec.Code, rec.Body.String())
		}
	}
	user.KubernetesGroups = nil
	empty()
	user.KubernetesGroups = []string{"ops"}
	clients.generation = "re-registered"
	empty()
	clients.generation = "local"
	store.rows["general"][0].ActiveRev = 0
	empty()
	for _, path := range []string{budgetsPath, modelsPath} {
		if got := aiRequest(t, srv, user, "GET", path, "").Code; got != 403 {
			t.Errorf("user GET %s = %d", path, got)
		}
	}
	svc.Router.GatewayOnly = true
	models := aiRequest(t, srv, admin, "GET", modelsPath, "")
	if !strings.Contains(models.Body.String(), `"gatewayOnly":true`) || !strings.Contains(models.Body.String(), `"capabilities":[`) {
		t.Fatal("admin routing metadata unavailable without a personal eligibility check")
	}
	if models.Code != 200 || models.Header().Get("Cache-Control") != "no-store" || !strings.Contains(models.Body.String(), `"tools":false`) || !strings.Contains(models.Body.String(), `"streaming":null`) {
		t.Fatalf("admin model snapshots %d %s", models.Code, models.Body.String())
	}
	if got := aiRequest(t, srv, admin, "GET", settingsPath+"?actorId=user", "").Code; got != 400 {
		t.Errorf("actor override = %d", got)
	}
}

func TestAISettingsAssignmentChecks(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	seed, _ := contract.BuiltinAgent("sre")
	store.rows["sre"] = []contract.AgentRevision{seed}
	g := &store.p.Grants[0]
	g.Model, g.AgentID, g.AgentRev = "", "", 0
	g.Rules[0].Tools = []string{"deployment-status", "events", "logs"}
	for i := range 33 {
		g.Assignments = append(g.Assignments, contract.Assignment{ID: uuid.NewString(), Model: fmt.Sprintf("choice-%d", i), AgentID: "sre", AgentRev: 1})
	}
	rec := aiRequest(t, srv, user, "GET", settingsPath, "")
	var result struct {
		Data ai.PersonalSettings `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != 200 || !result.Data.Incomplete || len(result.Data.Models) != 32 || len(clients.dyn.Actions()) != 32 {
		t.Fatalf("bounded checks %d, %d reads, %d models: %v", rec.Code, len(clients.dyn.Actions()), len(result.Data.Models), err)
	}
	first := result.Data.Models[0]
	if first.AssignmentID != g.Assignments[0].ID || len(first.Tools) != 1 || first.Tools[0] != "deployment-status" || first.Level != 1 {
		t.Fatalf("effective choice %+v", first)
	}
	selection := fmt.Sprintf(`{"grantId":%q,"assignmentId":%q}`, g.ID, first.AssignmentID)
	if got := aiRequest(t, srv, user, "POST", capsPath, selection).Code; got != 200 {
		t.Fatalf("selection %d", got)
	}
	store.rows["sre"][0].ActiveRev = 0
	if got := aiRequest(t, srv, user, "POST", capsPath, selection).Code; got != 403 {
		t.Fatalf("disabled agent %d", got)
	}
}

func TestAISettingsPersonalPreflight(t *testing.T) {
	svc, store, _ := settingsFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	store.personal = contract.Connection{ID: connectionID, OwnerID: user.ID, Revision: 1, Kind: "custom", Endpoint: "https://provider.example", TemplateID: templateID, TemplateRev: 2, HasCredential: true}
	tr := &denyOutbound{}
	old := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = old })
	path := personalConnections + "/" + connectionID + "/test"
	const body = `{"revision":1,"operationId":"854350b1-3e87-4c3f-9ced-1b325e261dc0"}`
	rec := aiRequest(t, srv, user, "POST", path, body)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ready":true`) || strings.Contains(rec.Body.String(), "provider.example") {
		t.Fatalf("test = %d %s", rec.Code, rec.Body.String())
	}
	if got := aiRequest(t, srv, admin, "POST", path, body).Code; got != 404 {
		t.Fatalf("other identity %d", got)
	}
	if got := aiRequest(t, srv, user, "POST", path, strings.Replace(body, `"revision":1`, `"revision":2`, 1)).Code; got != 409 {
		t.Fatalf("stale revision %d", got)
	}
	if got := aiRequest(t, srv, user, "POST", path, strings.Replace(body, "{", `{"endpoint":"https://example.com",`, 1)).Code; got != 400 {
		t.Fatalf("endpoint override %d", got)
	}
	svc.Router.GatewayOnly = true
	if got := aiRequest(t, srv, user, "POST", path, body).Code; got != 403 {
		t.Fatalf("disallowed route %d", got)
	}
	events := svc.Audit.(*aiAuditFixture).events
	if tr.calls.Load() != 0 || len(events) != 10 || events[0].Action != "connection.test" || events[1].Outcome != "success" {
		t.Fatalf("outbound %d events %v", tr.calls.Load(), events)
	}
}

func TestAISettingsBudgets(t *testing.T) {
	svc, store, _ := settingsFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	const body = `{"id":"854350b1-3e87-4c3f-9ced-1b325e261dc0","bindingId":"binding","startsAt":"2026-01-01T00:00:00Z","endsAt":"2099-01-01T00:00:00Z","calls":"10","bytes":"9007199254740993","tokens":"3000","costMicros":"0","currency":"USD"}`
	if got := aiRequest(t, srv, user, "POST", budgetsPath, body).Code; got != 403 || len(store.windows) != 0 {
		t.Fatalf("denied direct write = %d", got)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{strings.Replace(body, `"binding"`, `"old"`, 1), 409},
		{strings.Replace(body, `"10"`, `"0"`, 1), 400},
		{strings.Replace(body, `"10"`, `"1.5"`, 1), 400},
		{strings.Replace(body, `"10"`, `"9223372036854775808"`, 1), 400},
		{strings.Replace(body, "{", `{"actorId":"other",`, 1), 400},
		{body, 200},
	} {
		if rec := aiRequest(t, srv, admin, "POST", budgetsPath, tc.body); rec.Code != tc.want {
			t.Errorf("budget %d, want %d %s", rec.Code, tc.want, rec.Body.String())
		}
	}
	audit := svc.Audit.(*aiAuditFixture)
	audit.fail = "attempt"
	if got := aiRequest(t, srv, admin, "POST", budgetsPath, body).Code; got != 503 || len(store.windows) != 1 || store.windows[0].BindingID != "binding" || store.windows[0].Bytes != 9007199254740993 {
		t.Fatalf("fail closed %d %v", got, store.windows)
	}
	rec := aiRequest(t, srv, admin, "GET", budgetsPath, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"bytes":"9007199254740993"`) || !strings.Contains(rec.Body.String(), `"costMicros":"0"`) {
		t.Fatalf("budgets = %d %s", rec.Code, rec.Body.String())
	}
}

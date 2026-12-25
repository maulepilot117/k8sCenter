package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type setupTestStore struct{ *settingsStore }

func (*setupTestStore) SetupCapacity(context.Context, contract.Scope) (contract.SetupCapacity, error) {
	return contract.SetupCapacity{Calls: 2, Tokens: 999999, Bytes: 2097152}, nil
}
func TestAISetupReadiness(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	svc.Store = &setupTestStore{store}
	srv, admin, user := aiAuditServer(t, svc)
	admin.KubernetesGroups = []string{"ops"}
	admin.KubernetesUsername = "alice"
	fresh := *admin
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return &fresh, time.Now().Add(time.Hour), nil
	}
	g := store.p.Grants[0]
	req := fmt.Sprintf(`{"grantId":%q,"routeId":%q,"routeRev":1,"bindingId":"binding","policyRev":1,"generation":"local","model":"m"}`, g.ID, g.RouteID)
	const path = "/api/v1/ai/admin/models/readiness"
	if res := aiRequest(t, srv, user, "POST", path, req); res.Code != 403 {
		t.Fatalf("viewer %d", res.Code)
	}
	res := aiRequest(t, srv, admin, "POST", path, req)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"calls":"2"`) || !strings.Contains(res.Body.String(), `"inCatalog":true`) || strings.Contains(res.Body.String(), "session") {
		t.Fatalf("admin %d %s", res.Code, res.Body)
	}
	fresh.KubernetesGroups = nil
	if res := aiRequest(t, srv, admin, "POST", path, req); res.Code == 200 {
		t.Fatal("lost group still considered eligible")
	}
	fresh.KubernetesGroups = admin.KubernetesGroups
	clients.generation = "replaced"
	if res := aiRequest(t, srv, admin, "POST", path, req); res.Code == 200 {
		t.Fatal("stale registration")
	}
}

func TestAISetupReadinessRespectsPersonalPickerLimit(t *testing.T) {
	svc, store, clients := settingsFixture(t)
	svc.Store = &setupTestStore{store}
	srv, admin, _ := aiAuditServer(t, svc)
	admin.KubernetesGroups = []string{"ops"}
	admin.KubernetesUsername = "alice"
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return admin, time.Now().Add(time.Hour), nil
	}
	g := &store.p.Grants[0]
	g.Model, g.AgentID, g.AgentRev = "", "", 0
	for n := range 33 {
		g.Assignments = append(g.Assignments, contract.Assignment{ID: uuid.NewString(), Model: fmt.Sprintf("choice-%d", n), AgentID: "general", AgentRev: 1})
	}
	for _, n := range []int{31, 32} {
		a := g.Assignments[n]
		body := fmt.Sprintf(`{"grantId":%q,"assignmentId":%q,"routeId":%q,"routeRev":1,"bindingId":"binding","policyRev":1,"generation":"local","model":%q}`, g.ID, a.ID, g.RouteID, a.Model)
		res := aiRequest(t, srv, admin, "POST", "/api/v1/ai/admin/models/readiness", body)
		if res.Code != 200 || !strings.Contains(res.Body.String(), fmt.Sprintf(`"inCatalog":%t`, n < 32)) {
			t.Fatalf("assignment %d, response %d %s", n+1, res.Code, res.Body)
		}
	}
	if len(clients.dyn.Actions()) != 2 {
		t.Fatal("readiness must only read the selected assignment's targets")
	}
}

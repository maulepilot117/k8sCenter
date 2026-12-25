package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"calls":"2"`) || strings.Contains(res.Body.String(), "session") {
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

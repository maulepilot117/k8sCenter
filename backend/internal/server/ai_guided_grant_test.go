package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// Model the receipt check that PutPolicies performs before its revision check.
type guidedReplayStore struct {
	*aiMemoryStore
	receipt contract.PolicySet
}

func (m *guidedReplayStore) PutPolicies(ctx context.Context, actor string, p contract.PolicySet) error {
	if p.OperationID != "" && reflect.DeepEqual(p, m.receipt) {
		return nil
	}
	if err := m.aiMemoryStore.PutPolicies(ctx, actor, p); err != nil {
		return err
	}
	m.receipt = p
	return nil
}

func TestAIGuidedGrant(t *testing.T) {
	svc, clients := aiFixture(t) // rejects any identity except local/alice with group ops
	store := &guidedReplayStore{aiMemoryStore: svc.Store.(*aiMemoryStore)}
	svc.Store = store
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, Roles: []string{"admin"}, Provider: "local", SessionID: "session"}
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	factory := &perIdentityClientFactory{allow: map[string]bool{"alice": true}}
	srv.ResourceHandler = &resources.Handler{AccessChecker: resources.NewAccessChecker(factory, slog.Default())}
	checkCached := func() {
		t.Helper()
		ok, err := srv.ResourceHandler.AccessChecker.CanAccess(t.Context(), "local", "alice", admin.KubernetesGroups, "get", "deployments", "dev")
		if err != nil || !ok {
			t.Fatalf("expected cached local allow, got %v, %v", ok, err)
		}
	}
	checkCached()
	uid := "uid1"
	clients.dyn.PrependReactor("get", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if !factory.allow["alice"] {
			return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "api", nil)
		}
		return true, &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "api", "namespace": "dev", "uid": uid},
		}}, nil
	})
	var p aiPolicyWrite
	if err := json.Unmarshal([]byte(grantBody), &p); err != nil {
		t.Fatal(err)
	}
	p.OperationID = "0197eaad-411d-497c-a1f3-ad95a8b5272a"
	g := &p.Grants[0]
	g.RouteID = "shared"
	g.Assignments = []contract.Assignment{{ID: "ee7829c5-4e8b-4bae-b983-73c6759df381", AgentID: "sre", AgentRev: 1, Model: "m"}}
	g.Model, g.AgentID, g.AgentRev = "", "", 0
	g.Rules[0].Targets = []string{"apps/v1/deployments/dev/api/uid1"}
	put := func(want, reads int) {
		t.Helper()
		body, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		clients.dyn.ClearActions()
		rec := aiRequest(t, srv, admin, http.MethodPut, adminPath, string(body))
		if rec.Code != want || len(clients.dyn.Actions()) != reads {
			t.Fatalf("got %d, %d reads, want %d, %d reads: %s", rec.Code, len(clients.dyn.Actions()), want, reads, rec.Body.String())
		}
		if want == 403 && !strings.Contains(rec.Body.String(), "grant_target_changed") {
			t.Fatalf("missing guided error: %s", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "guidedGrant") {
			t.Fatal("request-only grant selector leaked into response")
		}
	}
	if rec := aiRequest(t, srv, admin, http.MethodPut, adminPath+"?guidedGrant="+g.ID, grantBody); rec.Code != 400 {
		t.Fatalf("unexpected query accepted: %d", rec.Code)
	}
	for _, invalid := range []string{`""`, "null", `"not-a-uuid"`, "false"} {
		p.GuidedGrant = json.RawMessage(invalid)
		put(400, 0)
	}
	p.GuidedGrant = json.RawMessage(`"` + g.ID + `"`)
	put(200, 1)
	if rec := aiRequest(t, srv, admin, http.MethodGet, adminPath, ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "guidedGrant") {
		t.Fatalf("policy read: %d %s", rec.Code, rec.Body.String())
	}
	factory.allow["alice"] = false
	checkCached()
	put(200, 0) // exact replay
	p.OperationID = ""
	put(409, 0) // stale revision
	p.Revision++
	put(403, 1) // revoked despite cached allow
	factory.allow["alice"] = true
	uid = "uid2"
	put(403, 1) // same name, different object
	if store.p.Revision != 1 {
		t.Fatal("denied write advanced policy")
	}
	// Enforce a single bound across multiple inherited allow rules.
	g.Rules = append(g.Rules, g.Rules[0])
	g.Rules[1].Targets = nil
	for i := range 32 {
		g.Rules[1].Targets = append(g.Rules[1].Targets, fmt.Sprintf("apps/v1/deployments/dev/api-%d/uid", i))
	}
	put(403, 0)
	g.Rules = g.Rules[:1]
	g.Rules[0].Targets = []string{"core/v1/pods/dev/api/uid1"}
	put(403, 1) // pod lacks the one required container
	clients.dyn.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "api", "namespace": "dev", "uid": "uid1"},
			"spec":     map[string]any{"containers": []any{map[string]any{"name": "app"}}},
		}}, nil
	})
	g.Rules[0].Targets = append(g.Rules[0].Targets, "core/v1/pods/dev/api/uid1", "core/v1/pods/dev/missing/uid2")
	put(403, 2) // duplicate skipped, second distinct pin checked
	g.Rules[0].Targets = g.Rules[0].Targets[:1]
	put(200, 1)
	p.Revision++
	factory.allow["alice"] = false
	g.Rules[0].Targets = []string{"apps/v1/deployments/dev/api/uid1"}
	p.GuidedGrant = nil
	put(200, 0) // advanced staging
	p.Revision++
	p.Grants = []contract.ExportGrant{}
	put(200, 0) // revoke
}

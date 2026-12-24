package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

package server

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/mcp"
	"github.com/kubecenter/kubecenter/internal/ai/workflow"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type offlineExtensions struct{ *workflowRepo }

func (o *offlineExtensions) ListMCP(context.Context, mcp.Scope, bool, int) ([]mcp.Tool, error) {
	return []mcp.Tool{}, nil
}
func (o *offlineExtensions) ListWorkflows(context.Context, workflow.Scope, bool, int) ([]workflow.Revision, error) {
	return []workflow.Revision{}, nil
}
func (o *offlineExtensions) WorkflowHistory(context.Context, workflow.Scope, int) ([]workflow.Run, error) {
	return []workflow.Run{o.job}, nil
}

func (o *offlineExtensions) Policies(context.Context, string) (contract.PolicySet, error) {
	return contract.PolicySet{}, contract.ErrDispatchUnavailable
}

func (o *offlineExtensions) ExtensionRegistration(context.Context, string) (contract.PolicySet, error) {
	return contract.PolicySet{ClusterID: "local", BindingID: "binding", Generation: "local", Revision: 3}, nil
}

func TestAIExtensionRecovery(t *testing.T) {
	svc, _ := aiFixture(t)
	repo := &offlineExtensions{&workflowRepo{mcpRepo: &mcpRepo{controlStore: &controlStore{PolicyStore: svc.Store}, token: "dedicated"}}}
	svc.Store = repo
	svc.Router = &ai.Router{Destinations: &ai.DestinationPolicy{}}
	svc.Pause = ai.NewPauseController(t.Context(), repo, nil)
	srv, admin, user := aiAuditServer(t, svc)
	for _, u := range []*auth.User{admin, user} {
		srv.Sessions.Store(auth.RefreshSession{Token: u.SessionID, SessionID: u.SessionID, UserID: u.ID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id == admin.ID {
			return admin, time.Now().Add(time.Hour), nil
		}
		return user, time.Now().Add(time.Hour), nil
	}
	call := func(actor *auth.User, method, path, body string, want int) {
		t.Helper()
		res := aiRequest(t, srv, actor, method, "/api/v1/ai/"+path, body)
		if res.Code != want {
			t.Errorf("%s %s: got %d want %d", method, path, res.Code, want)
		}
	}
	tool := "tools/mcp/" + uuid.NewString()
	run := "workflow-runs/" + uuid.NewString()
	repo.job.Epoch = 1
	call(user, "GET", "tools/mcp", "", 200)
	call(admin, "GET", "admin/workflows", "", 200)
	call(user, "GET", "workflow-runs", "", 200)
	call(user, "POST", tool+"/preview", "{}", 503)
	call(user, "POST", run+"/resume", `{"epoch":1}`, 503)
	call(user, "POST", run+"/pause", `{"epoch":1}`, 200)
	call(user, "POST", run+"/cancel", `{"epoch":2}`, 200)
	call(user, "DELETE", tool+"/credential", "", 200)
	call(admin, "POST", "admin/"+tool+"/disable", "{}", 200)
	if repo.token != "" || repo.tool.State != "disabled" || repo.job.State != "cancelled" {
		t.Fatal("protective actions did not reach the store")
	}
}

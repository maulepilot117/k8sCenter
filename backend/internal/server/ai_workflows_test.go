package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/mcp"
	"github.com/kubecenter/kubecenter/internal/ai/workflow"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type workflowRepo struct {
	*mcpRepo
	workflow.Store
	revision workflow.Revision
	job      workflow.Run
	claims   int
}

func (f *workflowRepo) WorkflowTool(ctx context.Context, a workflow.Scope, id string) (workflow.Tool, error) {
	return f.MCPTool(ctx, a, id)
}
func (f *workflowRepo) PublishWorkflow(ctx context.Context, a workflow.Scope, d workflow.Definition) (workflow.Revision, error) {
	f.revision = workflow.Revision{Definition: d, Reviewer: a.ActorID, State: "active"}
	return f.revision, nil
}
func (f *workflowRepo) GetWorkflow(ctx context.Context, a workflow.Scope, id string, v int64) (workflow.Revision, error) {
	if f.revision.ID != id || f.revision.Version != v {
		return workflow.Revision{}, contract.ErrDispatchDenied
	}
	return f.revision, nil
}
func (f *workflowRepo) StartWorkflow(ctx context.Context, a workflow.Scope, d workflow.Definition, pins map[string]int64) (workflow.Run, error) {
	f.job = workflow.Run{ID: uuid.NewString(), WorkflowID: d.ID, Version: d.Version, State: "ready", Epoch: 1, Credentials: pins, Budget: d.Budget, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
	return f.job, nil
}
func (f *workflowRepo) WorkflowRun(ctx context.Context, a workflow.Scope, id string) (workflow.Run, error) {
	if id != f.job.ID || a.ActorID != "user" {
		return workflow.Run{}, contract.ErrDispatchDenied
	}
	return f.job, nil
}
func (f *workflowRepo) ClaimWorkflow(ctx context.Context, a workflow.Scope, r workflow.Run) (workflow.Run, error) {
	f.claims++
	f.job.State = "running"
	f.job.Epoch++
	f.job.Spent += f.revision.Steps[r.Next].Timeout
	return f.job, nil
}
func (f *workflowRepo) CheckWorkflow(ctx context.Context, a workflow.Scope, r workflow.Run) error {
	if f.job.Epoch != r.Epoch || f.job.State != "running" {
		return contract.ErrConflict
	}
	return nil
}
func (f *workflowRepo) FinishWorkflow(ctx context.Context, a workflow.Scope, r workflow.Run, out *workflow.Result) (workflow.Run, error) {
	f.job.State = "failed"
	if out != nil {
		f.job.State = "completed"
	}
	f.job.Epoch++
	return f.job, nil
}
func (f *workflowRepo) ControlWorkflow(ctx context.Context, a workflow.Scope, id, action string, epoch int64) (workflow.Run, error) {
	if epoch != f.job.Epoch {
		return workflow.Run{}, contract.ErrConflict
	}
	f.job.Epoch++
	f.job.State = map[string]string{"pause": "paused", "resume": "ready", "cancel": "cancelled"}[action]
	return f.job, nil
}

func TestAIWorkflowRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	repo := &workflowRepo{mcpRepo: &mcpRepo{controlStore: &controlStore{PolicyStore: svc.Store}}}
	svc.Store = repo
	svc.Router = &ai.Router{Destinations: &ai.DestinationPolicy{}}
	svc.Pause = ai.NewPauseController(t.Context(), repo, nil)
	srv, admin, user := aiAuditServer(t, svc)
	for _, u := range []*auth.User{admin, user} {
		srv.Sessions.Store(auth.RefreshSession{Token: u.SessionID, SessionID: u.SessionID, UserID: u.ID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		u := user
		if id == admin.ID {
			u = admin
		}
		return u, time.Now().Add(time.Hour), nil
	}
	post := func(who *auth.User, path, body string, want int) string {
		t.Helper()
		res := aiRequest(t, srv, who, "POST", "/api/v1/ai/"+path, body)
		if res.Code != want || res.Header().Get("Cache-Control") != "no-store" && want != 403 {
			t.Fatalf("%s got %d want %d: %s", path, res.Code, want, res.Body)
		}
		return res.Body.String()
	}
	const registry = "admin/workflows"
	post(user, registry, "{}", 403)
	post(admin, "admin/tools/mcp", mcpBody, 200)
	repo.tool.CredentialVersion = 3
	body := fmt.Sprintf(`{"bindingId":"binding","generation":"local","definition":{"id":"check","actors":["user"],"version":1,"budget":20,"steps":[{"id":"first","toolId":%q,"digest":%q,"timeout":10,"inputs":{"minutes":{"value":15}}}]}}`, repo.tool.ID, repo.tool.Digest)
	post(admin, registry, strings.Replace(body, `"binding"`, `"old"`, 1), 409)
	post(admin, registry+"/test", strings.Replace(body, `"value":15`, `"value":15,"expr":"code"`, 1), 400)
	test := post(admin, registry+"/test", body, 200)
	if !strings.Contains(test, "healthy") || repo.revision.ID != "" || repo.claims != 0 {
		t.Fatal("synthetic test was not isolated")
	}
	post(admin, registry, body, 200)
	post(user, "workflows/check/1/start", "{}", 200)
	base := "workflow-runs/" + repo.job.ID + "/"
	post(admin, base+"preview", `{"epoch":1}`, 404)
	repo.job.Spent = 20
	post(user, base+"preview", `{"epoch":1}`, 422)
	repo.job.Spent = 0
	post(user, base+"preview", `{"epoch":1}`, 200)
	approval := func(epoch int64) string {
		return fmt.Sprintf(`{"epoch":%d,"nonce":%q,"digest":%q,"consent":true}`, epoch, repo.nonce, repo.digest)
	}
	post(user, base+"pause", `{"epoch":1}`, 200)
	post(user, base+"resume", `{"epoch":2}`, 200)
	post(user, base+"invoke", approval(3), 409)
	if repo.claims != 0 {
		t.Fatal("reused pre-pause consent")
	}
	post(user, base+"preview", `{"epoch":3}`, 200)
	repo.tool.CredentialVersion++
	post(user, base+"invoke", approval(3), 409)
	if repo.claims != 0 {
		t.Fatal("called with rotated credential")
	}
	repo.tool.CredentialVersion--
	// A busy outbound slot must neither burn approval nor reserve time.
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	x := workflowRequest{mcpRequest: mcpRequest{svc: svc, actor: user, repo: repo, slots: slots,
		scope: workflow.Scope{ActorID: user.ID, SessionID: user.SessionID, ClusterID: "local", BindingID: "binding", Generation: "local"}}, store: repo}
	req := httptest.NewRequest("POST", "/", strings.NewReader(approval(3)))
	_, err := x.workflowStep(httptest.NewRecorder(), req, "invoke", repo.job.ID, &contract.AuditEntry{})
	if err != errRemoteBusy || repo.nonce == "" || repo.claims != 0 {
		t.Fatal("busy request spent consent or budget", err)
	}
	// The missing credential stops the call before any external request.
	post(user, base+"invoke", approval(3), 502)
	if repo.claims != 1 || repo.job.Spent != 10 || repo.job.State != "failed" || repo.nonce != "" {
		t.Fatal("consent or claim reused")
	}
}

func TestAIRemoteSlot(t *testing.T) {
	var review mcp.Review
	if err := json.Unmarshal([]byte(mcpBody), &review); err != nil {
		t.Fatal(err)
	}
	name, digest, err := mcp.ValidateDefinition(review.Definition)
	if err != nil {
		t.Fatal(err)
	}
	tool := mcp.Tool{Review: review, ID: uuid.NewString(), Name: name, Digest: digest, Protocol: mcp.Protocol, CredentialVersion: 1}
	repo := new(mcpRepo)
	x := mcpRequest{repo: repo, slots: make(chan struct{}, 1)}
	x.slots <- struct{}{}
	post := func(op, body string) error {
		_, err := x.transfer(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body)), op, tool, contract.AuditEntry{})
		return err
	}
	if err := post("preview", `{"arguments":{"minutes":3}}`); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"consent":true,"nonce":%q,"digest":%q,"arguments":{"minutes":3}}`, repo.nonce, repo.digest)
	if err := post("invoke", strings.Replace(body, ":3}", ":4}", 1)); err != contract.ErrConflict {
		t.Fatal("validation must precede admission", err)
	}
	if err := post("invoke", body); err != errRemoteBusy || repo.nonce == "" {
		t.Fatal("busy invocation consumed approval", err)
	}
}

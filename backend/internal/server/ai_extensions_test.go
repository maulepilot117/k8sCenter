package server

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/mcp"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type mcpRepo struct {
	*controlStore
	mcp.Store
	tool                 mcp.Tool
	nonce, digest, token string
	afterRead            func()
}

func (f *mcpRepo) ReviewMCP(_ context.Context, s mcp.Scope, tool mcp.Tool) (mcp.Tool, error) {
	tool.State = "active"
	f.tool = tool
	return tool, nil
}
func (f *mcpRepo) MCPTool(_ context.Context, s mcp.Scope, id string) (mcp.Tool, error) {
	if f.tool.State != "active" || id != f.tool.ID {
		return mcp.Tool{}, contract.ErrDispatchDenied
	}
	return f.tool, nil
}
func (f *mcpRepo) SetMCPCredential(_ context.Context, _ mcp.Scope, id, token string) error {
	f.token = token
	f.tool.CredentialVersion++
	return nil
}
func (f *mcpRepo) MCPCredential(_ context.Context, s mcp.Scope, id string) (string, error) {
	if f.afterRead != nil {
		f.afterRead()
	}
	if s.CredentialVersion != f.tool.CredentialVersion {
		return "", contract.ErrDispatchDenied
	}
	return f.token, nil
}
func (f *mcpRepo) PreviewMCP(_ context.Context, _ mcp.Scope, id, n, d string) error {
	f.nonce, f.digest = n, d
	return nil
}
func (f *mcpRepo) ConsumeMCP(_ context.Context, _ mcp.Scope, id, n, d string) error {
	if n != f.nonce || d != f.digest {
		return contract.ErrConflict
	}
	f.nonce = ""
	return nil
}
func (f *mcpRepo) DisableMCP(_ context.Context, _ mcp.Scope, id string, q bool) error {
	f.tool.State = "disabled"
	if q {
		f.tool.State = "quarantined"
	}
	return nil
}

const mcpBody = `{"bindingId":"binding","generation":"local","readOnly":true,"protocol":"2026-07-28","endpoint":"https://example.com/mcp","serverName":"example","serverVersion":"1","serverActors":["user"],"toolActors":["user"],"serverReview":"Reviewed server permissions","toolReview":"Reviewed status access","definition":{"name":"status","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{"minutes":{"type":"integer"}},"required":["minutes"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"healthy":{"type":"boolean"}},"required":["healthy"],"additionalProperties":false}}}`

func TestAIMCPRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	repo := &mcpRepo{controlStore: &controlStore{PolicyStore: svc.Store}}
	svc.Store = repo
	svc.Router = &ai.Router{Destinations: &ai.DestinationPolicy{}}
	svc.Pause = ai.NewPauseController(t.Context(), repo, nil)
	srv, admin, user := aiAuditServer(t, svc)
	for _, u := range []*auth.User{admin, user} {
		srv.Sessions.Store(auth.RefreshSession{Token: u.SessionID, SessionID: u.SessionID, UserID: u.ID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	live := true
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		for _, u := range []*auth.User{admin, user} {
			if live && u.ID == id && u.SessionID == sid {
				return u, time.Now().Add(time.Minute), nil
			}
		}
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	const review = "/api/v1/ai/admin/tools/mcp"
	const token = "dedicated-mcp-credential"
	check := func(who *auth.User, method, path, body string, want int) string {
		t.Helper()
		res := aiRequest(t, srv, who, method, path, body)
		if res.Code != want || strings.Contains(res.Body.String(), token) {
			t.Fatalf("%s %s got %d want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res.Body.String()
	}
	check(user, "POST", review, mcpBody, 403)
	check(admin, "POST", review, strings.Replace(mcpBody, "true", "false", 1), 400)
	check(admin, "POST", review, strings.Replace(mcpBody, `"user"`, `"other"`, 1), 400)
	svc.Router.GatewayOnly = true
	check(admin, "POST", review, mcpBody, 400)
	svc.Router.GatewayOnly = false
	check(admin, "POST", review, strings.Replace(mcpBody, "binding\"", "old\"", 1), 409)
	check(admin, "POST", review, mcpBody, 200)
	if repo.tool.Reviewer != admin.ID || repo.tool.ID == "" || repo.tool.Digest == "" {
		t.Fatal("missing review metadata")
	}
	base := "/api/v1/ai/tools/mcp/" + repo.tool.ID
	cred := `{"endpoint":"https://example.com/mcp","token":"` + token + `","credentialVersion":0}`
	check(user, "POST", base+"/credential", strings.Replace(cred, "example", "other", 1), 400)
	check(user, "POST", base+"/credential", strings.Replace(cred, `,"credentialVersion":0`, "", 1), 400)
	check(user, "POST", base+"/credential", cred, 200)
	// Another tab rotates, then revokes, before the draft is submitted.
	draft := strings.Replace(cred, `"credentialVersion":0`, `"credentialVersion":1`, 1)
	repo.tool.CredentialVersion, repo.token = 2, "replacement"
	check(user, "POST", base+"/credential", draft, 409)
	if repo.token != "replacement" {
		t.Fatal("stale draft replaced the rotated credential")
	}
	repo.tool.CredentialVersion, repo.token = 0, ""
	check(user, "POST", base+"/credential", draft, 409)
	if repo.token != "" {
		t.Fatal("stale draft restored a revoked credential")
	}
	repo.tool.CredentialVersion, repo.token = 1, token
	check(user, "POST", base+"/preview", `{"arguments":{"minutes":2,"minutes":3}}`, 400)
	args := `{"arguments":{"minutes":2}}`
	check(user, "POST", base+"/preview", args, 200)
	approve := fmt.Sprintf(`{"nonce":%q,"digest":%q,"consent":true,"arguments":{"minutes":2}}`, repo.nonce, repo.digest)
	check(user, "POST", base+"/invoke", strings.Replace(approve, "true", "false", 1), 400)
	check(user, "POST", base+"/invoke", strings.Replace(approve, ":2}", ":3}", 1), 409)
	repo.tool.CredentialVersion++
	check(user, "POST", base+"/invoke", approve, 409)
	if repo.nonce == "" {
		t.Fatal("consumed changed preview")
	}
	// Lose the credential between the tool read and the dispatch gate.
	// A failed attempt still burns its nonce and cannot be retried.
	repo.tool.CredentialVersion--
	repo.token = ""
	check(user, "POST", base+"/invoke", approve, 502)
	if repo.nonce != "" {
		t.Fatal("failed dispatch left the approval reusable")
	}
	repo.token = token
	check(user, "POST", base+"/invoke", approve, 409)
	live = false
	check(user, "POST", base+"/preview", args, 404)
	live = true
	if _, err := svc.Pause.Set(t.Context(), "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	check(user, "POST", base+"/preview", args, 503)
	check(user, "DELETE", base+"/credential", "", 200)
	if repo.token != "" {
		t.Fatal("unable to revoke while paused")
	}
	check(admin, "POST", review+"/"+repo.tool.ID+"/disable", "{}", 200)
	if repo.tool.State != "disabled" {
		t.Fatal("tool stayed active")
	}
}

type mcpAuditLog struct {
	ai.AuditStore
	entries   []contract.AuditEntry
	failAllow bool
}

func (a *mcpAuditLog) Record(_ context.Context, e contract.AuditEntry) error {
	if a.failAllow && e.Verdict == "allow" && e.Phase == "attempt" {
		return ai.ErrAuditUnavailable
	}
	a.entries = append(a.entries, e)
	return nil
}

func TestAIMCPDispatchAudit(t *testing.T) {
	svc, _ := aiFixture(t)
	log := &mcpAuditLog{AuditStore: svc.Audit}
	svc.Audit = log
	repo := &mcpRepo{controlStore: &controlStore{PolicyStore: svc.Store}}
	svc.Store = repo
	svc.Router = &ai.Router{Destinations: &ai.DestinationPolicy{}}
	svc.Pause = ai.NewPauseController(t.Context(), repo, nil)
	srv, admin, user := aiAuditServer(t, svc)
	users := map[string]*auth.User{admin.ID: admin, user.ID: user}
	for _, u := range users {
		srv.Sessions.Store(auth.RefreshSession{Token: u.SessionID, SessionID: u.SessionID, UserID: u.ID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		return users[id], time.Now().Add(time.Minute), nil
	}
	const endpoint = "https://example.com/private-path"
	res := aiRequest(t, srv, admin, "POST", "/api/v1/ai/admin/tools/mcp", strings.Replace(mcpBody, "https://example.com/mcp", endpoint, 1))
	if res.Code != 200 {
		t.Fatal(res.Code)
	}
	base := "/api/v1/ai/tools/mcp/" + repo.tool.ID
	repo.tool.CredentialVersion = 1
	// Leave the bearer empty so even an authorized call stops before networking.
	reads := 0
	repo.afterRead = func() {
		reads++
		if len(log.entries) != 2 || log.entries[1].Verdict != "allow" || log.entries[1].Phase != "attempt" {
			t.Error("credential read before durable authorization")
		}
	}
	preview := func() string {
		t.Helper()
		if res := aiRequest(t, srv, user, "POST", base+"/preview", `{"arguments":{"minutes":23}}`); res.Code != 200 {
			t.Fatal(res.Code)
		}
		return fmt.Sprintf(`{"nonce":%q,"digest":%q,"consent":true,"arguments":{"minutes":23}}`, repo.nonce, repo.digest)
	}
	invoke := func(body string, status int) {
		t.Helper()
		log.entries = nil
		if res := aiRequest(t, srv, user, "POST", base+"/invoke", body); res.Code != status {
			t.Fatalf("invoke status %d want %d", res.Code, status)
		}
		if status != 502 {
			for _, e := range log.entries {
				if e.Verdict == "allow" {
					t.Fatal("unexpected authorization")
				}
			}
		}
	}
	approval := preview()
	invoke(strings.Replace(approval, "true", "false", 1), 400)
	log.failAllow = true
	invoke(approval, 503)
	if reads != 0 || repo.nonce != "" {
		t.Fatal("failed audit allowed dispatch or reuse")
	}
	log.failAllow = false
	invoke(approval, 409)
	approval = preview()
	invoke(approval, 502)
	if reads != 1 || len(log.entries) != 4 {
		t.Fatalf("reads %d events %d", reads, len(log.entries))
	}
	outer, allow, outcome := log.entries[0], log.entries[1], log.entries[2]
	route := fmt.Sprintf("https://example.com/sha256/%x", sha256.Sum256([]byte(endpoint)))
	if allow.OperationID != outer.OperationID || allow.AttemptID == outer.AttemptID || allow.Action != "mcp.invoke" ||
		allow.ActorID != user.ID || allow.ApproverID != admin.ID || allow.Target != repo.tool.ID || allow.Tool != "status" ||
		allow.ClusterID != "local" || allow.BindingID != "binding" || allow.PolicyRev != outer.PolicyRev || allow.RouteID != route ||
		outcome.AttemptID != allow.AttemptID || outcome.Outcome != "failure" {
		t.Fatal("missing dispatch identity, destination or outcome")
	}
	if raw := fmt.Sprint(log.entries); strings.Contains(raw, "private-path") || strings.Contains(raw, "minutes") {
		t.Fatal("audit leaked request details")
	}
	invoke(approval, 409)
	if reads != 1 {
		t.Fatal("replay reached the credential gate")
	}
}

func TestAIMCPSessionFence(t *testing.T) {
	svc, _ := aiFixture(t)
	svc.Router = &ai.Router{Destinations: &ai.DestinationPolicy{}}
	admin := &auth.User{ID: "admin", SessionID: "family", Provider: "local", Roles: []string{"admin"}}
	active := false
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		if !active {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return admin, time.Now().Add(time.Minute), nil
	}
	repo := &mcpRepo{token: "dedicated-mcp-credential"}
	x := mcpRequest{actor: admin, admin: true, svc: svc, repo: repo, family: func() bool { return active }, scope: mcp.Scope{BindingID: "binding", Generation: "local"}}
	// The original role check has already passed. Access expires during the upload.
	_, err := x.review(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(mcpBody)))
	if err == nil || repo.tool.Reviewer != "" {
		t.Error("review persisted after sign-out")
	}
	active = true
	repo.afterRead = func() { active = false }
	if token, err := x.authorize(t.Context()); err == nil || token != "" {
		t.Error("credential released after sign-out")
	}
	synctest.Test(t, func(t *testing.T) {
		active = true
		// Membership expires sooner than the refresh family.
		repo.afterRead = func() { time.Sleep(2 * time.Minute) }
		if token, err := x.authorize(t.Context()); err == nil || token != "" {
			t.Error("credential released after membership expired")
		}
	})
}

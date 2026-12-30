package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	mcp "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"
)

func TestAIMCPMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(61); err != nil {
		t.Fatal(err)
	}
	for n := range 2 {
		if err := m.Migrate(62); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			if err := RollbackAIMCPMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 61 || columnExists(t, pool, "ai_mcp_tools", "id") {
				t.Fatal(v, dirty, err)
			}
		}
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	for _, action := range []string{"mcp.review", "mcp.read", "mcp.disable", "mcp.credential", "mcp.preview", "mcp.invoke", "mcp.quarantine"} {
		if err := s.Record(ctx, contract.AuditEntry{ActorID: "admin", AttemptID: uuid.NewString(), OperationID: uuid.NewString(), Action: action, Phase: "attempt"}); err != nil {
			t.Fatal(action, err)
		}
	}
	if err := RollbackAIMCPMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("lost audit history", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 62 {
		t.Fatal(v, dirty, err)
	}
}

const mcpToken = "dedicated-token-example"

func mcpFixture(t *testing.T) (*AIStore, mcp.Store, mcp.Scope, mcp.Tool) {
	t.Helper()
	ctx := t.Context()
	s := aiQueueFixture(t)
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	scope := mcp.Scope{ActorID: "admin", SessionID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: p.BindingID}
	def := []byte(`{"name":"status","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{"minutes":{"type":"integer"}},"required":["minutes"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"healthy":{"type":"boolean"}},"required":["healthy"],"additionalProperties":false}}`)
	digest := strings.Repeat("a", 64)
	req := mcp.Tool{ID: uuid.NewString(), Reviewer: "admin", Name: "status", Digest: digest, Protocol: mcp.Protocol, Review: mcp.Review{
		Endpoint: "https://server.invalid/mcp", ServerName: "sample", ServerVersion: "1", Definition: def,
		ServerActors: []string{"one", "two", "server-only"}, ToolActors: []string{"one", "two", "tool-only"}, ServerReview: "server approved", ToolReview: "tool approved"}}
	var registry mcp.Store = s
	scope.SessionValid = func() bool { return true }

	tool, err := registry.ReviewMCP(ctx, scope, req)
	if err != nil || tool.ID != req.ID || tool.State != "active" || tool.Reviewer != "admin" || tool.ReviewedAt.IsZero() || !bytes.Equal(tool.Definition, def) {
		t.Fatal("review", err)
	}
	scope.ActorID = "one"
	return s, registry, scope, tool
}

func TestAIMCPRegistry(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	admin := a
	admin.ActorID = "admin"
	revoked := admin
	revoked.SessionValid = func() bool { return false }
	if err := r.DisableMCP(ctx, revoked, tool.ID, false); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("mutation survived sign-out", err)
	}
	next := tool
	next.ID = uuid.NewString()
	if _, err := r.ReviewMCP(ctx, admin, next); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("duplicate active tool", err)
	}
	for _, id := range []string{"server-only", "tool-only", "ONE", "admin", ""} {
		denied := a
		denied.ActorID = id
		if _, err := r.MCPTool(ctx, denied, tool.ID); err == nil {
			t.Fatal("unauthorized read", id)
		}
		if err := r.SetMCPCredential(ctx, denied, tool.ID, mcpToken); err == nil {
			t.Fatal("unauthorized write", id)
		}
		if tools, _ := r.ListMCP(ctx, denied, false, 0); len(tools) != 0 {
			t.Fatal("unauthorized listing", id)
		}
	}
	if got, err := r.ListMCP(ctx, a, false, 0); err != nil || len(got) != 1 || got[0].Reviewer != "" || len(got[0].ToolActors) != 0 || got[0].ServerReview != "" {
		t.Fatal("actor projection", err)
	}
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	if err := r.DisableMCP(ctx, admin, tool.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.MCPTool(ctx, a, tool.ID); err == nil {
		t.Fatal("disabled tool accessible")
	}
	if _, err := r.ReviewMCP(ctx, admin, tool); err == nil {
		t.Fatal("reused review ID")
	}
	if _, err := r.ReviewMCP(ctx, admin, next); err != nil {
		t.Fatal(err)
	}
	if got, err := r.MCPTool(ctx, a, next.ID); err != nil || got.CredentialVersion != 0 {
		t.Fatal("inherited credential", err)
	}
	if err := r.DisableMCP(ctx, a, next.ID, true); err != nil {
		t.Fatal(err)
	}
	history, err := r.ListMCP(ctx, admin, true, 0)
	if err != nil || len(history) != 2 || history[0].State != "quarantined" || history[0].ChangedBy != "one" || history[0].ChangedAt == nil || history[1].State != "disabled" || history[1].ChangedBy != "admin" || history[1].ServerReview != "server approved" {
		t.Fatal("history", err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), s.db.Pool.Config().ConnConfig.Database)
	if err := RollbackAIScaleApprovalMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIAccessTransitionMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIModelAccessMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIRunLimitsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAISimulationMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIWorkflowsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIMCPMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("lost reviews", err)
	}
}

func TestAIMCPCredential(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	first, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil || first.CredentialVersion <= 0 {
		t.Fatal(err)
	}
	a.CredentialVersion = first.CredentialVersion
	other := a
	other.ActorID = "two"
	if token, err := r.MCPCredential(ctx, other, tool.ID); err == nil || token != "" {
		t.Fatal("cross-user token")
	}
	var raw []byte
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext FROM ai_mcp_credentials").Scan(&raw); err != nil || bytes.Contains(raw, []byte(mcpToken)) {
		t.Fatal("token at rest", err)
	}
	// Two requests read the same version before attempting to replace it.
	done := make(chan error, 2)
	for _, token := range []string{mcpToken + "a", mcpToken + "b"} {
		go func() { done <- r.SetMCPCredential(ctx, a, tool.ID, token) }()
	}
	x, y := <-done, <-done
	if x != nil {
		x, y = y, x
	}
	if x != nil || !errors.Is(y, contract.ErrConflict) {
		t.Fatal("expected exactly one rotation", x, y)
	}
	live, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil || live.CredentialVersion <= first.CredentialVersion {
		t.Fatal("rotation failed to advance the version", err)
	}
	a.CredentialVersion = live.CredentialVersion
	if err := r.SetMCPCredential(ctx, a, tool.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken+"late"); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("in-flight rotation undid a revocation", err)
	}
	fresh := a
	fresh.CredentialVersion = 0
	if err := r.SetMCPCredential(ctx, fresh, tool.ID, "stale-first-draft"); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("a stale first enrollment survived a save and revoke", err)
	}
	revoked, err := r.MCPTool(ctx, fresh, tool.ID)
	if err != nil || revoked.CredentialVersion != 0 || revoked.CredentialRevision <= live.CredentialVersion {
		t.Fatal("missing revocation revision", err)
	}
	fresh.CredentialVersion = revoked.CredentialRevision
	if err := r.SetMCPCredential(ctx, fresh, tool.ID, mcpToken+"2"); err != nil {
		t.Fatal(err)
	}
	if token, err := r.MCPCredential(ctx, a, tool.ID); err == nil || token != "" {
		t.Fatal("stale credential resurrected")
	}
	current, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil || current.CredentialVersion <= live.CredentialVersion {
		t.Fatal("missing new version", err)
	}
	a.CredentialVersion = current.CredentialVersion
	path := filepath.Join(t.TempDir(), "keys")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapCredentials(ctx, 2); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if token, err := rotated.MCPCredential(ctx, a, tool.ID); err != nil || token != mcpToken+"2" {
		t.Fatal("rotation", err)
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_mcp_tools SET endpoint='https://other.invalid/mcp'"); err != nil {
		t.Fatal(err)
	}
	if token, err := rotated.MCPCredential(ctx, a, tool.ID); err == nil || token != "" {
		t.Fatal("misbound token")
	}
}

func TestAIExtensionRegistration(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_policies(binding_id,generation,owner_id,revision) VALUES($1,'local','admin',1)`, a.BindingID); err != nil {
		t.Fatal(err)
	}
	offline := NewAIStore(s.db, "local", "")
	if _, err := offline.Policies(ctx, "local"); err == nil {
		t.Fatal("expected unusable key")
	}
	p, err := offline.ExtensionRegistration(ctx, "local")
	if err != nil || p.Revision != 1 || p.BindingID != a.BindingID || p.Generation != a.Generation {
		t.Fatal("registration lost", err)
	}
	if err := offline.SetMCPCredential(ctx, a, tool.ID, ""); err == nil {
		t.Fatal("accepted stale policy revision")
	}
	a.PolicyRev = p.Revision
	if err := offline.SetMCPCredential(ctx, a, tool.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := offline.DisableMCP(ctx, a, tool.ID, false); err != nil {
		t.Fatal(err)
	}
}

func TestAIMCPLogin(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	a.ActorID = "ldap:corp:cn=pilot,dc=example"
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_mcp_tools SET tool_actors=ARRAY[$1::text],server_actors=ARRAY[$1::text] WHERE id=$2", a.ActorID, tool.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	current, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil || current.CredentialVersion <= 0 {
		t.Fatal("current credential missing", err)
	}
	a.CredentialVersion = current.CredentialVersion
	next := a
	next.SessionID = uuid.NewString()
	if token, err := r.MCPCredential(ctx, next, tool.ID); err == nil || token != "" {
		t.Fatal("new directory login inherited a bearer")
	}
	if view, err := r.MCPTool(ctx, next, tool.ID); err != nil || view.CredentialVersion != 0 {
		t.Fatal("credential visible to replacement login", err)
	}
	path := filepath.Join(t.TempDir(), "keys")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapCredentials(ctx, 2); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if token, err := rotated.MCPCredential(ctx, a, tool.ID); err != nil || token != mcpToken {
		t.Fatal("original login lost access after rotation", err)
	}
	next.CredentialVersion = 0
	if err := rotated.SetMCPCredential(ctx, next, tool.ID, "old-draft"); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("old draft replaced a different sign-in's credential", err)
	}
	view, err := rotated.MCPTool(ctx, next, tool.ID)
	if err != nil || view.CredentialVersion != 0 || view.CredentialRevision <= 0 {
		t.Fatal("missing edit revision", err)
	}
	next.CredentialVersion = view.CredentialRevision
	if err := rotated.SetMCPCredential(ctx, next, tool.ID, "new-login-token"); err != nil {
		t.Fatal(err)
	}
	if token, err := rotated.MCPCredential(ctx, a, tool.ID); err == nil || token != "" {
		t.Fatal("replaced token still accessible")
	}
}

func TestAIMCPPreview(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	got, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.CredentialVersion = got.CredentialVersion
	nonce, digest := uuid.NewString(), strings.Repeat("b", 64)
	if err := r.PreviewMCP(ctx, a, tool.ID, nonce, digest); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := s.db.Pool.QueryRow(ctx, "SELECT row_to_json(p)::text FROM ai_mcp_previews p").Scan(&body); err != nil || strings.Contains(body, a.SessionID) {
		t.Fatal("session at rest", err)
	}
	for _, change := range []func(*mcp.Scope){
		func(x *mcp.Scope) { x.ActorID = "two" },
		func(x *mcp.Scope) { x.SessionID += "x" },
		func(x *mcp.Scope) { x.BindingID = uuid.NewString() },
		func(x *mcp.Scope) { x.Generation += "x" },
		func(x *mcp.Scope) { x.PolicyRev++ },
		func(x *mcp.Scope) { x.CredentialVersion++ },
		func(x *mcp.Scope) { x.ClusterID += "x" },
	} {
		wrong := a
		change(&wrong)
		if err := r.ConsumeMCP(ctx, wrong, tool.ID, nonce, digest); err == nil {
			t.Fatal("accepted changed scope")
		}
	}
	if err := r.ConsumeMCP(ctx, a, tool.ID, nonce, strings.Repeat("c", 64)); err == nil {
		t.Fatal("accepted changed arguments")
	}
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- r.ConsumeMCP(ctx, a, tool.ID, nonce, digest) }()
	}
	if x, y := <-done, <-done; (x == nil) == (y == nil) {
		t.Fatal("consumption race", x, y)
	}
	for range 32 {
		if err := r.PreviewMCP(ctx, a, tool.ID, uuid.NewString(), digest); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.PreviewMCP(ctx, a, tool.ID, uuid.NewString(), digest); err == nil {
		t.Fatal("unbounded previews")
	}
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_mcp_previews SET expires_at=clock_timestamp()"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Pool.QueryRow(ctx, "SELECT nonce::text FROM ai_mcp_previews LIMIT 1").Scan(&nonce); err != nil {
		t.Fatal(err)
	}
	if err := r.ConsumeMCP(ctx, a, tool.ID, nonce, digest); err == nil {
		t.Fatal("expired preview accepted")
	}
	nonce = uuid.NewString()
	if err := r.PreviewMCP(ctx, a, tool.ID, nonce, digest); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutPolicies(ctx, "admin", p); err != nil {
		t.Fatal(err)
	}
	if err := r.ConsumeMCP(ctx, a, tool.ID, nonce, digest); err == nil {
		t.Fatal("stale policy accepted")
	}
	a.PolicyRev++
	if err := r.ConsumeMCP(ctx, a, tool.ID, nonce, digest); err == nil {
		t.Fatal("preview transferred to new policy")
	}
	if _, err := s.db.Pool.Exec(ctx, "DELETE FROM clusters WHERE is_local"); err != nil {
		t.Fatal(err)
	}
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	a.PolicyRev = 0
	if _, err := r.MCPTool(ctx, a, tool.ID); err == nil {
		t.Fatal("stale registration accepted")
	}
}

func TestAIMCPAuditRetention(t *testing.T) {
	ctx := t.Context()
	s, _, a, tool := mcpFixture(t)
	grant := contract.AuditEntry{
		Action: "mcp.invoke", Verdict: "allow", Phase: "attempt",
		OperationID: uuid.NewString(), AttemptID: uuid.NewString(),
		ActorID: a.ActorID, ApproverID: tool.Reviewer, ClusterID: a.ClusterID, BindingID: a.BindingID,
		Tool: tool.Name, Target: tool.ID, RouteID: "https://server.invalid/sha256/" + strings.Repeat("c", 64),
	}
	if err := s.Record(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if tag, err := s.db.Pool.Exec(ctx, "DELETE FROM clusters WHERE is_local"); err != nil || tag.RowsAffected() != 1 {
		t.Fatal("remove registration", err)
	}
	history, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: grant.OperationID})
	if err != nil || len(history) != 1 || history[0].RouteID != grant.RouteID || history[0].ApproverID != tool.Reviewer ||
		history[0].Target != tool.ID || history[0].Verdict != "allow" {
		t.Fatal("lost dispatch authorization after cluster deletion", err)
	}
}

func TestAIMCPInFlightQuarantine(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	p, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutPolicies(ctx, "admin", p); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*mcp.Scope){
		func(x *mcp.Scope) { x.BindingID = uuid.NewString() },
		func(x *mcp.Scope) { x.Generation += "x" },
		func(x *mcp.Scope) { x.ActorID = "server-only" },
		func(x *mcp.Scope) { x.ActorID = "tool-only" },
	} {
		wrong := a
		change(&wrong)
		if err := r.DisableMCP(ctx, wrong, tool.ID, true); !errors.Is(err, contract.ErrConflict) {
			t.Fatal("quarantine crossed a grant boundary", err)
		}
	}
	if err := r.DisableMCP(ctx, a, tool.ID, true); err != nil {
		t.Fatal("policy replacement prevented quarantine", err)
	}
	a.PolicyRev++
	if _, err := r.MCPTool(ctx, a, tool.ID); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("unsafe tool still active", err)
	}
}

func TestAIMCPPause(t *testing.T) {
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	got, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.CredentialVersion = got.CredentialVersion
	nonce, digest := uuid.NewString(), strings.Repeat("b", 64)
	if err := r.PreviewMCP(ctx, a, tool.ID, nonce, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if err := r.PreviewMCP(ctx, a, tool.ID, uuid.NewString(), digest); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("paused preview", err)
	}
	if err := r.ConsumeMCP(ctx, a, tool.ID, nonce, digest); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("paused consume", err)
	}
	if token, err := r.MCPCredential(ctx, a, tool.ID); !errors.Is(err, contract.ErrDispatchDenied) || token != "" {
		t.Fatal("paused token", err)
	}
	if err := r.SetMCPCredential(ctx, a, tool.ID, ""); err != nil {
		t.Fatal("paused revoke", err)
	}
	var count int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_mcp_previews").Scan(&count); err != nil || count != 0 {
		t.Fatal("preview survived revocation", err)
	}
}

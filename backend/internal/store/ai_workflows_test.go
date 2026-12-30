package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	wf "github.com/kubecenter/kubecenter/internal/ai/workflow"
)

func TestAIWorkflowMigration(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(62); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := m.Migrate(63); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := RollbackAIWorkflowsMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 62 || columnExists(t, pool, "ai_workflow_runs", "id") || columnExists(t, pool, "ai_workflows", "version") {
				t.Fatal(v, dirty, err)
			}
		}
	}
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	for _, action := range []string{"workflow.read", "workflow.publish", "workflow.test", "workflow.disable", "workflow.start", "workflow.control", "workflow.preview", "workflow.invoke"} {
		if err := s.Record(ctx, contract.AuditEntry{ActorID: "admin", AttemptID: uuid.NewString(), OperationID: uuid.NewString(), Action: action, Phase: "attempt"}); err != nil {
			t.Fatal(action, err)
		}
	}
	if err := RollbackAIWorkflowsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("lost workflow audit history", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 63 {
		t.Fatal(v, dirty, err)
	}
}

func workflowFixture(t *testing.T) (*AIStore, wf.Scope, wf.Definition, map[string]int64) {
	t.Helper()
	ctx := t.Context()
	s, r, a, tool := mcpFixture(t)
	var def map[string]any
	if err := json.Unmarshal(tool.Definition, &def); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_mcp_tools SET digest=$1 WHERE id=$2", digest, tool.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.SetMCPCredential(ctx, a, tool.ID, mcpToken); err != nil {
		t.Fatal(err)
	}
	current, err := r.MCPTool(ctx, a, tool.ID)
	if err != nil {
		t.Fatal(err)
	}
	step := wf.Step{ID: "first", ToolID: tool.ID, Digest: digest, Timeout: 5, Inputs: map[string]wf.Input{"minutes": {Value: json.RawMessage("1")}}}
	admin := a
	admin.ActorID = "admin"
	// A separate approval and personal credential consume the earlier result.
	target := tool
	target.ID, target.Name = uuid.NewString(), "check"
	target.Definition = json.RawMessage(`{"annotations":{"readOnlyHint":true},"inputSchema":{"additionalProperties":false,"properties":{"ready":{"type":"boolean"}},"required":["ready"],"type":"object"},"name":"check","outputSchema":{"additionalProperties":false,"properties":{"healthy":{"type":"boolean"}},"required":["healthy"],"type":"object"}}`)
	target.Digest = fmt.Sprintf("%x", sha256.Sum256(target.Definition))
	if _, err := r.ReviewMCP(ctx, admin, target); err != nil {
		t.Fatal(err)
	}
	if err := r.SetMCPCredential(ctx, a, target.ID, mcpToken+"2"); err != nil {
		t.Fatal(err)
	}
	target, err = r.MCPTool(ctx, a, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	second := wf.Step{ID: "second", ToolID: target.ID, Digest: target.Digest, Timeout: 5, Inputs: map[string]wf.Input{"ready": {From: "first", Field: "healthy"}}}
	d := wf.Definition{ID: "health", Version: 1, Actors: []string{a.ActorID}, Budget: 10, Steps: []wf.Step{step, second}}
	if _, err := s.PublishWorkflow(ctx, admin, d); err != nil {
		t.Fatal(err)
	}
	return s, a, d, map[string]int64{tool.ID: current.CredentialVersion, target.ID: target.CredentialVersion}
}

func TestAIWorkflowRegistry(t *testing.T) {
	ctx := t.Context()
	s, a, d, creds := workflowFixture(t)
	admin := a
	admin.ActorID = "admin"
	if tool, err := s.WorkflowTool(ctx, admin, d.Steps[0].ToolID); err != nil || tool.State != "active" || tool.CredentialVersion != 0 {
		t.Fatal("reviewer lookup", err)
	}
	other := a
	other.ActorID = "two"
	if _, err := s.GetWorkflow(ctx, other, d.ID, d.Version); err == nil {
		t.Fatal("granted to unlisted actor")
	}
	if rows, err := s.ListWorkflows(ctx, a, false, 0); err != nil || len(rows) != 1 || len(rows[0].Actors) != 0 || rows[0].Reviewer != "" || rows[0].NextVersion != 0 {
		t.Fatal("actor projection", err)
	}
	if rows, err := s.ListWorkflows(ctx, other, false, 0); err != nil || len(rows) != 0 {
		t.Fatal("leaked workflow", err)
	}
	if _, err := s.StartWorkflow(ctx, a, d, nil); err == nil {
		t.Fatal("missing credential")
	}
	bad := d
	bad.Budget++
	if _, err := s.StartWorkflow(ctx, a, bad, creds); err == nil {
		t.Fatal("definition changed")
	}
	run, err := s.StartWorkflow(ctx, a, d, creds)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int64{0, 1, 3} {
		bad.Version = version
		if _, err := s.PublishWorkflow(ctx, admin, bad); err == nil {
			t.Fatal("skipped or reused revision", version)
		}
	}
	bad.Version = 2
	bad.Actors = []string{"server-only"}
	if _, err := s.PublishWorkflow(ctx, admin, bad); err == nil {
		t.Fatal("broadened ACL")
	}
	d.Version++
	if _, err := s.PublishWorkflow(ctx, admin, d); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimWorkflow(ctx, a, run); err == nil {
		t.Fatal("superseded revision granted")
	}
	if err := s.DisableWorkflow(ctx, admin, d.ID, 1); err == nil {
		t.Fatal("stale disable")
	}
	if err := s.DisableWorkflow(ctx, admin, d.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkflow(ctx, a, d.ID, 2); err == nil {
		t.Fatal("disabled revision granted")
	}
	rows, err := s.ListWorkflows(ctx, admin, true, 0)
	if err != nil || len(rows) != 2 || rows[0].State != "disabled" || rows[1].State != "superseded" || rows[1].Reviewer != "admin" {
		t.Fatal("review history", rows, err)
	}
	// Skip the disabled latest version just as a page boundary would.
	older, err := s.ListWorkflows(ctx, admin, true, 1)
	if err != nil || len(older) != 1 || older[0].Version != 1 || older[0].NextVersion != 3 {
		t.Fatal("reuse version must include earlier pages", older, err)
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
	if err := RollbackAIWorkflowsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("lost workflow history", err)
	}
}

func TestAIWorkflowLease(t *testing.T) {
	ctx := t.Context()
	s, a, d, creds := workflowFixture(t)
	r, err := s.StartWorkflow(ctx, a, d, creds)
	if err != nil || r.State != "ready" || r.Epoch != 1 || r.ExpiresAt.Sub(r.CreatedAt) != 30*time.Minute {
		t.Fatal(r, err)
	}
	signedOut := a
	signedOut.SessionValid = func() bool { return false }
	if _, err := s.ClaimWorkflow(ctx, signedOut, r); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("sign-out did not roll back claim", err)
	}
	type answer struct {
		run wf.Run
		err error
	}
	done := make(chan answer, 2)
	for range 2 {
		go func() { got, err := s.ClaimWorkflow(ctx, a, r); done <- answer{got, err} }()
	}
	x, y := <-done, <-done
	if x.err != nil {
		x, y = y, x
	}
	lease := x.run
	if x.err != nil || !errors.Is(y.err, contract.ErrConflict) || lease.State != "running" || lease.Spent != 5 || lease.Epoch != 2 {
		t.Fatal("lease race", x, y)
	}
	if err := s.CheckWorkflow(ctx, a, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ControlWorkflow(ctx, a, r.ID, "pause", r.Epoch); err == nil {
		t.Fatal("stale pause")
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckWorkflow(ctx, a, lease); err == nil {
		t.Fatal("pause bypass")
	}
	paused, err := s.ControlWorkflow(ctx, a, r.ID, "pause", lease.Epoch)
	if err != nil || paused.State != "paused" {
		t.Fatal(err)
	}
	if _, err := s.ControlWorkflow(ctx, a, r.ID, "resume", paused.Epoch); err == nil {
		t.Fatal("resume despite global pause")
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", false); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.ControlWorkflow(ctx, a, r.ID, "resume", paused.Epoch)
	if err != nil || resumed.State != "ready" || resumed.Spent != 5 {
		t.Fatal(err)
	}
	if _, err := s.FinishWorkflow(ctx, a, lease, nil); err == nil {
		t.Fatal("stale lease")
	}
	next, err := s.ClaimWorkflow(ctx, a, resumed)
	if err != nil || next.Spent != 10 {
		t.Fatal(next, err)
	}
	ready, err := s.FinishWorkflow(ctx, a, next, workflowResult(d.Steps[0]))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimWorkflow(ctx, a, ready); err == nil {
		t.Fatal("exceeded shared budget")
	}
	ready.Spent = 0
	if _, err := s.ClaimWorkflow(ctx, a, ready); err == nil {
		t.Fatal("accepted forged debit")
	}
	if err := s.DisableMCP(ctx, a, d.Steps[0].ToolID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkflowRun(ctx, a, r.ID); err == nil {
		t.Fatal("output survived revocation")
	}
	if _, err := s.SetAIPaused(ctx, "admin", "local", true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ControlWorkflow(ctx, a, r.ID, "cancel", ready.Epoch); err != nil || got.State != "cancelled" || got.Results[0].Output != nil {
		t.Fatal("cannot cancel revoked run", err)
	}
	if rows, err := s.WorkflowHistory(ctx, a, 0); err != nil || len(rows) != 1 || rows[0].State != "cancelled" {
		t.Fatal("lost history", err)
	}
	var cleared bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext IS NULL FROM ai_workflow_runs WHERE id=$1", r.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatal("cancel retained output", err)
	}
	t.Run("lease expiry", func(t *testing.T) {
		s, a, d, creds := workflowFixture(t)
		r, err := s.StartWorkflow(ctx, a, d, creds)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := s.ClaimWorkflow(ctx, a, r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Pool.Exec(ctx, "UPDATE ai_workflow_runs SET lease_until=clock_timestamp()"); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckWorkflow(ctx, a, lease); err == nil {
			t.Fatal("expired lease still authorized")
		}
		if _, err := s.FinishWorkflow(ctx, a, lease, workflowResult(d.Steps[0])); err == nil {
			t.Fatal("late result accepted")
		}
		if err := s.PurgeWorkflows(ctx); err != nil {
			t.Fatal(err)
		}
		if rows, err := s.WorkflowHistory(ctx, a, 0); err != nil || len(rows) != 1 || rows[0].State != "failed" || rows[0].Spent != 5 {
			t.Fatal("unsettled lease", err)
		}
	})
	t.Run("prior source rotated", func(t *testing.T) {
		s, a, d, creds := workflowFixture(t)
		r, err := s.StartWorkflow(ctx, a, d, creds)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := s.ClaimWorkflow(ctx, a, r)
		if err != nil {
			t.Fatal(err)
		}
		r, err = s.FinishWorkflow(ctx, a, lease, workflowResult(d.Steps[0]))
		if err != nil {
			t.Fatal(err)
		}
		lease, err = s.ClaimWorkflow(ctx, a, r)
		if err != nil {
			t.Fatal(err)
		}
		source := a
		source.CredentialVersion = creds[d.Steps[0].ToolID]
		if err := s.SetMCPCredential(ctx, source, d.Steps[0].ToolID, mcpToken+"3"); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckWorkflow(ctx, a, lease); err == nil {
			t.Fatal("accepted revoked source")
		}
		if _, err := s.FinishWorkflow(ctx, a, lease, workflowResult(d.Steps[1])); err == nil {
			t.Fatal("released revoked output")
		}
		if _, err := s.WorkflowRun(ctx, a, lease.ID); err == nil {
			t.Fatal("read revoked output")
		}
		if got, err := s.FinishWorkflow(ctx, a, lease, nil); err != nil || got.State != "failed" || got.Results[0].Output != nil {
			t.Fatal("could not settle revoked run", err)
		}
	})
}

func workflowResult(step wf.Step) *wf.Result {
	return &wf.Result{Step: step.ID, ToolID: step.ToolID, Digest: step.Digest, Output: json.RawMessage(`{"healthy":true}`)}
}

func TestAIWorkflowResults(t *testing.T) {
	ctx := t.Context()
	s, a, d, creds := workflowFixture(t)
	r, err := s.StartWorkflow(ctx, a, d, creds)
	if err != nil {
		t.Fatal(err)
	}
	for i, step := range d.Steps {
		lease, err := s.ClaimWorkflow(ctx, a, r)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range []func(*wf.Scope){
			func(a *wf.Scope) { a.ActorID = "two" },
			func(a *wf.Scope) { a.BindingID = uuid.NewString() },
			func(a *wf.Scope) { a.ClusterID += "x" },
			func(a *wf.Scope) { a.Generation += "x" },
			func(a *wf.Scope) { a.PolicyRev++ },
			func(a *wf.Scope) { a.SessionID += "x" },
			func(a *wf.Scope) { a.SessionValid = func() bool { return false } },
		} {
			other := a
			change(&other)
			if err := s.CheckWorkflow(ctx, other, lease); err == nil {
				t.Fatal("accepted changed scope")
			}
			if got, err := s.WorkflowRun(ctx, other, r.ID); err == nil || len(got.Results) != 0 {
				t.Fatal("leaked outputs")
			}
			if got, _ := s.WorkflowHistory(ctx, other, 0); len(got) != 0 {
				t.Fatal("leaked history")
			}
		}
		if _, err := s.FinishWorkflow(ctx, a, lease, workflowResult(d.Steps[1-i])); err == nil {
			t.Fatal("wrong result lineage")
		}
		r, err = s.FinishWorkflow(ctx, a, lease, workflowResult(step))
		if err != nil || r.Next != i+1 || r.Spent != 5*(i+1) {
			t.Fatal(r, err)
		}
		if _, err := s.FinishWorkflow(ctx, a, lease, nil); err == nil {
			t.Fatal("repeated finish")
		}
	}
	if r.State != "completed" {
		t.Fatal(r.State)
	}
	history, err := s.WorkflowHistory(ctx, a, 0)
	if err != nil || len(history) != 1 || len(history[0].Results) != 2 || history[0].Results[1].Output != nil || history[0].Results[1].Step != "second" {
		t.Fatal("history", err)
	}
	var body []byte
	if err := s.db.Pool.QueryRow(ctx, "SELECT row_to_json(r)::text FROM ai_workflow_runs r").Scan(&body); err != nil || bytes.Contains(body, []byte("healthy")) || bytes.Contains(body, []byte(a.SessionID)) {
		t.Fatal("sensitive data at rest", err)
	}
	path := filepath.Join(t.TempDir(), "keys")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if n, err := rotated.RewrapCredentials(ctx, 1); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
	replaceAIRing(t, path, ringTwo)
	got, err := rotated.WorkflowRun(ctx, a, r.ID)
	if err != nil || len(got.Results) != 2 || !bytes.Equal(got.Results[1].Output, workflowResult(d.Steps[1]).Output) {
		t.Fatal("rotation", err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_workflow_runs SET created_at=created_at-interval '1 hour',expires_at=expires_at-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.WorkflowRun(ctx, a, r.ID); err == nil {
		t.Fatal("expired output")
	}
	if err := rotated.PurgeWorkflows(ctx); err != nil {
		t.Fatal(err)
	}
	var purged bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext IS NULL AND key_version IS NULL FROM ai_workflow_runs").Scan(&purged); err != nil || !purged {
		t.Fatal("ciphertext remains", err)
	}
	if history, err := rotated.WorkflowHistory(ctx, a, 0); err != nil || len(history) != 1 || history[0].State != "completed" || len(history[0].Results) != 2 {
		t.Fatal("purge erased history", err)
	}
	if _, err := s.db.Pool.Exec(ctx, `UPDATE ai_workflow_runs SET created_at=created_at-interval '31 days',expires_at=expires_at-interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	if history, err := rotated.WorkflowHistory(ctx, a, 0); err != nil || len(history) != 0 {
		t.Fatal("retention bypass", err)
	}
	if err := rotated.PurgeWorkflows(ctx); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_workflow_runs").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("history retained", err)
	}
}

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/mcp"
	"github.com/kubecenter/kubecenter/internal/ai/workflow"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// No queued work or background agent. Only a user-approved step can occupy
// the same remote slot as a direct MCP request. The database owns the lease.
// Local cancellation also interrupts a request already waiting for a response.
type workflowCall struct {
	mu    sync.Mutex
	id    string
	epoch int64
	stop  context.CancelFunc
}

func (c *workflowCall) attach(ctx context.Context, r workflow.Run) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.id, c.epoch, c.stop = r.ID, r.Epoch, cancel
	c.mu.Unlock()
	return ctx, func() {
		cancel()
		c.mu.Lock()
		c.id, c.stop = "", nil
		c.mu.Unlock()
	}
}

func (c *workflowCall) interrupt(id string, epoch int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id == id && c.epoch == epoch && c.stop != nil {
		c.stop()
	}
}

func (s *Server) registerAIWorkflows(ar, admin chi.Router, slots chan struct{}) {
	const defs = "/ai/admin/workflows"
	const runs = "/ai/workflow-runs"
	current := new(workflowCall)
	handle := func(op string, management bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			u, ok := httputil.RequireUser(w, r)
			if !ok || !s.aiAvailable(w) {
				return
			}
			repo, ok := s.AI.Store.(workflow.Store)
			tools, ready := s.AI.Store.(mcp.Store)
			if !ok || !ready || s.AI.Session == nil || s.AI.Pause == nil {
				aiUnavailable(w)
				return
			}
			x := workflowRequest{store: repo, current: current, mcpRequest: mcpRequest{
				slots: slots,
				svc:   s.AI, repo: tools, actor: u, admin: management, family: func() bool { return s.knowledgeSession(u) },
			}}
			x.serveWorkflow(w, r, op)
		}
	}
	admin.Get(defs, aiAdmission(2, 8, handle("list", true)))
	admin.Post(defs, aiAdmission(1, 5, s.aiWork(handle("publish", true))))
	admin.Post(defs+"/test", aiAdmission(2, 8, s.aiWork(handle("test", true))))
	admin.Post(defs+"/{id}/{version}/disable", aiAdmission(1, 5, handle("disable", true)))
	ar.Get("/ai/workflows", aiAdmission(2, 8, handle("list", false)))
	ar.Post("/ai/workflows/{id}/{version}/start", aiAdmission(1, 5, s.aiWork(handle("start", false))))
	ar.Get(runs, aiAdmission(2, 10, handle("history", false)))
	ar.Get(runs+"/{run}", aiAdmission(3, 12, handle("detail", false)))
	for _, op := range []string{"preview", "invoke", "resume"} {
		ar.Post(runs+"/{run}/"+op, aiAdmission(2, 8, s.aiWork(handle(op, false))))
	}
	for _, op := range []string{"pause", "cancel"} {
		ar.Post(runs+"/{run}/"+op, aiAdmission(2, 8, handle(op, false)))
	}
}

type workflowRequest struct {
	mcpRequest
	store   workflow.Store
	current *workflowCall
}

var workflowName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var errWorkflowBudget = errors.New("insufficient workflow budget")

func validWorkflowUUID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}

func (x *workflowRequest) serveWorkflow(w http.ResponseWriter, r *http.Request, op string) {
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	cluster := middleware.ClusterIDFromContext(ctx)
	run := chi.URLParam(r, "run")
	if !validAIClusterID(cluster) || (run != "" && !validWorkflowUUID(run)) || (op != "list" && op != "history" && r.URL.RawQuery != "") {
		writeMCPError(w, errAIInvalid)
		return
	}
	p, err := x.extensionPolicy(ctx, cluster, op == "list" || op == "history" || op == "disable" || op == "pause" || op == "cancel")
	if err != nil || p.ClusterID != cluster || p.BindingID == "" || p.Generation == "" {
		aiUnavailable(w)
		return
	}
	x.scope = workflow.Scope{ActorID: x.actor.ID, SessionID: x.actor.SessionID, ClusterID: cluster, Generation: p.Generation, BindingID: p.BindingID, PolicyRev: p.Revision}
	action := op
	switch op {
	case "list", "history", "detail":
		action = "read"
	case "pause", "resume", "cancel":
		action = "control"
	}
	entry := contract.AuditEntry{ActorID: x.actor.ID, Action: "workflow." + action, ClusterID: cluster, BindingID: p.BindingID, PolicyRev: p.Revision, Target: run}
	var data any
	err = ai.RunAudited(ctx, x.svc.Audit, entry, func(e *contract.AuditEntry) error {
		if !x.live(ctx) {
			return errAIDenied
		}
		var callErr error
		data, callErr = x.workflowAction(w, r.WithContext(ctx), op, run, e)
		return callErr
	})
	if err == nil && !x.live(ctx) {
		err = errAIDenied
	}
	// Results and previews may have lost a source grant while the durable
	// audit outcome was being recorded. A changed epoch invalidates the view.
	if err == nil && (op == "detail" || op == "invoke" || op == "preview") {
		var epoch int64
		switch value := data.(type) {
		case workflow.Run:
			epoch = value.Epoch
		case workflowPreview:
			epoch = value.epoch
		}
		actual, checkErr := x.store.WorkflowRun(ctx, x.scope, run)
		if checkErr != nil || actual.Epoch != epoch {
			err = contract.ErrConflict
		}
	}
	if err != nil {
		writeMCPError(w, err)
		return
	}
	httputil.WriteData(w, data)
}

func (x *workflowRequest) workflowAction(w http.ResponseWriter, r *http.Request, op, run string, e *contract.AuditEntry) (any, error) {
	ctx := r.Context()
	switch op {
	case "list", "history":
		offset := 0
		if r.URL.RawQuery != "" {
			n, err := strconv.Atoi(r.URL.Query().Get("offset"))
			if err != nil || n < 0 || n > 100000 || r.URL.RawQuery != "offset="+strconv.Itoa(n) {
				return nil, errAIInvalid
			}
			offset = n
		}
		if op == "history" {
			return x.store.WorkflowHistory(ctx, x.scope, offset)
		}
		return x.store.ListWorkflows(ctx, x.scope, x.admin, offset)
	case "publish", "test":
		return x.reviewWorkflow(w, r, op, e)
	case "disable", "start":
		var body *struct{}
		id := chi.URLParam(r, "id")
		raw := chi.URLParam(r, "version")
		v, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || v <= 0 || strconv.FormatInt(v, 10) != raw || !workflowName.MatchString(id) || !decodeAI(w, r, &body) || body == nil {
			return nil, errAIInvalid
		}
		if !x.live(ctx) {
			return nil, errAIDenied
		}
		e.Target = id + "/" + raw
		if op == "disable" {
			return map[string]string{"id": id}, x.store.DisableWorkflow(ctx, x.scope, id, v)
		}
		plan, _, pins, err := x.activeWorkflow(ctx, id, v)
		if err != nil {
			return nil, err
		}
		job, err := x.store.StartWorkflow(ctx, x.scope, plan.Definition, pins)
		if err == nil {
			e.Target = job.ID
		}
		return job, err
	case "detail":
		return x.store.WorkflowRun(ctx, x.scope, run)
	case "pause", "resume", "cancel":
		var body struct {
			Epoch int64 `json:"epoch"`
		}
		if !decodeAI(w, r, &body) || body.Epoch <= 0 {
			return nil, errAIInvalid
		}
		if !x.live(ctx) {
			return nil, errAIDenied
		}
		e.Target = run + "/" + op
		job, err := x.store.ControlWorkflow(ctx, x.scope, run, op, body.Epoch)
		if err == nil && op != "resume" {
			x.current.interrupt(run, body.Epoch)
		}
		return job, err
	case "preview", "invoke":
		return x.workflowStep(w, r, op, run, e)
	}
	return nil, errAIInvalid
}

func (x *workflowRequest) reviewWorkflow(w http.ResponseWriter, r *http.Request, op string, e *contract.AuditEntry) (any, error) {
	var body struct {
		BindingID  string              `json:"bindingId"`
		Generation string              `json:"generation"`
		Definition workflow.Definition `json:"definition"`
	}
	if !decodeAI(w, r, &body) {
		return nil, errAIInvalid
	}
	if body.BindingID != x.scope.BindingID || body.Generation != x.scope.Generation {
		return nil, contract.ErrConflict
	}
	ctx := r.Context()
	plan, tools, _, err := x.compileWorkflow(ctx, body.Definition)
	if err != nil {
		return nil, err
	}
	results, err := workflow.Synthetic(plan, tools)
	if err != nil {
		return nil, errAIInvalid
	}
	if !x.live(ctx) {
		return nil, errAIDenied
	}
	e.Target = fmt.Sprintf("%s/%d", plan.ID, plan.Version)
	if op == "test" {
		return map[string]any{"workflow": plan, "results": results}, nil
	}
	return x.store.PublishWorkflow(ctx, x.scope, plan.Definition)
}

func (x *workflowRequest) activeWorkflow(ctx context.Context, id string, v int64) (workflow.Workflow, []workflow.Tool, map[string]int64, error) {
	rev, err := x.store.GetWorkflow(ctx, x.scope, id, v)
	if err != nil || rev.ID != id || rev.Version != v || rev.State != "active" || !slices.Contains(rev.Actors, x.actor.ID) {
		return workflow.Workflow{}, nil, nil, errAIDenied
	}
	return x.compileWorkflow(ctx, rev.Definition)
}

// Resolve by immutable approval ID. The admin's catalog is only available
// for synthetic validation and publication. Execution uses personal grants.
func (x *workflowRequest) compileWorkflow(ctx context.Context, d workflow.Definition) (workflow.Workflow, []workflow.Tool, map[string]int64, error) {
	var empty workflow.Workflow
	if len(d.Steps) == 0 || len(d.Steps) > 20 {
		return empty, nil, nil, errAIInvalid
	}
	tools := make([]workflow.Tool, 0, len(d.Steps))
	pins := make(map[string]int64)
	for _, step := range d.Steps {
		if !validWorkflowUUID(step.ToolID) {
			return empty, nil, nil, errAIInvalid
		}
		if _, ok := pins[step.ToolID]; ok {
			continue
		}
		lookup := x.repo.MCPTool
		if x.admin {
			lookup = x.store.WorkflowTool
		}
		t, err := lookup(ctx, x.scope, step.ToolID)
		if err != nil || t.ID != step.ToolID || t.State != "active" || !x.destination(t.Endpoint) {
			return empty, nil, nil, errAIDenied
		}
		name, digest, err := mcp.ValidateDefinition(t.Definition)
		if err != nil || t.Name != name || t.Digest != digest || t.Digest != step.Digest || t.Protocol != mcp.Protocol {
			return empty, nil, nil, contract.ErrConflict
		}
		if !x.admin && t.CredentialVersion <= 0 {
			return empty, nil, nil, contract.ErrConflict
		}
		pins[t.ID] = t.CredentialVersion
		tools = append(tools, t)
	}
	plan, err := workflow.Compile(d, tools)
	if err != nil {
		return empty, nil, nil, errAIInvalid
	}
	return plan, tools, pins, nil
}

type workflowPreview struct {
	mcpPreview
	Step       string        `json:"step"`
	Definition workflow.Step `json:"definition"`
	epoch      int64
}

func (x *workflowRequest) workflowStep(w http.ResponseWriter, r *http.Request, op, id string, e *contract.AuditEntry) (any, error) {
	var request struct {
		Epoch int64 `json:"epoch"`
	}
	var approval struct {
		Epoch   int64  `json:"epoch"`
		Nonce   string `json:"nonce"`
		Digest  string `json:"digest"`
		Consent bool   `json:"consent"`
	}
	if op == "preview" {
		if !decodeAI(w, r, &request) {
			return nil, errAIInvalid
		}
	} else {
		if !decodeAI(w, r, &approval) || !approval.Consent || !validWorkflowUUID(approval.Nonce) {
			return nil, errAIInvalid
		}
		request.Epoch = approval.Epoch
	}
	ctx := r.Context()
	if !x.live(ctx) {
		return nil, errAIDenied
	}
	job, err := x.store.WorkflowRun(ctx, x.scope, id)
	if err != nil {
		return nil, err
	}
	if job.ID != id || request.Epoch != job.Epoch || job.State != "ready" {
		return nil, contract.ErrConflict
	}
	plan, tools, pins, err := x.activeWorkflow(ctx, job.WorkflowID, job.Version)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(pins, job.Credentials) {
		return nil, contract.ErrConflict
	}
	if job.Next >= 0 && job.Next < len(plan.Steps) && job.Budget-job.Spent < plan.Steps[job.Next].Timeout {
		return nil, errWorkflowBudget
	}
	step, args, err := workflow.Prepare(plan, tools, job)
	if err != nil {
		return nil, contract.ErrConflict
	}
	index := slices.IndexFunc(tools, func(t workflow.Tool) bool { return t.ID == step.ToolID })
	if index < 0 || mcp.ValidateArgs(tools[index], args) != nil {
		return nil, errAIDenied
	}
	tool := tools[index]
	x.id = tool.ID
	x.scope.CredentialVersion = tool.CredentialVersion
	e.Target = job.ID + "/" + step.ID + "/" + tool.ID
	e.Tool = tool.Name

	// The durable approval also binds the sign-in family. A direct MCP grant,
	// another step, or even the same step after resume cannot be substituted.
	a := x.scope
	pin, err := json.Marshal([]any{"workflow/v1", a.ClusterID, a.Generation, a.BindingID, a.PolicyRev, a.ActorID,
		job.ID, job.WorkflowID, job.Version, job.Epoch, job.Next, pins, step,
		tool.Endpoint, tool.Protocol, tool.ServerName, tool.ServerVersion, tool.Name, args})
	if err != nil {
		return nil, errAIInvalid
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(pin))
	if op == "preview" {
		expiry := time.Now().UTC().Add(2 * time.Minute)
		if job.ExpiresAt.Before(expiry) {
			expiry = job.ExpiresAt
		}
		out := workflowPreview{mcpPreview: mcpPreview{Nonce: uuid.NewString(), Digest: digest, Endpoint: tool.Endpoint, Name: tool.Name, Arguments: args, ExpiresAt: expiry}, Step: step.ID, Definition: step, epoch: job.Epoch}
		return out, x.repo.PreviewMCP(ctx, a, tool.ID, out.Nonce, digest)
	}
	if digest != approval.Digest {
		return nil, contract.ErrConflict
	}
	if !x.reserveRemote() {
		return nil, errRemoteBusy
	}
	defer func() { <-x.slots }()
	if err = x.repo.ConsumeMCP(ctx, a, tool.ID, approval.Nonce, digest); err != nil {
		return nil, err
	}
	lease, err := x.store.ClaimWorkflow(ctx, a, job)
	if err != nil {
		return nil, err
	}
	work, stop := x.current.attach(ctx, lease)
	defer stop()
	gate := func(check context.Context) error {
		return x.store.CheckWorkflow(check, a, lease)
	}
	result, err := workflow.RunStep(work, plan, tools, job, gate, func(call context.Context, s workflow.Step, values json.RawMessage) (workflow.Result, error) {
		if s.ID != step.ID || s.ToolID != tool.ID || !bytes.Equal(values, args) {
			return workflow.Result{}, contract.ErrConflict
		}
		evidence, err := x.dispatchMCP(call, tool, values, *e, gate)
		if err != nil {
			return workflow.Result{}, err
		}
		return workflow.Result{Step: s.ID, ToolID: evidence.ToolID, Digest: evidence.Digest, Output: evidence.Result}, nil
	})
	if err != nil {
		// A disconnected caller cannot leave a reusable claim. A concurrent
		// control operation wins because the store checks the exact lease epoch.
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = x.store.FinishWorkflow(final, a, lease, nil)
		return nil, err
	}
	return x.store.FinishWorkflow(work, a, lease, &result)
}

package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/mcp"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// Remote tools have their own approval boundary. They are never registered as
// native collectors or available to a model, monitor or background worker.
func (s *Server) registerMCP(ar, admin chi.Router, slots chan struct{}) {
	const registry = "/ai/admin/tools/mcp"
	const tools = "/ai/tools/mcp"
	handle := func(op string, management bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			u, ok := httputil.RequireUser(w, r)
			if !ok || !s.aiAvailable(w) {
				return
			}
			repo, ok := s.AI.Store.(mcp.Store)
			if !ok || s.AI.Session == nil || s.AI.Pause == nil {
				aiUnavailable(w)
				return
			}
			x := mcpRequest{svc: s.AI, repo: repo, actor: u, admin: management, slots: slots}
			x.family = func() bool { return s.knowledgeSession(u) }
			x.serve(w, r, op)
		}
	}
	admin.Get(registry, aiAdmission(2, 8, handle("list", true)))
	admin.Post(registry, aiAdmission(1, 5, s.aiWork(handle("review", true))))
	admin.Post(registry+"/{id}/disable", aiAdmission(1, 5, handle("disable", true)))
	ar.Get(tools, aiAdmission(2, 8, handle("list", false)))
	ar.Post(tools+"/{id}/credential", aiAdmission(1, 5, s.aiWork(handle("credential", false))))
	ar.Delete(tools+"/{id}/credential", aiAdmission(1, 5, handle("credential", false)))
	ar.Post(tools+"/{id}/preview", aiAdmission(2, 8, s.aiWork(handle("preview", false))))
	ar.Post(tools+"/{id}/invoke", aiAdmission(1, 5, s.aiWork(handle("invoke", false))))
}

type mcpRequest struct {
	slots  chan struct{}
	svc    *ai.Service
	repo   mcp.Store
	actor  *auth.User
	admin  bool
	scope  mcp.Scope
	family func() bool
	id     string
}

func (x *mcpRequest) live(ctx context.Context) bool {
	u := x.actor
	if u.Scope != "" || u.SessionID == "" || u.ID == "" {
		return false
	}
	current, end, err := x.svc.Session(ctx, u.ID, u.SessionID)
	// The refresh family can outlive its membership assertion. Carry the
	// resolver deadline through the store transaction and the TLS gate.
	family := x.family
	x.scope.SessionValid = func() bool { return family != nil && family() && end.After(time.Now()) }
	return err == nil && current != nil && end.After(time.Now()) && ctx.Err() == nil &&
		current.ID == u.ID && current.Provider == u.Provider && current.SessionID == u.SessionID && current.SessionEpoch == u.SessionEpoch &&
		current.Scope == "" && current.KubernetesUsername == u.KubernetesUsername && slices.Equal(current.KubernetesGroups, u.KubernetesGroups) &&
		(!x.admin || auth.IsAdmin(current))
}

var errRemoteMCP = errors.New("remote call failed")
var errRemoteBusy = errors.New("remote tool busy")

// Validate ownership, arguments and approval before taking the shared
// network slot. A busy response leaves the nonce unspent.
func (x *mcpRequest) reserveRemote() bool {
	select {
	case x.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Protective controls need the live registration and revision, never the
// grant contents. Keep full policy loading for commands that can grant or
// exercise access, even if the store supports metadata-only reads.
func (x *mcpRequest) extensionPolicy(ctx context.Context, cluster string, protective bool) (contract.PolicySet, error) {
	if protective {
		if repo, ok := x.svc.Store.(interface {
			ExtensionRegistration(context.Context, string) (contract.PolicySet, error)
		}); ok {
			return repo.ExtensionRegistration(ctx, cluster)
		}
	}
	return x.svc.Store.Policies(ctx, cluster)
}

func (x *mcpRequest) serve(w http.ResponseWriter, r *http.Request, op string) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	cluster := middleware.ClusterIDFromContext(ctx)
	if !validAIClusterID(cluster) {
		writeMCPError(w, errAIInvalid)
		return
	}
	x.id = chi.URLParam(r, "id")
	if op == "review" {
		x.id = uuid.NewString()
	}
	if op != "list" {
		id, err := uuid.Parse(x.id)
		if err != nil || id == uuid.Nil || id.String() != x.id || r.URL.RawQuery != "" {
			writeMCPError(w, errAIInvalid)
			return
		}
	}
	p, err := x.extensionPolicy(ctx, cluster, op == "list" || op == "disable" || op == "credential" && r.Method == http.MethodDelete)
	if err != nil || p.ClusterID != cluster || p.BindingID == "" || p.Generation == "" {
		aiUnavailable(w)
		return
	}
	x.scope = mcp.Scope{ActorID: x.actor.ID, SessionID: x.actor.SessionID, ClusterID: cluster,
		Generation: p.Generation, BindingID: p.BindingID, PolicyRev: p.Revision}
	action := "mcp." + op
	if op == "list" {
		action = "mcp.read"
	}
	entry := contract.AuditEntry{ActorID: x.actor.ID, Action: action, ClusterID: cluster, BindingID: p.BindingID, PolicyRev: p.Revision, Target: x.id}
	var data any
	err = ai.RunAudited(ctx, x.svc.Audit, entry, func(e *contract.AuditEntry) error {
		if !x.live(ctx) {
			return errAIDenied
		}
		var runErr error
		data, runErr = x.run(w, r.WithContext(ctx), op, e)
		return runErr
	})
	if err == nil && !x.live(ctx) {
		err = errAIDenied
	}
	if err == nil && op == "invoke" {
		// A revoke or disable may have committed while writing the audit outcome.
		if _, err = x.authorize(ctx); err != nil {
			err = errAIDenied
		}
	}
	if err != nil {
		writeMCPError(w, err)
		return
	}
	httputil.WriteData(w, data)
}

func writeMCPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errRemoteBusy):
		httputil.WriteErrorWithReason(w, 429, "Remote tool busy", "ai_rate_limited", nil)
	case errors.Is(err, errWorkflowBudget):
		httputil.WriteErrorWithReason(w, 422, "Insufficient time for this step. Cancel and start a new run.", "workflow_budget", nil)
	case errors.Is(err, errAIInvalid):
		httputil.WriteErrorWithReason(w, 400, "Invalid tool request", "invalid_request", nil)
	case errors.Is(err, errAIDenied), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "Tool unavailable", "not_found", nil)
	case errors.Is(err, contract.ErrConflict):
		httputil.WriteErrorWithReason(w, 409, "Review the request again", "conflict", nil)
	case errors.Is(err, errRemoteMCP):
		httputil.WriteErrorWithReason(w, 502, "Remote tool failed", "mcp_failed", nil)
	default:
		aiUnavailable(w)
	}
}

func (x *mcpRequest) destination(endpoint string) bool {
	r := x.svc.Router
	return r != nil && r.Destinations != nil && (!r.GatewayOnly || r.Gateways[endpoint]) && r.Destinations.ValidateMCP(endpoint) == nil
}

var mcpServerPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func validMCPActors(server, tool []string) bool {
	overlap := false
	for _, group := range [][]string{server, tool} {
		if len(group) == 0 || len(group) > 64 {
			return false
		}
		for i, id := range group {
			if id == "" || len(id) > 256 || strings.Contains(id, "*") || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0 || slices.Contains(group[:i], id) {
				return false
			}
		}
	}
	for _, id := range tool {
		overlap = overlap || slices.Contains(server, id)
	}
	return overlap
}

func (x *mcpRequest) review(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		mcp.Review
		BindingID  string `json:"bindingId"`
		Generation string `json:"generation"`
		Protocol   string `json:"protocol"`
		ReadOnly   bool   `json:"readOnly"`
	}
	if !decodeAI(w, r, &in) || !in.ReadOnly || in.Protocol != mcp.Protocol || !x.destination(in.Endpoint) || !validMCPActors(in.ServerActors, in.ToolActors) {
		return nil, errAIInvalid
	}
	if in.BindingID != x.scope.BindingID || in.Generation != x.scope.Generation {
		return nil, contract.ErrConflict
	}
	for _, s := range []string{in.ServerName, in.ServerVersion} {
		if !mcpServerPart.MatchString(s) || !ai.SafeMCPIdentifier(s) {
			return nil, errAIInvalid
		}
	}
	for _, s := range []string{in.ServerReview, in.ToolReview} {
		if len(s) > 256 || strings.TrimSpace(s) == "" || strings.IndexFunc(s, unicode.IsControl) >= 0 || !ai.SafeMCPIdentifier(s) {
			return nil, errAIInvalid
		}
	}
	name, digest, err := mcp.ValidateDefinition(in.Definition)
	if err != nil {
		return nil, errAIInvalid
	}
	if !x.live(r.Context()) {
		return nil, errAIDenied
	}
	return x.repo.ReviewMCP(r.Context(), x.scope, mcp.Tool{Review: in.Review, ID: x.id, Name: name, Protocol: mcp.Protocol, Digest: digest, Reviewer: x.actor.ID})
}

func (x *mcpRequest) run(w http.ResponseWriter, r *http.Request, op string, e *contract.AuditEntry) (any, error) {
	ctx := r.Context()
	ack := map[string]string{"id": x.id}
	switch op {
	case "list":
		offset := 0
		if r.URL.RawQuery != "" {
			var err error
			offset, err = strconv.Atoi(r.URL.Query().Get("offset"))
			if err != nil || offset < 0 || offset > 100000 || r.URL.RawQuery != "offset="+strconv.Itoa(offset) {
				return nil, errAIInvalid
			}
		}
		rows, err := x.repo.ListMCP(ctx, x.scope, x.admin, offset)
		if rows == nil {
			rows = []mcp.Tool{}
		}
		return rows, err
	case "review":
		return x.review(w, r)
	case "disable":
		var body *struct{}
		if !decodeAI(w, r, &body) || body == nil {
			return nil, errAIInvalid
		}
		if !x.live(ctx) {
			return nil, errAIDenied
		}
		return ack, x.repo.DisableMCP(ctx, x.scope, x.id, false)
	case "credential":
		if r.Method == http.MethodDelete {
			if r.ContentLength != 0 {
				return nil, errAIInvalid
			}
			return ack, x.repo.SetMCPCredential(ctx, x.scope, x.id, "")
		}
	}
	tool, err := x.repo.MCPTool(ctx, x.scope, x.id)
	if err != nil || tool.ID != x.id || tool.State != "active" || !x.destination(tool.Endpoint) ||
		!slices.Contains(tool.ServerActors, x.actor.ID) || !slices.Contains(tool.ToolActors, x.actor.ID) {
		return nil, errAIDenied
	}
	e.Tool = tool.Name
	x.scope.CredentialVersion = tool.CredentialVersion
	if op == "credential" {
		var in struct {
			Endpoint          string `json:"endpoint"`
			Token             string `json:"token"`
			CredentialVersion *int64 `json:"credentialVersion"`
		}
		if !decodeAI(w, r, &in) || in.CredentialVersion == nil || *in.CredentialVersion < 0 ||
			in.Endpoint != tool.Endpoint || in.Token == x.actor.SessionID || mcp.ValidateToken(in.Token) != nil {
			return nil, errAIInvalid
		}
		// Reject stale editors here. The store rechecks this version under lock.
		if *in.CredentialVersion != max(tool.CredentialRevision, tool.CredentialVersion) {
			return nil, contract.ErrConflict
		}
		x.scope.CredentialVersion = *in.CredentialVersion
		if !x.live(ctx) {
			return nil, errAIDenied
		}
		return ack, x.repo.SetMCPCredential(ctx, x.scope, x.id, in.Token)
	}
	return x.transfer(w, r, op, tool, *e)
}

type mcpPreview struct {
	Nonce     string          `json:"nonce"`
	Digest    string          `json:"digest"`
	Endpoint  string          `json:"endpoint"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	ExpiresAt time.Time       `json:"expiresAt"`
}

// Validate the original bytes before canonicalizing. Only closed sets of
// booleans and safe integers are allowed. No implicit evidence or prompts.
func (x *mcpRequest) transfer(w http.ResponseWriter, r *http.Request, op string, tool mcp.Tool, dispatch contract.AuditEntry) (any, error) {
	ctx := r.Context()
	var body struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	var approval struct {
		Arguments json.RawMessage `json:"arguments"`
		Nonce     string          `json:"nonce"`
		Digest    string          `json:"digest"`
		Consent   bool            `json:"consent"`
	}
	if op == "preview" {
		if !decodeAI(w, r, &body) {
			return nil, errAIInvalid
		}
	} else {
		if !decodeAI(w, r, &approval) || !approval.Consent {
			return nil, errAIInvalid
		}
		id, err := uuid.Parse(approval.Nonce)
		if err != nil || id == uuid.Nil || id.String() != approval.Nonce {
			return nil, errAIInvalid
		}
		body.Arguments = approval.Arguments
	}
	if mcp.ValidateArgs(tool, body.Arguments) != nil {
		return nil, errAIInvalid
	}
	if tool.CredentialVersion <= 0 {
		return nil, contract.ErrConflict
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(body.Arguments, &args) != nil {
		return nil, errAIInvalid
	}
	canonical, err := json.Marshal(args)
	if err != nil {
		return nil, errAIInvalid
	}
	a := x.scope
	pin, err := json.Marshal([]any{a.ClusterID, a.Generation, a.BindingID, a.PolicyRev, a.ActorID, a.CredentialVersion,
		tool.ID, tool.Endpoint, tool.Protocol, tool.ServerName, tool.ServerVersion, tool.Name, tool.Digest, json.RawMessage(canonical)})
	if err != nil {
		return nil, errAIInvalid
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(pin))
	if op == "preview" {
		preview := mcpPreview{Nonce: uuid.NewString(), Digest: digest, Endpoint: tool.Endpoint, Name: tool.Name, Arguments: canonical, ExpiresAt: time.Now().UTC().Add(2 * time.Minute)}
		return preview, x.repo.PreviewMCP(ctx, a, tool.ID, preview.Nonce, digest)
	}
	if approval.Digest != digest {
		return nil, contract.ErrConflict
	}
	if !x.reserveRemote() {
		return nil, errRemoteBusy
	}
	defer func() { <-x.slots }()
	if err = x.repo.ConsumeMCP(ctx, a, tool.ID, approval.Nonce, digest); err != nil {
		return nil, err
	}
	return x.dispatchMCP(ctx, tool, canonical, dispatch, nil)
}

// Direct and workflow calls share the same destination evidence, credential
// checks and quarantine path. Workflow dispatch also fences every transfer
// (including the check on the verified TLS connection) against its lease.
func (x *mcpRequest) dispatchMCP(ctx context.Context, tool mcp.Tool, canonical json.RawMessage, dispatch contract.AuditEntry, lease func(context.Context) error) (mcp.Evidence, error) {
	a := x.scope
	// A request attempt alone cannot prove consent. Persist a distinct allow
	// attempt under the same operation before even reading the credential.
	// Keep the reviewed origin and a path-safe identity after registry deletion.
	endpoint, err := url.Parse(tool.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || tool.Reviewer == "" {
		return mcp.Evidence{}, errAIDenied
	}
	dispatch.ApproverID = tool.Reviewer
	dispatch.RouteID = fmt.Sprintf("https://%s/sha256/%x", endpoint.Host, sha256.Sum256([]byte(tool.Endpoint)))
	dispatch.Verdict = "allow"
	var out mcp.Evidence
	err = ai.RunAudited(ctx, x.svc.Audit, dispatch, func(*contract.AuditEntry) error {
		a.Authorize = func(check context.Context) (string, error) {
			token, err := x.authorize(check)
			if err == nil && lease != nil {
				if err = lease(check); err != nil {
					return "", err
				}
			}
			return token, err
		}
		a.Quarantine = x.quarantine
		var callErr error
		out, callErr = mcp.NewClient(x.svc.Router.Destinations).Invoke(ctx, a, tool, canonical)
		if callErr != nil {
			return errRemoteMCP
		}
		return nil
	})
	if err != nil {
		return mcp.Evidence{}, err
	}
	return out, nil
}

// MCPCredential checks the live registration, policy revision, both actor
// lists, pause, tool state and exact credential version under the DB lock.
// Decryption binds the immutable tool ID, definition and destination.
func (x mcpRequest) authorize(ctx context.Context) (string, error) {
	if !x.live(ctx) || x.svc.Pause.Paused() {
		return "", errAIDenied
	}
	token, err := x.repo.MCPCredential(ctx, x.scope, x.id)
	if err != nil || ctx.Err() != nil || x.svc.Pause.Paused() || x.scope.SessionValid == nil || !x.scope.SessionValid() {
		return "", errAIDenied
	}
	return token, nil
}

func (x *mcpRequest) quarantine(ctx context.Context) error {
	a := x.scope
	entry := contract.AuditEntry{ActorID: a.ActorID, Action: "mcp.quarantine", ClusterID: a.ClusterID, BindingID: a.BindingID, PolicyRev: a.PolicyRev, Target: x.id}
	// Disable before the separate audit write. An audit outage must never
	// keep a drifted tool callable. The invocation already has a durable attempt.
	err := x.repo.DisableMCP(ctx, a, x.id, true)
	return ai.RunAudited(ctx, x.svc.Audit, entry, func(*contract.AuditEntry) error { return err })
}

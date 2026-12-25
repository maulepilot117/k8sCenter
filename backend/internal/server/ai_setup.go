package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

type modelSetup struct {
	svc    *ai.Service
	binder interface {
		provider.CloudBinder
		BindCatalog(context.Context, string, contract.Connection, string, func(context.Context) error) (ai.CloudBinding, error)
	}
}

type probeStore interface {
	ai.DispatchStore
	SetupCapacity(context.Context, contract.Scope) (contract.SetupCapacity, error)
	InvestigationModel(context.Context, string, int64, string) (contract.ModelSnapshot, error)
	Seal(store.RecordBinding, []byte) ([]byte, int, error)
	Open(store.RecordBinding, []byte, int) ([]byte, error)
	ClaimAIProbe(context.Context, string, contract.Scope) (contract.Lease, error)
	Finish(context.Context, contract.Lease, string) error
	SaveAIProbe(context.Context, contract.Lease, contract.Consent, int64, bool) error
}

type aiVerifyModel struct {
	RouteID      string `json:"routeId"`
	RouteRev     int64  `json:"routeRev"`
	GrantID      string `json:"grantId"`
	AssignmentID string `json:"assignmentId,omitempty"`
	Model        string `json:"model"`
	OperationID  string `json:"operationId"`
	Confirmation string `json:"confirmation,omitempty"`
}

type modelVerification struct {
	Confirmation string    `json:"confirmation,omitempty"`
	Destination  string    `json:"destination,omitempty"`
	Prompt       string    `json:"prompt,omitempty"`
	InputTokens  int64     `json:"inputTokens,omitempty"`
	OutputTokens int64     `json:"outputTokens,omitempty"`
	Bytes        int64     `json:"bytes,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
	Verified     bool      `json:"verified"`
	UsageKnown   bool      `json:"usageKnown"`
}

var (
	errNoProbe        = errors.New("no trusted model limits")
	errProbeCatalog   = errors.New("model catalog unavailable")
	errProbeUncertain = errors.New("model verification uncertain")
)

func (s *Server) handleAIModelDiscovery(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RouteID  string `json:"routeId"`
		RouteRev int64  `json:"routeRev"`
	}
	s.aiAudited(w, r, "connection.test", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || !validConnectionID(req.RouteID) || req.RouteRev < 1 {
			return nil, errAIInvalid
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		m := modelSetup{s.AI, s.AI.Router}
		c, err := m.connection(ctx, u, req.RouteID, req.RouteRev)
		if err != nil {
			return nil, err
		}
		e.RouteID, e.RouteRev = c.ID, c.Revision
		result, err := m.catalog(ctx, u, c, nil)
		if err != nil {
			return nil, err
		}
		type candidate struct {
			Model        string `json:"model"`
			ContextLimit *int64 `json:"contextLimit,omitempty"`
		}
		models := make([]candidate, 0, len(result.Models))
		for _, model := range result.Models {
			models = append(models, candidate{model.ID, model.ContextLimit})
		}
		e.Verdict = "allow"
		return map[string]any{"models": models, "manual": result.Manual, "partial": result.Partial}, nil
	})
}

func (m modelSetup) admin(ctx context.Context, u *auth.User) (*auth.User, time.Time, error) {
	if u == nil || u.ID == "" || u.SessionID == "" || u.Scope != "" || !auth.IsAdmin(u) || m.svc.Session == nil || m.svc.Pause.Paused() || ctx.Err() != nil {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	fresh, end, err := m.svc.Session(ctx, u.ID, u.SessionID)
	if err != nil {
		return nil, time.Time{}, err
	}
	if fresh == nil || fresh.ID != u.ID || fresh.SessionID != u.SessionID || fresh.Scope != "" || !auth.IsAdmin(fresh) || !end.After(time.Now()) {
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	return fresh, end, nil
}

func (m modelSetup) connection(ctx context.Context, u *auth.User, id string, rev int64) (contract.Connection, error) {
	var zero contract.Connection
	if _, _, err := m.admin(ctx, u); err != nil {
		return zero, err
	}
	router := m.svc.Router
	if router == nil || router.Store == nil {
		return zero, contract.ErrDispatchUnavailable
	}
	c, err := router.Store.Connection(ctx, u.ID, id, rev)
	if err != nil {
		return zero, err
	}
	if c.ID != id || !c.Shared || c.Revoked || !c.HasCredential {
		return zero, contract.ErrConnectionNotFound
	}
	if c.Revision != rev {
		return zero, contract.ErrConflict
	}
	if approved, err := router.Prepare(c); err != nil || approved != c {
		return zero, contract.ErrDispatchDenied
	}
	return c, nil
}

func (m modelSetup) catalog(ctx context.Context, u *auth.User, c contract.Connection, grant func(context.Context) error) (provider.CatalogResult, error) {
	check := func(ctx context.Context) error {
		if grant != nil {
			return grant(ctx)
		}
		_, _, err := m.admin(ctx, u)
		return err
	}
	result, err := provider.Catalog(ctx, c.Kind, func(ctx context.Context, target string) (ai.CloudBinding, error) {
		return m.binder.BindCatalog(ctx, u.ID, c, target, check)
	})
	if err != nil {
		return provider.CatalogResult{}, errProbeCatalog
	}
	if live, err := m.connection(ctx, u, c.ID, c.Revision); err != nil || live != c {
		return provider.CatalogResult{}, contract.ErrDispatchDenied
	}
	return result, nil
}

func (s *Server) handleAIModelVerification(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	e := contract.AuditEntry{ActorID: u.ID, Action: "eligibility.check"}
	var req aiVerifyModel
	valid := decodeAI(w, r, &req) && r.URL.RawQuery == "" && validConnectionID(req.RouteID) && validConnectionID(req.GrantID) && validConnectionID(req.OperationID) &&
		(req.AssignmentID == "" || validConnectionID(req.AssignmentID)) && req.RouteRev > 0 && req.Model != "" && len(req.Model) <= 192 && len(req.Confirmation) <= 4096
	if cluster := middleware.ClusterIDFromContext(r.Context()); validAIClusterID(cluster) {
		e.ClusterID = cluster
	} else {
		valid = false
	}
	if valid {
		e.OperationID = req.OperationID
		if req.Confirmation != "" {
			e.Action = "probe.approve"
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	var out modelVerification
	err := ai.RunAudited(ctx, s.AI.Audit, e, func(entry *contract.AuditEntry) error {
		if !valid {
			return errAIInvalid
		}
		var err error
		out, err = (modelSetup{s.AI, s.AI.Router}).verify(ctx, u, entry, req)
		switch {
		case err == nil:
			entry.Verdict = "allow"
		case errors.Is(err, contract.ErrDispatchDenied):
			entry.Verdict, entry.Outcome = "deny", "denied"
		case errors.Is(err, errProbeUncertain):
			entry.Outcome = "uncertain"
		}
		return err
	})
	fail := func(code int, reason, msg string) { httputil.WriteErrorWithReason(w, code, msg, reason, nil) }
	switch {
	case err == nil:
		httputil.WriteData(w, out)
	case errors.Is(err, errAIInvalid):
		fail(400, "invalid_request", "Invalid model verification request")
	case errors.Is(err, contract.ErrDispatchDenied):
		fail(403, "export_denied", "Verification needs an eligible administrator")
	case errors.Is(err, contract.ErrBudgetExceeded):
		fail(429, "budget_exceeded", "The verification request does not fit the active budgets")
	case errors.Is(err, contract.ErrQueueFull):
		fail(429, "queue_full", "No interactive slot available")
	case errors.Is(err, contract.ErrConsentRequired):
		fail(409, "consent_required", "Review the verification request again")
	case errors.Is(err, contract.ErrConflict), errors.Is(err, contract.ErrConnectionNotFound):
		fail(409, "policy_conflict", "The connection, grant or model changed. Refresh setup.")
	case errors.Is(err, errNoProbe):
		fail(409, "verification_unavailable", "Trusted model limits are unavailable. Use an operator report.")
	case errors.Is(err, errProbeCatalog):
		fail(503, "catalog_unavailable", "Could not verify model metadata. No inference was sent.")
	case errors.Is(err, errProbeUncertain), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		fail(503, "probe_uncertain", "Verification stopped. Check usage before trying again. A charge may apply.")
	default:
		aiUnavailable(w)
	}
}

// Seal a short-lived review fingerprint, never raw session or policy data.
// The immutable job ID serializes competing confirmations across replicas.
func probeReview(db probeStore, req aiVerifyModel, q contract.Scope, username string, digest [32]byte, destination string, max contract.Usage, end time.Time) (time.Time, time.Time, string, error) {
	b := store.RecordBinding{OwnerID: q.ActorID, RowID: req.OperationID, Purpose: "model-probe-review", Revision: q.RouteRev}
	payload, err := json.Marshal([]any{q, q.Groups, username, req.GrantID, digest, destination, max})
	if err != nil {
		return time.Time{}, time.Time{}, "", err
	}
	type review struct {
		At, Expires time.Time
		Hash        [32]byte
	}
	expected := sha256.Sum256(payload)
	if req.Confirmation == "" {
		at := time.Now().UTC().Truncate(time.Microsecond)
		expiry := at.Add(time.Minute)
		if end.Before(expiry) {
			expiry = end
		}
		if q.ExpiresAt.Before(expiry) {
			expiry = q.ExpiresAt
		}
		raw, _ := json.Marshal(review{at, expiry, expected})
		sealed, version, err := db.Seal(b, raw)
		if err != nil {
			return time.Time{}, time.Time{}, "", err
		}
		return at, expiry, strconv.Itoa(version) + "." + base64.RawURLEncoding.EncodeToString(sealed), nil
	}
	v, cipher, _ := strings.Cut(req.Confirmation, ".")
	version, err := strconv.Atoi(v)
	sealed, decErr := base64.RawURLEncoding.DecodeString(cipher)
	if err != nil || version < 1 || decErr != nil {
		return time.Time{}, time.Time{}, "", contract.ErrConsentRequired
	}
	raw, err := db.Open(b, sealed, version)
	var prior review
	if err != nil || json.Unmarshal(raw, &prior) != nil || prior.Hash != expected || prior.At.After(time.Now()) || !prior.Expires.After(time.Now()) {
		return time.Time{}, time.Time{}, "", contract.ErrConsentRequired
	}
	if end.Before(prior.Expires) {
		prior.Expires = end
	}
	return prior.At, prior.Expires, "", nil
}

func (m modelSetup) verify(ctx context.Context, u *auth.User, e *contract.AuditEntry, req aiVerifyModel) (modelVerification, error) {
	var zero modelVerification
	db, ok := m.svc.Store.(probeStore)
	if !ok || m.svc.Agents == nil {
		return zero, contract.ErrDispatchUnavailable
	}
	c, err := m.connection(ctx, u, req.RouteID, req.RouteRev)
	if err != nil {
		return zero, err
	}
	fresh, end, err := m.admin(ctx, u)
	if err != nil {
		return zero, err
	}
	d, err := m.svc.Eligible(ctx, fresh, e.ClusterID, req.GrantID, req.AssignmentID)
	if err != nil {
		return zero, err
	}
	grantScope := d.Scope
	q := d.Scope
	if !d.Allowed || q.RouteID != c.ID || q.RouteRev != c.Revision || q.Model != req.Model || !slices.Contains(q.Fields, "prompt") || !slices.Contains(q.Fields, "output") {
		return zero, contract.ErrDispatchDenied
	}
	e.RouteID, e.RouteRev, e.BindingID, e.PolicyRev = c.ID, c.Revision, q.BindingID, q.PolicyRev
	e.Model = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(q.Model)))
	if c.Kind != "anthropic" && c.Kind != "gemini" {
		return zero, errNoProbe
	}
	route, err := m.svc.Router.Resolve(ctx, q)
	if err != nil {
		return zero, err
	}
	destination, _, err := ai.CloudEndpoints(route, ai.CloudIdentity{})
	if err != nil {
		return zero, errNoProbe
	}
	max := contract.Usage{Bytes: 1024, BytesKnown: true, InputTokens: 512, InputKnown: true, OutputTokens: 32, OutputKnown: true}
	limits, err := db.SetupCapacity(ctx, q)
	if err != nil {
		return zero, err
	}
	if !limits.Allows(max.Tokens(), max.Bytes) {
		return zero, contract.ErrBudgetExceeded
	}
	// A partial operator report still constrains the synthetic request. Reject
	// any change between approval and dispatch, including a new negative report.
	readReport := func(ctx context.Context) (contract.ModelSnapshot, error) {
		report, err := db.InvestigationModel(ctx, q.RouteID, q.RouteRev, q.Model)
		if errors.Is(err, contract.ErrConnectionNotFound) {
			return contract.ModelSnapshot{}, nil
		}
		if err != nil {
			return contract.ModelSnapshot{}, err
		}
		if report.RouteID != q.RouteID || report.RouteRev != q.RouteRev || report.Model != q.Model {
			return contract.ModelSnapshot{}, contract.ErrConflict
		}
		return report, nil
	}
	current, err := readReport(ctx)
	if err != nil {
		return zero, err
	}
	if current.ContextLimit != nil && *current.ContextLimit < max.Tokens() || current.Streaming != nil && !*current.Streaming {
		return zero, errNoProbe
	}
	if current.Streaming != nil && current.ContextLimit != nil {
		return zero, contract.ErrConflict
	}
	const prompt = "Reply with exactly OK."
	q.InvestigationID, q.MaxBytes = req.OperationID, max.Bytes
	d.Scope = q
	request := contract.Request{Scope: q, Messages: []contract.Message{{Role: "user", Content: prompt}}, MaxOutputTokens: max.OutputTokens}
	username := fresh.KubernetesUsername
	checkSession := func(ctx context.Context) error {
		report, err := readReport(ctx)
		if err != nil || !reflect.DeepEqual(report, current) {
			return contract.ErrDispatchDenied
		}
		current, _, err := m.admin(ctx, u)
		if err != nil {
			return err
		}
		if current.KubernetesUsername != username || !slices.Equal(current.KubernetesGroups, grantScope.Groups) {
			return contract.ErrDispatchDenied
		}
		return ctx.Err()
	}
	model := ai.Model{ID: q.Model}
	prepare := func(r ai.Route, d contract.Decision, q contract.Request, max contract.Usage) (ai.PreparedTransfer, error) {
		// Dispatcher invokes Prepare after the potentially slow target reads,
		// including at its one-shot, post-TLS gate. Refresh the subject here.
		if err := checkSession(ctx); err != nil {
			return nil, err
		}
		return provider.PrepareTransfer(provider.Dependencies{Route: r, Decision: d, Maximum: max, Model: model, Binder: m.binder, Timeout: 15 * time.Second}, q, "probe")
	}
	prepared, err := prepare(route, d, request, max)
	if errors.Is(err, contract.ErrDispatchDenied) {
		return zero, err
	}
	if err != nil {
		return zero, errNoProbe
	}
	at, expiry, token, err := probeReview(db, req, q, username, prepared.Digest(), destination, max, end)
	if err != nil {
		return zero, err
	}
	if token != "" {
		return modelVerification{Confirmation: token, Destination: destination, Prompt: prompt, InputTokens: max.InputTokens, OutputTokens: max.OutputTokens, Bytes: max.Bytes, ExpiresAt: expiry}, nil
	}
	ctx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	check := func(ctx context.Context) error {
		fresh, _, err := m.admin(ctx, u)
		if err != nil {
			return err
		}
		live, err := m.svc.Eligible(ctx, fresh, grantScope.ClusterID, req.GrantID, req.AssignmentID)
		if err != nil {
			return err
		}
		if !live.Allowed || !contract.SameScope(live.Scope, grantScope) || fresh.KubernetesUsername != username || !slices.Equal(fresh.KubernetesGroups, grantScope.Groups) {
			return contract.ErrDispatchDenied
		}
		return checkSession(ctx)
	}
	request.Scope.Since, request.Scope.Until = at, at
	request.Scope.Groups = nil
	lease, err := db.ClaimAIProbe(ctx, req.OperationID, request.Scope)
	if err != nil {
		return zero, err
	}
	status := "failed"
	defer func() {
		if status != "" {
			final, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			_ = db.Finish(final, lease, status)
		}
	}()
	result, err := m.catalog(ctx, u, c, check)
	if err != nil {
		return zero, err
	}
	idx := slices.IndexFunc(result.Models, func(x ai.Model) bool { return x.ID == q.Model })
	if idx < 0 || result.Models[idx].ContextLimit == nil || *result.Models[idx].ContextLimit < max.Tokens() {
		return zero, errNoProbe
	}
	model = result.Models[idx]
	if current.ContextLimit != nil {
		model.ContextLimit = new(min(*current.ContextLimit, *model.ContextLimit))
	}
	dispatch := ai.Dispatcher{Service: m.svc, Store: db, Purpose: "probe", Maximum: max, ConsentID: req.OperationID, PreviewedAt: at, Prepare: prepare,
		Authorize: func(ctx context.Context, _ contract.Request) (*auth.User, time.Time, error) {
			user, end, err := m.admin(ctx, u)
			if err != nil {
				return nil, time.Time{}, err
			}
			if user.KubernetesUsername != username || !slices.Equal(user.KubernetesGroups, grantScope.Groups) {
				return nil, time.Time{}, contract.ErrDispatchDenied
			}
			return user, end, nil
		}}
	consent, err := dispatch.Approve(ctx, req.OperationID, lease.JobID, req.GrantID, request, prepared.Digest())
	if err != nil {
		return zero, err
	}
	e.ApproverID = u.ID
	var text, stopped bool
	usage, err := dispatch.Send(ctx, lease, request, func(delta contract.Delta) error {
		switch delta.Kind {
		case "text":
			text = text || strings.TrimSpace(delta.Text) != ""
		case "finish":
			stopped = delta.Text == "stop"
		case "usage":
		default:
			return contract.ErrDispatchDenied
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, contract.ErrBudgetExceeded) || errors.Is(err, contract.ErrConsentRequired) || errors.Is(err, contract.ErrDispatchDenied) {
			return zero, err
		}
		status = "uncertain"
		return zero, errProbeUncertain
	}
	if !text || !stopped {
		return zero, errProbeUncertain
	}
	if err = check(ctx); err != nil {
		return zero, errProbeUncertain
	}
	known := usage.InputKnown && usage.OutputKnown
	if err = db.SaveAIProbe(ctx, lease, consent, *model.ContextLimit, known); err != nil {
		return zero, errProbeUncertain
	}
	status = ""
	return modelVerification{Verified: true, UsageKnown: known}, nil
}

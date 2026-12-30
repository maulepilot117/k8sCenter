package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
	"golang.org/x/time/rate"
	kjson "sigs.k8s.io/json"
)

// POST /capabilities takes a grantId and, for shared routes, an assignmentId.
// The server derives the agent revision, model and restrictions from the grant.
// Admins GET /admin/policies for the selected cluster and PUT the replacement
// with the same registration and revision. An empty grants array revokes all.
func (s *Server) registerAIRoutes(ar chi.Router) {
	s.registerAIKnowledge(ar)
	ar.Get("/ai/operations", aiAdmission(2, 8, s.handleAIOverview))
	ar.Get("/ai/findings/{id}", aiAdmission(4, 16, s.handleAIFinding))
	ar.Post("/ai/plans", aiAdmission(1, 5, s.aiWork(s.handleAIPlan)))
	ar.Post("/ai/investigations/{id}/scale-preview", aiAdmission(1, 5, s.aiWork(s.handleAIScalePreview)))
	ar.Get("/ai/workloads", aiAdmission(2, 10, s.handleAIWorkloads))
	ar.Get("/ai/plans/{id}", aiAdmission(4, 10, s.handleAIPlanRead))
	ar.Post("/ai/plans/{id}/reject", aiAdmission(1, 5, s.handleAIPlanReject))
	ar.Get("/ai/operations/{id}/verify", aiAdmission(3, 12, s.handleAIVerification))
	ar.Post("/ai/plans/{id}/approve", aiAdmission(1, 5, s.aiWork(s.handleAIPlanApproval)))
	ar.Get("/ai/operations/{id}", aiAdmission(4, 30, s.handleAIOperation))
	ar.Post("/ai/investigations", aiAdmission(1, 5, s.aiWork(s.handleInvestigation("create"))))
	ar.Post("/ai/investigations/{id}/messages", aiAdmission(2, 10, s.aiWork(s.handleInvestigation("message"))))
	ar.Post("/ai/investigations/{id}/handoffs", aiAdmission(1, 5, s.aiWork(s.handleInvestigation("handoff"))))
	ar.Get("/ai/investigations", aiAdmission(1, 5, s.handleInvestigation("list")))
	ar.Post("/ai/investigations/search", aiAdmission(1, 5, s.handleInvestigation("search")))
	ar.Get("/ai/investigations/{id}", aiAdmission(4, 30, s.handleInvestigation("detail")))
	ar.Get("/ai/investigations/{id}/events", aiAdmission(8, 32, s.handleAIEvents()))
	ar.Get("/ai/investigations/{id}/evidence", aiAdmission(4, 30, s.handleInvestigation("evidence")))
	ar.Delete("/ai/investigations/{id}", aiAdmission(1, 5, s.handleInvestigation("delete")))
	ar.Post("/ai/capabilities", aiAdmission(4, 60, s.aiWork(s.handleAIEligibility)))
	ar.Post("/ai/investigations/{id}/consents", aiAdmission(4, 60, s.aiWork(s.handleAIApproval("investigation"))))
	ar.Post("/ai/connections/{id}/probe", aiAdmission(1, 30, s.aiWork(s.handleAIApproval("probe"))))
	ar.Post("/ai/investigations/{id}/stop", aiAdmission(4, 60, s.handleAIStop))
	ar.Get("/ai/me/usage", aiAdmission(4, 60, s.handleAIUsage))
	ar.Get("/ai/me/models", aiAdmission(4, 30, s.handleAIModelChoices))
	ar.Put("/ai/me/default-model", aiAdmission(1, 15, s.aiWork(s.handleAIDefaultModel)))
	ar.Get("/ai/me/settings", aiAdmission(1, 5, s.handleAISettings))
	ar.Post("/ai/me/connections/{id}/test", aiAdmission(1, 30, s.aiWork(s.handleAIConnectionTest)))
	admin := ar.With(middleware.RequireAdmin)
	admin.Post("/ai/admin/pause", aiAdmission(1, 5, s.handleAIPause(true)))
	admin.Post("/ai/admin/remediation/stop", aiAdmission(2, 8, s.handleAICanaryStop))
	admin.Post("/ai/admin/resume", aiAdmission(1, 5, s.handleAIPause(false)))
	s.registerAIMonitors(ar, admin)
	admin.Post("/ai/admin/monitors/{id}/simulate", aiAdmission(2, 12, s.aiWork(s.handleAISimulation)))
	admin.Put("/ai/admin/model-access", aiAdmission(1, 15, s.aiWork(s.handleAIModelAccess)))
	admin.Post("/ai/admin/model-access/preview", aiAdmission(1, 15, s.aiWork(s.handleAITransitionPreview)))
	admin.Post("/ai/admin/model-access/apply", aiAdmission(1, 15, s.aiWork(s.handleAITransitionApply)))
	admin.Get("/ai/admin/models", aiAdmission(4, 60, s.handleAIModels))
	admin.Post("/ai/admin/models/discover", aiAdmission(1, 5, s.aiWork(s.handleAIModelDiscovery)))
	admin.Post("/ai/admin/models/verify", aiAdmission(1, 10, s.aiWork(s.handleAIModelVerification)))
	admin.Post("/ai/admin/models/readiness", aiAdmission(1, 30, s.aiWork(s.handleAISetupReadiness)))
	admin.Get("/ai/admin/budgets", aiAdmission(4, 60, s.handleAIBudgets))
	admin.Post("/ai/admin/budgets", aiAdmission(1, 30, s.handleAIBudgets))
	s.registerAIAgents(admin)
	remoteSlots := make(chan struct{}, 1)
	s.registerMCP(ar, admin, remoteSlots)
	s.registerAIWorkflows(ar, admin, remoteSlots)
	s.registerAIConnections(admin, "/ai/admin/connections", true)
	s.registerAIConnections(ar, "/ai/me/connections", false)
	admin.Get("/ai/admin/policies", s.handleAIPolicies)
	// RequireAdmin runs before admission so denied requests cannot drain write budgets.
	admin.Put("/ai/admin/policies", aiAdmission(1, 30, s.handleAIPolicies))
	admin.Get("/ai/admin/audit", s.handleAIAudit)
	admin.Get("/ai/admin/operations", aiAdmission(2, 6, s.handleAIOperations))
	admin.Get("/ai/admin/retention", s.handleAIRetention)
	admin.Put("/ai/admin/retention", aiAdmission(1, 30, s.handleAIRetention))
}

// Usage is personal across all clusters. Even an administrator cannot select
// another actor or narrow the totals with query parameters or a request body.
func (s *Server) handleAIUsage(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	if s.AI.Usage == nil || strings.TrimSpace(u.ID) == "" {
		aiUnavailable(w)
		return
	}
	if r.URL.RawQuery != "" || r.ContentLength != 0 {
		httputil.WriteErrorWithReason(w, http.StatusBadRequest, "Invalid AI request", "invalid_request", nil)
		return
	}
	summary, err := s.AI.Usage.UsageSummary(r.Context(), u.ID)
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, summary)
}

// Each route gets one token bucket per replica. Reject before decoding
// or writing attempts, with constant memory regardless of actor count.
func aiAdmission(perSecond rate.Limit, burst int, next http.HandlerFunc) http.HandlerFunc {
	limiter := rate.NewLimiter(perSecond, burst)
	return func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "1")
			httputil.WriteErrorWithReason(w, http.StatusTooManyRequests, "AI request limit exceeded", "ai_rate_limited", nil)
			return
		}
		next(w, r)
	}
}

func aiUnavailable(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, 503, "AI unavailable", "ai_unavailable", nil)
}

func (s *Server) aiAvailable(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.AI == nil || s.AI.Store == nil || s.AI.Clients == nil || s.AI.Audit == nil || (strings.TrimSpace(s.Config.AI.KeyFile) == "" && len(strings.TrimSpace(s.Config.AI.EncryptionKey)) < 32) {
		aiUnavailable(w)
		return false
	}
	return true
}

func decodeAI(w http.ResponseWriter, r *http.Request, v any) bool {
	limit := int64(128 << 10)
	if _, ok := v.(*aiPlanRequest); ok {
		// Bounded JSON envelope. The decoded manifest has its own 1 MiB limit.
		limit = 2 << 20
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		// Exact field names and duplicate checks prevent a later key from
		// silently replacing a deny rule, including via a case variant.
		strict, err := kjson.UnmarshalStrict(body, v)
		_, policy := v.(*aiPolicyWrite)
		if err == nil && len(strict) == 0 && (!policy || validAIGrantFields(body)) {
			return true
		}
	}

	return false
}

// The typed grant loses the distinction between omitted fields and explicit
// null, empty or zero values. Check presence after strict decoding.
func validAIGrantFields(body []byte) bool {
	var wire struct {
		Grants []map[string]json.RawMessage `json:"grants"`
	}
	if json.Unmarshal(body, &wire) != nil {
		return false
	}
	for _, grant := range wire.Grants {
		if assignments, ok := grant["assignments"]; ok {
			if string(assignments) == "null" || grant["model"] != nil || grant["agentId"] != nil || grant["agentRev"] != nil {
				return false
			}
		}
	}
	return true
}

var (
	errAIConnectionsUnavailable = errors.New("AI connections unavailable")
	errAIInvalid                = errors.New("invalid AI request")
	errAIPolicy                 = errors.New("invalid AI policy")
	errAIDenied                 = errors.New("AI export denied")
	errAIExecutionStopped       = errors.New("AI execution stopped")
)

// Decode before logging only to extract a canonical operation ID.
// No response is sent until both the attempt and the outcome are durable.
func (s *Server) aiAudited(w http.ResponseWriter, r *http.Request, action string, body any, run func(*auth.User, *contract.AuditEntry) (any, error)) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	entry := contract.AuditEntry{ActorID: u.ID, Action: action}
	valid := decodeAI(w, r, body)
	connection := strings.HasPrefix(action, "connection.")
	if action != "retention.update" && !connection {
		cluster := middleware.ClusterIDFromContext(r.Context())
		if validAIClusterID(cluster) {
			entry.ClusterID = cluster
		} else {
			valid = false
		}
	}
	if valid {
		switch p := body.(type) {
		case *contract.AccessTransitionRequest:
			entry.Tool = "model.preview"
		case *contract.AccessTransitionApply:
			entry.OperationID, entry.Tool = string(p.OperationID), "model.simplify"
			if p.Reverse {
				entry.Tool = "model.restore"
			}
		case *modelAccessWrite:
			entry.OperationID, entry.Tool = string(p.OperationID), "model.access"
		case *defaultModelWrite:
			entry.OperationID, entry.Tool = string(p.OperationID), "model.default"
		case *aiPlanRequest:
			entry.OperationID = string(p.OperationID)
		case *aiScaleRequest:
			entry.OperationID, entry.Tool = string(p.OperationID), "scale.preview"
		case *aiExecutionRequest:
			entry.OperationID = string(p.OperationID)
		case *aiPolicyWrite:
			entry.OperationID = string(p.OperationID)
		case *sharedConnectionWrite:
			entry.OperationID = string(p.OperationID)
		case *personalConnectionWrite:
			entry.OperationID = string(p.OperationID)
		case *aiConnectionTest:
			entry.OperationID = string(p.OperationID)
		case *aiBudgetWindow:
			entry.OperationID = string(p.ID)
		case *aiApprovalRequest:
			entry.OperationID = string(p.OperationID)
		case *aiStopRequest:
			entry.OperationID = string(p.OperationID)
		case *ai.InvestigationInput:
			entry.OperationID = string(p.OperationID)
		case *aiAgentRequest:
			entry.OperationID = string(p.OperationID)
		case *monitorRevision:
			if job := chi.URLParam(r, "job"); action == "monitor.approve" && validConnectionID(job) {
				entry.OperationID = job
			}
		}
	}
	var data any
	err := ai.RunAudited(r.Context(), s.AI.Audit, entry, func(e *contract.AuditEntry) error {
		if !valid {
			return errAIInvalid
		}
		var err error
		data, err = run(u, e)
		// A later item can be denied after an earlier write. Preserve the
		// consumed approval's outcome and direct callers to the operation.
		if action == "plan.approve" && e.Verdict == "allow" && err != nil && !errors.Is(err, ai.ErrAuditUnavailable) {
			return errAIExecutionStopped
		}
		if errors.Is(err, contract.ErrDispatchDenied) {
			e.Verdict, e.Outcome = "deny", "denied"
		}
		return err
	})
	switch {
	case err == nil:
		httputil.WriteData(w, data)
	case errors.Is(err, errAIExecutionStopped):
		httputil.WriteErrorWithReason(w, 409, "Execution stopped. Check the operation before preparing a new preview.", "execution_stopped", map[string]any{"operationId": entry.OperationID})
	case errors.Is(err, store.ErrPrivateThreadLimit):
		httputil.WriteErrorWithReason(w, 507, "Saved conversation limit reached. Start a temporary conversation or delete an accessible one.", "ai_thread_quota", nil)
	case errors.Is(err, ai.ErrModelAuth):
		httputil.WriteErrorWithReason(w, 400, "Check the saved provider credential.", "model_auth", nil)
	case errors.Is(err, ai.ErrModelID):
		httputil.WriteErrorWithReason(w, 400, "Check the exact model ID and availability.", "model_id", nil)
	case errors.Is(err, ai.ErrModelTrust):
		httputil.WriteErrorWithReason(w, 400, "Check the approved endpoint, TLS trust and provider binding.", "model_trust", nil)
	case errors.Is(err, ai.ErrModelMetadata):
		httputil.WriteErrorWithReason(w, 503, "Check provider connectivity and model listing permissions.", "model_metadata", nil)
	case store.IsAIContentQuota(err):
		httputil.WriteErrorWithReason(w, 507, "AI retained content limit reached", "ai_content_quota", nil)
	case errors.Is(err, contract.ErrConnectionLimit):
		httputil.WriteErrorWithReason(w, 429, "AI connection limit reached", "connection_limit", nil)
	case errors.Is(err, contract.ErrConnectionNotFound):
		httputil.WriteErrorWithReason(w, 404, "AI connection not found", "connection_not_found", nil)
	case errors.Is(err, contract.ErrAgentNotFound):
		httputil.WriteErrorWithReason(w, 404, "AI agent revision not found", "agent_not_found", nil)
	case errors.Is(err, contract.ErrInvalidAgent):
		httputil.WriteErrorWithReason(w, 400, "Invalid AI agent or incompatible model", "invalid_agent", nil)
	case strings.HasPrefix(action, "agent.") && errors.Is(err, contract.ErrConflict):
		httputil.WriteErrorWithReason(w, 409, "AI agent changed", "agent_conflict", nil)
	case errors.Is(err, contract.ErrNoJob):
		httputil.WriteErrorWithReason(w, 404, "AI transfer not found", "transfer_not_found", nil)
	case errors.Is(err, contract.ErrConsentRequired):
		httputil.WriteErrorWithReason(w, 409, "AI consent required", "consent_required", nil)
	case errors.Is(err, contract.ErrBudgetExceeded):
		httputil.WriteErrorWithReason(w, 429, "AI budget exceeded", "budget_exceeded", nil)
	case errors.Is(err, contract.ErrQueueFull):
		httputil.WriteErrorWithReason(w, 429, "AI queue full", "queue_full", nil)
	case errors.Is(err, errAIInvalid), errors.Is(err, contract.ErrInvalidConnection):
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
	case errors.Is(err, errAIPolicy):
		httputil.WriteErrorWithReason(w, 400, "Invalid export policy", "invalid_policy", nil)
	case errors.Is(err, errProbeCatalog):
		httputil.WriteErrorWithReason(w, 503, "Could not fetch the model catalog. Check the connection or enter an approved model ID.", "catalog_unavailable", nil)
	case errors.Is(err, contract.ErrDispatchDenied) && action == "policy.replace" && entry.Tool != "model.access":
		httputil.WriteErrorWithReason(w, 403, "Review selected resources and read permissions", "grant_target_changed", nil)
	case errors.Is(err, errAIDenied), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 403, "AI export denied", "export_denied", nil)
	case connection && errors.Is(err, contract.ErrConflict):
		httputil.WriteErrorWithReason(w, 409, "AI connection changed", "connection_conflict", nil)
	case errors.Is(err, contract.ErrConflict):
		in, isInvestigation := body.(*ai.InvestigationInput)
		if entry.Tool == "model.access" || entry.Tool == "model.default" || isInvestigation && in.AccessID != "" {
			httputil.WriteErrorWithReason(w, 409, "The model selection changed. Refresh the available models.", "model_conflict", nil)
			return
		}
		if strings.HasPrefix(action, "monitor.") {
			httputil.WriteErrorWithReason(w, 409, "Monitor or event changed", "monitor_conflict", nil)
			return
		}
		if action == "plan.preview" || action == "plan.approve" {
			httputil.WriteErrorWithReason(w, 409, "AI plan or target changed", "plan_conflict", nil)
			return
		}
		if action == "budget.create" {
			httputil.WriteErrorWithReason(w, 409, "AI budget already exists or registration changed", "budget_conflict", nil)
			return
		}
		if action == "consent.approve" || action == "probe.approve" || action == "investigation.stop" {
			httputil.WriteErrorWithReason(w, 409, "AI transfer changed", "transfer_conflict", nil)
			return
		}
		if action == "retention.update" {
			httputil.WriteErrorWithReason(w, 409, "AI retention changed", "retention_conflict", nil)
			return
		}
		httputil.WriteErrorWithReason(w, 409, "AI policy or registration changed", "policy_conflict", nil)
	default:
		aiUnavailable(w)
	}
}

func (s *Server) handleAIEligibility(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GrantID      string `json:"grantId"`
		AssignmentID string `json:"assignmentId"`
	}
	s.aiAudited(w, r, "eligibility.check", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		d, err := s.AI.Eligible(r.Context(), u, e.ClusterID, req.GrantID, req.AssignmentID)
		if err != nil {
			return nil, err
		}
		if !d.Allowed {
			e.Verdict, e.Outcome = "deny", "denied"
			return nil, errAIDenied
		}
		// Correlate opaque administrator labels without copying them into audit history.
		fingerprint := func(label string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(label))) }
		e.RouteID = fingerprint(d.Scope.RouteID)
		e.AgentID = fingerprint(d.Scope.AgentID)
		e.Model = fingerprint(d.Scope.Model)
		e.Verdict = "allow"
		e.AgentRev, e.RouteRev, e.PolicyRev = d.Scope.AgentRev, d.Scope.RouteRev, d.Scope.PolicyRev
		e.BindingID = d.Scope.BindingID
		return map[string]bool{"eligible": true}, nil
	})
}

// The guided selector is request-only. Distinguish omission (advanced
// staging or revocation) from an explicit null or malformed selector.
type aiPolicyWrite struct {
	contract.PolicySet
	GuidedGrant json.RawMessage `json:"guidedGrant,omitempty"`
}

func (s *Server) handleAIPolicies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		if !s.aiAvailable(w) {
			return
		}
		// An editor must never copy a reversible exception into the base policy.
		read := s.AI.Store.Policies
		if db, ok := s.AI.Store.(interface {
			BasePolicies(context.Context, string) (contract.PolicySet, error)
		}); ok {
			read = db.BasePolicies
		}
		p, err := read(ctx, middleware.ClusterIDFromContext(ctx))
		if err != nil {
			aiUnavailable(w)
			return
		}
		httputil.WriteData(w, p)
		return
	}
	var req aiPolicyWrite
	s.aiAudited(w, r, "policy.replace", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" {
			return nil, errAIInvalid
		}
		p := req.PolicySet
		if !ai.ValidPolicies(p) {
			return nil, errAIPolicy
		}
		if p.ClusterID != e.ClusterID {
			return nil, contract.ErrConflict
		}
		if err := s.AI.CheckAgentDefaults(ctx, p); err != nil {
			return nil, err
		}
		if req.GuidedGrant != nil {
			var id string
			if json.Unmarshal(req.GuidedGrant, &id) != nil || !validConnectionID(id) {
				return nil, errAIInvalid
			}
			if err := s.AI.CheckGuidedGrant(ctx, u, p, id); err != nil {
				return nil, err
			}
		}
		if err := s.AI.Store.PutPolicies(ctx, u.ID, p); err != nil {
			return nil, err
		}
		// Identical operation retries return the original replacement even
		// after another admin has moved the policy forward.
		p.Revision++
		e.PolicyRev = p.Revision
		return p, nil
	})
}

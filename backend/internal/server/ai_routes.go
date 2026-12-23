package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	kjson "sigs.k8s.io/json"
)

// POST /capabilities takes a grantId and, for shared routes, an assignmentId.
// The server derives the agent revision, model and restrictions from the grant.
// Admins GET /admin/policies for the selected cluster and PUT the replacement
// with the same registration and revision. An empty grants array revokes all.
func (s *Server) registerAIRoutes(ar chi.Router) {
	ar.Post("/ai/capabilities", s.handleAIEligibility)
	admin := ar.With(middleware.RequireAdmin)
	admin.Get("/ai/admin/policies", s.handleAIPolicies)
	admin.Put("/ai/admin/policies", s.handleAIPolicies)
}

func aiUnavailable(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, 503, "AI unavailable", "ai_unavailable", nil)
}

func (s *Server) aiAvailable(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.AI == nil || s.AI.Store == nil || s.AI.Clients == nil || len(strings.TrimSpace(s.Config.AI.EncryptionKey)) < 32 {
		aiUnavailable(w)
		return false
	}
	return true
}

func decodeAI(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err == nil {
		// Exact field names and duplicate checks prevent a later key from
		// silently replacing a deny rule, including via a case variant.
		strict, err := kjson.UnmarshalStrict(body, v)
		_, policy := v.(*contract.PolicySet)
		if err == nil && len(strict) == 0 && (!policy || validAIGrantFields(body)) {
			return true
		}
	}
	httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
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

func (s *Server) handleAIEligibility(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	var req struct {
		GrantID      string `json:"grantId"`
		AssignmentID string `json:"assignmentId"`
	}
	if !decodeAI(w, r, &req) {
		return
	}
	d, err := s.AI.Eligible(r.Context(), u, middleware.ClusterIDFromContext(r.Context()), req.GrantID, req.AssignmentID)
	if err != nil {
		aiUnavailable(w)
		return
	}
	if !d.Allowed {
		httputil.WriteErrorWithReason(w, 403, "AI export denied", d.Reason, nil)
		return
	}
	httputil.WriteData(w, map[string]bool{"eligible": true})
}

func (s *Server) handleAIPolicies(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	ctx := r.Context()
	cluster := middleware.ClusterIDFromContext(ctx)
	if r.Method == http.MethodGet {
		p, err := s.AI.Store.Policies(ctx, cluster)
		if err != nil {
			aiUnavailable(w)
			return
		}
		httputil.WriteData(w, p)
		return
	}
	var p contract.PolicySet
	if !decodeAI(w, r, &p) {
		return
	}
	if !ai.ValidPolicies(p) {
		httputil.WriteErrorWithReason(w, 400, "Invalid export policy", "invalid_policy", nil)
		return
	}
	err := contract.ErrConflict
	if p.ClusterID == cluster {
		err = s.AI.Store.PutPolicies(ctx, u.ID, p)
	}
	if errors.Is(err, contract.ErrConflict) {
		httputil.WriteErrorWithReason(w, 409, "AI policy or registration changed", "policy_conflict", nil)
		return
	}
	if err != nil {
		aiUnavailable(w)
		return
	}
	// Optional operationId deduplicates the same PUT by this admin for the
	// lifetime of this registration. Without it, every PUT uses revision CAS.
	// Both an initial success and an identical replay return the original
	// replacement, even if a later admin has since applied a different policy.
	p.Revision++
	httputil.WriteData(w, p)
}

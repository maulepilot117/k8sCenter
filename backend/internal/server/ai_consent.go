package server

import (
	"encoding/hex"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type aiApprovalRequest struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	JobID       string                     `json:"jobId"`
	Digest      string                     `json:"digest"`
}

type aiStopRequest struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
}

// Approval records consent for a server-held preview. Only a leased worker
// can trigger dispatch, which checks the live authorization again.
func (s *Server) handleAIApproval(purpose string) http.HandlerFunc {
	action := "consent.approve"
	if purpose == "probe" {
		action = "probe.approve"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var req aiApprovalRequest
		s.aiAudited(w, r, action, &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
			id := chi.URLParam(r, "id")
			var digest [32]byte
			if r.URL.RawQuery != "" || !validConnectionID(id) || !validConnectionID(req.JobID) || req.OperationID == "" || len(req.Digest) != hex.EncodedLen(len(digest)) {
				return nil, errAIInvalid
			}
			if _, err := hex.Decode(digest[:], []byte(req.Digest)); err != nil {
				return nil, errAIInvalid
			}
			if u.ID == "" || u.SessionID == "" {
				return nil, contract.ErrDispatchDenied
			}
			if s.AI.Transfers == nil || s.AI.Router == nil || s.AI.Router.Store == nil {
				return nil, contract.ErrDispatchUnavailable
			}
			ctx := r.Context()
			p, err := s.AI.Transfers.Preview(ctx, u, e.ClusterID, req.JobID)
			if err != nil {
				return nil, err
			}
			scope := p.Request.Scope
			if p.JobID != req.JobID || p.Purpose != purpose || scope.ActorID != u.ID || scope.SessionID != u.SessionID ||
				scope.ClusterID != e.ClusterID || !validConnectionID(scope.RouteID) || scope.RouteRev < 1 || scope.InvestigationID == "" ||
				(purpose == "investigation" && scope.InvestigationID != id) || (purpose == "probe" && scope.RouteID != id) {
				return nil, contract.ErrNoJob
			}
			now := time.Now()
			if !scope.ExpiresAt.After(now) || p.PreviewedAt.IsZero() || p.PreviewedAt.After(now) || !p.PreviewedAt.Add(15*time.Minute).After(now) {
				return nil, contract.ErrConsentRequired
			}
			c, err := s.AI.Router.Store.Connection(ctx, u.ID, scope.RouteID, scope.RouteRev)
			if err != nil {
				return nil, err
			}
			if c.ID != scope.RouteID || c.Revoked || !c.HasCredential || (!c.Shared && c.OwnerID != u.ID) {
				return nil, contract.ErrConnectionNotFound
			}
			if c.Revision != scope.RouteRev {
				return nil, contract.ErrConflict
			}
			if purpose == "probe" && ((c.Shared && !auth.IsAdmin(u)) || !ai.ValidProbeRequest(p.Request)) {
				return nil, contract.ErrDispatchDenied
			}
			// Approve compares the supplied digest with the canonical server request.
			consent, err := s.AI.Transfers.Approve(ctx, u, p, string(req.OperationID), digest)
			if err != nil {
				return nil, err
			}
			e.ApproverID, e.Verdict = u.ID, "allow"
			e.RouteID, e.RouteRev, e.PolicyRev = c.ID, c.Revision, scope.PolicyRev
			return struct {
				JobID     string    `json:"jobId"`
				Strict    bool      `json:"strict"`
				ExpiresAt time.Time `json:"expiresAt"`
			}{p.JobID, consent.Strict, consent.ExpiresAt.UTC()}, nil
		})
	}
}

// Stop checks ownership in storage and does not require a still-valid preview,
// connection or grant. Revoking access must not prevent cancellation.
func (s *Server) handleAIStop(w http.ResponseWriter, r *http.Request) {
	var req aiStopRequest
	s.aiAudited(w, r, "investigation.stop", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		id := chi.URLParam(r, "id")
		if r.URL.RawQuery != "" || !validConnectionID(id) || req.OperationID == "" {
			return nil, errAIInvalid
		}
		if u.ID == "" || u.SessionID == "" {
			return nil, contract.ErrDispatchDenied
		}
		if s.AI.Transfers == nil {
			return nil, contract.ErrDispatchUnavailable
		}
		if err := s.AI.Transfers.Stop(r.Context(), u, e.ClusterID, id, string(req.OperationID)); err != nil {
			return nil, err
		}
		return map[string]bool{"stopped": true}, nil
	})
}

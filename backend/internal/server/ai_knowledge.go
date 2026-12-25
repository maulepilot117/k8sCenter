package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

func (s *Server) registerAIKnowledge(ar chi.Router) {
	const memory = "/ai/memory"
	const shares = "/ai/investigations/{id}/shares"
	ar.Get(memory, aiAdmission(1, 5, s.handleKnowledge("list")))
	ar.Get(memory+"/owned", aiAdmission(1, 5, s.handleKnowledge("owned")))
	ar.Post(memory+"/search", aiAdmission(1, 5, s.handleKnowledge("search")))
	ar.Get(memory+"/{item}", aiAdmission(4, 16, s.handleKnowledge("inspect")))
	ar.Get(memory+"/{item}/export", aiAdmission(1, 5, s.handleKnowledge("export")))
	ar.Post(memory, aiAdmission(1, 5, s.aiWork(s.handleKnowledge("save"))))
	ar.Patch(memory+"/{item}", aiAdmission(1, 5, s.aiWork(s.handleKnowledge("correct"))))
	ar.Delete(memory+"/{item}", aiAdmission(1, 5, s.handleKnowledge("forget")))
	ar.Post(shares, aiAdmission(1, 5, s.aiWork(s.handleKnowledge("invite"))))
	ar.Patch(shares+"/{item}", aiAdmission(1, 5, s.aiWork(s.handleKnowledge("updateShare"))))
	ar.Delete(shares+"/{item}", aiAdmission(1, 5, s.handleKnowledge("revoke")))
	ar.Get(shares+"/{item}/events", aiAdmission(4, 16, s.handleKnowledge("resume")))
}

// Check the sign-in family before doing work and again after the durable
// audit outcome, which can block even after the last authorization check.
func (s *Server) knowledgeSession(u *auth.User) bool {
	if s.Sessions == nil || u.ID == "" || u.SessionID == "" || u.Scope != "" {
		return false
	}
	row := aiLiveSession(s.Sessions, u.ID, u.SessionID)
	return row.UserID == u.ID && row.Provider == u.Provider && row.SessionEpoch == u.SessionEpoch
}

func (s *Server) handleKnowledge(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, ok := httputil.RequireUser(w, r)
		if !ok || !s.aiAvailable(w) {
			return
		}
		cluster := middleware.ClusterIDFromContext(r.Context())
		if !validAIClusterID(cluster) {
			httputil.WriteErrorWithReason(w, 400, "Invalid cluster", "invalid_request", nil)
			return
		}
		if s.AI.Investigations == nil {
			aiUnavailable(w)
			return
		}
		k := s.AI.Investigations.Knowledge(cluster)
		if k == nil {
			aiUnavailable(w)
			return
		}
		s.serveKnowledge(w, r, u, k, op)
	}
}

func (s *Server) serveKnowledge(w http.ResponseWriter, r *http.Request, u *auth.User, k *knowledge.Knowledge, op string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	action := "knowledge.read"
	switch op {
	case "save", "correct", "forget", "invite", "updateShare", "revoke":
		action = "knowledge.write"
	}
	var data any
	entry := contract.AuditEntry{ActorID: u.ID, ClusterID: k.Cluster, Action: action}
	err := ai.RunAudited(r.Context(), s.AI.Audit, entry, func(e *contract.AuditEntry) error {
		if !s.knowledgeSession(u) {
			return contract.ErrNoJob
		}
		var err error
		data, err = knowledgeRequest(w, r, k, u, op)
		if err == nil {
			e.Verdict = "allow"
			// Trace corrections without retaining replaced text in the audit log.
			if action == "knowledge.write" {
				e.Target = chi.URLParam(r, "item")
				if saved, ok := data.(knowledge.Memory); ok {
					e.Target = saved.ID + "/" + strconv.FormatInt(saved.Revision, 10)
				}
			}
		} else if errors.Is(err, contract.ErrNoJob) || errors.Is(err, contract.ErrDispatchDenied) {
			e.Verdict, e.Outcome = "deny", "denied"
		}
		return err
	})
	// Revocation, expiry or a correction may have won while the audit
	// outcome was being recorded. Never deliver a stale revision.
	if err == nil {
		switch v := data.(type) {
		case shareSnapshot:
			if !k.StillVisible(r.Context(), u, v.item) {
				err = contract.ErrNoJob
			}
		case knowledge.Memory:
			if !k.StillVisible(r.Context(), u, v) {
				err = contract.ErrNoJob
			}
		case []knowledge.Memory:
			data, err = k.Visible(r.Context(), u, v)
		}
	}
	if err == nil && !s.knowledgeSession(u) {
		err = contract.ErrNoJob
	}
	switch {
	case store.IsAIContentQuota(err):
		httputil.WriteErrorWithReason(w, 507, "AI retained content limit reached", "ai_content_quota", nil)
	case errors.Is(err, contract.ErrInvalidJob):
		httputil.WriteErrorWithReason(w, 400, "Invalid memory request", "invalid_request", nil)
	case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "Item unavailable. Regenerate using accessible evidence.", "not_found", nil)
	case errors.Is(err, contract.ErrConflict):
		httputil.WriteErrorWithReason(w, 409, "Reload the current revision", "conflict", nil)
	case err != nil:
		aiUnavailable(w)
	case op == "resume":
		writeShareSnapshot(w, data.(shareSnapshot))
	default:
		httputil.WriteData(w, data)
	}
}

func knowledgeRequest(w http.ResponseWriter, r *http.Request, k *knowledge.Knowledge, u *auth.User, op string) (any, error) {
	ctx := r.Context()
	item, investigation := chi.URLParam(r, "item"), chi.URLParam(r, "id")
	if item != "" && !validConnectionID(item) || investigation != "" && !validConnectionID(investigation) {
		return nil, contract.ErrInvalidJob
	}
	if op != "resume" && op != "owned" && r.URL.RawQuery != "" || r.Method == http.MethodGet && r.ContentLength != 0 {
		return nil, contract.ErrInvalidJob
	}
	switch op {
	case "owned":
		after := r.URL.Query().Get("after")
		if r.URL.RawQuery != "" && (r.URL.RawQuery != "after="+after || !validConnectionID(after)) {
			return nil, contract.ErrInvalidJob
		}
		return k.Owned(ctx, u, after)
	case "list", "search":
		var body struct {
			Query string `json:"query"`
			Page  uint16 `json:"page"`
		}
		if op == "search" && (!decodeAI(w, r, &body) || strings.TrimSpace(body.Query) == "" || len(body.Query) > 256) {
			return nil, contract.ErrInvalidJob
		}
		return k.SearchPage(ctx, u, body.Query, body.Page)
	case "inspect":
		return k.Read(ctx, u, item)
	case "export":
		return k.Export(ctx, u, item)
	case "resume":
		return resumeShare(r, k, u, investigation, item)
	case "forget", "revoke":
		var body struct {
			Revision int64 `json:"revision"`
		}
		if !decodeAI(w, r, &body) || body.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		return map[string]string{"id": item}, k.ForgetBound(ctx, u, item, body.Revision, investigation)
	case "save", "correct", "invite", "updateShare":
		var in knowledge.Input
		if op == "invite" || op == "updateShare" {
			// The route fixes both the kind and the entire set of source IDs.
			var share struct {
				Content   string             `json:"content"`
				Audience  knowledge.Audience `json:"audience"`
				ExpiresAt time.Time          `json:"expiresAt"`
				Revision  int64              `json:"revision"`
			}
			if !decodeAI(w, r, &share) {
				return nil, contract.ErrInvalidJob
			}
			in = knowledge.Input{Kind: "share", SourceIDs: []string{investigation}, Content: share.Content, Audience: share.Audience, ExpiresAt: share.ExpiresAt, Revision: share.Revision}
		} else if !decodeAI(w, r, &in) || in.Kind == "share" {
			return nil, contract.ErrInvalidJob
		}
		if item == "" && in.Revision != 0 || item != "" && in.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		return k.Save(ctx, u, item, in)
	default:
		return nil, contract.ErrInvalidJob
	}
}

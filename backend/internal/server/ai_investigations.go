package server

import (
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"net/http"
)

func (s *Server) handleInvestigation(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := httputil.RequireUser(w, r)
		if !ok || !s.aiAvailable(w) {
			return
		}
		engine := s.AI.Investigations
		if engine == nil {
			aiUnavailable(w)
			return
		}
		cluster, id := middleware.ClusterIDFromContext(r.Context()), chi.URLParam(r, "id")
		if r.URL.RawQuery != "" || !validAIClusterID(cluster) || id != "" && !validConnectionID(id) {
			httputil.WriteErrorWithReason(w, 400, "Invalid investigation request", "invalid_request", nil)
			return
		}
		ctx := r.Context()
		var data any
		var err error
		switch action {
		case "list", "search":
			// Search terms are private. Keep them out of URLs and access logs.
			var body struct {
				Query string `json:"query"`
			}
			if action == "search" && (!decodeAI(w, r, &body) || body.Query == "" || len(body.Query) > 256) {
				httputil.WriteErrorWithReason(w, 400, "Invalid search", "invalid_request", nil)
				return
			}
			data, err = engine.History(ctx, u, cluster, body.Query)
		case "detail", "evidence":
			v, e := engine.Detail(ctx, u, cluster, id)
			data, err = v, e
			if action == "evidence" {
				data = v.Evidence
			}
		case "delete":
			err = ai.RunAudited(ctx, s.AI.Audit, contract.AuditEntry{Action: "investigation.delete", ActorID: u.ID, ClusterID: cluster}, func(e *contract.AuditEntry) error {
				return engine.Delete(ctx, u, cluster, id)
			})
			data = map[string]string{"id": id}
		default:
			var in ai.InvestigationInput
			s.aiAudited(w, r, "investigation."+action, &in, func(user *auth.User, e *contract.AuditEntry) (any, error) {
				if in.OperationID == "" || action != "create" && in.Temporary {
					return nil, errAIInvalid
				}
				if in.AccessID != "" || in.AccessRev != 0 || in.DefaultRevision != 0 {
					if action != "create" || !validConnectionID(in.AccessID) || in.AccessRev < 1 || in.DefaultRevision < 1 || in.GrantID != "" || in.AssignmentID != "" {
						return nil, errAIInvalid
					}
				} else if action == "create" && in.GrantID == "" {
					return nil, errAIInvalid
				}
				if action == "create" {
					id, err = engine.Start(ctx, user, cluster, in)
				} else {
					err = engine.Change(ctx, user, cluster, id, in, action == "handoff")
				}
				if err != nil {
					return nil, err
				}
				e.Verdict = "allow"
				return map[string]string{"id": id}, nil
			})
			return
		}
		switch {
		case err == nil:
			httputil.WriteData(w, data)
		case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
			httputil.WriteErrorWithReason(w, 404, "Investigation not found", "not_found", nil)
		case errors.Is(err, contract.ErrConflict):
			httputil.WriteErrorWithReason(w, 409, "Investigation changed", "conflict", nil)
		default:
			aiUnavailable(w)
		}
	}
}

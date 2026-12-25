package server

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai/change"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) handleAIVerification(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	id := chi.URLParam(r, "id")
	if !validConnectionID(id) || !validAIClusterID(cluster) || r.ContentLength != 0 || r.URL.RawQuery != "" {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	var snapshot change.RolloutVerification
	err := s.aiAuditedRead(r.Context(), u.ID, cluster, "operation.verify", id, func() error {
		exec, err := s.aiExecutor(r, cluster)
		if err != nil {
			return err
		}
		snapshot, err = exec.VerifyRollout(r.Context(), u, id)
		return err
	})
	switch {
	case err == nil:
		httputil.WriteData(w, snapshot)
	case errors.Is(err, contract.ErrConflict), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "AI operation not found", "operation_not_found", nil)
	default:
		aiUnavailable(w)
	}
}

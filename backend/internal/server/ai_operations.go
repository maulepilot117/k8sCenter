package server

import (
	"context"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) handleAIOperations(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	if !validAIClusterID(cluster) || r.URL.RawQuery != "" || r.ContentLength != 0 {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	if s.AI.Operations == nil {
		aiUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var out ai.Operations
	err := s.aiAuditedRead(ctx, u.ID, cluster, "operations.read", "", func() error {
		var err error
		out, err = s.AI.Operations(ctx)
		return err
	})
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, out)
}

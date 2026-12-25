package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) handleAIWorkloads(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	if !validAIClusterID(cluster) || r.URL.RawQuery != "" || r.ContentLength != 0 {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	policy := executionPolicy{s, token}
	var out ai.WorkloadOptions
	err := s.aiAuditedRead(ctx, u.ID, cluster, "workload-preview", "", func() error {
		live, err := policy.liveUser(ctx, u)
		if err == nil {
			out, err = s.AI.Workloads(ctx, live, cluster)
		}
		if err == nil {
			_, err = policy.liveUser(ctx, u)
		}
		return err
	})
	if errors.Is(err, contract.ErrDispatchDenied) {
		httputil.WriteErrorWithReason(w, 403, "Workload access denied", "workload_denied", nil)
		return
	}
	if err != nil {
		aiUnavailable(w)
		return
	}
	if !s.ChangesService.Available() {
		for i := range out.Choices {
			out.Choices[i].Level = 2
		}
	}
	httputil.WriteData(w, out)
}

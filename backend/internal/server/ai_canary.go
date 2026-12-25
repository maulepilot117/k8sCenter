package server

import (
	"context"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

type canaryView struct {
	Requested bool `json:"requested"`
	remediation.Status
}

// A Stop never depends on worker availability, a prior audit write or the
// global pause gate. Failure to persist its outcome cannot re-arm the permit.
func (s *Server) handleAICanaryStop(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	if !auth.IsAdmin(u) || u.Scope != "" {
		httputil.WriteErrorWithReason(w, 403, "Administrator required", "forbidden", nil)
		return
	}
	var in *struct{}
	cluster := middleware.ClusterIDFromContext(r.Context())
	if !validAIClusterID(cluster) || r.URL.RawQuery != "" || !decodeAI(w, r, &in) || in == nil {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	if s.AI == nil || !s.Config.AI.RemediationCanary || s.Monitors == nil {
		aiUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	stopped := s.Monitors.StopCanary(ctx)
	status := s.Monitors.CanaryStatus()
	entry := contract.AuditEntry{ActorID: u.ID, ClusterID: cluster, Action: "operations.pause", Tool: "remediation.stop", OperationID: status.OperationID}
	if err := ai.RunAudited(ctx, s.AI.Audit, entry, func(*contract.AuditEntry) error { return stopped }); err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, canaryView{Requested: true, Status: status})
}

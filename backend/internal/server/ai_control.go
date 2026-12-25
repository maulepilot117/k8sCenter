package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

type overviewReader interface {
	Overview(context.Context, string, string, string) (store.AIOverview, error)
	SubmittedAIWrites(context.Context) ([]store.SubmittedWrite, error)
	AIPaused(context.Context) (bool, error)
}

type operationView struct {
	Canary *canaryView `json:"canary,omitempty"`
	store.AIOverview
	Admin      bool                   `json:"admin"`
	Monitoring bool                   `json:"monitoring"`
	Simulation bool                   `json:"simulation,omitempty"`
	Paused     bool                   `json:"paused"`
	Pressure   *ai.PressureStatus     `json:"pressure"`
	Usage      *contract.UsageSummary `json:"usage"`
}

// Register a request before any work starts so pausing cancels the same
// context used for authorization, dry runs and provider requests. Recovery,
// deletion, reads, rejection and ordinary Kubernetes management stay available.
func (s *Server) aiWork(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.AI == nil {
			aiUnavailable(w)
			return
		}
		ctx, stop, err := s.AI.Pause.Work(r.Context())
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			httputil.WriteErrorWithReason(w, http.StatusServiceUnavailable, "AI is paused", "ai_paused", nil)
			return
		}
		defer stop()
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) handleAIOverview(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	if !validAIClusterID(cluster) || r.URL.RawQuery != "" || r.ContentLength != 0 {
		httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
		return
	}
	repo, ok := s.AI.Store.(overviewReader)
	if !ok || s.AI.Pause == nil {
		aiUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out := operationView{Admin: auth.IsAdmin(u), Monitoring: s.Monitors != nil}
	out.Simulation = out.Admin && out.Monitoring && s.Config.AI.Simulation
	if out.Admin && u.Scope == "" && s.Config.AI.RemediationCanary {
		out.Canary = &canaryView{Requested: true, Status: s.Monitors.CanaryStatus()}
	}
	err := s.aiAuditedRead(ctx, u.ID, cluster, "operations.read", "", func() error {
		var err error
		out.AIOverview, err = repo.Overview(ctx, u.ID, u.SessionID, cluster)
		if err != nil {
			return err
		}
		s.restrictMonitorActivity(ctx, u, &out)
		if s.AI.Usage != nil {
			if usage, e := s.AI.Usage.UsageSummary(ctx, u.ID); e == nil {
				out.Usage = &usage
			}
		}
		if out.Admin && s.AI.Operations != nil {
			if status, e := s.AI.Operations(ctx); e == nil {
				out.Pressure = &status.Pressure
			}
		}
		paused, err := repo.AIPaused(ctx)
		out.Paused = paused || s.AI.Pause.Paused()
		return err
	})
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, out)
}

// Management IDs let the owner disable a monitor after losing access. Run
// metadata, including counters, requires the same live grant as the detail
// route. Check each revision once, outside the database snapshot. Cap the
// number and duration of Kubernetes lookups per request on small clusters.
func (s *Server) restrictMonitorActivity(ctx context.Context, u *auth.User, out *operationView) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	seen := map[string]int64{}
	allowed := func(id string, rev int64) bool {
		if id == "" {
			return true
		}
		if checked, ok := seen[id]; ok {
			return rev > 0 && checked == rev
		}
		if s.Monitors == nil || len(seen) >= 8 || ctx.Err() != nil {
			out.ActivityLimited = true
			return false
		}
		seen[id] = 0
		m, reveal, err := s.Monitors.InspectMonitor(ctx, u, out.ClusterID, id)
		if err != nil || !reveal || m.State != "active" || m.Revision != rev || m.Pin.Generation != out.Generation {
			out.ActivityLimited = true
			return false
		}
		seen[id] = rev
		return true
	}
	out.Approvals = slices.DeleteFunc(out.Approvals, func(a store.OverviewApproval) bool { return !allowed(a.MonitorID, a.Revision) })
	out.Findings = slices.DeleteFunc(out.Findings, func(f store.OverviewFinding) bool { return !allowed(f.MonitorID, f.Revision) })
	out.Jobs = slices.DeleteFunc(out.Jobs, func(j store.OverviewJob) bool {
		if allowed(j.MonitorID, j.Revision) {
			return false
		}
		if j.State == "queued" {
			out.Backlog--
		}
		return true
	})
	for _, j := range out.DroppedMonitors {
		if !allowed(j.MonitorID, j.Revision) {
			out.Dropped--
		}
	}
	for i := range out.Monitors {
		m := &out.Monitors[i]
		if m.CollectionStatus != nil && !allowed(m.ID, m.Revision) {
			m.CollectionStatus = nil
		}
	}
}

func (s *Server) handleAIPause(paused bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := httputil.RequireUser(w, r)
		if !ok || !s.aiAvailable(w) {
			return
		}
		if !auth.IsAdmin(u) || u.Scope != "" {
			httputil.WriteErrorWithReason(w, 403, "Administrator required", "forbidden", nil)
			return
		}
		cluster := middleware.ClusterIDFromContext(r.Context())
		var in *struct{}
		if !validAIClusterID(cluster) || r.URL.RawQuery != "" || !decodeAI(w, r, &in) || in == nil {
			httputil.WriteErrorWithReason(w, 400, "Invalid AI request", "invalid_request", nil)
			return
		}
		repo, ok := s.AI.Store.(overviewReader)
		if !ok || s.AI.Pause == nil {
			aiUnavailable(w)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		// The store commits the pause, cancellations and audit outcome together.
		canceled, err := s.AI.Pause.Set(ctx, u.ID, cluster, paused)
		if err != nil {
			aiUnavailable(w)
			return
		}
		// Failure of the receipt read must never roll back an emergency pause.
		writes, err := repo.SubmittedAIWrites(ctx)
		if err != nil {
			writes = nil
		}
		httputil.WriteData(w, map[string]any{"paused": paused, "canceled": canceled, "submittedWrites": writes, "writesUnavailable": err != nil})
	}
}

type findingLookup interface {
	FindingMonitor(context.Context, string, string, string) (string, error)
}

func (s *Server) handleAIFinding(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	cluster, job := middleware.ClusterIDFromContext(r.Context()), chi.URLParam(r, "id")
	if !validAIClusterID(cluster) || !validConnectionID(job) || r.URL.RawQuery != "" || r.ContentLength != 0 {
		httputil.WriteErrorWithReason(w, 400, "Invalid finding request", "invalid_request", nil)
		return
	}
	if s.Monitors == nil {
		aiUnavailable(w)
		return
	}
	db, ok := s.Monitors.Store.(findingLookup)
	if !ok {
		aiUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var data map[string]any
	err := ai.RunAudited(ctx, s.AI.Audit, contract.AuditEntry{ActorID: u.ID, ClusterID: cluster, Action: "monitor.read", Target: job}, func(e *contract.AuditEntry) error {
		id, err := db.FindingMonitor(ctx, u.ID, cluster, job)
		if err != nil {
			return err
		}
		run, err := s.Monitors.Run(ctx, u, cluster, id, job)
		if err != nil {
			return err
		}
		if run.JobID != job || len(run.Scope.Targets) != 1 {
			return contract.ErrNoJob
		}
		data = monitorRunView(run)
		data["monitorId"], data["target"], data["generation"] = id, run.Scope.Targets[0], run.Scope.Generation
		e.Verdict = "allow"
		return nil
	})
	switch {
	case err == nil:
		httputil.WriteData(w, data)
	case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "Finding unavailable", "finding_not_found", nil)
	default:
		aiUnavailable(w)
	}
}

func monitorRunView(run contract.MonitorRun) map[string]any {
	return map[string]any{"jobId": run.JobID, "revision": run.Revision, "source": run.Source, "observedAt": run.ObservedAt,
		"status": run.Status, "held": run.Held && !run.Approved, "approved": run.Approved, "expiresAt": run.ExpiresAt,
		"prompt": run.Prompt, "finding": run.Finding, "collection": run.Collection}
}

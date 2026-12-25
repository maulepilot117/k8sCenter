package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func (s *Server) registerAIMonitors(ar, admin chi.Router) {
	const path = "/ai/monitors"
	ar.Post(path, aiAdmission(1, 5, s.handleAIMonitorWrite("create")))
	ar.Patch(path+"/{id}", aiAdmission(2, 8, s.handleAIMonitorWrite("change")))
	ar.Post(path+"/{id}/disable", aiAdmission(2, 8, s.handleAIMonitorWrite("disable")))
	ar.Post(path+"/{id}/runs/{job}/approve", aiAdmission(2, 8, s.handleAIMonitorWrite("approve")))
	for _, suffix := range []string{"", "/{id}", "/{id}/runs/{job}"} {
		ar.Get(path+suffix, aiAdmission(4, 16, s.handleAIMonitorRead))
	}
	// Only an authenticated installation administrator may submit a transition.
	// Neither a public webhook nor the provider can create background work.
	admin.Post("/ai/admin/monitors/{id}/events", aiAdmission(4, 16, s.handleAIMonitorWrite("trigger")))
}

// Keep credentials, scope fingerprints, groups and private run content off
// management responses. A reassignment gives access to the new revision only.
func monitorView(m contract.Monitor, reveal bool) map[string]any {
	out := map[string]any{"id": m.ID, "ownerId": m.OwnerID, "clusterId": m.ClusterID, "revision": m.Revision, "state": m.State}
	if reveal && (m.State == "active" || m.State == "draft") {
		out["config"] = m.Config
		out["preview"] = map[string]any{"targets": m.Pin.Targets, "agentId": m.Pin.AgentID, "agentRev": m.Pin.AgentRev,
			"routeId": m.Pin.RouteID, "routeRev": m.Pin.RouteRev, "model": m.Pin.Model, "profile": m.Pin.Profile,
			"policyRev": m.Pin.PolicyRev, "expiresAt": m.Pin.ExpiresAt, "requiresApproval": m.Strict || !m.Config.Unattended,
			"prompt": monitor.Prompt(m), "calls": 1}
	}
	return out
}

func (s *Server) handleAIMonitorRead(w http.ResponseWriter, r *http.Request) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	svc := s.Monitors
	if svc == nil {
		aiUnavailable(w)
		return
	}
	cluster := middleware.ClusterIDFromContext(r.Context())
	id, job := chi.URLParam(r, "id"), chi.URLParam(r, "job")
	if !validAIClusterID(cluster) || r.URL.RawQuery != "" || r.ContentLength != 0 || id != "" && !validConnectionID(id) || job != "" && !validConnectionID(job) {
		httputil.WriteErrorWithReason(w, 400, "Invalid monitor request", "invalid_request", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var data any
	err := ai.RunAudited(ctx, s.AI.Audit, contract.AuditEntry{ActorID: u.ID, ClusterID: cluster, Action: "monitor.read", Target: id}, func(e *contract.AuditEntry) error {
		if id == "" {
			owner := u.ID
			if auth.IsAdmin(u) {
				owner = ""
			}
			ids, err := svc.Store.MonitorIDs(ctx, cluster, owner)
			if err != nil {
				return err
			}
			data = map[string]any{"ids": ids}
		} else if job != "" {
			run, err := svc.Run(ctx, u, cluster, id, job)
			if err != nil {
				return err
			}
			data = map[string]any{"jobId": job, "revision": run.Revision, "source": run.Source, "observedAt": run.ObservedAt,
				"status": run.Status, "held": run.Held && !run.Approved, "approved": run.Approved, "expiresAt": run.ExpiresAt, "prompt": run.Prompt, "finding": run.Finding, "collection": run.Collection}
		} else {
			m, reveal, err := svc.InspectMonitor(ctx, u, cluster, id)
			if err != nil {
				return err
			}
			out := monitorView(m, reveal)
			if reveal && m.State == "active" {
				ids, err := svc.Store.MonitorRunIDs(ctx, id, m.Revision)
				if err != nil {
					return err
				}
				out["runs"] = ids
				if m.Config.Collection != nil {
					store, ok := svc.Store.(monitor.ScheduleStore)
					if !ok {
						return contract.ErrDispatchUnavailable
					}
					status, err := store.CollectionStatus(ctx, id, m.Revision)
					if err != nil {
						return err
					}
					out["collectionStatus"] = status
				}
			}
			data = out
		}
		e.Verdict = "allow"
		return nil
	})
	switch {
	case err == nil:
		httputil.WriteData(w, data)
	case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "Monitor unavailable", "monitor_not_found", nil)
	default:
		aiUnavailable(w)
	}
}

type monitorRevision struct {
	Revision int64 `json:"revision"`
}

func (s *Server) handleAIMonitorWrite(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc := s.Monitors
		w.Header().Set("Cache-Control", "no-store")
		if svc == nil {
			aiUnavailable(w)
			return
		}
		id, job := chi.URLParam(r, "id"), chi.URLParam(r, "job")
		var c contract.MonitorConfig
		var change monitor.Change
		var rev monitorRevision
		var event monitor.Trigger
		var body any = &rev
		action := "monitor.write"
		switch op {
		case "create":
			body = &c
		case "change":
			body = &change
		case "trigger":
			body, action = &event, "monitor.trigger"
		case "approve":
			action = "monitor.approve"
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		s.aiAudited(w, r.WithContext(ctx), action, body, func(u *auth.User, e *contract.AuditEntry) (any, error) {
			if r.URL.RawQuery != "" || op != "create" && !validConnectionID(id) || op == "approve" && !validConnectionID(job) {
				return nil, errAIInvalid
			}
			e.Target = id
			var m contract.Monitor
			var err error
			switch op {
			case "create":
				m, err = svc.Create(ctx, u, e.ClusterID, c)
			case "change", "disable":
				if op == "disable" {
					change = monitor.Change{Action: "disable", Revision: rev.Revision}
				}
				m, err = svc.Change(ctx, u, e.ClusterID, id, change)
			case "trigger":
				if !auth.IsAdmin(u) {
					return nil, contract.ErrDispatchDenied
				}
				if _, err = svc.Get(ctx, u, e.ClusterID, id); err != nil {
					return nil, err
				}
				job, err = svc.Trigger(ctx, id, event)
				if err != nil {
					return nil, err
				}
				e.Verdict = "allow"
				return map[string]any{"jobId": job, "suppressed": job == ""}, nil
			case "approve":
				if err = svc.Approve(ctx, u, e.ClusterID, id, job, rev.Revision); err != nil {
					return nil, err
				}
				e.Verdict = "allow"
				return map[string]any{"jobId": job, "approved": true}, nil
			default:
				return nil, errAIInvalid
			}
			if errors.Is(err, contract.ErrInvalidJob) {
				return nil, errAIInvalid
			}
			if err != nil {
				return nil, err
			}
			e.Verdict, e.Target = "allow", m.ID
			return monitorView(m, u.ID == m.OwnerID), nil
		})
	}
}

package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
)

// The installation switch can expose status but never supplies a permit.
func TestAICanaryRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	db := &controlStore{PolicyStore: svc.Store}
	svc.Store = db
	svc.Pause = ai.NewPauseController(t.Context(), db, nil)
	srv, admin, user := aiAuditServer(t, svc)
	const base = "/api/v1/ai/"
	const stop = base + "admin/remediation/stop"
	overview := func() string {
		t.Helper()
		r := aiRequest(t, srv, admin, "GET", base+"operations", "")
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("overview %d", r.Code)
		}
		return r.Body.String()
	}
	if strings.Contains(overview(), `"canary"`) {
		t.Fatal("enabled by default")
	}
	srv.Config.AI.RemediationCanary = true
	if r := overview(); !strings.Contains(r, `"state":"locked"`) || !strings.Contains(r, "awaiting_review") {
		t.Fatal(r)
	}
	if r := aiRequest(t, srv, user, "GET", base+"operations", ""); r.Code != 200 || strings.Contains(r.Body.String(), `"canary"`) {
		t.Fatal("non-admin status")
	}
	if r := aiRequest(t, srv, user, "POST", stop, "{}"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	for _, op := range []string{"arm", "execute", "resume"} {
		r := aiRequest(t, srv, admin, "POST", base+"admin/remediation/"+op, "{}")
		if r.Code != 404 && r.Code != 405 {
			t.Fatal(op, r.Code)
		}
	}
	m := &monitor.MonitorService{Pause: svc.Pause, Store: &monitorRouteStore{}, Paused: func() bool { return false }}
	srv.Monitors = m
	now := time.Now()
	p := remediation.Permit{MonitorID: uuid.NewString(), OperationID: uuid.NewString(), OwnerID: admin.ID, ReviewerID: "second", ReviewID: "fixture", Level: 4,
		ClusterID: "local", BindingID: "binding", Generation: "local", MonitorRevision: 1, Disposable: true, Approved: true,
		Rule: remediation.Rule{Name: "web", Namespace: "dev", UID: "uid", IdentityID: "pilot", Limits: remediation.Limits{Effect: "scale-up", WindowStart: now.Add(-time.Minute), WindowEnd: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour), MinReplicas: 1, MaxReplicas: 2, Delta: 1, CPUThreshold: 80, MaxAttempts: 1, HealthDeadlineSeconds: 30, CooldownSeconds: 60}}}
	var alerted bool
	cfg := remediation.Config{Enabled: true, Permit: p, Target: unusedScaleTarget{},
		Authorize: func(context.Context, string, string) (remediation.Permit, error) { return p, nil },
		Record:    func(context.Context, remediation.Status) error { return nil },
		Notify:    func(context.Context, remediation.Status) error { alerted = true; return nil }}
	lookup := func(context.Context, string) (monitor.Trigger, error) { return monitor.Trigger{}, nil }
	if err := m.BindCanary(srv.Config.AI, cfg, lookup); err != nil {
		t.Fatal(err)
	}
	if err := m.BindCanary(srv.Config.AI, cfg, lookup); err == nil {
		t.Fatal("second permit accepted")
	}
	if !strings.Contains(overview(), `"state":"ready"`) {
		t.Fatal("reviewed fixture unavailable")
	}
	for _, data := range []string{"null", `{"enabled":true}`} {
		if r := aiRequest(t, srv, admin, "POST", stop, data); r.Code != 400 {
			t.Fatal(r.Code)
		}
	}
	if r := aiRequest(t, srv, admin, "POST", stop, "{}"); r.Code != 200 || !strings.Contains(r.Body.String(), "operator_stop") || !alerted {
		t.Fatal(r.Code, r.Body)
	}
	audit := svc.Audit.(*aiAuditFixture)
	event := audit.events[len(audit.events)-1]
	if event.ActorID != admin.ID || event.Tool != "remediation.stop" || event.Outcome != "success" {
		t.Fatal(event)
	}
	for _, op := range []string{"pause", "resume"} {
		if r := aiRequest(t, srv, admin, "POST", base+"admin/"+op, "{}"); r.Code != 200 {
			t.Fatal(r.Code)
		}
	}
	if !strings.Contains(overview(), `"state":"stopped"`) {
		t.Fatal("global resume rearmed canary")
	}
}

// Panics on any target access. Administrative controls cannot start work.
type unusedScaleTarget struct{ remediation.Target }

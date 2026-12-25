package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type simulationStore struct {
	*controlStore
	trials []remediation.Trial
	id     string
}

func (s *simulationStore) RecordSimulation(_ context.Context, m contract.Monitor, trial remediation.Trial, id string) error {
	if m.OwnerID != s.owner || m.Revision != 2 {
		return contract.ErrConflict
	}
	s.trials = append(s.trials, trial)
	s.id = id
	return nil
}

func TestAISimulationRoutes(t *testing.T) {
	svc, clients := aiFixture(t)
	db := &simulationStore{controlStore: &controlStore{PolicyStore: svc.Store}}
	svc.Store = db
	svc.Pause = ai.NewPauseController(t.Context(), db, nil)
	srv, admin, user := aiAuditServer(t, svc)
	audit := svc.Audit.(*aiAuditFixture)
	c := contract.MonitorConfig{GrantID: uuid.NewString(), AssignmentID: uuid.NewString(), IdentityID: "oncall", Target: "apps/v1/deployments/dev/web/uid1",
		Source: "alert", Severity: "critical", Unattended: true, Fields: []string{"metadata", "output"},
		Budget:          contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 256, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
		CooldownSeconds: 60, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	pin := contract.Scope{ActorID: admin.ID, SessionID: "monitor:private", ClusterID: "local", Generation: "local", BindingID: "binding", AssignmentID: c.AssignmentID,
		PolicyRev: 1, AgentID: "custom", AgentRev: 1, RouteID: "org", RouteRev: 1, Model: "model", Profile: "balanced", Fields: c.Fields, Tools: []string{"metadata"}, MaxBytes: 65536,
		Targets: []string{c.Target}, Namespaces: []string{"dev"}, ExpiresAt: time.Now().Add(time.Hour)}
	src := &monitorRouteStore{m: contract.Monitor{ID: uuid.NewString(), OwnerID: admin.ID, ClusterID: "local", State: "active", Revision: 2, Config: c, Pin: pin}}
	allowed := true
	srv.Monitors = &monitor.MonitorService{Store: src, Authority: func(context.Context, contract.Monitor) (*auth.User, contract.Decision, error) {
		return &auth.User{ID: admin.ID, SessionID: pin.SessionID}, contract.Decision{Allowed: allowed, Level: 1, Scope: pin}, nil
	}}
	const body = `{"generation":"local","revision":2,"asOf":"2026-01-01T01:00:00Z",
 "limits":{"effect":"scale-up","minReplicas":1,"maxReplicas":5,"delta":1,"cpuThreshold":80,
 "cooldownSeconds":300,"maxAttempts":3,"healthDeadlineSeconds":60,"windowStart":"2026-01-01T00:00:00Z","windowEnd":"2026-01-01T02:00:00Z","expiresAt":"2026-01-01T03:00:00Z"},
 "observation":{"observedAt":"2026-01-01T00:59:50Z","uid":"uid1","resourceVersion":"10","replicas":3,"health":"degraded","controller":"none","cpuPercent":90,"attempts":0,"activeOperations":0}}`
	path := "/api/v1/ai/admin/monitors/" + src.m.ID + "/simulate"
	post := func(actor *auth.User, data string, status int) string {
		t.Helper()
		before := len(db.trials)
		rec := aiRequest(t, srv, actor, "POST", path, data)
		if rec.Code != status || (status != 200 && before != len(db.trials)) {
			t.Fatalf("got %d %s, want %d", rec.Code, rec.Body, status)
		}
		if status == 200 && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable simulation")
		}
		return rec.Body.String()
	}
	overview := func(who *auth.User) bool {
		t.Helper()
		rec := aiRequest(t, srv, who, "GET", "/api/v1/ai/operations", "")
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body)
		}
		return strings.Contains(rec.Body.String(), `"simulation":true`)
	}
	if overview(admin) {
		t.Fatal("enabled by default")
	}
	post(admin, body, 503)
	srv.Config.AI.Simulation = true
	if overview(user) || !overview(admin) {
		t.Fatal("simulation capability")
	}
	post(user, body, 403)
	post(admin, strings.Replace(body, `"delta":1`, `"delta":1,"execute":true`, 1), 400)
	post(admin, strings.Replace(body, "scale-up", "delete", 1), 400)
	post(admin, strings.Replace(body, `"revision":2`, `"revision":1`, 1), 409)
	post(admin, strings.Replace(body, "local", "replaced", 1), 409)
	src.m.OwnerID = user.ID
	post(admin, body, 404)
	src.m.OwnerID = admin.ID
	audit.fail = "attempt"
	post(admin, body, 503)
	audit.fail = ""
	raw := post(admin, body, 200)
	if len(db.trials) != 1 {
		t.Fatalf("trials: %d", len(db.trials))
	}
	trial := db.trials[0]
	if trial.Rule.Name != "web" || trial.Rule.UID != "uid1" || trial.Rule.IdentityID != "oncall" || trial.Verdict.Outcome != "eligible" || trial.Verdict.TargetReplicas != 4 || len(trial.Verdict.Checks) == 0 || !strings.Contains(raw, db.id) || strings.Contains(raw, pin.SessionID) {
		t.Fatal(raw)
	}
	assertAudit := func(wantTool string) {
		t.Helper()
		if len(audit.events) == 0 {
			t.Fatalf("missing audit event for %s", wantTool)
		}
		last := audit.events[len(audit.events)-1]
		if last.OperationID != db.id || last.Action != "remediation.simulate" || last.Outcome != "success" || last.Tool != wantTool {
			t.Fatalf("expected successful %s audit for %s, got %+v", wantTool, db.id, last)
		}
	}
	assertAudit("simulation.eligible")
	post(admin, strings.Replace(body, `"controller":"none"`, `"controller":"hpa"`, 1), 200)
	if len(db.trials) != 2 || db.trials[1].Verdict.Outcome != "blocked" {
		t.Fatal("unsafe trial not logged")
	}
	assertAudit("simulation.blocked")
	post(admin, strings.Replace(body, `"health":"degraded"`, `"health":"healthy"`, 1), 200)
	if len(db.trials) != 3 || db.trials[2].Verdict.Outcome != "no-op" {
		t.Fatal("healthy trial not logged as no-op")
	}
	assertAudit("simulation.no-op")
	log, _ := json.Marshal(audit.events)
	if strings.Contains(string(log), "uid1") || strings.Contains(string(log), "cpuPercent") {
		t.Fatal("simulation observation leaked into audit")
	}
	allowed = false
	post(admin, body, 404)
	if src.m.State != "suspended" {
		t.Fatal("revoked monitor remained active")
	}
	if res := aiRequest(t, srv, admin, "POST", "/api/v1/ai/admin/pause", "{}"); res.Code != 200 {
		t.Fatal(res.Code, res.Body)
	}
	post(admin, body, 503)
	if len(clients.dyn.Actions()) != 0 {
		t.Fatal("simulation touched Kubernetes")
	}
}

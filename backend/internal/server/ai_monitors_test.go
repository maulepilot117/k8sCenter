package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/auth"
	db "github.com/kubecenter/kubecenter/internal/store"
)

type monitorRouteStore struct {
	monitor.Repository
	m   contract.Monitor
	run contract.MonitorRun
}

func (s *monitorRouteStore) PutMonitor(_ context.Context, m contract.Monitor) error {
	s.m = m
	return nil
}
func (s *monitorRouteStore) Monitor(_ context.Context, id string) (contract.Monitor, error) {
	if id != s.m.ID {
		return contract.Monitor{}, contract.ErrNoJob
	}
	return s.m, nil
}
func (s *monitorRouteStore) MonitorRunIDs(context.Context, string, int64) ([]string, error) {
	return []string{s.run.JobID}, nil
}
func (s *monitorRouteStore) MonitorRun(context.Context, string) (contract.MonitorRun, error) {
	return s.run, nil
}
func (s *monitorRouteStore) FindingMonitor(_ context.Context, _, _, _ string) (string, error) {
	// Even a successful lookup never grants an administrator owner access.
	return s.m.ID, nil
}
func (s *monitorRouteStore) ReviewMonitor(context.Context, string, string, int64) error {
	s.run.Approved = true
	return nil
}

func TestAIMonitorRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	audit := svc.Audit.(*aiAuditFixture)
	const root = "/api/v1/ai/monitors"
	request := func(actor *auth.User, method, path, body string, want int) string {
		t.Helper()
		rec := aiRequest(t, srv, actor, method, path, body)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body.String(), want)
		}
		return rec.Body.String()
	}
	request(user, "GET", root, "", 503)
	request(nil, "POST", root, "{}", 401)
	store := &monitorRouteStore{}
	expires := time.Now().Add(time.Hour)
	allowed := true
	srv.Monitors = &monitor.MonitorService{Store: store, Authority: func(_ context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
		u := &auth.User{ID: user.ID, SessionID: "monitor:private"}
		c := m.Config
		return u, contract.Decision{Allowed: allowed, Strict: true, Level: 1, Scope: contract.Scope{
			ActorID: u.ID, SessionID: u.SessionID, ClusterID: m.ClusterID, Generation: "v1", BindingID: "pin", AssignmentID: c.AssignmentID,
			PolicyRev: 1, AgentID: "custom", AgentRev: 1, RouteID: "org", RouteRev: 1, Model: "model", Profile: "balanced",
			Fields: c.Fields, Tools: []string{"metadata"}, MaxBytes: 65536, Targets: []string{c.Target}, Namespaces: []string{"dev"}, ExpiresAt: expires,
		}}, nil
	}}
	c := contract.MonitorConfig{GrantID: uuid.NewString(), AssignmentID: uuid.NewString(), IdentityID: "oncall", Target: "apps/v1/deployments/dev/private-web/abc",
		Source: "alert", Severity: "critical", Unattended: true, Fields: []string{"metadata", "output"},
		Budget:          contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 256, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
		CooldownSeconds: 60, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	body, _ := json.Marshal(c)
	request(user, "POST", root, `{"sessionId":"browser"}`, 400)
	audit.fail = "attempt"
	request(user, "POST", root, string(body), 503)
	if store.m.ID != "" {
		t.Fatal("created without audit")
	}
	audit.fail = ""
	draft := request(user, "POST", root, string(body), 200)
	if !strings.Contains(draft, c.Target) || strings.Contains(draft, "monitor:private") {
		t.Fatal("invalid preview")
	}
	path := root + "/" + store.m.ID
	request(user, "POST", "/api/v1/ai/admin/monitors/"+store.m.ID+"/events", "{}", 403)
	request(user, "PATCH", path, `{"revision":2,"action":"activate"}`, 409)
	request(user, "PATCH", path, `{"revision":1,"action":"activate"}`, 200)
	store.run = contract.MonitorRun{MonitorID: store.m.ID, JobID: uuid.NewString(), Revision: 2, Scope: store.m.Pin,
		Held: true, Status: "waiting", Prompt: monitor.Prompt(store.m), ExpiresAt: expires}
	foreign := *user
	foreign.ID = "other"
	request(&foreign, "GET", path, "", 404)
	private := func(body string) {
		t.Helper()
		if strings.Contains(body, "config") || strings.Contains(body, "preview") || strings.Contains(body, store.run.JobID) || strings.Contains(body, c.Target) {
			t.Error("leaked private metadata")
		}
	}
	private(request(admin, "GET", path, "", 200))
	run := path + "/runs/" + store.run.JobID
	finding := "/api/v1/ai/findings/" + store.run.JobID
	private(request(admin, "GET", finding, "", 404))
	if body := request(user, "GET", finding, "", 200); !strings.Contains(body, c.Target) || strings.Contains(body, "monitor:private") {
		t.Fatal("missing target or exposed delegation")
	}
	request(admin, "GET", run, "", 404)
	request(user, "POST", run+"/approve", `{"revision":2}`, 200)
	for _, e := range audit.events[len(audit.events)-2:] {
		if e.Action != "monitor.approve" || e.OperationID != store.run.JobID {
			t.Error("approval audit not bound to job", e.Phase)
		}
	}
	audit.fail = "outcome"
	private(request(user, "GET", finding, "", 503))
	private(request(user, "GET", path, "", 503))
	audit.fail = ""
	overview := func() string {
		view := operationView{AIOverview: db.AIOverview{ClusterID: "local", Generation: "v1",
			Monitors:  []db.OverviewMonitor{{ID: store.m.ID, Revision: 2, State: "active", CollectionStatus: &contract.CollectionStatus{Result: "held"}}},
			Findings:  []db.OverviewFinding{{ID: store.run.JobID, MonitorID: store.m.ID, Revision: 2}},
			Approvals: []db.OverviewApproval{{ID: store.run.JobID, Kind: "monitor", MonitorID: store.m.ID, Revision: 2}},
			Jobs:      []db.OverviewJob{{ID: store.run.JobID, MonitorID: store.m.ID, Revision: 2, State: "queued"}}, Backlog: 1}}
		srv.restrictMonitorActivity(t.Context(), user, &view)
		b, _ := json.Marshal(view)
		return string(b)
	}
	if body := overview(); strings.Count(body, store.run.JobID) != 3 || !strings.Contains(body, "collectionStatus") {
		t.Fatal("missing authorized activity", body)
	}
	allowed = false
	if body := overview(); strings.Contains(body, store.run.JobID) || strings.Contains(body, "collectionStatus") || !strings.Contains(body, `"backlog":0`) {
		t.Fatal("revoked activity", body)
	}
	private(request(user, "GET", path, "", 200))
	if store.m.State != "suspended" {
		t.Error("revocation did not suspend active monitor")
	}
	request(user, "GET", run, "", 404)
	private(request(user, "GET", finding, "", 404))
	private(request(user, "POST", path+"/disable", `{"revision":3}`, 200))
}

package monitor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

func monitorDB(t *testing.T) *store.DB {
	t.Helper()
	raw := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if raw == "" && os.Getenv("KUBECENTER_TEST_REQUIRE_DATABASE") != "1" {
		t.Skip("requires test database")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || u.Query().Has("dbname") {
		t.Fatal("invalid test database")
	}
	admin, err := pgx.Connect(t.Context(), raw)
	if err != nil {
		t.Fatal("test database connection failed")
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := "monitor_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{name}.Sanitize()
	if _, err = admin.Exec(t.Context(), "CREATE DATABASE "+ident); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP DATABASE "+ident); err != nil {
			t.Error(err)
		}
	})
	u.Path, u.RawPath = "/"+name, ""
	db, err := store.New(t.Context(), u.String(), 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestAIMonitorAuthority(t *testing.T) {
	ctx := t.Context()
	db := monitorDB(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	owner := &auth.User{ID: "owner", SessionID: "browser-token-canary"}
	now := time.Now().UTC().Truncate(time.Microsecond)
	deadline := now.Add(time.Hour)
	c := contract.MonitorConfig{GrantID: uuid.NewString(), AssignmentID: uuid.NewString(), IdentityID: "oncall", Target: "apps/v1/deployments/dev/web/abc", Source: "alert", Severity: "critical", Unattended: true, Fields: []string{"metadata", "output"}, Budget: contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 256, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"}, CooldownSeconds: 60, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	groups := []string{"ops"}
	strict := false
	transfers := 0
	service := &MonitorService{Store: s, Authority: func(ctx context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
		u := &auth.User{ID: owner.ID, SessionID: "monitor:delegate", KubernetesGroups: groups}
		return u, contract.Decision{Allowed: true, Strict: strict, Level: 1, Scope: contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: "local", Generation: "v1", BindingID: "pin", AssignmentID: c.AssignmentID, PolicyRev: 1, AgentID: "custom", AgentRev: 1, RouteID: "org", RouteRev: 1, Model: "model", Profile: "balanced", Fields: c.Fields, Tools: []string{"metadata"}, MaxBytes: 65536, Targets: []string{c.Target}, Namespaces: []string{"dev"}, ExpiresAt: deadline}}, nil
	}, Send: func(context.Context, contract.Lease, contract.Monitor, contract.MonitorRun, func(context.Context) (*auth.User, contract.Decision, error)) (string, error) {
		transfers++
		return "summary", nil
	}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func() contract.Monitor {
		c.IdentityID = uuid.NewString()
		m, err := service.Create(ctx, owner, "local", c)
		must(err)
		if m.State != "draft" || m.Pin.SessionID == owner.SessionID {
			t.Fatal("unreviewed definition or browser authority")
		}
		m, err = service.Change(ctx, owner, "local", m.ID, Change{Revision: m.Revision, Action: "activate"})
		must(err)
		return m
	}
	m := create()
	invalid := c
	invalid.Source = "rollout"
	invalid.Target = "core/v1/pods/dev/web/abc"
	if _, err := service.Create(ctx, owner, "local", invalid); !errors.Is(err, contract.ErrInvalidJob) {
		t.Error("rollout preview accepted Pod", err)
	}
	e := Trigger{EventID: "one", Source: "alert", TargetUID: "abc", ObservedAt: now, RuleRevision: m.Revision, Origin: "alertmanager", Transition: "firing"}
	var job string
	for range 100 {
		id, err := service.Trigger(ctx, m.ID, e)
		must(err)
		if id == "" || job != "" && job != id {
			t.Fatal("event duplicated")
		}
		job = id
	}
	var jobs int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_jobs").Scan(&jobs))
	if jobs != 1 {
		t.Fatal(jobs)
	}
	run, err := s.MonitorRun(ctx, job)
	must(err)
	if run.Scope.SessionID != m.Pin.SessionID || run.Scope.SessionID == owner.SessionID {
		t.Fatal("unexpected session")
	}
	lease, err := s.Claim(ctx, "worker", "shared")
	must(err)
	groups = nil
	if service.Dispatch(ctx, lease) == nil || transfers != 0 {
		t.Fatal("sent after owner group revocation")
	}
	m, err = s.Monitor(ctx, m.ID)
	must(err)
	if m.State != "suspended" {
		t.Fatal(m.State)
	}
	groups = []string{"ops"}
	if _, err = service.Change(ctx, owner, "local", m.ID, Change{Revision: m.Revision, Action: "edit", Config: &c}); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("owner could clear suspension", err)
	}
	reviewed, err := service.Change(ctx, &auth.User{ID: "admin", Roles: []string{"admin"}}, "local", m.ID, Change{Revision: m.Revision, Action: "reassign", OwnerID: owner.ID, Config: &c})
	must(err)
	if reviewed.State != "draft" || reviewed.Revision != m.Revision+1 {
		t.Fatal("review did not require new activation")
	}
	if _, err = service.Trigger(ctx, reviewed.ID, e); err == nil {
		t.Fatal("draft accepted old event")
	}
	m = create()
	deadline = now.Add(-time.Minute)
	if _, err = service.Trigger(ctx, m.ID, e); err == nil {
		t.Fatal("expired delegate")
	}
	m, err = s.Monitor(ctx, m.ID)
	must(err)
	if m.State != "suspended" {
		t.Fatal(m.State)
	}
	deadline = now.Add(time.Hour)
	strict = true
	m = create()
	for _, bad := range []Trigger{func() Trigger { x := e; x.Origin = "monitor"; return x }(), func() Trigger { x := e; x.TargetUID = "other"; return x }(), func() Trigger { x := e; x.RuleRevision--; return x }()} {
		if _, err := service.Trigger(ctx, m.ID, bad); err == nil {
			t.Fatal("untrusted event")
		}
	}
	id, err := service.Trigger(ctx, m.ID, e)
	must(err)
	held, err := s.MonitorRun(ctx, id)
	must(err)
	if !held.Held || held.Approved || held.Status != "waiting" || transfers != 0 {
		t.Fatal("strict consent bypassed")
	}
	if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("held job runnable", err)
	}
	if service.Approve(ctx, &auth.User{ID: "other"}, "local", m.ID, id, m.Revision) == nil {
		t.Fatal("foreign approval")
	}
	must(service.Approve(ctx, owner, "local", m.ID, id, m.Revision))
	lease, err = s.Claim(ctx, "worker", "shared")
	must(err)
	must(service.Dispatch(ctx, lease))
	if transfers != 1 || service.Dispatch(ctx, lease) == nil || transfers != 1 {
		t.Fatal("replay")
	}
	if run, err := service.Run(ctx, owner, "local", m.ID, id); err != nil || run.Finding != "summary" {
		t.Fatal("missing owner finding", err)
	}
	live := service.Authority
	service.Authority = func(ctx context.Context, snapshot contract.Monitor) (*auth.User, contract.Decision, error) {
		u, d, err := live(ctx, snapshot)
		snapshot.OwnerID, snapshot.State = "replacement", "draft"
		snapshot.Revision++
		must(s.PutMonitor(ctx, snapshot))
		return u, d, err
	}
	if run, err := service.Run(ctx, owner, "local", m.ID, id); !errors.Is(err, contract.ErrNoJob) || run.Finding != "" {
		t.Fatal("former owner read finding across reassignment", err)
	}
}

func TestMonitorTransitions(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	m := contract.Monitor{Revision: 1, Config: contract.MonitorConfig{Target: "apps/v1/deployments/dev/web/abc", QueueSeconds: 60}}
	for _, tc := range []struct{ source, origin, transition string }{
		{"alert", "alertmanager", "firing"}, {"rollout", "controller", "failed"}, {"diagnostic", "diagnostics", "degraded"},
	} {
		m.Config.Source = tc.source
		e := Trigger{EventID: "event-1", Source: tc.source, Origin: tc.origin, Transition: tc.transition, TargetUID: "abc", ObservedAt: now, RuleRevision: 1}
		if !matches(m, e, now) || matches(m, e, now.Add(-time.Second)) || matches(m, e, now.Add(time.Minute)) {
			t.Fatal("transition time boundary", tc)
		}
		e.Transition = "healthy"
		if matches(m, e, now) {
			t.Fatal("unrecognized transition", tc)
		}
	}
	m.Config.Maintenance = []contract.MaintenanceWindow{{Start: 1380, End: 60}}
	for _, h := range []int{22, 23, 24, 25} {
		if quiet(m.Config, now.Add(time.Duration(h-12)*time.Hour)) != (h == 23 || h == 24) {
			t.Fatal("UTC maintenance boundary", h)
		}
	}
}

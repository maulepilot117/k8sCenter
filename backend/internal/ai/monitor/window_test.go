package monitor

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestAIMonitorBounds(t *testing.T) {
	ctx := t.Context()
	db := monitorDB(t)
	repo := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	now := time.Now().UTC().Truncate(time.Minute)
	limit := contract.CollectionRule{Mode: "continuous", IntervalSeconds: 60, WindowSeconds: 60, MaxLines: 64, MaxBytes: 4096, SampleEvery: 1, MaxSeconds: 5}
	target := "core/v1/pods/dev/web/uid"
	c := contract.MonitorConfig{IdentityID: "log-watch", GrantID: uuid.NewString(), Target: target, Fields: []string{"logs", "output"}, Source: "continuous", Collection: &limit, Severity: "warning",
		Budget:      contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 512, InputKnown: true, OutputTokens: 256, OutputKnown: true, CostMicros: 1000, CostKnown: true, Currency: "USD"},
		Maintenance: []contract.MaintenanceWindow{}, QueueSeconds: 300, CooldownSeconds: 1, Audience: "owner", Destinations: []string{"inbox"}}
	user := &auth.User{ID: "owner", SessionID: "monitor:delegation", KubernetesGroups: []string{"ops"}}
	svc := &MonitorService{Store: repo, Authority: func(_ context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
		return user, contract.Decision{Allowed: true, Level: 1, Strict: true, Scope: contract.Scope{
			ActorID: user.ID, SessionID: user.SessionID, ClusterID: "local", BindingID: "pin", Generation: "gen", RouteID: "route", RouteRev: 1, PolicyRev: 1, AgentID: "custom", AgentRev: 1,
			Profile: "balanced", Model: "model", Targets: []string{target}, Namespaces: []string{"dev"}, Fields: c.Fields, Tools: []string{"logs"}, MaxBytes: c.Budget.Bytes, ExpiresAt: now.Add(time.Hour)}}, nil
	}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	m, err := svc.Create(ctx, user, "local", c)
	must(err)
	m, err = svc.Change(ctx, user, "local", m.ID, Change{Revision: m.Revision, Action: "activate"})
	must(err)
	// Simulate a restart after two days. Only the newest closed UTC window is eligible.
	_, err = db.Pool.Exec(ctx, "UPDATE ai_monitor_windows SET activated_at=$2,next_at=$2 WHERE monitor_id=$1", m.ID, now.Add(-48*time.Hour))
	must(err)
	reads := 0
	var paused atomic.Bool
	read := func(ctx context.Context, m contract.Monitor, d contract.Decision, start, end time.Time) (contract.CollectionResult, error) {
		reads++
		if reads == 2 {
			paused.Store(true)
			<-ctx.Done()
			return contract.CollectionResult{}, ctx.Err()
		}
		if !end.Equal(now) || !start.Equal(now.Add(-time.Minute)) {
			t.Fatal("replayed old window", start, end)
		}
		line := start.Add(time.Second).Format(time.RFC3339Nano) + " ERROR private-canary\n"
		summary, err := native.SummarizeLogs([]byte(strings.Repeat(line, 5000)), limit, start, end)
		if err != nil || summary.Lines != 1 || summary.Errors != 1 || summary.Bytes > limit.MaxBytes || !summary.Truncated {
			t.Fatalf("invalid summary %+v: %v", summary, err)
		}
		return contract.CollectionResult{Logs: &summary}, nil
	}
	fresh := func() *Scheduler { return &Scheduler{Service: svc, Store: repo, Read: read, Paused: paused.Load} }
	must(fresh().Tick(ctx, now))
	must(fresh().Tick(ctx, now))
	if reads != 1 {
		t.Fatal("duplicate collection after restart", reads)
	}
	ids, err := repo.MonitorRunIDs(ctx, m.ID, m.Revision)
	must(err)
	if len(ids) != 1 {
		t.Fatal("jobs", ids)
	}
	r, err := repo.MonitorRun(ctx, ids[0])
	must(err)
	if !r.Held || r.Approved || r.Status != "waiting" || strings.Contains(r.Prompt, "private-canary") || r.Collection == nil || r.Collection.Logs.Errors != 1 {
		t.Fatal("unsafe retained run")
	}
	if _, err := svc.Trigger(ctx, m.ID, Trigger{Source: "continuous", TargetUID: "uid", EventID: "forged", ObservedAt: now, RuleRevision: m.Revision}); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("manual trigger for collection", err)
	}
	if err := fresh().Tick(ctx, now.Add(time.Minute)); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	paused.Store(false)
	must(fresh().Tick(ctx, now.Add(time.Minute)))
	if reads != 2 {
		t.Fatal("paused window replayed")
	}
	m.Config.Maintenance = []contract.MaintenanceWindow{{Start: 0, End: 1440}}
	m.Revision++
	must(repo.PutMonitor(ctx, m))
	must(fresh().Tick(ctx, now.Add(3*time.Minute)))
	if reads != 2 {
		t.Fatal("read during maintenance")
	}
	var jobs, incidents, writes int
	must(db.Pool.QueryRow(ctx, "SELECT count(*),count(incident_id),(SELECT count(*) FROM ai_plans) FROM ai_monitor_runs").Scan(&jobs, &incidents, &writes))
	if jobs != 1 || incidents != 0 || writes != 0 {
		t.Fatalf("jobs %d, incidents %d, plans %d", jobs, incidents, writes)
	}
	m.Config.Maintenance = []contract.MaintenanceWindow{}
	m.Revision++
	must(repo.PutMonitor(ctx, m))
	authz := svc.Authority
	svc.Authority = func(ctx context.Context, snapshot contract.Monitor) (*auth.User, contract.Decision, error) {
		u, d, err := authz(ctx, snapshot)
		snapshot.State = "disabled"
		snapshot.Revision++
		must(repo.PutMonitor(ctx, snapshot))
		return u, d, err
	}
	if err := fresh().Tick(ctx, now.Add(5*time.Minute)); !errors.Is(err, contract.ErrConflict) || reads != 2 {
		t.Fatal("read after disable during authorization", reads, err)
	}
}

func TestMaintenanceGap(t *testing.T) {
	c := contract.MonitorConfig{Collection: &contract.CollectionRule{Mode: "continuous", MaxSeconds: 10}, Maintenance: []contract.MaintenanceWindow{{Start: 721, End: 722}}}
	noon := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if windowSuppressed(c, noon.Add(-time.Minute), noon) ||
		!windowSuppressed(c, noon.Add(-time.Minute), noon.Add(125*time.Second)) ||
		!windowSuppressed(c, noon, noon.Add(55*time.Second)) ||
		windowSuppressed(c, noon.Add(2*time.Minute), noon.Add(3*time.Minute)) {
		t.Fatal("query crossed maintenance or skipped an open window")
	}
}

func TestAICollectionEligibility(t *testing.T) {
	for _, tc := range []struct {
		json string
		want bool
	}{
		{`{"status":{"replicas":3,"readyReplicas":2}}`, true},
		{`{"status":{"replicas":3,"readyReplicas":3}}`, false},
		{`{"status":{"replicas":3}}`, true},
	} {
		c, err := readStatus([]byte(tc.json))
		if err != nil || deliveryEligible(&c) != tc.want {
			t.Fatal("deployment predicate", err)
		}
	}
	if _, err := readStatus([]byte(`{"status":{}}`)); err == nil {
		t.Fatal("missing deployment status treated as healthy")
	}
	for _, n := range []int{0, 1} {
		c := contract.CollectionResult{Logs: &contract.WindowSummary{Lines: 1, Errors: n}}
		if deliveryEligible(&c) != (n > 0) {
			t.Fatal("log predicate")
		}
	}
}

package monitor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestAIGlobalPause(t *testing.T) {
	ctx := t.Context()
	s := store.NewAIStore(monitorDB(t), "local", strings.Repeat("k", 32))
	schedule := ai.NewScheduler(s, ai.DefaultPressurePolicy())
	pause := ai.NewPauseController(ctx, s, schedule)
	c := contract.MonitorConfig{GrantID: uuid.NewString(), AssignmentID: uuid.NewString(), IdentityID: uuid.NewString(), Target: "apps/v1/deployments/dev/web/abc", Source: "alert", Severity: "critical", Unattended: true, Fields: []string{"metadata", "output"},
		Budget:          contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 256, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
		CooldownSeconds: 1, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	u := &auth.User{ID: "owner", SessionID: "monitor:delegate"}
	pin := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: "local", Generation: "v1", BindingID: "pin", AssignmentID: c.AssignmentID, PolicyRev: 1, AgentID: "custom", AgentRev: 1, RouteID: "org", RouteRev: 1, Model: "model", Profile: "balanced", Fields: c.Fields, Tools: []string{"metadata"}, MaxBytes: 65536, Targets: []string{c.Target}, Namespaces: []string{"dev"}, ExpiresAt: time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)}
	svc := &MonitorService{Store: s, Pause: pause, Authority: func(context.Context, contract.Monitor) (*auth.User, contract.Decision, error) {
		return u, contract.Decision{Allowed: true, Level: 1, Scope: pin}, nil
	}}
	m := contract.Monitor{ID: uuid.NewString(), OwnerID: u.ID, ClusterID: "local", State: "active", Revision: 1, Pin: pin, Config: c}
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	e := Trigger{EventID: "one", Source: "alert", TargetUID: "abc", ObservedAt: time.Now(), RuleRevision: 1, Origin: "alertmanager", Transition: "firing"}
	job, err := svc.Trigger(ctx, m.ID, e)
	if err != nil || job == "" {
		t.Fatal(job, err)
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil {
		t.Fatal(err)
	}
	work, stop, err := pause.Work(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	started := make(chan struct{})
	done := make(chan error, 1)
	svc.Send = func(ctx context.Context, _ contract.Lease, _ contract.Monitor, _ contract.MonitorRun, _ func(context.Context) (*auth.User, contract.Decision, error)) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	go func() { done <- svc.Dispatch(work, l) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("no provider dispatch", err)
	case <-time.After(5 * time.Second):
		t.Fatal("provider dispatch timeout")
	}
	// Hold every event between authorization and admission. They all
	// pass the process gate before pause and must hit the durable fence.
	const burst = 24
	var wg sync.WaitGroup
	entered := make(chan struct{}, burst)
	release := make(chan struct{})
	authorize := svc.Authority
	svc.Authority = func(ctx context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, contract.Decision{}, ctx.Err()
		}
		return authorize(ctx, m)
	}
	for range burst {
		wg.Go(func() {
			event := e
			event.EventID = uuid.NewString()
			if _, err := svc.Trigger(ctx, m.ID, event); !errors.Is(err, contract.ErrDispatchDenied) {
				t.Error("admitted an in-flight alert during pause", err)
			}
		})
	}
	timeout := time.After(10 * time.Second)
	for range burst {
		select {
		case <-entered:
		case <-timeout:
			close(release)
			wg.Wait()
			t.Fatal("alerts failed to reach authorization")
		}
	}
	_, err = pause.Set(ctx, "admin", "local", true)
	close(release)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("dispatch succeeded after pause")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not stop")
	}
	if work.Err() == nil || s.CheckLease(ctx, l) == nil {
		t.Fatal("live worker after pause")
	}
	if r, err := s.MonitorRun(ctx, job); err != nil || r.Status != "canceled" {
		t.Fatal(r.Status, err)
	}
	if _, err := svc.Trigger(ctx, m.ID, e); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("accepted event", err)
	}
	if _, err := s.Claim(ctx, "worker", "shared"); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("claimed after pause", err)
	}
	if !ai.NewPauseController(ctx, s, ai.NewScheduler(s, ai.DefaultPressurePolicy())).Paused() {
		t.Fatal("restart lost pause")
	}
	if _, err := pause.Set(ctx, "admin", "local", false); err != nil || pause.Paused() || !schedule.Pressure().Paused {
		t.Fatal("resume bypassed pressure recovery", err)
	}
}

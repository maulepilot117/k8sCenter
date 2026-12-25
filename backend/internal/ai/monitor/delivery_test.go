package monitor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

type fakeIncidentStore struct{ count int }

func TestAIMonitorIncidentDispatch(t *testing.T) {
	ctx := t.Context()
	db := monitorDB(t)
	repo := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	u := &auth.User{ID: "owner", Provider: "local", KubernetesUsername: "alice", SessionID: "monitor:delegate"}
	c := contract.MonitorConfig{
		GrantID: uuid.NewString(), IdentityID: "oncall", Target: "apps/v1/deployments/dev/web/abc",
		Source: "alert", Severity: "critical", Unattended: true, Fields: []string{"metadata", "output"},
		Budget: contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true,
			OutputTokens: 256, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
		CooldownSeconds: 60, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{},
		Audience: "owner", Destinations: []string{"inbox"}, Delivery: contract.DeliveryRule{Incident: true},
	}
	scope := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: "local", Generation: "v1", BindingID: "pin",
		PolicyRev: 1, AgentID: "custom", AgentRev: 1, RouteID: "org", RouteRev: 1, Model: "model", Profile: "balanced",
		Fields: c.Fields, Tools: []string{"metadata"}, MaxBytes: 65536, Targets: []string{c.Target}, Namespaces: []string{"dev"},
		ExpiresAt: time.Now().Add(time.Hour)}
	service := &MonitorService{Store: repo, Deliver: NewDelivery(repo, nil, 30),
		Authority: func(context.Context, contract.Monitor) (*auth.User, contract.Decision, error) {
			return u, contract.Decision{Allowed: true, Level: 1, Scope: scope}, nil
		},
		Send: func(context.Context, contract.Lease, contract.Monitor, contract.MonitorRun, func(context.Context) (*auth.User, contract.Decision, error)) (string, error) {
			return "private provider output", nil
		},
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	m, err := service.Create(ctx, u, "local", c)
	must(err)
	m, err = service.Change(ctx, u, "local", m.ID, Change{Revision: m.Revision, Action: "activate"})
	must(err)
	event := Trigger{EventID: "private-event", Source: "alert", TargetUID: "abc", ObservedAt: time.Now(), RuleRevision: m.Revision, Origin: "alertmanager", Transition: "firing"}
	job, err := service.Trigger(ctx, m.ID, event)
	must(err)
	lease, err := repo.Claim(ctx, "worker", "shared")
	must(err)
	must(service.Dispatch(ctx, lease))
	var count int
	must(db.Pool.QueryRow(ctx, `SELECT count(*) FROM incidents i JOIN ai_monitor_runs r ON r.incident_id=i.id
		WHERE r.job_id=$1 AND i.owner_id=$2 AND i.title='Monitor incident' AND i.summary='' AND i.evidence_count=0`, job, u.ID).Scan(&count))
	if count != 1 {
		t.Fatal("missing owner-only incident")
	}
}

func (s *fakeIncidentStore) CreateMonitorIncident(context.Context, contract.Monitor, string, int) (uuid.UUID, error) {
	s.count++
	return uuid.New(), nil
}

func TestAIMonitorDelivery(t *testing.T) {
	ctx := t.Context()
	store := &fakeIncidentStore{}
	deliver := NewDelivery(store, nil, 30)
	m := contract.Monitor{ID: uuid.NewString(), OwnerID: "owner", ClusterID: "local", Revision: 1, State: "active", Config: contract.MonitorConfig{Audience: "owner"}}
	scope := contract.Scope{ActorID: m.OwnerID, ClusterID: "local"}
	r := contract.MonitorRun{MonitorID: m.ID, JobID: uuid.NewString(), Revision: m.Revision, Scope: scope}
	authorized := true
	check := func(context.Context) (*auth.User, contract.Decision, error) {
		return &auth.User{ID: m.OwnerID, Provider: "local", KubernetesUsername: "alice"}, contract.Decision{Allowed: authorized, Level: 1, Scope: scope}, nil
	}
	if err := deliver(ctx, m, r, check); err != nil || store.count != 0 {
		t.Fatalf("implicit delivery %v", err)
	}
	m.Config.Delivery.Incident = true
	remote := m
	remote.ClusterID = "remote"
	if deliver(ctx, remote, r, check) == nil || store.count != 0 {
		t.Fatal("remote capture allowed")
	}
	unauthorized := m
	unauthorized.Config.Delivery.ChannelID = uuid.NewString()
	unauthorized.Config.Delivery.RecipientID = "other"
	if deliver(ctx, unauthorized, r, check) == nil || store.count != 0 {
		t.Fatal("unapproved audience")
	}
	authorized = false
	if deliver(ctx, m, r, check) == nil || store.count != 0 {
		t.Fatal("revoked owner")
	}
	authorized = true
	if err := deliver(ctx, m, r, check); err != nil || store.count != 1 {
		t.Fatalf("owner-only incident %v", err)
	}
	m.Config.Delivery.ChannelID = uuid.NewString()
	m.Config.Delivery.RecipientID = m.OwnerID
	checks := 0
	revoke := func(ctx context.Context) (*auth.User, contract.Decision, error) {
		checks++
		authorized = checks == 1
		return check(ctx)
	}
	if err := deliver(ctx, m, r, revoke); err != contract.ErrDispatchDenied || checks != 2 || store.count != 2 {
		t.Fatalf("revocation before push: %v, checks %d, incidents %d", err, checks, store.count)
	}
}

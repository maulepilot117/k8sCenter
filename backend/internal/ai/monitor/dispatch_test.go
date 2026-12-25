package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
)

type monitorDispatchFixture struct{ *monitorFixture }

func (monitorDispatchFixture) TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error) {
	return &k8s.TargetSchema{ClusterID: "local", Generation: "local"}, nil
}

type monitorTransfer struct {
	body   string
	before func()
	sends  int
	text   []string
}

func (p *monitorTransfer) BindCloud(context.Context, contract.Scope, ai.Route, ai.CloudIdentity) (ai.CloudBinding, error) {
	if p.before != nil {
		p.before()
	}
	return ai.CloudBinding{Provider: p, Credential: []byte("synthetic")}, nil
}

func (p *monitorTransfer) RoundTrip(req *http.Request) (*http.Response, error) {
	p.sends++
	defer req.Body.Close()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	p.body = string(body)
	var response strings.Builder
	for _, text := range p.text {
		encoded, _ := json.Marshal(text)
		fmt.Fprintf(&response, `data: {"candidates":[{"content":{"parts":[{"text":%s}]}}]}`+"\n\n", encoded)
	}
	response.WriteString(`data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\n")
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response.String()))}, nil
}

// Use the real queue, grants, approvals, dispatcher, budgets and projection.
// Only Kubernetes, the owner lookup, agent catalog and provider are simulated.
func TestAIMonitorDispatch(t *testing.T) {
	for _, source := range []string{"alert", "scheduled"} {
		t.Run(source, func(t *testing.T) { testMonitorDispatch(t, source) })
	}
}

func testMonitorDispatch(t *testing.T, source string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := monitorDB(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	p, err := s.Policies(ctx, "local")
	must(err)
	conn, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "gemini", Endpoint: "https://generativelanguage.googleapis.com"}, []byte("test"))
	must(err)
	now := time.Now().UTC()
	must(store.ImportAIModel(ctx, db.Pool, store.AIModelReport{ConnectionID: conn.ID, ConnectionRevision: 1, Kind: conn.Kind,
		Model: "model", Streaming: new(true), ContextLimit: new(int64(4096)), ObservedAt: now}))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: "owner", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Calls: 10, Bytes: 65536, Tokens: 65536}))
	c := contract.MonitorConfig{IdentityID: "review", GrantID: uuid.NewString(), Source: "alert", Severity: "warning", Fields: []string{"metadata", "output"},
		Target: "apps/v1/deployments/prod/web/u", Unattended: true, Budget: contract.Usage{Bytes: 4096, BytesKnown: true, InputTokens: 512,
			InputKnown: true, OutputTokens: 128, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
		QueueSeconds: 120, CooldownSeconds: 1, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	f := &monitorFixture{t: t}
	f.agent = contract.AgentRevision{ID: uuid.NewString(), Revision: 1, ActiveRev: 1, State: "published", Config: contract.AgentConfig{
		Name: "Monitor", Description: "Inspect metadata", Instructions: "Never include this text", ClusterID: "local", BindingID: p.BindingID,
		RouteID: conn.ID, RouteRev: 1, Model: "model", Profile: "restricted", Groups: []string{"ops"}, Namespaces: []string{"prod"},
		Fields: c.Fields, Tools: []contract.ToolRef{{ID: "metadata", Version: 1}}, MaxLevel: 1, MaxCalls: 1, MaxSeconds: 60, MaxBytes: 8192,
	}}
	rule := contract.Policy{Effect: "allow", Groups: []string{"ops"}, Namespaces: []string{"prod"}, Targets: []string{c.Target, "apps/v1/deployments/prod/unrelated/u"},
		Fields: c.Fields, Tools: []string{"metadata"}, Profile: "restricted", ExpiresAt: now.Add(time.Hour)}
	if source == "scheduled" {
		c.Source, c.Fields = source, []string{"output", "status"}
		c.Collection = &contract.CollectionRule{Mode: source, IntervalSeconds: 60, MaxSeconds: 10}
		rule.Fields, rule.Tools, rule.Profile = c.Fields, []string{"deployment-status"}, "balanced"
		f.agent.Config.Fields, f.agent.Config.Profile = c.Fields, rule.Profile
		f.agent.Config.Tools = []contract.ToolRef{{ID: "deployment-status", Version: 1}}
	}
	p.Grants = []contract.ExportGrant{{ID: c.GrantID, RouteID: conn.ID, RouteRev: 1, AgentID: f.agent.ID, AgentRev: 1, Model: "model", Rules: []contract.Policy{rule}}}
	must(s.PutPolicies(ctx, "admin", p))
	a := monitorApproval{ID: c.IdentityID, OwnerID: "owner", OwnerUsername: "alice", ClusterID: "local", Generation: "local", BindingID: p.BindingID,
		GrantID: c.GrantID, RouteID: conn.ID, RouteRev: 1, Source: c.Source, Collection: c.Collection, Target: c.Target, Unattended: true, Budget: c.Budget, ExpiresAt: now.Add(time.Hour)}
	path := filepath.Join(t.TempDir(), "approval.json")
	owner := &auth.User{ID: "owner", Provider: "local", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}}
	service := &ai.Service{Store: s, Clients: monitorDispatchFixture{f}, Router: &ai.Router{Policies: s, Store: s, Destinations: &ai.DestinationPolicy{}},
		Agents: &ai.Registry{Store: f, Tools: ai.NativeTools()}}
	authority := NewAuthority(service, path, func(context.Context, string, string) (*auth.User, error) { return owner, nil })
	for _, tc := range []struct {
		name string
		text []string
		want string
	}{
		{"reviewed", []string{"Check the deployment."}, "Check the deployment."},
		{"unattended", []string{"Inspect status."}, "Inspect status."},
		{"duplicate", []string{"Inspect status."}, "Inspect status."},
		{"withdrawn", nil, ""},
		{"oversize", []string{strings.Repeat("x", 8193)}, ""},
		{"sensitive", []string{"Authorization: Bea", "rer sentinel-do-not-send"}, ""},
		{"revoked", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.ID = tc.name
			cfg := c
			cfg.IdentityID = a.ID
			cfg.Unattended = tc.name != "reviewed"
			expected := Prompt(contract.Monitor{Config: cfg})
			if cfg.Collection != nil {
				expected += " Replicas 4, ready 2."
			}
			f.delegate = "kubecenter-monitor:" + tc.name
			data, err := json.Marshal([]monitorApproval{a})
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			transfer := &monitorTransfer{text: tc.text}
			reads := 0
			if tc.name == "withdrawn" {
				// After binding, the authority reads the owner UID first.
				// Withdraw during the dispatcher's independent eligibility read.
				transfer.before = func() {
					f.onOwnerRead = func() {
						reads++
						if reads == 2 {
							if err := os.Remove(path); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				defer func() { f.onOwnerRead = nil }()
			}
			if tc.name == "revoked" {
				transfer.before = func() { f.denied = f.delegate }
			}
			send := NewDispatch(service, s, func(route ai.Route, decision contract.Decision, req contract.Request, max contract.Usage, model ai.Model) (ai.PreparedTransfer, error) {
				want := contract.Message{Role: "user", Content: expected}
				if max != c.Budget || req.MaxOutputTokens != c.Budget.OutputTokens || len(req.Tools)+len(req.ResponseSchema) != 0 ||
					!slices.Equal(req.Messages, []contract.Message{want}) || !slices.Equal(req.EvidenceIDs, []string{"monitor-event"}) {
					t.Fatal("unexpected outbound request")
				}
				return provider.PrepareTransfer(provider.Dependencies{Binder: transfer, Route: route, Decision: decision, Maximum: max, Model: model, Timeout: time.Minute}, req, "investigation")
			})
			mgr := &MonitorService{Store: s, Authority: authority, Send: send}
			m, err := mgr.Create(ctx, owner, "local", cfg)
			if err != nil {
				t.Fatal("create", err)
			}
			m, err = mgr.Change(ctx, owner, "local", m.ID, Change{Revision: m.Revision, Action: "activate"})
			if err != nil {
				t.Fatal("activate", err)
			}
			var id string
			if cfg.Collection == nil {
				id, err = mgr.Trigger(ctx, m.ID, Trigger{EventID: "canary", Source: "alert", TargetUID: "u", ObservedAt: now, RuleRevision: m.Revision, Origin: "alertmanager", Transition: "firing"})
			} else {
				if _, err := db.Pool.Exec(ctx, "UPDATE ai_monitor_windows SET activated_at=$2,next_at=$2 WHERE monitor_id=$1", m.ID, now.Add(-time.Hour)); err != nil {
					t.Fatal(err)
				}
				scheduler := Scheduler{Service: mgr, Store: s, Paused: func() bool { return false },
					Read: func(context.Context, contract.Monitor, contract.Decision, time.Time, time.Time) (contract.CollectionResult, error) {
						return readStatus([]byte(`{"status":{"replicas":4,"readyReplicas":2}}`))
					}}
				if err := scheduler.Tick(ctx, time.Now()); err != nil {
					t.Fatal(err)
				}
				ids, err := s.MonitorRunIDs(ctx, m.ID, m.Revision)
				if err != nil || len(ids) != 1 {
					t.Fatalf("scheduled jobs %v: %v", ids, err)
				}
				id = ids[0]
			}
			if err != nil {
				t.Fatal("trigger", err)
			}
			if !cfg.Unattended {
				if err := mgr.Approve(ctx, owner, "local", m.ID, id, m.Revision); err != nil {
					t.Fatal("approve", err)
				}
			}
			lease, err := s.Claim(ctx, "worker", "shared")
			if err != nil || lease.JobID != id {
				t.Fatal("claim", err)
			}
			if tc.name == "duplicate" {
				// Interleave the duplicate while the first call has a reserved attempt.
				transfer.before = func() {
					transfer.before = nil
					if err := mgr.Dispatch(ctx, lease); !errors.Is(err, contract.ErrLeaseLost) {
						t.Errorf("duplicate dispatch: %v", err)
					}
				}
			}
			err = mgr.Dispatch(ctx, lease)
			wantSends := 1
			if tc.name == "revoked" || tc.name == "withdrawn" {
				wantSends = 0
			}
			if (err == nil) != (tc.want != "") || transfer.sends != wantSends || tc.name == "revoked" && f.denied == "" || tc.name == "withdrawn" && reads < 2 {
				t.Fatalf("transfers %d, dispatch %v", transfer.sends, err)
			}
			if transfer.sends == 1 {
				want := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%q}]}],"generationConfig":{"maxOutputTokens":128}}`, expected)
				if transfer.body != want {
					t.Fatal("unexpected provider payload")
				}
			}
			run, err := s.MonitorRun(ctx, id)
			if err != nil || run.Finding != tc.want || (run.Status == "completed") != (tc.want != "") {
				t.Fatalf("unexpected monitor finding or status %s: %v", run.Status, err)
			}
		})
	}
}

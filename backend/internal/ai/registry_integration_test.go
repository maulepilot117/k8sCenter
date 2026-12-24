package ai_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestAIAgentPublication(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	route, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("synthetic"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	u := &auth.User{ID: "admin", Roles: []string{"admin"}, Provider: "local", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, SessionID: uuid.NewString()}
	a := contract.AgentRevision{ID: uuid.NewString(), Revision: 1, OperationID: uuid.NewString(), Config: contract.AgentConfig{
		Name: "Payments", Description: "Review", Instructions: "Explain status", ClusterID: "local", BindingID: p.BindingID, Namespaces: []string{"dev"}, Groups: []string{"ops"}, RouteID: route.ID, RouteRev: route.Revision, Model: "review", Fields: []string{"status"}, Profile: "balanced", MaxLevel: 1, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 4096, Tools: []contract.ToolRef{{ID: "deployment-status", Version: 1}}}}
	rule := contract.Policy{Effect: "allow", Groups: a.Config.Groups, Profile: a.Config.Profile, Namespaces: a.Config.Namespaces, Targets: []string{"apps/v1/deployments/dev/web/uid"}, Fields: a.Config.Fields, Tools: []string{"deployment-status"}, ExpiresAt: time.Now().Add(time.Hour)}
	p.Grants = []contract.ExportGrant{{ID: uuid.NewString(), RouteID: route.ID, RouteRev: route.Revision, AgentID: a.ID, AgentRev: 1, Model: a.Config.Model, Rules: []contract.Policy{rule}}}
	must(s.PutPolicies(ctx, u.ID, p))
	obj := &unstructured.Unstructured{Object: map[string]any{"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"name": "web", "namespace": "dev", "uid": "uid"}}}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	svc := &ai.Service{Store: s, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}, Clients: transferCluster{dyn: dyn}}
	reg := &ai.Registry{Store: s, ActorID: u.ID, Tools: ai.NativeTools(), Validate: svc.ValidateAgentPublication}
	svc.Agents = reg
	if _, err = reg.Publish(ctx, a, 0); !errors.Is(err, contract.ErrInvalidAgent) {
		t.Fatalf("missing capability snapshot: %v", err)
	}
	report := store.AIModelReport{ConnectionID: route.ID, ConnectionRevision: route.Revision, Kind: route.Kind, Model: a.Config.Model, Streaming: new(true), ContextLimit: new(int64(8192)), ObservedAt: time.Now().UTC().Add(-time.Hour)}
	wrong := report
	wrong.ConnectionRevision++
	if err = store.ImportAIModel(ctx, db.Pool, wrong); err == nil {
		t.Fatal("accepted stale connection")
	}
	wrong = report
	wrong.Kind = "openai"
	if err = store.ImportAIModel(ctx, db.Pool, wrong); err == nil {
		t.Fatal("accepted wrong provider kind")
	}
	must(store.ImportAIModel(ctx, db.Pool, report))
	if _, err = reg.Publish(ctx, a, 0); !errors.Is(err, contract.ErrInvalidAgent) {
		t.Fatalf("unknown tools: %v", err)
	}
	stale := report
	report.ObservedAt = report.ObservedAt.Add(time.Minute)
	report.Tools = new(true)
	must(store.ImportAIModel(ctx, db.Pool, report))
	if err = store.ImportAIModel(ctx, db.Pool, stale); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("old observation overwrote new", err)
	}
	var auditCount int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_audit_events WHERE action='agent.model.import' AND model LIKE 'sha256:%'").Scan(&auditCount))
	if auditCount != 4 {
		t.Fatal("expected atomic audit pairs", auditCount)
	}
	_, err = svc.TestAgent(ctx, u, a, false)
	must(err)
	denied := *u
	denied.KubernetesGroups = nil
	if _, err = svc.TestAgent(ctx, &denied, a, true); !errors.Is(err, contract.ErrDispatchDenied) || len(dyn.Actions()) != 0 {
		t.Fatal("tester bypassed audience or synthetic test reached cluster", err)
	}
	preview, err := svc.TestAgent(ctx, u, a, true)
	must(err)
	if preview.Level != 1 || preview.CheckedTargets != 1 || len(dyn.Actions()) != 1 || dyn.Actions()[0].GetVerb() != "get" {
		t.Fatal("expected one authorized read", preview)
	}
	// Commit a capability change in the gap between validation and activation.
	racing := *reg
	racing.Validate = func(ctx context.Context, candidate ai.AgentRevision) (contract.Scope, error) {
		q, err := svc.ValidateAgentPublication(ctx, candidate)
		must(err)
		report.Tools = new(false)
		report.ObservedAt = report.ObservedAt.Add(time.Minute)
		must(store.ImportAIModel(ctx, db.Pool, report))
		return q, nil
	}
	if _, err = racing.Publish(ctx, a, 0); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("activated after model downgrade", err)
	}
	if _, err = s.Agent(ctx, a.ID, 0); !errors.Is(err, contract.ErrAgentNotFound) {
		t.Fatal("failed publication wrote a revision", err)
	}
	report.Tools = new(true)
	report.ObservedAt = report.ObservedAt.Add(time.Minute)
	must(store.ImportAIModel(ctx, db.Pool, report))
	published, err := reg.Publish(ctx, a, 0)
	must(err)
	if published.PublisherID != u.ID || published.ActiveRev != 1 {
		t.Fatal(published)
	}
	report.Tools = new(false)
	report.ObservedAt = report.ObservedAt.Add(time.Minute)
	must(store.ImportAIModel(ctx, db.Pool, report))
	if d, _ := svc.Eligible(ctx, u, "local", p.Grants[0].ID, ""); d.Allowed {
		t.Fatal("downgraded model allowed")
	}
	report.Tools = new(true)
	report.ObservedAt = report.ObservedAt.Add(time.Minute)
	must(store.ImportAIModel(ctx, db.Pool, report))
	_, err = reg.Disable(ctx, ai.AgentRevision{ID: a.ID, OperationID: uuid.NewString()}, 1)
	must(err)
	if _, err = reg.Pinned(ctx, a.ID, 1); err == nil {
		t.Fatal("disabled pin allowed")
	}
	rollback := ai.AgentRevision{ID: a.ID, OperationID: uuid.NewString(), SourceID: a.ID, SourceRev: 1}
	if _, err = reg.Rollback(ctx, rollback, 2); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("rollback inherited prior grant", err)
	}
	p, err = s.Policies(ctx, "local")
	must(err)
	p.Grants[0].AgentRev = 3
	must(s.PutPolicies(ctx, u.ID, p))
	racing.Validate = func(ctx context.Context, candidate ai.AgentRevision) (contract.Scope, error) {
		q, err := svc.ValidateAgentPublication(ctx, candidate)
		must(err)
		current, err := s.Policies(ctx, "local")
		must(err)
		current.Grants = nil
		must(s.PutPolicies(ctx, u.ID, current))
		return q, nil
	}
	if _, err = racing.Rollback(ctx, rollback, 2); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("rolled back after grant removal", err)
	}
	current, err := s.Policies(ctx, "local")
	must(err)
	current.Grants = p.Grants
	must(s.PutPolicies(ctx, u.ID, current))
	restored, err := reg.Rollback(ctx, rollback, 2)
	must(err)
	if restored.ActiveRev != 3 || restored.DisableEpoch != 1 {
		t.Fatal("rollback reused old approval", restored)
	}
	if _, err = reg.Pinned(ctx, a.ID, 1); err == nil {
		t.Fatal("rollback revived invalidated agent")
	}
}

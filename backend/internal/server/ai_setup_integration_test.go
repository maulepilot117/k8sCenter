package server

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
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// Like the dispatcher integration test, isolate global capacity and the local
// registration in a throwaway database. Only transport and Kubernetes are fake.
func modelChoiceDB(t *testing.T) *store.DB {
	t.Helper()
	raw := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if raw == "" {
		if os.Getenv("KUBECENTER_TEST_REQUIRE_DATABASE") == "1" {
			t.Fatal("test database required")
		}
		t.Skip("requires KUBECENTER_TEST_DATABASE_URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "postgresql" && u.Scheme != "postgres" || u.Query().Has("dbname") {
		t.Fatal("invalid database URL")
	}
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("cannot open test database")
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := "ai_setup_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+ident)
	must(err)
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if _, err := admin.Exec(stop, "DROP DATABASE "+ident); err != nil {
			t.Error(err)
		}
	})
	u.Path, u.RawPath = "/"+name, ""
	db, err := store.New(ctx, u.String(), 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	must(err)
	t.Cleanup(db.Close)
	return db
}

func TestAIProbeIntegration(t *testing.T) {
	ctx := t.Context()
	db := modelChoiceDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sql := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := sql.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "anthropic", Endpoint: "https://api.anthropic.com"}, []byte("secret-canary"))
	must(err)
	actor := &auth.User{ID: "admin", Username: "admin", SessionID: uuid.NewString(), KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, Roles: []string{"admin"}}
	svc, clients := aiFixture(t)
	deploy := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": "dev", "name": "web", "uid": "uid1"}}}
	clients.dyn = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deploy)
	svc.Store, svc.Audit = sql, sql
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return actor, time.Now().Add(time.Hour), nil
	}
	svc.Router = &ai.Router{Store: sql, Policies: sql, Destinations: &ai.DestinationPolicy{}}
	svc.Agents = &ai.Registry{Store: sql, Tools: ai.NativeTools()}
	transport := &setupProbeFixture{catalog: `{"data":[{"id":"m","max_input_tokens":200000,"max_tokens":8192}],"has_more":false}`}
	setup := modelSetup{svc: svc, binder: transport}
	req := aiVerifyModel{OperationID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, GrantID: uuid.NewString(), AssignmentID: uuid.NewString(), Model: "m"}
	run := func() (modelVerification, error) {
		return setup.verify(ctx, actor, &contract.AuditEntry{ClusterID: "local"}, req)
	}
	if _, err = run(); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("no grant", err)
	}
	policy, err := sql.Policies(ctx, "local")
	must(err)
	rule := contract.Policy{Effect: "allow", Strict: true, ActorIDs: []string{"admin"}, Profile: "restricted", Namespaces: []string{"dev"}, Targets: []string{"apps/v1/deployments/dev/web/uid1"}, Tools: []string{"deployment-status", "dependency-graph"}, Fields: []string{"prompt", "output", "instructions", "status", "graph"}, ExpiresAt: time.Now().Add(time.Hour)}
	policy.Grants = []contract.ExportGrant{{ID: req.GrantID, RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{{ID: req.AssignmentID, AgentID: "sre", AgentRev: 1, Model: "m"}}}}
	must(sql.PutPolicies(ctx, actor.ID, policy))
	if _, err = run(); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatal("no budget", err)
	}
	must(sql.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), BindingID: policy.BindingID, StartsAt: time.Now().Add(-time.Minute), EndsAt: time.Now().Add(time.Hour), Calls: 2, Tokens: 10000, Bytes: 2 << 20}))
	preview, err := run()
	must(err)
	if transport.gets != 0 || transport.paid != 0 || preview.Confirmation == "" {
		t.Fatal("preview sent provider traffic")
	}
	req.Confirmation = preview.Confirmation
	result, err := run()
	must(err)
	if !result.Verified || !result.UsageKnown || transport.gets != 1 || transport.paid != 1 {
		t.Fatal("verification did not run once")
	}
	report, err := sql.InvestigationModel(ctx, c.ID, c.Revision, "m")
	must(err)
	if report.Streaming == nil || !*report.Streaming || report.ContextLimit == nil || *report.ContextLimit != 8192 || report.Tools != nil || report.StructuredOutput != nil {
		t.Fatal("wrong model evidence")
	}
	var calls int
	must(db.Pool.QueryRow(ctx, `SELECT count(*) FROM ai_reservations WHERE binding_id=$1 AND actual_input_tokens=7 AND actual_output_tokens=2`, policy.BindingID).Scan(&calls))
	if calls != 1 {
		t.Fatal("reservation not settled")
	}
	if _, err = run(); err == nil || transport.paid != 1 || transport.gets != 1 {
		t.Fatal("replay contacted provider")
	}
}

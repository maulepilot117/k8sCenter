package ai_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestNoAgentRegistered(t *testing.T) {
	c := &provider.Coordinator{}
	l := contract.Lease{JobID: uuid.NewString()}
	if ready, err := c.Ready(t.Context(), l); err != nil || ready {
		t.Fatal("unregistered agent may run")
	}
	if err := c.Dispatch(t.Context(), l); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal(err)
	}
	if _, err := c.Preview(context.Background(), &auth.User{ID: "owner"}, "local", l.JobID); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal(err)
	}
}

// Queue capacity is installation-wide. Use a disposable database per test.
func transferDatabase(t *testing.T) *store.DB {
	t.Helper()
	raw := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if raw == "" {
		if os.Getenv("KUBECENTER_TEST_REQUIRE_DATABASE") == "1" {
			t.Fatal("test database required")
		}
		t.Skip("requires KUBECENTER_TEST_DATABASE_URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "postgresql" && u.Scheme != "postgres" || u.Query().Has("dbname") {
		t.Fatal("invalid test database URL")
	}
	admin, err := pgx.Connect(t.Context(), raw)
	if err != nil {
		t.Fatal("cannot connect to test database")
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := "transfer_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	u.Path = "/" + name
	u.RawPath = ""
	db, err := store.New(t.Context(), u.String(), 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

type transferCluster struct {
	k8s.ClusterClients
	dyn dynamic.Interface
}

func (c transferCluster) TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error) {
	return &k8s.TargetSchema{ClusterID: "local", Generation: "local"}, nil
}
func (c transferCluster) DynamicClientForCluster(context.Context, string, string, []string) (dynamic.Interface, error) {
	return c.dyn, nil
}

type transferRecorder struct {
	duringCall func()
	answer     string
	proposals  []contract.ToolProposal
	truncated  bool
	calls      int
	body       []byte
	redirect   bool
}

func (r *transferRecorder) BindGateway(context.Context, contract.Scope, ai.Route, ai.GatewayPolicy, bool) (http.RoundTripper, []byte, error) {
	return r, []byte("synthetic"), nil
}
func (r *transferRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	defer req.Body.Close()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	r.body = body
	if r.duringCall != nil {
		r.duringCall()
	}
	if r.redirect {
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://unapproved.invalid"}}, Body: http.NoBody}, nil
	}
	const reply = `data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}],"usage":null}

data: {"id":"chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chat","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}

data: [DONE]

`
	bodyText := reply
	if r.answer != "" {
		encoded, err := json.Marshal(r.answer)
		if err != nil {
			return nil, err
		}
		bodyText = strings.Replace(bodyText, `"ok"`, string(encoded), 1)
	}
	if r.truncated {
		bodyText = strings.ReplaceAll(bodyText, `"finish_reason":"stop"`, `"finish_reason":"length"`)
	}
	if len(r.proposals) > 0 {
		calls := make([]map[string]any, len(r.proposals))
		for index, prop := range r.proposals {
			calls[index] = map[string]any{"index": index, "id": prop.ID, "type": "function",
				"function": map[string]string{"name": prop.Name, "arguments": string(prop.Arguments)}}
		}
		raw, err := json.Marshal(calls)
		if err != nil {
			return nil, err
		}
		if r.answer == "" {
			bodyText = strings.Replace(bodyText, `"content":"ok"`, `"tool_calls":`+string(raw), 1)
		} else {
			bodyText = strings.Replace(bodyText, `"content":`, `"tool_calls":`+string(raw)+`,"content":`, 1)
		}
		bodyText = strings.Replace(bodyText, `"finish_reason":"stop"`, `"finish_reason":"tool_calls"`, 1)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(bodyText))}, nil
}

func TestAIDispatchIntegration(t *testing.T) {
	testAIDispatch(t, false)
}

func TestAIDispatchRevocation(t *testing.T) {
	testAIDispatch(t, true)
}

func testAIDispatch(t *testing.T, revoke bool) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("synthetic"))
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	p, err := s.Policies(ctx, "local")
	must(err)
	owner := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "operator"}
	scope := contract.Scope{ActorID: owner.ID, SessionID: owner.SessionID, InvestigationID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: p.BindingID, PolicyRev: 1, RouteID: c.ID, RouteRev: c.Revision, AgentID: "general", AgentRev: 1, Model: "review", Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid"}, Fields: []string{"status"}, Since: now.Add(-time.Hour), Until: now, ExpiresAt: now.Add(time.Hour), MaxBytes: 16384}
	if revoke {
		scope.AgentID = "sre"
		scope.Tools = []string{"deployment-status"}
		owner.KubernetesGroups = []string{"ops"}
	}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{owner.ID}, Groups: owner.KubernetesGroups, Profile: scope.Profile, Namespaces: scope.Namespaces, Targets: scope.Targets, Fields: scope.Fields, Tools: scope.Tools, ExpiresAt: scope.ExpiresAt}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, AgentID: scope.AgentID, AgentRev: 1, Model: scope.Model, Rules: []contract.Policy{rule}}
	p.Grants = []contract.ExportGrant{grant}
	must(s.PutPolicies(ctx, "admin", p))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: owner.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 5, Bytes: 32768, Tokens: 8192}))
	registry := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	registry.Tools[0].Collect = func(context.Context, contract.Scope, string) (ai.Source, error) {
		t.Fatal("revoked collector ran")
		return ai.Source{}, nil
	}
	check := func(_ context.Context, q contract.Scope) (contract.Decision, error) {
		q.Groups = owner.KubernetesGroups
		return ai.Decide(q, grant.Rules), nil
	}
	run, err := registry.Pin(ctx, scope, check)
	must(err)
	another := *registry
	if _, err = another.Pin(ctx, scope, check); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("repeated durable pin", err)
	}
	scope = run.Scope()
	jobID, err := s.Enqueue(ctx, contract.Job{ID: uuid.NewString(), Scope: scope, InputRef: uuid.NewString(), Pool: "interactive", Deadline: now.Add(time.Minute * 5)})
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	pod := &unstructured.Unstructured{Object: map[string]any{"kind": "Pod", "apiVersion": "v1", "metadata": map[string]any{"namespace": "dev", "name": "web", "uid": "uid"}}}
	svc := &ai.Service{Agents: registry, Store: s, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}, Clients: transferCluster{dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pod)}}

	q := contract.Request{Scope: scope, Messages: []contract.Message{{Role: "user", Content: "filtered question"}}, EvidenceIDs: []string{"e1"}, MaxOutputTokens: 128}
	rec := &transferRecorder{}
	maxUsage := contract.Usage{BytesKnown: true, Bytes: 4096, InputTokens: 512, InputKnown: true, OutputTokens: 128, OutputKnown: true}
	dep := provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: scope.Model, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: ai.Model{ID: scope.Model, ContextLimit: new(int64(4096)), Streaming: new(true)}, Maximum: maxUsage, Timeout: 5 * time.Second}
	live := scope
	live.Groups = owner.KubernetesGroups
	dep.Route, err = svc.Router.Resolve(ctx, live)
	must(err)
	dep.Decision = contract.Decision{Scope: scope, Allowed: true}
	prepared, err := provider.PrepareTransfer(dep, q, "investigation")
	must(err)
	a := provider.TransferAction{Preview: contract.TransferPreview{PreviewedAt: now, JobID: jobID, GrantID: grant.ID, Purpose: "investigation", Maximum: maxUsage, Request: q}, Dependencies: dep, AttemptID: uuid.NewString(),
		Authorize: func(_ context.Context, r contract.Request) (*auth.User, time.Time, error) {
			if r.Scope.AgentID != scope.AgentID || r.Scope.AgentRev != 1 || len(r.EvidenceIDs) != 1 || r.EvidenceIDs[0] != "e1" {
				return nil, time.Time{}, contract.ErrDispatchDenied
			}
			return owner, scope.ExpiresAt, nil
		}, Emit: func(ctx context.Context, lease contract.Lease, attempt string, _ contract.Delta) error {
			var live bool
			err := db.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM ai_jobs WHERE id=$1 AND worker_id=$2 AND epoch=$3 AND attempt_id=$4 AND lease_until>clock_timestamp())", lease.JobID, lease.WorkerID, lease.Epoch, attempt).Scan(&live)
			if err != nil || !live {
				return contract.ErrLeaseLost
			}
			return nil
		}}
	co := provider.Coordinator{Store: s, Service: svc, Resolve: func(context.Context, string) (provider.TransferAction, error) { return a, nil }}
	if ready, err := co.Ready(ctx, l); err != nil || ready {
		t.Fatal("ready before consent")
	}
	preview, err := co.Preview(ctx, owner, "local", jobID)
	must(err)
	consent, err := co.Approve(ctx, owner, preview, uuid.NewString(), prepared.Digest())
	must(err)
	a.ConsentID = consent.ID
	if ready, err := co.Ready(ctx, l); err != nil || !ready {
		t.Fatalf("approved job unavailable: %v", err)
	}
	if revoke {
		owner.KubernetesGroups = nil
		if _, err := run.Call(ctx, ai.ToolRef{ID: "deployment-status", Version: 1}, scope.Targets[0]); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatal("group removal failed to deny tool", err)
		}
		owner.KubernetesGroups = []string{"ops"}
		if err := co.Dispatch(ctx, l); !errors.Is(err, contract.ErrDispatchDenied) || rec.calls != 0 {
			t.Fatal("restoring group revived consent", err, rec.calls)
		}
		scope.AgentPin = ""
		if _, err := registry.Pin(ctx, scope, check); !errors.Is(err, contract.ErrConflict) {
			t.Fatal("revocation reset the budget", err)
		}
		return
	}
	must(co.Dispatch(ctx, l))
	if rec.calls != 1 || sha256.Sum256(rec.body) != consent.Digest || strings.Contains(string(rec.body), scope.SessionID) || strings.Contains(string(rec.body), scope.AgentPin) {
		t.Fatal("provider bytes differ from preview")
	}
	if err := co.Dispatch(ctx, l); err == nil || rec.calls != 1 {
		t.Fatal("worker redelivery sent twice")
	}

	rec.redirect = true
	a.AttemptID = uuid.NewString()
	a.Preview.Request.Messages = []contract.Message{{Role: "user", Content: "filtered follow-up"}}
	if err := co.Dispatch(ctx, l); err == nil || rec.calls != 2 {
		t.Fatalf("redirect: calls=%d, err=%v", rec.calls, err)
	}
	var outcomes int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_audit_events WHERE operation_id=$1 AND ((phase='attempt' AND verdict='allow') OR (phase='outcome' AND outcome IN ('success','uncertain')))", consent.ID).Scan(&outcomes))
	if outcomes != 4 {
		t.Fatalf("attempts and outcomes: %d", outcomes)
	}
	// Even an otherwise valid, still-resolvable action cannot use the old
	// durable consent after switching away and back to the same revision.
	next := scope
	next.AgentID = "sre"
	other, err := run.Handoff(ctx, owner, next)
	must(err)
	active, err := other.Handoff(ctx, owner, scope)
	must(err)
	if active.Scope().AgentPin == scope.AgentPin {
		t.Fatal("reused original generation")
	}
	must(s.ExpireAgentRun(ctx, scope))
	_, _, err = s.CheckAgentRun(ctx, active.Scope())
	must(err)
	stalePreview, err := co.Preview(ctx, owner, "local", jobID)
	must(err)
	if _, err = co.Approve(ctx, owner, stalePreview, uuid.NewString(), prepared.Digest()); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("approved stale generation", err)
	}
	a.AttemptID = uuid.NewString()
	rec.redirect = false
	if err := co.Dispatch(ctx, l); !errors.Is(err, contract.ErrDispatchDenied) || rec.calls != 2 {
		t.Fatal("stale consent after handoff", err)
	}
	must(co.Stop(ctx, owner, scope.ClusterID, scope.InvestigationID, uuid.NewString()))
	if err := co.Dispatch(ctx, l); err == nil || rec.calls != 2 {
		t.Fatal("transfer resumed after stop")
	}
}

package ai_test

import (
	"context"
	"crypto/sha256"

	"encoding/json"
	"errors"
	"io"
	"net/http"

	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"k8s.io/client-go/dynamic/fake"
)

// Keep both the credential lookup and provider protocol real. Only the wire is synthetic.
type studioProbe struct {
	db         *store.AIStore
	connection contract.Connection
	answer     string
	calls      int
}

func (r *studioProbe) BindGateway(ctx context.Context, scope contract.Scope, _ ai.Route, _ ai.GatewayPolicy, _ bool) (http.RoundTripper, []byte, error) {
	key, err := r.db.ConnectionCredential(ctx, scope.ActorID, r.connection)
	return r, key, err
}
func (r *studioProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	r.calls++
	if req.Header.Get("Authorization") != "Bearer fixture" || req.URL.Host != "models.example" {
		return nil, errors.New("wrong credential or destination")
	}
	content, _ := json.Marshal(r.answer)
	stream := `data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":` + string(content) + `},"finish_reason":null}]}

data: {"id":"chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"id":"chat","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2980,"total_tokens":2987}}

data: [DONE]

`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}, nil
}

func TestAccessTransitionHomelab(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "lm-studio", Endpoint: "https://models.example/v1"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const target = "apps/v1/deployments/dev/frontend/id"
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "restricted", Namespaces: []string{"dev"}, Targets: []string{target}, Fields: []string{"prompt", "instructions", "output", "status", "graph"}, Tools: []string{"deployment-status", "dependency-graph"}, ExpiresAt: now.Add(time.Hour)}
	rule.MaxLevel = new(1)
	rule.Strict = true
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{rule}}
	assignment := contract.Assignment{ID: uuid.NewString(), AgentID: uuid.NewString(), AgentRev: 1, Model: "meta/muse-glimmer-1.5", Rules: []contract.Policy{rule}, DefaultFor: []string{"workload"}, AutoReadWorkload: true}
	grant.Assignments = []contract.Assignment{assignment}
	p.Grants = []contract.ExportGrant{grant}
	if !ai.ValidPolicies(p) {
		t.Fatal("invalid workload fixture")
	}
	must(s.PutPolicies(ctx, "admin", p))
	must(store.ImportAIModel(ctx, db.Pool, store.AIModelReport{ConnectionID: c.ID, ConnectionRevision: c.Revision, Kind: c.Kind, Model: assignment.Model, Streaming: new(true), Tools: new(true), ContextLimit: new(int64(32768)), ObservedAt: now}))
	cfg := contract.AgentConfig{Name: "Local SRE", Description: "Inspect one deployment", Instructions: "Explain the supplied evidence", ClusterID: "local", BindingID: p.BindingID, RouteID: c.ID, RouteRev: c.Revision, Model: assignment.Model, Profile: rule.Profile, ActorIDs: rule.ActorIDs, Namespaces: rule.Namespaces, Fields: rule.Fields, Tools: []contract.ToolRef{{ID: "deployment-status", Version: 1}, {ID: "dependency-graph", Version: 1}}, MaxLevel: 1, MaxBytes: 65536, MaxCalls: 2, MaxSeconds: 600, MaxOutputTokens: 4096}
	_, err = s.SaveAgent(ctx, contract.AgentRevision{ID: assignment.AgentID, OwnerID: "admin", PublisherID: "admin", Revision: 1, OperationID: uuid.NewString(), State: "published", Action: "publish", Config: cfg}, 0, contract.Scope{ClusterID: "local", BindingID: p.BindingID, Generation: p.Generation, PolicyRev: p.Revision + 1, AgentID: assignment.AgentID, AgentRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: assignment.Model, ExpiresAt: rule.ExpiresAt})
	must(err)
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: u.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 25, Bytes: 8 << 20, Tokens: 1024000}))
	reg := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	preview, err := s.PreviewAccessTransition(ctx, "admin", "local", contract.AccessTransitionRequest{GrantID: grant.ID, AssignmentID: assignment.ID}, reg.TransitionChecks())
	must(err)
	if len(preview.Changes) != 0 || !preview.After.AutomaticWorkload || !preview.After.BudgetRequired || !slices.Equal(preview.After.Targets, []string{target}) {
		t.Fatal("review changed access")
	}
	_, err = s.ApplyAccessTransition(ctx, "admin", "local", contract.AccessTransitionApply{AccessTransitionRequest: preview.AccessTransitionRequest, PolicyRev: preview.PolicyRev, RouteRev: preview.RouteRev, Digest: preview.Digest, ExpiresAt: preview.ExpiresAt, Confirmed: []string{}, OperationID: contract.PolicyOperationID(uuid.NewString())}, reg.TransitionChecks())
	must(err)
	obj := new(unstructured.Unstructured)
	const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"frontend","uid":"id"},"status":{"readyReplicas":2}}`
	must(obj.UnmarshalJSON([]byte(deployment)))
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)

	reads := 0
	rec := &studioProbe{db: s, connection: c}
	reg.Tools[0].Collect = func(_ context.Context, q contract.Scope, target string) (ai.Source, error) {
		reads++
		return ai.Source{Scope: q, Target: target, Kind: "object", Verb: "get", ObservedAt: time.Now(), Complete: true, Raw: []byte(deployment)}, nil
	}
	svc := &ai.Service{Store: s, Agents: reg, Clients: transferCluster{dyn: dyn}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}
	i := ai.NewInvestigations(svc, s)
	i.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id != u.ID || sid != u.SessionID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return u, now.Add(time.Hour), nil
	}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		if q.MaxOutputTokens != 4096 || max.OutputTokens != 4096 {
			t.Fatal("wrong output reservation", q.MaxOutputTokens, max.OutputTokens)
		}
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Auth: "bearer", CredentialSHA256: sha256.Sum256([]byte("fixture"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	i.Model = s.InvestigationModel
	index := slices.IndexFunc(reg.Tools, func(tool ai.Tool) bool { return tool.ID == "dependency-graph" })
	reg.Tools[index].Collect = func(_ context.Context, q contract.Scope, pin string) (ai.Source, error) {
		return ai.Source{Scope: q, Target: pin, Kind: "graph", Verb: "get", ObservedAt: time.Now(), Complete: false, Raw: []byte(`{"target":"apps/v1/deployments/dev/frontend/id","nodeCount":1,"edgeCount":0}`)}, nil
	}
	p, err = s.Policies(ctx, "local")
	must(err)
	in := ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Generation: p.Generation, Message: "Check this deployment", Tool: "dependency-graph", Target: target, Intent: "investigate"}
	if _, err = i.Start(ctx, u, "local", in); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("accepted missing policy revision", err)
	}
	in.PolicyRev = p.Revision
	rec.answer = strings.Repeat(" ready", 2979) + " verified"
	id, err := i.Start(ctx, u, "local", in)
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "investigate" || rec.calls != 0 {
		t.Fatal("expected automatic consent", action, err)
	}
	must(i.Dispatch(ctx, l))
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "complete" || rec.calls != 1 || v.Preview != nil || !v.TimingV2 || v.IdleExpiresAt == nil || v.ActiveDeadline != nil {
		t.Fatal("unexpected auto-read result", v.State, rec.calls)
	}
	if v.Messages[len(v.Messages)-1].Content != rec.answer || len(v.Evidence) == 0 || !v.Evidence[0].Incomplete {
		t.Fatal("incomplete graph or long answer lost")
	}
	var n int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_consents c JOIN ai_dispatches d ON d.consent_id=c.id WHERE c.job_id=$1 AND c.strict AND d.outcome='success'", l.JobID).Scan(&n))
	if n != 1 {
		t.Fatal("missing digest-bound accounting")
	}
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_audit_events e JOIN ai_consents c ON c.id::text=e.operation_id::text WHERE c.job_id=$1 AND c.automatic AND e.action='dispatch' AND coalesce(e.approver_id,'')='' AND e.actor_id=$2", l.JobID, u.ID).Scan(&n))
	if n != 2 {
		t.Fatal("automatic dispatch attributed to a human approver", n)
	}
}

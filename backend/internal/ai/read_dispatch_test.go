package ai_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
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

type readDispatchCase struct {
	name, intent                 string
	contextLimit                 *int64
	planningLimit, total, output int64
	failCollect, failSnapshot    bool
	failAccessAt                 int
}

func TestReadAdmissionDispatch(t *testing.T) {
	for _, tc := range []readDispatchCase{
		{name: "chat", total: 4096, output: 1024},
		{name: "investigate", intent: "investigate", total: 4096, output: 1024},
		{name: "one-sided", planningLimit: 512, total: 512, output: 256},
		{name: "context", contextLimit: new(int64(1536)), total: 1536, output: 768},
		{name: "collect_recheck", failCollect: true, failAccessAt: 2},
		{name: "collect_snapshot", failCollect: true, failSnapshot: true},
		{name: "dispatch_snapshot", failSnapshot: true},
		{name: "dispatch_recheck", failAccessAt: 2},
		{name: "dispatch_route", failAccessAt: 3},
		{name: "transport_route", failAccessAt: 9},
	} {
		t.Run(tc.name, func(t *testing.T) { testReadAdmissionDispatch(t, tc) })
	}
}

// Fail once after authorization so the next lookup sees the live selection.
type readDispatchStore struct {
	*store.AIStore
	failSnapshot bool
	failAccessAt int
}

func (s *readDispatchStore) ModelAccess(ctx context.Context, actor, cluster, id string) (contract.ModelAccess, error) {
	if s.failAccessAt > 0 {
		s.failAccessAt--
		if s.failAccessAt == 0 {
			return contract.ModelAccess{}, errors.New("temporary selection store failure")
		}
	}
	return s.AIStore.ModelAccess(ctx, actor, cluster, id)
}

func (s *readDispatchStore) ModelForAccess(ctx context.Context, q contract.Scope) (contract.ModelSnapshot, error) {
	if s.failSnapshot {
		s.failSnapshot = false
		return contract.ModelSnapshot{}, errors.New("temporary snapshot store failure")
	}
	return s.AIStore.ModelForAccess(ctx, q)
}

func testReadAdmissionDispatch(t *testing.T, tc readDispatchCase) {
	intent := tc.intent
	if intent == "" {
		intent = "chat"
	}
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
	admin := &auth.User{ID: uuid.NewString(), Roles: []string{"admin"}}
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	c, err := s.SaveConnection(ctx, admin.ID, contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("synthetic"))
	must(err)
	data := contract.ModelChat
	if intent == "investigate" {
		data = contract.ModelSummaries
	}
	access, err := s.SaveModelAccess(ctx, admin, "local", contract.ModelAccess{RouteID: c.ID, RouteRev: c.Revision, Model: "review", Billing: contract.SharedCredential, DataScope: data, Audience: []string{u.ID}})
	must(err)
	svc := &ai.Service{Store: s, Agents: &ai.Registry{Store: s, Tools: ai.NativeTools()}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}
	end := time.Now().Add(time.Hour)
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id != u.ID || sid != u.SessionID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return u, end, nil
	}
	i := ai.NewInvestigations(svc, s)
	svc.Investigations = i
	lookup := &readDispatchStore{AIStore: s}
	svc.Router.Store = lookup
	i.CheckProvider = func(_ context.Context, route ai.Route, _ []byte, _ ai.MetadataBinder) (*ai.Model, error) {
		return &ai.Model{ID: route.Model, ContextLimit: tc.contextLimit, PlanningLimit: tc.planningLimit}, nil
	}
	i.Session = svc.Session
	rec := &transferRecorder{}
	in := ai.InvestigationInput{Intent: intent, AccessID: access.ID, AccessRev: access.Revision, Message: "What is a Kubernetes Deployment?"}
	wantEvidence := 0
	if intent == "investigate" {
		const root = "apps/v1/deployments/dev/web/id"
		const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"id"},"status":{"readyReplicas":2}}`
		obj := new(unstructured.Unstructured)
		must(obj.UnmarshalJSON([]byte(deployment)))
		svc.Clients = transferCluster{dyn: fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
		in.Target, in.Generation = root, access.Generation
		wantEvidence = 4
		for n, tool := range svc.Agents.Tools {
			svc.Agents.Tools[n].Collect = func(_ context.Context, q contract.Scope, target string) (ai.Source, error) {
				src := ai.Source{Scope: q, Target: target, Kind: tool.Kind, Verb: "get", ReadPins: []contract.ReadPin{{Target: root, Verb: "get"}}, ObservedAt: time.Now()}
				switch tool.Kind {
				case "object":
					src.Complete = true
					src.Raw = []byte(deployment)
				case "graph":
					src.Raw = []byte(`{"target":"apps/v1/deployments/dev/web/id","nodeCount":1,"edgeCount":0}`)
				case "event":
				default:
					t.Fatal("unapproved tool")
				}
				return src, nil
			}
		}
	}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		if (intent == "chat" && len(q.EvidenceIDs) != 0) || (intent == "investigate" && len(q.EvidenceIDs) < wantEvidence) || len(q.Tools) != 0 || m.Streaming != nil || m.Tools != nil || (m.ContextLimit == nil) != (tc.contextLimit == nil) {
			t.Fatal("implicit evidence or invented capabilities")
		}
		if tc.total != 0 && (max.Tokens() != tc.total || q.MaxOutputTokens != tc.output) {
			t.Fatalf("prepared %d total, %d output, want %d and %d", max.Tokens(), q.MaxOutputTokens, tc.total, tc.output)
		}
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	id, err := i.Start(ctx, u, "local", in)
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if tc.failCollect {
		lookup.failAccessAt, lookup.failSnapshot = tc.failAccessAt, tc.failSnapshot
	}
	if !tc.failCollect {
		if action, err := i.Next(ctx, l); err != nil || action != "investigate" || rec.calls != 0 {
			t.Fatalf("no automatic read: %s %v calls=%d", action, err, rec.calls)
		}
		lookup.failAccessAt, lookup.failSnapshot = tc.failAccessAt, tc.failSnapshot
		must(i.Dispatch(ctx, l))
	}
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	if tc.failAccessAt != 0 || tc.failSnapshot {
		if v.State != "paused" || rec.calls != 0 {
			t.Fatalf("transient failure state=%s calls=%d", v.State, rec.calls)
		}
		must(i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: l.JobID, Resume: true}, false))
		return
	}
	var wire struct {
		MaxTokens int64 `json:"max_tokens"`
	}
	must(json.Unmarshal(rec.body, &wire))
	if wire.MaxTokens != tc.output {
		t.Fatalf("sent max_tokens=%d, want %d", wire.MaxTokens, tc.output)
	}
	if v.State != "complete" || rec.calls != 1 || !bytes.Contains(rec.body, []byte(in.Message)) || v.Preview != nil || len(v.Evidence) != wantEvidence || len(v.Messages) != 2 || v.Messages[1].Content != "ok" {
		t.Fatalf("unexpected dispatch state=%s calls=%d reason=%s", v.State, rec.calls, v.Reason)
	}
	var sends, budgets, reservations int
	must(db.Pool.QueryRow(ctx, `SELECT count(*),(SELECT count(*) FROM ai_budgets),(SELECT count(*) FROM ai_reservations)
 FROM ai_consents c JOIN ai_dispatches d ON d.consent_id=c.id WHERE c.job_id=$1 AND c.access_id=$2 AND c.grant_id IS NULL AND c.automatic AND c.strict AND d.outcome='success'`, l.JobID, access.ID).Scan(&sends, &budgets, &reservations))
	if sends != 1 || budgets != 0 || reservations != 1 {
		t.Fatalf("sends=%d budgets=%d reservations=%d", sends, budgets, reservations)
	}
	if err := i.Dispatch(ctx, l); err == nil || rec.calls != 1 {
		t.Fatal("stale worker retried a completed request")
	}
	for _, mixed := range []ai.InvestigationInput{{AssignmentID: uuid.NewString()}, {PolicyRev: 1}} {
		mixed.JobID, mixed.Message = l.JobID, "Explain that in more detail."
		if err := i.Change(ctx, u, "local", id, mixed, false); err == nil {
			t.Fatal("accepted legacy selectors on model follow-up")
		}
	}
	must(i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: l.JobID, Message: "Explain that in more detail."}, false))
	l, err = s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "investigate" {
		t.Fatal(action, err)
	}
	must(i.Dispatch(ctx, l))
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	must(db.Pool.QueryRow(ctx, `SELECT count(distinct c.id) FROM ai_consents c JOIN ai_dispatches d ON d.consent_id=c.id WHERE c.job_id=$1 AND c.automatic AND c.strict AND d.outcome='success'`, l.JobID).Scan(&sends))
	if sends != 2 || rec.calls != 2 {
		t.Fatalf("follow-up has %d calls, %d authorizations", rec.calls, sends)
	}
}

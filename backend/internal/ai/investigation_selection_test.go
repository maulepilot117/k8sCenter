package ai_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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
	"k8s.io/client-go/dynamic/fake"
)

func TestInvestigationUnavailableSelection(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC()
	const target = "core/v1/pods/dev/web/id"
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{target}, Fields: []string{"prompt", "instructions", "output", "logs"}, Tools: []string{"logs"}, ExpiresAt: now.Add(time.Hour)}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{rule}, AgentID: uuid.NewString(), AgentRev: 1, Model: "review"}
	p.Grants = []contract.ExportGrant{g}
	must(s.PutPolicies(ctx, "admin", p))
	must(store.ImportAIModel(ctx, db.Pool, store.AIModelReport{ConnectionID: c.ID, ConnectionRevision: c.Revision, Kind: c.Kind, Model: g.Model, Streaming: new(true), Tools: new(true), ContextLimit: new(int64(4096)), ObservedAt: now}))
	cfg := contract.AgentConfig{Name: "Reader", Description: "Inspect selected logs", Instructions: "Explain the supplied evidence", ClusterID: "local", BindingID: p.BindingID, RouteID: c.ID, RouteRev: c.Revision, Model: g.Model, Profile: rule.Profile, ActorIDs: rule.ActorIDs, Namespaces: rule.Namespaces, Fields: rule.Fields, Tools: []contract.ToolRef{{ID: "logs", Version: 1}}, MaxLevel: 1, MaxBytes: 65536, MaxCalls: 2, MaxSeconds: 120}
	_, err = s.SaveAgent(ctx, contract.AgentRevision{ID: g.AgentID, OwnerID: "admin", PublisherID: "admin", Revision: 1, OperationID: uuid.NewString(), State: "published", Action: "publish", Config: cfg}, 0, contract.Scope{ClusterID: "local", BindingID: p.BindingID, Generation: p.Generation, PolicyRev: p.Revision + 1, AgentID: g.AgentID, AgentRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: g.Model, ExpiresAt: rule.ExpiresAt})
	must(err)
	pod := new(unstructured.Unstructured)
	must(pod.UnmarshalJSON([]byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"dev","name":"web","uid":"id"}}`)))
	reg := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	reads := 0
	logs := slices.IndexFunc(reg.Tools, func(t ai.Tool) bool { return t.ID == "logs" })
	reg.Tools[logs].Collect = func(_ context.Context, q contract.Scope, pin string) (ai.Source, error) {
		reads++
		return ai.Source{Scope: q, Target: pin, Kind: "logs", Verb: "get", Subresource: "log", ObservedAt: time.Now(), Truncated: true}, nil
	}
	i := ai.NewInvestigations(&ai.Service{Store: s, Agents: reg, Clients: transferCluster{dyn: fake.NewSimpleDynamicClient(runtime.NewScheme(), pod)}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}, s)
	i.Session = func(context.Context, string, string) (*auth.User, time.Time, error) { return u, rule.ExpiresAt, nil }
	i.Model = func(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
		t.Fatal("attempted provider preparation")
		return contract.ModelSnapshot{}, nil
	}
	id, err := i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: g.ID, Generation: p.Generation, Tool: "logs", Target: target, Intent: "explain-selection", Message: "Explain this interval", Since: now.Add(-time.Minute).Format(time.RFC3339Nano), Until: now.Format(time.RFC3339Nano)})
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	payload, err := json.Marshal(v)
	must(err)
	if reads != 1 || v.State != "paused" || !strings.Contains(string(payload), `"reason":"selection_unavailable"`) || v.CanFollowUp == nil || *v.CanFollowUp || v.Preview != nil || len(v.Evidence) != 0 || v.Digest != "" {
		t.Fatal("unsafe unavailable log state", v.State, reads)
	}
	if err := i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: v.JobID, Resume: true}, false); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale selection resumed", err)
	}
	must(i.Stop(ctx, u, "local", id, uuid.NewString()))
}

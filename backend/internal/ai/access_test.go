package ai

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

type readStore struct {
	routeFixture
	access               contract.ModelAccess
	accessErr, policyErr error
}

func (f *readStore) ModelAccess(_ context.Context, actor, cluster, id string) (contract.ModelAccess, error) {
	if actor != "alice" || cluster != "local" || id != f.access.ID {
		return contract.ModelAccess{}, contract.ErrDispatchDenied
	}
	return f.access, f.accessErr
}
func (f *readStore) Policies(context.Context, string) (contract.PolicySet, error) {
	return f.policy, f.policyErr
}

type readClients struct{ dispatchClients }

func (c readClients) DynamicClientForCluster(_ context.Context, cluster, user string, groups []string) (dynamic.Interface, error) {
	if cluster != "local" || user != "alice-k8s" || !slices.Equal(groups, []string{"ops"}) {
		return nil, contract.ErrDispatchDenied
	}
	return c.dyn, nil
}

func readFixture(t *testing.T) (*Service, *auth.User, *readStore, InvestigationInput) {
	t.Helper()
	u := &auth.User{ID: "alice", SessionID: "session", KubernetesUsername: "alice-k8s", KubernetesGroups: []string{"ops"}}
	c := contract.Connection{ID: uuid.NewString(), Revision: 2, OwnerID: "admin", Shared: true, HasCredential: true, Kind: "litellm", Endpoint: "https://gateway.example/api"}
	p := contract.PolicySet{ClusterID: "local", BindingID: uuid.NewString(), Generation: "local", Revision: 1, Grants: []contract.ExportGrant{}}
	a := contract.ModelAccess{ID: uuid.NewString(), Revision: 3, OwnerID: c.OwnerID, ClusterID: "local", BindingID: p.BindingID, Generation: p.Generation, PolicyID: uuid.NewString(), PolicyRev: 1,
		RouteID: c.ID, RouteRev: c.Revision, TemplateID: c.ID, TemplateRev: c.Revision, Model: "example", Billing: contract.SharedCredential, DataScope: contract.ModelSummaries}
	f := &readStore{routeFixture: routeFixture{row: c, policy: p}, access: a}
	pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"uid": "uid", "namespace": "dev", "name": "web"}}}
	s := &Service{Store: f, Router: &Router{Store: f, Policies: f, Destinations: &DestinationPolicy{}}, Clients: readClients{dispatchClients{dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pod)}},
		Session: func(_ context.Context, id, session string) (*auth.User, time.Time, error) {
			if id != u.ID || session != u.SessionID {
				return nil, time.Time{}, contract.ErrDispatchDenied
			}
			return u, time.Now().Add(time.Hour), nil
		}}
	return s, u, f, InvestigationInput{Intent: "chat", AccessID: a.ID, AccessRev: a.Revision}
}

func TestChatWithoutTarget(t *testing.T) {
	s, u, f, in := readFixture(t)
	// Any Kubernetes call, including a schema lookup, would panic.
	s.Clients = struct{ k8s.ClusterClients }{}
	f.access.DataScope = contract.ModelChat
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	q := d.Scope
	if err != nil || !d.Allowed || d.Level != 1 || q.AgentID != "general" || q.AgentRev != 1 ||
		q.Profile != "restricted" || q.ContextTarget != "" || len(q.Namespaces)+len(q.Targets)+len(q.Tools) != 0 ||
		!slices.Equal(q.Fields, []string{"prompt", "instructions", "output"}) ||
		q.ExpiresAt.After(time.Now().Add(15*time.Minute)) || s.RecheckRead(t.Context(), u, q) != nil || f.reads != 0 {
		t.Fatalf("chat: %+v %v", d, err)
	}
	for _, change := range []func(*InvestigationInput){
		func(i *InvestigationInput) { i.Intent = "" }, func(i *InvestigationInput) { i.Target = "core/v1/pods/dev/web/uid" },
		func(i *InvestigationInput) { i.GrantID = uuid.NewString() }, func(i *InvestigationInput) { i.MemoryID = uuid.NewString() },
		func(i *InvestigationInput) { i.AssignmentID = uuid.NewString() }, func(i *InvestigationInput) { i.Tool = "events" },
		func(i *InvestigationInput) { i.PolicyRev = 1 }, func(i *InvestigationInput) { i.AccessRev++ },
	} {
		bad := in
		change(&bad)
		if v, _ := s.ResolveRead(t.Context(), u, "local", bad); v.Allowed {
			t.Errorf("accepted %+v", bad)
		}
	}
	for name, change := range map[string]func(*readStore){
		"governed": func(f *readStore) { f.access.Governed = true },
		"deny": func(f *readStore) {
			f.policy.Grants = []contract.ExportGrant{{
				ID: uuid.NewString(), RouteID: q.RouteID, RouteRev: q.RouteRev, AgentID: q.AgentID, AgentRev: q.AgentRev,
				Model: q.Model, Rules: []contract.Policy{{Effect: "deny"}},
			}}
			if !ValidPolicies(f.policy) {
				t.Fatal("invalid deny fixture")
			}
		},
		"policy outage":    func(f *readStore) { f.policyErr = contract.ErrDispatchUnavailable },
		"audience revoked": func(f *readStore) { f.accessErr = contract.ErrDispatchDenied },
		"policy revision":  func(f *readStore) { f.policy.Revision++ },
		"new model":        func(f *readStore) { f.access.Model = "different" },
		"revoked route":    func(f *readStore) { f.row.Revoked = true },
	} {
		before := *f
		change(f)
		if s.RecheckRead(t.Context(), u, q) == nil {
			t.Errorf("retained access after %s", name)
		}
		*f = before
	}
	s.Router.GatewayOnly = true
	if s.RecheckRead(t.Context(), u, q) == nil {
		t.Fatal("bypassed gateway policy")
	}
}

func TestScopedRead(t *testing.T) {
	s, u, f, in := readFixture(t)
	in.Intent, in.Generation, in.Target = "investigate", "local", "core/v1/pods/dev/web/uid"
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	q := d.Scope
	if err != nil || !d.Allowed || q.AgentID != "sre" || q.ContextTarget != in.Target ||
		!slices.Equal(q.Targets, []string{in.Target}) || !slices.Equal(q.Namespaces, []string{"dev"}) ||
		!slices.Equal(q.Tools, []string{"metadata", "events", "dependency-graph"}) ||
		!slices.Equal(q.Fields, []string{"prompt", "instructions", "output", "metadata", "event", "graph"}) ||
		s.RecheckRead(t.Context(), u, q) != nil {
		t.Fatalf("pod: %+v %v", d, err)
	}
	for _, change := range []func(*InvestigationInput){
		func(i *InvestigationInput) { i.Generation = "" }, func(i *InvestigationInput) { i.Generation = "old" },
		func(i *InvestigationInput) { i.Target = "core/v1/pods/other/web/uid" }, func(i *InvestigationInput) { i.Target = "core/v1/pods/dev/web/old" },
		func(i *InvestigationInput) { i.Target = "core/v1/secrets/dev/web/uid" }, func(i *InvestigationInput) { i.Target = "" }, func(i *InvestigationInput) { i.Tool = "logs" },
		func(i *InvestigationInput) {
			i.Intent = "explain-selection"
			i.Since = "2026-01-01T00:00:00Z"
			i.Until = "2026-01-01T00:00:01Z"
		},
	} {
		bad := in
		change(&bad)
		if v, _ := s.ResolveRead(t.Context(), u, "local", bad); v.Allowed {
			t.Errorf("accepted %+v", bad)
		}
	}
	for _, change := range []func(*contract.Scope){
		func(v *contract.Scope) { v.Namespaces = []string{"other"} }, func(v *contract.Scope) { v.Tools = append(v.Tools, "logs") }, func(v *contract.Scope) { v.Fields = append(v.Fields, "logs") },
		func(v *contract.Scope) { v.RouteRev++ }, func(v *contract.Scope) { v.ReadPrincipal = "other" }, func(v *contract.Scope) { v.SessionID = "other" },
	} {
		bad := cloneScope(q)
		change(&bad)
		if s.RecheckRead(t.Context(), u, bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	f.access.DataScope = contract.ModelChat
	if s.RecheckRead(t.Context(), u, q) == nil {
		t.Fatal("chat-only access exported a Pod")
	}
	f.access.DataScope = contract.ModelSummaries
	stale := *u
	stale.KubernetesGroups = []string{"ops", "admin"}
	if s.RecheckRead(auth.ContextWithUser(t.Context(), &stale), u, q) == nil {
		t.Fatal("stale context could impersonate additional groups")
	}
	stale = *u
	stale.SessionEpoch++
	if s.RecheckRead(t.Context(), &stale, q) == nil {
		t.Fatal("session epoch mismatch")
	}
	stale = *u
	u.KubernetesGroups = nil
	if s.RecheckRead(t.Context(), &stale, q) == nil {
		t.Fatal("accepted stale groups")
	}
	if v, _ := s.ResolveRead(t.Context(), u, "local", in); v.Allowed {
		t.Fatal("denied root authorized")
	}
}

func TestScopedReadHistory(t *testing.T) {
	s, u, f, in := readFixture(t)
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatal(err)
	}
	q := d.Scope
	q.ExpiresAt = time.Now().Add(-time.Minute)
	q.Until = q.ExpiresAt
	u.SessionID = "today"
	if s.RecheckRead(t.Context(), u, q) == nil {
		t.Fatal("expired session authorized")
	}
	v, err := s.recheckHistoryRead(t.Context(), u, q)
	if err != nil || !v.Allowed || v.Scope.SessionID != u.SessionID || !v.Scope.ExpiresAt.After(time.Now()) {
		t.Fatalf("history: %+v %v", v, err)
	}
	f.access.Revision++
	if v, _ := s.recheckHistoryRead(t.Context(), u, q); v.Allowed {
		t.Fatal("stale selection")
	}
}

func TestScopedReadPersonalBilling(t *testing.T) {
	s, u, f, in := readFixture(t)
	f.access.Billing = contract.PersonalKey
	if d, _ := s.ResolveRead(t.Context(), u, "local", in); d.Allowed {
		t.Fatal("shared template paid for personal access")
	}
	f.row.ID = uuid.NewString()
	f.row.OwnerID, f.row.Shared = u.ID, false
	f.row.TemplateID, f.row.TemplateRev = f.access.TemplateID, f.access.TemplateRev
	f.access.RouteID = f.row.ID
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	if err != nil || !d.Allowed || d.Scope.RouteID != f.row.ID {
		t.Fatalf("personal billing: %+v %v", d, err)
	}
	f.row.OwnerID = "another"
	if s.RecheckRead(t.Context(), u, d.Scope) == nil {
		t.Fatal("other payer's key accepted")
	}
	f.row.OwnerID = u.ID
	f.row.TemplateRev++
	if s.RecheckRead(t.Context(), u, d.Scope) == nil {
		t.Fatal("stale template accepted")
	}
}

func TestScopedReadDeployment(t *testing.T) {
	s, u, f, in := readFixture(t)
	dep := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"uid": "uid", "namespace": "dev", "name": "web"}}}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), dep)
	s.Clients = readClients{dispatchClients{dyn: dyn}}
	in.Intent, in.Generation, in.Target = "investigate", "local", "apps/v1/deployments/dev/web/uid"
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	if err != nil || !d.Allowed || !slices.Equal(d.Scope.Tools, []string{"metadata", "events", "deployment-status", "dependency-graph"}) ||
		!slices.Equal(d.Scope.Fields, []string{"prompt", "instructions", "output", "metadata", "event", "status", "graph"}) {
		t.Fatalf("deployment: %+v %v", d, err)
	}
	if actions := dyn.Actions(); len(actions) != 1 || actions[0].GetVerb() != "get" || actions[0].GetNamespace() != "dev" {
		t.Fatalf("unexpected Kubernetes calls %v", actions)
	}
	dyn.PrependReactor("get", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		f.access.Revision++
		return false, nil, nil
	})
	if s.RecheckRead(t.Context(), u, d.Scope) == nil {
		t.Fatal("retained model access revoked while waiting for the root")
	}
}

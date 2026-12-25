package monitor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	authz "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"
)

type monitorFixture struct {
	ai.PolicyStore
	ai.AgentStore
	ai.ConnectionStore
	policy      contract.PolicySet
	agent       contract.AgentRevision
	connection  contract.Connection
	t           *testing.T
	denied      string
	delegate    string
	replaced    string
	onOwnerRead func()
}

func (f *monitorFixture) Policies(context.Context, string) (contract.PolicySet, error) {
	return f.policy, nil
}
func (f *monitorFixture) Agent(context.Context, string, int64) (contract.AgentRevision, error) {
	return f.agent, nil
}
func (f *monitorFixture) Connection(context.Context, string, string, int64) (contract.Connection, error) {
	return f.connection, nil
}
func (f *monitorFixture) TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error) {
	return &k8s.TargetSchema{ClusterID: "local", Generation: "g"}, nil
}
func (f *monitorFixture) ClientForCluster(_ context.Context, cluster, user string, groups []string) (kubernetes.Interface, error) {
	delegate := f.delegate
	if delegate == "" {
		delegate = "kubecenter-monitor:review"
	}
	if cluster != "local" || user == delegate && len(groups) != 0 || user != delegate && user != "alice" {
		f.t.Fatalf("unexpected impersonation %s %s %v", cluster, user, groups)
	}
	client := fake.NewClientset()
	client.PrependReactor("create", "selfsubjectaccessreviews", func(a ktest.Action) (bool, runtime.Object, error) {
		r := a.(ktest.CreateAction).GetObject().(*authz.SelfSubjectAccessReview)
		attr := r.Spec.ResourceAttributes
		if attr == nil || attr.Verb != "get" || attr.Group != "apps" || attr.Version != "v1" || attr.Resource != "deployments" || attr.Name != "web" || attr.Namespace != "prod" || attr.Subresource != "" {
			f.t.Fatalf("bad access review %+v", attr)
		}
		r.Status.Allowed = f.denied != user
		return true, r, nil
	})
	return client, nil
}
func (f *monitorFixture) DynamicClientForCluster(_ context.Context, cluster, user string, groups []string) (dynamic.Interface, error) {
	uid := "u"
	if f.replaced == user {
		uid = "other"
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": "prod", "name": "web", "uid": uid}}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	if user == "alice" && f.onOwnerRead != nil {
		client.PrependReactor("get", "deployments", func(ktest.Action) (bool, runtime.Object, error) {
			f.onOwnerRead()
			return false, nil, nil
		})
	}
	return client, nil
}

func TestMonitorAuthorityLive(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "approved.json")
	budget := contract.Usage{Bytes: 2048, BytesKnown: true, InputTokens: 512, InputKnown: true, OutputTokens: 128, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"}
	fields := []string{"metadata", "output"}
	a := monitorApproval{
		ID: "review", OwnerID: "owner", OwnerUsername: "alice", ClusterID: "local", Generation: "g", BindingID: "b",
		GrantID: uuid.NewString(), RouteID: uuid.NewString(), RouteRev: 1, Source: "alert",
		Target: "apps/v1/deployments/prod/web/u", Unattended: true, Budget: budget, ExpiresAt: time.Now().In(time.FixedZone("test", 19800)).Add(time.Hour),
	}
	m := contract.Monitor{OwnerID: a.OwnerID, ClusterID: a.ClusterID, Config: contract.MonitorConfig{
		IdentityID: a.ID, GrantID: a.GrantID, Target: a.Target, Source: a.Source, Unattended: true, Budget: budget, Fields: fields,
	}}
	write := func(items ...monitorApproval) {
		t.Helper()
		raw, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(a)
	f := &monitorFixture{t: t}
	f.agent = contract.AgentRevision{ID: uuid.NewString(), Revision: 1, ActiveRev: 1, State: "published", Config: contract.AgentConfig{
		Name: "Monitor", Description: "Inspect metadata", Instructions: "Explain evidence",
		ClusterID: "local", BindingID: "b", RouteID: a.RouteID, RouteRev: 1, Model: "model", Profile: "restricted",
		Groups: []string{"ops"}, Namespaces: []string{"prod"}, Fields: fields, Tools: []contract.ToolRef{{ID: "metadata", Version: 1}},
		MaxLevel: 1, MaxCalls: 1, MaxSeconds: 10, MaxBytes: 8192,
	}}
	rule := contract.Policy{
		Effect: "allow", Groups: []string{"ops"}, Namespaces: []string{"prod"},
		Targets: []string{a.Target, "apps/v1/deployments/prod/unrelated/u"},
		Fields:  fields, Tools: []string{"metadata"}, Profile: "restricted", ExpiresAt: a.ExpiresAt.Add(time.Hour),
	}
	f.policy = contract.PolicySet{ClusterID: "local", Generation: "g", BindingID: "b", Revision: 1, Grants: []contract.ExportGrant{{
		ID: a.GrantID, RouteID: a.RouteID, RouteRev: 1, AgentID: f.agent.ID,
		AgentRev: 1, Model: "model", Rules: []contract.Policy{rule},
	}}}
	f.connection = contract.Connection{ID: a.RouteID, Revision: 1, Kind: "litellm", Endpoint: "https://gateway.example", HasCredential: true, Shared: true, OwnerID: "owner", TemplateID: uuid.NewString(), TemplateRev: 1}
	service := &ai.Service{Store: f, Clients: f, Router: &ai.Router{Policies: f, Store: f, Destinations: &ai.DestinationPolicy{}}, Agents: &ai.Registry{Store: f, Tools: ai.NativeTools()}}
	owner := &auth.User{ID: "owner", Provider: "local", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}}
	authorize := NewAuthority(service, path, func(context.Context, string, string) (*auth.User, error) { return owner, nil })
	u, d, err := authorize(ctx, m)
	if err != nil || u == nil || !d.Allowed || !slices.Equal(d.Scope.Targets, []string{a.Target}) ||
		!slices.Equal(d.Scope.Fields, fields) || !slices.Equal(d.Scope.Tools, []string{"metadata"}) ||
		!d.Scope.ExpiresAt.Equal(a.ExpiresAt) || !strings.HasPrefix(u.SessionID, "monitor:") ||
		owner.SessionID != "" || len(f.policy.Grants[0].Rules[0].Targets) != 2 {
		t.Fatalf("first authorization: %+v %v", d, err)
	}
	reject := func(m contract.Monitor) {
		t.Helper()
		if u, d, err := authorize(ctx, m); err == nil || u != nil || d.Allowed {
			t.Fatalf("unexpected authorization %+v", d)
		}
	}
	checks := 0
	revokeDuringRead := NewAuthority(service, path, func(context.Context, string, string) (*auth.User, error) {
		checks++
		if checks == 2 {
			return nil, auth.ErrUserNotFound
		}
		return owner, nil
	})
	if _, _, err := revokeDuringRead(ctx, m); err == nil {
		t.Fatal("owner disappeared during authorization")
	}
	withdrawn := NewAuthority(service, path, func(context.Context, string, string) (*auth.User, error) {
		write()
		return owner, nil
	})
	if _, _, err := withdrawn(ctx, m); err == nil {
		t.Fatal("approval withdrawn during authorization")
	}
	write(a)
	owner.KubernetesGroups = []string{"ops", "added"}
	if next, _, err := authorize(ctx, m); err != nil || next.SessionID == u.SessionID {
		t.Fatal("group pin unchanged")
	}
	owner.KubernetesGroups = nil
	reject(m)
	owner.KubernetesGroups = []string{"ops"}
	for _, user := range []string{"alice", "kubecenter-monitor:review"} {
		f.denied = user
		reject(m)
		f.denied = ""
		f.replaced = user
		reject(m)
		f.replaced = ""
	}
	owner.SessionID = "browser"
	reject(m)
	owner.SessionID = ""
	g := &f.policy.Grants[0]
	g.Rules = append(g.Rules, contract.Policy{Effect: "deny", Targets: []string{a.Target}})
	reject(m)
	g.Rules = g.Rules[:1]
	g.Rules[0].Strict = true
	if _, live, err := authorize(ctx, m); err != nil || !live.Strict {
		t.Fatal("strict policy lost")
	}
	g.Rules[0].Strict = false
	f.connection.Shared = false
	reject(m)
	f.connection.Shared = true
	f.policy.BindingID = "replaced"
	reject(m)
	f.policy.BindingID = "b"
	g.Rules[0].Namespaces = []string{"other"}
	reject(m)
	g.Rules[0].Namespaces = rule.Namespaces
	// Lowering any single reservation must also invalidate authorization.
	for _, field := range []string{"cost", "input", "output", "bytes"} {
		t.Run("lower-"+field, func(t *testing.T) {
			lower := m
			switch field {
			case "cost":
				lower.Config.Budget.CostMicros--
			case "input":
				lower.Config.Budget.InputTokens--
			case "output":
				lower.Config.Budget.OutputTokens--
			case "bytes":
				lower.Config.Budget.Bytes--
			}
			if _, err := readMonitorApproval(path, lower); err == nil {
				t.Fatal("accepted reduced reservation")
			}
		})
	}
	changed := m
	changed.Config.Budget.Bytes++
	reject(changed)
	changed = m
	changed.OwnerID = "other"
	reject(changed)
	changed = m
	changed.Config.Source = "rollout"
	reject(changed)
	changed = m
	changed.Config.Delivery = contract.DeliveryRule{Incident: true}
	reject(changed)
	changed = m
	changed.Config.Collection = &contract.CollectionRule{Mode: "scheduled", IntervalSeconds: 300, MaxSeconds: 10}
	reject(changed)
	changed = m
	changed.Config.Fields = []string{"metadata", "output", "logs"}
	reject(changed)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(string(raw), "{", `{"token":"never",`, 1),
		strings.Replace(string(raw), "{", `{"id":"review",`, 1),
		strings.Replace(string(raw), `"ownerId"`, `"OwnerID"`, 1),
		string(raw) + " []",
		string(raw) + strings.Repeat(" ", 1<<20),
	} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		reject(m)
	}
	a.Unattended = false
	write(a)
	reject(m)
	a.Unattended = true
	write(a, a)
	reject(m)
	a.ExpiresAt = time.Now().Add(-time.Second)
	write(a)
	reject(m)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reject(m)
}

package ai_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

type nativeHTTPCluster struct {
	transferCluster
	host string
}

func (c nativeHTTPCluster) RESTConfigForCluster(_ context.Context, cluster, user string, groups []string) (*rest.Config, error) {
	if cluster != "local" {
		return nil, contract.ErrDispatchDenied
	}
	return &rest.Config{Host: c.host, Impersonate: rest.ImpersonationConfig{UserName: user, Groups: groups}}, nil
}

// Exercise the same registry wiring as startup with a real scope fingerprint.
// A second call must still match the original pin after bytes were charged.
func TestPinnedNativeCollection(t *testing.T) {
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}}
	ctx := auth.ContextWithUser(t.Context(), u)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	route, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const target = "apps/v1/deployments/dev/web/id"
	q := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, InvestigationID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: p.BindingID, PolicyRev: 1,
		RouteID: route.ID, RouteRev: 1, AgentID: "sre", AgentRev: 1, Model: "review", Profile: "restricted", Namespaces: []string{"dev"}, Targets: []string{target},
		Fields: []string{"status", "metadata", "event"}, Tools: []string{"deployment-status", "events"}, Since: now.Add(-time.Minute), Until: now.Add(time.Minute), ExpiresAt: now.Add(time.Hour), MaxBytes: 128 << 10}
	rules := []contract.Policy{{Effect: "allow", ActorIDs: []string{u.ID}, Groups: []string{"ops"}, Profile: q.Profile, Namespaces: q.Namespaces, Targets: q.Targets, Fields: q.Fields, Tools: q.Tools, ExpiresAt: q.ExpiresAt}}
	p.Grants = []contract.ExportGrant{{ID: uuid.NewString(), RouteID: route.ID, RouteRev: 1, AgentID: q.AgentID, AgentRev: 1, Model: q.Model, Rules: rules}}
	must(s.PutPolicies(ctx, "admin", p))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/apis/apps/v1/namespaces/dev/deployments/web" ||
			r.Header.Get("Impersonate-User") != u.KubernetesUsername || !slices.Equal(r.Header.Values("Impersonate-Group"), u.KubernetesGroups) {
			t.Error("unexpected target or impersonation headers")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"id"},"status":{"readyReplicas":2}}`)
	}))
	defer server.Close()
	cluster := nativeHTTPCluster{host: server.URL}
	reg := &ai.Registry{Store: s}
	svc := &ai.Service{Agents: reg, Store: s, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}, Clients: cluster}
	c := native.Collector{Clients: cluster, Authorize: svc.AuthorizeCollection}
	reg.Tools = c.Tools()
	run, err := reg.Pin(ctx, q, func(_ context.Context, requested contract.Scope) (contract.Decision, error) {
		requested.Groups = u.KubernetesGroups
		return ai.Decide(requested, rules), nil
	})
	must(err)
	ref := ai.ToolRef{ID: "deployment-status", Version: 1}
	for range 2 {
		e, err := run.Call(ctx, ref, target)
		must(err)
		if !contract.SameScope(e.Scope, run.Scope()) {
			t.Fatal("projection lost the run fingerprint")
		}
		if !e.Available || string(e.Sanitized) != `{"status":{"readyReplicas":2}}` {
			t.Fatalf("unexpected evidence %s", e.Sanitized)
		}
	}
	reads := requests.Load()
	if reads != 2 {
		t.Fatalf("got %d reads, want 2", reads)
	}
	if _, err := c.Collect(ctx, run.Scope(), "events", []byte(`{"target":"`+target+`"}`)); err == nil || requests.Load() != reads {
		t.Fatal("events v1 upgraded to list without a new agent revision")
	}
	must(s.RevokeConnection(ctx, "admin", true, route.ID, route.Revision))
	if _, err := run.Call(ctx, ref, target); !errors.Is(err, contract.ErrDispatchDenied) || requests.Load() != reads {
		t.Fatal("read after route revocation", err)
	}
}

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

func TestScopedReadNative(t *testing.T) {
	const root = "apps/v1/deployments/dev/web/d1"
	const dep = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"d1"},"spec":{"selector":{"matchLabels":{"app":"web"}}},"status":{"readyReplicas":2,"conditions":[{"message":"private"}]}}`
	const rs = `{"apiVersion":"apps/v1","kind":"ReplicaSet","metadata":{"namespace":"dev","name":"set","uid":"r1","labels":{"app":"web"},"ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"d1","controller":true}]}}`
	const pod = `{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"dev","name":"ok","uid":"p1","labels":{"app":"web"},"ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"set","uid":"r1","controller":true}]}}`
	denied := strings.NewReplacer("ok", "private", "p1", "p2").Replace(pod)
	replaced := strings.NewReplacer("ok", "replaced", "p1", "p3").Replace(pod)
	now := time.Now().UTC()
	u := &auth.User{ID: "id", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"devs"}}
	s := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: "local", Generation: "local", BindingID: "binding", AccessID: "access", AccessRev: 1, ReadPrincipal: u.KubernetesUsername, Intent: "investigate", ContextTarget: root, Targets: []string{root}, Namespaces: []string{"dev"}, Tools: []string{"dependency-graph", "events", "deployment-status"}, Fields: []string{"graph", "event", "status"}, Since: now.Add(-time.Hour), ExpiresAt: now.Add(time.Minute)}
	var childDenied atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Impersonate-User") != "alice" || !slices.Equal(r.Header.Values("Impersonate-Group"), []string{"devs"}) {
			t.Error("missing impersonation")
		}
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/dev/deployments/web":
			io.WriteString(w, dep)
		case "/apis/apps/v1/namespaces/dev/replicasets", "/api/v1/namespaces/dev/pods":
			if q.Get("labelSelector") != "app=web" || q.Get("limit") != "8" {
				t.Errorf("unbounded discovery %s", r.URL)
			}
			if strings.HasSuffix(r.URL.Path, "pods") {
				io.WriteString(w, `{"kind":"PodList","apiVersion":"v1","items":[`+pod+","+denied+","+replaced+`]}`)
			} else {
				io.WriteString(w, `{"kind":"ReplicaSetList","apiVersion":"apps/v1","items":[`+rs+`]}`)
			}
		case "/apis/apps/v1/namespaces/dev/replicasets/set":
			io.WriteString(w, rs)
		case "/api/v1/namespaces/dev/pods/ok":
			io.WriteString(w, pod)
		case "/api/v1/namespaces/dev/pods/replaced":
			io.WriteString(w, strings.Replace(replaced, "p3", "new", 1))
		case "/api/v1/namespaces/dev/pods/private":
			childDenied.Store(true)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/namespaces/dev/events":
			if q.Get("fieldSelector") != "involvedObject.uid=d1" || q.Get("limit") != "32" {
				t.Errorf("unbounded events %s", r.URL)
			}
			io.WriteString(w, `{"kind":"EventList","apiVersion":"v1","items":[{"apiVersion":"v1","kind":"Event","metadata":{"name":"note","namespace":"dev","uid":"e1","creationTimestamp":"`+now.Format(time.RFC3339)+`"},"involvedObject":{"apiVersion":"apps/v1","kind":"Deployment","name":"web","namespace":"dev","uid":"d1"},"type":"Warning","reason":"PrivateReason","message":"private"}]}`)
		default:
			t.Errorf("unexpected read %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	calls := 0
	c := native.Collector{Clients: nativeHTTPCluster{host: server.URL}, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
		calls++
		return u, contract.Decision{Allowed: true, Scope: s, Level: 1}, nil
	}}
	for _, tool := range c.Tools() {
		if tool.Collect == nil || !slices.Contains(s.Tools, tool.ID) {
			continue
		}
		if tool.ID == "dependency-graph" && tool.Version == 1 {
			if _, err := tool.Collect(t.Context(), s, root); err == nil {
				t.Error("v1 permitted discovery")
			}
			continue
		}
		src, err := tool.Collect(t.Context(), s, root)
		if err != nil {
			t.Fatal(tool.ID, err)
		}
		want := []contract.ReadPin{{Target: root, Verb: "get"}}
		switch tool.ID {
		case "dependency-graph":
			for _, pin := range []string{"apps/v1/replicasets/dev/set/r1", "core/v1/pods/dev/ok/p1"} {
				want = append(want, contract.ReadPin{Target: pin, Verb: "get"}, contract.ReadPin{Target: pin, Verb: "list"})
			}
		case "events":
			want = append(want, contract.ReadPin{Target: "core/v1/events/dev/note/e1", Verb: "list"})
		}
		if !slices.Equal(src.ReadPins, want) {
			t.Errorf("wrong %s pins %v", tool.ID, src.ReadPins)
		}
		raw := string(src.Raw)
		if strings.Contains(strings.ToLower(raw), "private") {
			t.Errorf("%s leaked %s", tool.ID, raw)
		}
		if tool.ID == "dependency-graph" && (src.Complete || !childDenied.Load() || !strings.Contains(raw, `"nodeCount":3`) || !strings.Contains(raw, `"edgeCount":2`)) {
			t.Errorf("wrong partial graph %s", raw)
		}
	}
	if calls != 6 {
		t.Errorf("expected authorization before and after each collection, got %d", calls)
	}
	const podTarget = "core/v1/pods/dev/ok/p1"
	s.ContextTarget = podTarget
	s.Targets = []string{podTarget}
	for _, tool := range c.Tools() {
		if tool.ID != "dependency-graph" || tool.Version != 2 {
			continue
		}
		src, err := tool.Collect(t.Context(), s, podTarget)
		want := []contract.ReadPin{{Target: podTarget, Verb: "get"}, {Target: "apps/v1/replicasets/dev/set/r1", Verb: "get"}}
		if err != nil || !slices.Equal(src.ReadPins, want) || !strings.Contains(string(src.Raw), `"nodeCount":2`) {
			t.Fatalf("wrong Pod graph %v %s %v", src.ReadPins, src.Raw, err)
		}
	}
	// A broadened tool list cannot enable legacy logs on a model access read.
	s.Tools = append(s.Tools, "logs")
	s.Fields = append(s.Fields, "logs")
	s.Profile = "extended"
	before := calls
	if _, err := c.Collect(t.Context(), s, "logs", []byte(`{"target":"core/v1/pods/dev/ok/p1"}`)); err == nil || calls != before {
		t.Errorf("access scope entered legacy logs: %v", err)
	}
}

func TestScopedReadNativeOptionalEvents(t *testing.T) {
	const root = "core/v1/pods/dev/web/p1"
	user := &auth.User{ID: "id", SessionID: "session", KubernetesUsername: "alice"}
	for _, mode := range []string{"empty", "forbidden", "503", "502", "429", "408", "401", "replaced", "revoked", "legacy", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := contract.Scope{ActorID: user.ID, SessionID: user.SessionID, ClusterID: "local", Generation: "local", BindingID: "binding", AccessID: "access", AccessRev: 1, ReadPrincipal: user.KubernetesUsername, Intent: "investigate", ContextTarget: root, Targets: []string{root}, Namespaces: []string{"dev"}, Tools: []string{"events"}, Fields: []string{"event"}, Since: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(time.Minute)}
			if mode == "legacy" {
				s.AccessID, s.AccessRev, s.ReadPrincipal = "", 0, ""
			}
			var reads, lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Impersonate-User") != "alice" {
					t.Error("missing impersonation")
				}
				switch r.URL.Path {
				case "/api/v1/namespaces/dev/pods/web":
					uid := "p1"
					if reads.Add(1) == 2 && mode == "replaced" {
						uid = "p2"
					}
					io.WriteString(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"dev","name":"web","uid":"`+uid+`"}}`)
				case "/api/v1/namespaces/dev/events":
					lists.Add(1)
					if mode == "cancelled" {
						cancel()
					}
					if code := map[string]int{"503": 503, "502": 502, "429": 429, "408": 408, "401": 401}[mode]; code != 0 {
						w.WriteHeader(code)
						return
					}
					if mode == "forbidden" || mode == "revoked" {
						w.WriteHeader(http.StatusForbidden)
						io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403,"message":"private"}`)
						return
					}
					io.WriteString(w, `{"apiVersion":"v1","kind":"EventList","items":[]}`)
				default:
					t.Errorf("unexpected path %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			checks := 0
			collector := native.Collector{Clients: nativeHTTPCluster{host: server.URL}, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
				checks++
				if mode == "revoked" && checks == 2 {
					return nil, contract.Decision{}, contract.ErrDispatchDenied
				}
				return user, contract.Decision{Allowed: true, Scope: s, Level: 1}, nil
			}}
			for _, tool := range collector.Tools() {
				if tool.ID != "events" || tool.Version != 2 {
					continue
				}
				src, err := tool.Collect(ctx, s, root)
				if lists.Load() != 1 {
					t.Fatal("event list not attempted exactly once")
				}
				switch mode {
				case "401", "legacy":
					if !errors.Is(err, contract.ErrDispatchUnavailable) {
						t.Fatalf("expected fatal event response: %v", err)
					}
				case "cancelled":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("lost cancellation: %v", err)
					}
				case "revoked", "replaced":
					if reads.Load() != 2 || !errors.Is(err, contract.ErrDispatchDenied) || len(src.ReadPins) != 0 {
						t.Fatalf("lost post-check: reads %d error %v", reads.Load(), err)
					}
				default:
					if err != nil || checks != 2 || reads.Load() != 2 || src.Kind != "event" || src.Verb != "get" || src.Target != root || src.Complete || src.Truncated || src.Raw != nil || !slices.Equal(src.ReadPins, []contract.ReadPin{{Target: root, Verb: "get"}}) {
						t.Fatalf("optional events not safely omitted: reads %d checks %d error %v", reads.Load(), checks, err)
					}
				}
				return
			}
			t.Fatal("missing events v2")
		})
	}
}

func TestScopedReadNativeGraphBounds(t *testing.T) {
	const root = "apps/v1/deployments/dev/web/d1"
	const rs = `{"apiVersion":"apps/v1","kind":"ReplicaSet","metadata":{"namespace":"dev","name":"rs-N","uid":"r-N","labels":{"app":"web"},"ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"d1","controller":true}]}}`
	for _, mode := range []string{"continued", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			sets := []string{}
			for _, id := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
				sets = append(sets, strings.ReplaceAll(rs, "-N", "-"+id))
				if mode == "continued" {
					break
				}
			}
			var podLists, podGets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				const path = "/apis/apps/v1/namespaces/dev/replicasets"
				switch r.URL.Path {
				case "/apis/apps/v1/namespaces/dev/deployments/web":
					io.WriteString(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"d1"},"spec":{"selector":{"matchLabels":{"app":"web"}}}}`)
				case path:
					io.WriteString(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[`+strings.Join(sets, ",")+`]}`)
				case "/api/v1/namespaces/dev/pods":
					podLists.Add(1)
					io.WriteString(w, `{"apiVersion":"v1","kind":"PodList","metadata":{"continue":"private"},"items":[{"kind":"Pod","apiVersion":"v1","metadata":{"name":"private","uid":"p","namespace":"dev","labels":{"app":"web"},"ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"rs-1","uid":"r-1","controller":true}]}}]}`)
				case "/api/v1/namespaces/dev/pods/private":
					podGets.Add(1)
					w.WriteHeader(http.StatusForbidden)
				default:
					if id, ok := strings.CutPrefix(r.URL.Path, path+"/rs-"); ok {
						io.WriteString(w, strings.ReplaceAll(rs, "-N", "-"+id))
						return
					}
					t.Errorf("unexpected path %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			user := &auth.User{ID: "id", SessionID: "session", KubernetesUsername: "alice"}
			s := contract.Scope{ActorID: user.ID, SessionID: user.SessionID, ClusterID: "local", Generation: "local", BindingID: "binding", AccessID: "access", AccessRev: 1, ReadPrincipal: user.KubernetesUsername, Intent: "investigate", ContextTarget: root, Targets: []string{root}, Namespaces: []string{"dev"}, Tools: []string{"dependency-graph"}, Fields: []string{"graph"}, Since: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(time.Minute)}
			c := native.Collector{Clients: nativeHTTPCluster{host: server.URL}, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
				return user, contract.Decision{Allowed: true, Scope: s, Level: 1}, nil
			}}
			for _, tool := range c.Tools() {
				if tool.ID != "dependency-graph" || tool.Version != 2 {
					continue
				}
				src, err := tool.Collect(t.Context(), s, root)
				var want int32
				if mode == "continued" {
					want = 1
				}
				if err != nil || src.Complete || src.Truncated || len(src.ReadPins) != 1+2*len(sets) || podLists.Load() != want || podGets.Load() != want {
					t.Fatalf("unexpected graph complete=%v truncated=%v pins=%d pod lists=%d gets=%d err=%v", src.Complete, src.Truncated, len(src.ReadPins), podLists.Load(), podGets.Load(), err)
				}
				return
			}
			t.Fatal("missing graph v2")
		})
	}
}

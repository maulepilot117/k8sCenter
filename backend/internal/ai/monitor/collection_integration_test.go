package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	authz "k8s.io/api/authorization/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Use real client-go requests for both live authorization and collection.
// The prefixed endpoint distinguishes projected reads from UID checks.
type collectionCluster struct {
	*monitorFixture
	host string
}

func (c collectionCluster) RESTConfigForCluster(_ context.Context, cluster, user string, groups []string) (*rest.Config, error) {
	if cluster != "local" || user != "kubecenter-monitor:watch" || len(groups) != 0 {
		c.t.Fatal("wrong collection principal")
	}
	return &rest.Config{Host: c.host + "/collect", Impersonate: rest.ImpersonationConfig{UserName: user}}, nil
}
func (c collectionCluster) ClientForCluster(_ context.Context, cluster, user string, groups []string) (kubernetes.Interface, error) {
	if cluster != "local" || !(user == "alice" && slices.Equal(groups, []string{"ops"}) || user == "kubecenter-monitor:watch" && len(groups) == 0) {
		c.t.Fatal("wrong reviewer")
	}
	return kubernetes.NewForConfig(&rest.Config{Host: c.host, ContentConfig: rest.ContentConfig{ContentType: "application/json"}, Impersonate: rest.ImpersonationConfig{UserName: user, Groups: groups}})
}
func (c collectionCluster) DynamicClientForCluster(_ context.Context, cluster, user string, groups []string) (dynamic.Interface, error) {
	if cluster != "local" || !(user == "alice" && slices.Equal(groups, []string{"ops"}) || user == "kubecenter-monitor:watch" && len(groups) == 0) {
		c.t.Fatal("wrong UID reader")
	}
	return dynamic.NewForConfig(&rest.Config{Host: c.host, Impersonate: rest.ImpersonationConfig{UserName: user, Groups: groups}})
}

func TestMonitorCollectionIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, mode, deny string
		duringRead       bool
	}{
		{"deployment", "scheduled", "", false},
		{"pod", "continuous", "", false},
		{"owner-denied", "continuous", "alice", false},
		{"delegate-denied", "continuous", "kubecenter-monitor:watch", false},
		{"owner-revoked-during-read", "continuous", "alice", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := monitorDB(t)
			repo := store.NewAIStore(db, "local", strings.Repeat("k", 32))
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC().Truncate(time.Minute)
			rule := contract.CollectionRule{Mode: tc.mode, IntervalSeconds: 60, MaxSeconds: 10}
			tool, fields, target := "deployment-status", []string{"output", "status"}, "apps/v1/deployments/prod/web/u"
			resource, group, apiPath := "deployments", "apps", "/apis/apps/v1/namespaces/prod/deployments/web"
			object := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"prod","name":"web","uid":"u"},"status":{"replicas":5,"readyReplicas":3}}`
			if tc.mode == "continuous" {
				rule.WindowSeconds, rule.MaxLines, rule.MaxBytes, rule.SampleEvery = 60, 50, 4096, 1
				tool, fields, target = "logs", []string{"logs", "output"}, "core/v1/pods/prod/web/u"
				resource, group, apiPath = "pods", "", "/api/v1/namespaces/prod/pods/web"
				object = `{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"prod","name":"web","uid":"u"},"spec":{"containers":[{"name":"app"}]}}`
			}
			var revoke atomic.Bool
			var ownerChecks, delegateChecks, reads, logs atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user := r.Header.Get("Impersonate-User")
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
					var review authz.SelfSubjectAccessReview
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&review) != nil || review.Spec.ResourceAttributes == nil {
						t.Error("invalid review")
						w.WriteHeader(400)
						return
					}
					a := review.Spec.ResourceAttributes
					if a.Verb != "get" || a.Resource != resource || a.Group != group || a.Version != "v1" || a.Namespace != "prod" || a.Name != "web" || (a.Subresource != "" && (a.Subresource != "log" || resource != "pods")) {
						t.Errorf("unexpected review %+v", a)
					}
					review.Status.Allowed = true
					if a.Subresource == "log" {
						if user == "alice" {
							ownerChecks.Add(1)
						} else if user == "kubecenter-monitor:watch" {
							delegateChecks.Add(1)
						} else {
							t.Error("unexpected principal")
						}
						review.Status.Allowed = !(revoke.Load() && user == tc.deny)
					}
					if err := json.NewEncoder(w).Encode(review); err != nil {
						t.Error(err)
					}
				case apiPath, "/collect" + apiPath:
					if r.Method != "GET" {
						t.Error("unexpected write")
					}
					if strings.HasPrefix(r.URL.Path, "/collect") {
						reads.Add(1)
						if user != "kubecenter-monitor:watch" {
							t.Error("unapproved read")
						}
					}
					fmt.Fprint(w, object)
				case "/collect/api/v1/namespaces/prod/pods/web/log":
					if user != "kubecenter-monitor:watch" || r.Method != "GET" || r.URL.Query().Get("container") != "app" {
						t.Error("unapproved log request")
					}
					logs.Add(1)
					if tc.duringRead {
						revoke.Store(true)
					}
					w.Header().Set("Content-Type", "text/plain")
					fmt.Fprintf(w, "%s ERROR private-canary\n%s ok\n", now.Add(-time.Second).Format(time.RFC3339), now.Add(-time.Second).Format(time.RFC3339))
				default:
					t.Error("unexpected path", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			c := contract.MonitorConfig{IdentityID: "watch", GrantID: uuid.NewString(), Source: tc.mode, Target: target, Collection: &rule, Fields: fields, Severity: "warning",
				Budget:       contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 512, InputKnown: true, OutputTokens: 128, OutputKnown: true, CostKnown: true, CostMicros: 1000, Currency: "USD"},
				QueueSeconds: 300, CooldownSeconds: 1, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
			a := monitorApproval{ID: c.IdentityID, OwnerID: "owner", OwnerUsername: "alice", ClusterID: "local", Generation: "g", BindingID: "b", GrantID: c.GrantID, RouteID: uuid.NewString(), RouteRev: 1, Source: c.Source, Target: c.Target, Collection: &rule, Budget: c.Budget, ExpiresAt: now.Add(time.Hour)}
			raw, err := json.Marshal([]monitorApproval{a})
			must(err)
			path := filepath.Join(t.TempDir(), "approval.json")
			must(os.WriteFile(path, raw, 0600))
			f := &monitorFixture{t: t}
			f.agent = contract.AgentRevision{ID: uuid.NewString(), Revision: 1, ActiveRev: 1, State: "published", Config: contract.AgentConfig{
				Name: "Monitor", Description: "Inspect target", Instructions: "Explain evidence", ClusterID: "local", BindingID: a.BindingID, RouteID: a.RouteID, RouteRev: 1, Model: "model", Profile: "balanced",
				Groups: []string{"ops"}, Namespaces: []string{"prod"}, Fields: c.Fields, Tools: []contract.ToolRef{{ID: tool, Version: 1}}, MaxLevel: 1, MaxCalls: 1, MaxSeconds: 10, MaxBytes: 8192}}
			allow := contract.Policy{Effect: "allow", Groups: []string{"ops"}, Namespaces: []string{"prod"}, Targets: []string{target}, Fields: c.Fields, Tools: []string{tool}, Profile: "balanced", ExpiresAt: a.ExpiresAt}
			f.policy = contract.PolicySet{ClusterID: "local", Generation: "g", BindingID: a.BindingID, Revision: 1, Grants: []contract.ExportGrant{{ID: a.GrantID, RouteID: a.RouteID, RouteRev: 1, AgentID: f.agent.ID, AgentRev: 1, Model: "model", Rules: []contract.Policy{allow}}}}
			f.connection = contract.Connection{ID: a.RouteID, Revision: 1, Kind: "litellm", Endpoint: "https://gateway.example", HasCredential: true, Shared: true, OwnerID: "owner", TemplateID: uuid.NewString(), TemplateRev: 1}
			clients := collectionCluster{f, server.URL}
			service := &ai.Service{Store: f, Clients: clients, Router: &ai.Router{Policies: f, Store: f, Destinations: &ai.DestinationPolicy{}}, Agents: &ai.Registry{Store: f, Tools: ai.NativeTools()}}
			owner := &auth.User{ID: "owner", Provider: "local", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}}
			mgr := &MonitorService{Store: repo, Authority: NewAuthority(service, path, func(context.Context, string, string) (*auth.User, error) { return owner, nil })}
			m, err := mgr.Create(ctx, owner, "local", c)
			must(err)
			m, err = mgr.Change(ctx, owner, "local", m.ID, Change{Revision: m.Revision, Action: "activate"})
			must(err)
			_, err = db.Pool.Exec(ctx, "UPDATE ai_monitor_windows SET activated_at=$2,next_at=$2 WHERE monitor_id=$1", m.ID, now.Add(-time.Hour))
			must(err)
			ownerChecks.Store(0)
			delegateChecks.Store(0)
			revoke.Store(tc.deny != "" && !tc.duringRead)
			scheduler := Scheduler{Service: mgr, Store: repo, Read: NewCollection(mgr, clients), Paused: func() bool { return false }}
			tickErr := scheduler.Tick(ctx, now)
			ids, err := repo.MonitorRunIDs(ctx, m.ID, m.Revision)
			must(err)
			if tc.deny != "" {
				updated, err := repo.Monitor(ctx, m.ID)
				must(err)
				if !errors.Is(tickErr, contract.ErrDispatchDenied) || len(ids) != 0 || updated.State != "suspended" || ownerChecks.Load() == 0 || tc.deny != "alice" && delegateChecks.Load() == 0 {
					t.Fatalf("denial failed: %v jobs=%d reads=%d logs=%d", tickErr, len(ids), reads.Load(), logs.Load())
				}
				if tc.duringRead {
					if logs.Load() != 1 || ownerChecks.Load() < 2 {
						t.Fatal("owner was not rechecked after reading logs")
					}
				} else if logs.Load() != 0 || reads.Load() != 0 {
					t.Fatal("read after revocation")
				}
				return
			}
			must(tickErr)
			if len(ids) != 1 || reads.Load() == 0 {
				t.Fatalf("jobs=%d reads=%d", len(ids), reads.Load())
			}
			run, err := repo.MonitorRun(ctx, ids[0])
			must(err)
			result := run.Collection
			if result == nil || !run.Held || strings.Contains(run.Prompt, "private-canary") {
				t.Fatal("missing or unsafe collection")
			}
			if tc.mode == "scheduled" {
				if result.Replicas == nil || *result.Replicas != 5 || result.Ready == nil || *result.Ready != 3 || result.Logs != nil || logs.Load() != 0 {
					t.Fatal("incorrect deployment projection")
				}
			} else if result.Logs == nil || result.Logs.Lines != 2 || result.Logs.Errors != 1 || logs.Load() != 1 || ownerChecks.Load() < 2 || delegateChecks.Load() < 2 {
				t.Fatalf("missing log summary or live checks: %+v", result.Logs)
			}
		})
	}
}

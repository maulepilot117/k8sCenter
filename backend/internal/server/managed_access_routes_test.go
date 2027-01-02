package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

type managedTestHub string

func (h managedTestHub) Ready(_ context.Context, _ access.Target, _ string) (*rest.Config, error) {
	return &rest.Config{Host: string(h)}, nil
}

func TestManagedAccessRoutes(t *testing.T) {
	ctx := t.Context()
	db := modelChoiceDB(t)
	policy := store.NewAccessStore(db.Pool)
	template := testServer(t)
	local := auth.NewLocalProvider(store.NewUserStore(db.Pool), template.Logger)
	registry := auth.NewProviderRegistry()
	registry.RegisterCredential("local", "Local", local)
	var calls atomic.Int32
	var hold atomic.Bool
	var pauseDiscovery atomic.Bool
	probing, resume := make(chan struct{}), make(chan struct{})
	started, release := make(chan struct{}), make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasPrefix(r.Header.Get("Impersonate-User"), "k8sc:u:") || len(r.Header.Values("Impersonate-Group")) != 1 || !strings.HasPrefix(r.Header.Get("Impersonate-Group"), "k8sc:g:") {
			t.Error("incorrect managed identity")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			if pauseDiscovery.CompareAndSwap(true, false) {
				close(probing)
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprint(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
		case "/api/v1/namespaces/team-a/pods":
			if hold.Load() {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(403)
		}
	}))
	defer target.Close()
	srv := New(Deps{Pilot: &ManagedAccess{Policy: policy, Hub: managedTestHub(target.URL)}, Config: template.Config, Logger: template.Logger, TokenManager: template.TokenManager, LocalAuth: local, AuthRegistry: registry, OIDCStateStore: auth.NewOIDCStateStore(), Sessions: auth.NewSessionStore(), AuditLogger: template.AuditLogger, RateLimiter: middleware.NewRateLimiter(), ReadyFn: func() bool { return true }})
	token, _ := loginAdmin(t, srv)
	check := func(token string, path string, code int, gen string) {
		t.Helper()
		req := authedRequest("GET", "/api/v1"+path, token, "")
		if gen != "" {
			req.Header.Set("X-Cluster-ID", "hub")
			req.Header.Set("X-Cluster-Generation", gen)
		}
		w := serve(srv, req)
		if w.Code != code {
			t.Fatalf("%s: %d want %d %s", path, w.Code, code, w.Body.String())
		}
	}
	check(token, "/auth/me", 200, "")
	check(token, "/access/targets", 200, "")
	check(token, "/resources/pods", 404, "")
	check(token, "/clusters", 404, "")
	check(token, "/admin/access/principals", 200, "")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	member, err := local.CreateUser(ctx, "regular", "password1234", []string{"user"}, nil)
	must(err)
	memberToken, _, err := srv.issueSignInTokens(httptest.NewRecorder(), member, false, member.SessionEpoch)
	must(err)
	check(memberToken, "/admin/access/principals", 403, "")
	admin, err := srv.TokenManager.ValidateAccessToken(token)
	must(err)
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "hub", "in-cluster"))
	must(policy.StageShadowCatalog(ctx, admin.Subject, access.Target{ID: "hub", Generation: "local", Marker: "marker"}, []access.Entry{{TargetID: "hub", Generation: "local", Namespace: "team-a", NamespaceUID: "ns-a", Role: "kc-reader", RoleUID: "role", BindingName: "kc-reader", BindingUID: "bind", RulesDigest: strings.Repeat("b", 64), Approved: true}}))
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	var id string
	for _, p := range snap.Principals {
		if p.Subject == member.ID {
			id = p.ID
		}
	}
	path := "/access/targets/hub/namespaces/team-a/pods"
	check(token, path, 403, "local")
	check(memberToken, path, 403, "local")
	change := func(c access.Change) access.Review {
		t.Helper()
		b, err := json.Marshal(c)
		must(err)
		req := authedRequest("POST", "/api/v1/admin/access/preview", token, string(b))
		w := serve(srv, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var out struct{ Data access.Review }
		must(json.Unmarshal(w.Body.Bytes(), &out))
		req = authedRequest("POST", "/api/v1/admin/access/commit", token, fmt.Sprintf(`{"previewId":%q}`, out.Data.ID))
		req.Header.Set("Idempotency-Key", uuid.NewString())
		w = serve(srv, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return out.Data
	}
	w := serve(srv, authedRequest("POST", "/api/v1/admin/access/preview", token, `{}`))
	if w.Code != 428 {
		t.Fatal(w.Code)
	}
	grantStepUp(t, srv, token)
	g := change(access.Change{Reason: "grant", CreateGroups: []access.Group{{Provider: "local", Instance: "local", Name: "team"}}}).Change.CreateGroups[0]
	change(access.Change{Reason: "membership", Members: []access.MemberEdit{{PrincipalID: id, GroupID: g.ID, Add: true}}})
	grant := change(access.Change{Reason: "role", Add: []access.Grant{{GroupID: g.ID, EntryID: snap.Catalog[0].ID}}}).Change.Add[0]
	check(token, "/admin/access/history", 200, "")
	check(token, path, 403, "local")
	check(memberToken, path, 409, "old")
	check(memberToken, path, 409, "")
	check(memberToken, strings.ReplaceAll(path, "team-a", "team-b"), 403, "local")
	check(memberToken, strings.ReplaceAll(path, "pods", "secrets"), 403, "local")
	if calls.Load() != 0 {
		t.Fatal("denied request contacted target")
	}
	check(memberToken, "/access/targets", 200, "")
	check(memberToken, path, 200, "local")
	check(memberToken, "/access/targets/hub/permissions?namespace=team-a", 200, "local")
	hold.Store(true)
	deferred := make(chan int, 1)
	go func() {
		req := authedRequest("GET", "/api/v1"+path, memberToken, "")
		req.Header.Set("X-Cluster-ID", "hub")
		req.Header.Set("X-Cluster-Generation", "local")
		deferred <- serve(srv, req).Code
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("delayed read did not reach Kubernetes")
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	before := calls.Load()
	change(access.Change{Reason: "end", Revoke: []string{grant.ID}})
	close(release)
	if status := <-deferred; status != 409 {
		t.Fatalf("stale read returned %d", status)
	}
	check(memberToken, path, 403, "local")
	if calls.Load() != before {
		t.Fatal("revoked request contacted target")
	}
	replacement := change(access.Change{Reason: "restore", Add: []access.Grant{{GroupID: g.ID, EntryID: snap.Catalog[0].ID}}}).Change.Add[0]
	pauseDiscovery.Store(true)
	listResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		listResult <- serve(srv, authedRequest("GET", "/api/v1/access/targets", memberToken, ""))
	}()
	select {
	case <-probing:
	case <-time.After(5 * time.Second):
		t.Fatal("expected readiness probe")
	}
	change(access.Change{Reason: "retire during discovery", Revoke: []string{replacement.ID}})
	close(resume)
	result := <-listResult
	if result.Code != 200 || strings.Contains(result.Body.String(), "team-a") {
		t.Fatal("returned retired assignment", result.Code)
	}
	change(access.Change{Reason: "suspend", Suspend: []access.Suspension{{PrincipalID: id, Suspend: true}}})
	check(memberToken, "/auth/me", 401, "")
	// Repeat registration with production-like resource dependencies.
	srv.Router = chi.NewRouter()
	srv.ResourceHandler = &resources.Handler{}
	srv.registerRoutes()
	check(token, "/ws/exec/team-a/pod/container", 404, "")
	check(token, "/ws/logs/team-a/pod/container", 404, "")
	check(token, "/ws/resources", 404, "")
	db.Close()
	request := authedRequest("POST", "/api/v1/auth/refresh", token, `{"refreshToken":"fixture"}`)
	if status := serve(srv, request).Code; status != 503 {
		t.Fatalf("temporary database outage returned %d", status)
	}
}

func TestPilotRulesStayNamespaced(t *testing.T) {
	u := access.WorkloadIdentity{Sources: []access.Source{{Role: "kc-editor", Namespace: "dev"}, {Role: "kc-reader", Namespace: "prod"}}}
	if len(pilotRules(u, "")) != 0 || len(pilotRules(u, "prod")) != 6 || len(pilotRules(u, "dev")) != 8 {
		t.Fatal("cross-namespace role union")
	}
}

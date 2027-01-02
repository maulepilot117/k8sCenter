package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

// TestManagedReplicaBursts exercises the managed read path under contention.
// Both routers use the same PostgreSQL database, with separate pools and
// session state. Only hub readiness and the Kubernetes endpoint are fixtures.
// Latency includes queueing from the common release of each burst. Pool wait
// time is cumulative across concurrent acquires, not wall-clock duration.
func TestManagedReplicaBursts(t *testing.T) {
	const (
		connections = 4
		members     = 4
		normal      = 16
	)
	ctx := t.Context()
	db := modelChoiceDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var reviews, lists atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Impersonate-User"), "k8sc:u:") ||
			len(r.Header.Values("Impersonate-Group")) != 1 || !strings.HasPrefix(r.Header.Get("Impersonate-Group"), "k8sc:g:") {
			t.Error("missing managed identity at target")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			reviews.Add(1)
			fmt.Fprint(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
		case "GET /api/v1/namespaces/blue/pods":
			lists.Add(1)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"PodList","items":[]}`)
		default:
			t.Errorf("unexpected target path %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer target.Close()

	var replicas [2]*Server
	var pools [2]*pgxpool.Pool
	for i := range replicas {
		cfg := db.Pool.Config()
		cfg.MaxConns, cfg.MinConns = connections, 0
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		must(err)
		t.Cleanup(pool.Close)
		pools[i] = pool
		template := testServer(t)
		users := store.NewUserStore(pool)
		local := auth.NewLocalProvider(users, template.Logger)
		reg := auth.NewProviderRegistry()
		reg.RegisterCredential("local", "Local", local)
		replicas[i] = New(Deps{
			Config: template.Config, Logger: template.Logger, TokenManager: template.TokenManager,
			TokenValidator: auth.NewTokenValidator(template.TokenManager, users),
			LocalAuth:      local, AuthRegistry: reg, AuditLogger: template.AuditLogger,
			RateLimiter: middleware.NewRateLimiter(), Sessions: auth.NewSessionStore(),
			Pilot: &ManagedAccess{Policy: store.NewAccessStore(pool), Hub: managedTestHub(target.URL)},
		})
	}
	policy := replicas[0].Pilot.Policy
	must(policy.ConfigurePilot(ctx, true))
	token, _ := loginAdmin(t, replicas[0])
	admin, err := replicas[0].TokenManager.ValidateAccessToken(token)
	must(err)
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "hub", "in-cluster"))
	must(policy.StageShadowCatalog(ctx, admin.Subject, access.Target{ID: "hub", Generation: "local", Marker: "marker"}, []access.Entry{{
		TargetID: "hub", Generation: "local", Namespace: "blue", NamespaceUID: "ns", Role: "kc-reader",
		RoleUID: "role", RulesDigest: strings.Repeat("b", 64), BindingName: "kc-reader", BindingUID: "bind", Approved: true,
	}}))
	change := func(c access.Change) access.Review {
		t.Helper()
		review, err := policy.PreviewShadow(ctx, admin.Subject, c)
		must(err)
		_, err = policy.CommitShadow(ctx, admin.Subject, review.ID, uuid.NewString())
		must(err)
		return review
	}
	group := change(access.Change{Reason: "load fixture", CreateGroups: []access.Group{{Provider: "local", Instance: "local", Name: "readers"}}}).Change.CreateGroups[0]
	var tokens [members]string
	var edits []access.MemberEdit
	for i := range tokens {
		s := replicas[i%len(replicas)]
		u, err := s.LocalAuth.CreateUser(ctx, fmt.Sprintf("reader%d", i), "password1234", []string{"user"}, nil)
		must(err)
		tokens[i], _, err = s.issueSignInTokens(httptest.NewRecorder(), u, false, u.SessionEpoch)
		must(err)
		claims, err := s.TokenManager.ValidateAccessToken(tokens[i])
		must(err)
		id, _, _, err := policy.AccessPrincipal(ctx, auth.UserFromClaims(claims))
		must(err)
		edits = append(edits, access.MemberEdit{PrincipalID: id, GroupID: group.ID, Add: true})
	}
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	grant := change(access.Change{Reason: "enable readers", Members: edits, Add: []access.Grant{{GroupID: group.ID, EntryID: snap.Catalog[0].ID}}}).Change.Add[0]

	burst := func(label string, n, want int, withdrawn time.Time) {
		t.Helper()
		beforeReviews, beforeLists := reviews.Load(), lists.Load()
		before := [2]*pgxpool.Stat{pools[0].Stat(), pools[1].Stat()}
		latencies := make([]time.Duration, n)
		statuses := make([]int, n)
		var ready, done sync.WaitGroup
		ready.Add(n)
		done.Add(n)
		start := make(chan struct{})
		var released time.Time
		for i := range n {
			go func() {
				defer done.Done()
				// Every signed session reaches both replicas.
				req := authedRequest(http.MethodGet, "/api/v1/access/targets/hub/namespaces/blue/pods", tokens[(i/2)%members], "")
				req.Header.Set("X-Cluster-ID", "hub")
				req.Header.Set("X-Cluster-Generation", "local")
				ready.Done()
				<-start
				statuses[i] = serve(replicas[i%2], req).Code
				latencies[i] = time.Since(released)
			}()
		}
		ready.Wait()
		released = time.Now()
		close(start)
		done.Wait()
		var first [2]time.Duration
		for i, status := range statuses {
			if status != want {
				t.Fatalf("%s replica %d request %d: HTTP %d, want %d", label, i%2, i, status, want)
			}
			if first[i%2] == 0 || latencies[i] < first[i%2] {
				first[i%2] = latencies[i]
			}
		}
		wantCalls := int64(0)
		if want == http.StatusOK {
			wantCalls = int64(n)
		}
		if checks, reads := reviews.Load()-beforeReviews, lists.Load()-beforeLists; checks != wantCalls || reads != wantCalls {
			t.Fatalf("%s target reviews=%d lists=%d, expected %d each", label, checks, reads, wantCalls)
		}
		slices.Sort(latencies)
		t.Logf("%s concurrent=%d status=%d p50=%s p95=%s max=%s target_reviews=%d pod_lists=%d",
			label, n, want, latencies[(n-1)/2], latencies[(95*n-1)/100], latencies[n-1], wantCalls, wantCalls)
		for i, pool := range pools {
			after := pool.Stat()
			t.Logf("%s replica=%d connections=%d/%d acquires=%d waits=%d cumulative_wait=%s canceled=%d",
				label, i, after.TotalConns(), after.MaxConns(), after.AcquireCount()-before[i].AcquireCount(),
				after.EmptyAcquireCount()-before[i].EmptyAcquireCount(), after.EmptyAcquireWaitTime()-before[i].EmptyAcquireWaitTime(),
				after.CanceledAcquireCount()-before[i].CanceledAcquireCount())
			if !withdrawn.IsZero() {
				t.Logf("replica=%d commit_return_to_first_denial=%s", i, released.Sub(withdrawn)+first[i])
			}
		}
	}
	burst("warmup", 2*members, http.StatusOK, time.Time{})
	burst("allowed", normal, http.StatusOK, time.Time{})
	burst("allowed-double", 2*normal, http.StatusOK, time.Time{})
	change(access.Change{Reason: "withdraw readers", Revoke: []string{grant.ID}})
	burst("withdrawn", normal, http.StatusForbidden, time.Now())
	burst("withdrawn-double", 2*normal, http.StatusForbidden, time.Time{})
}

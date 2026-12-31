package helm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/time/rate"
	"helm.sh/helm/v4/pkg/release/common"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/notifications"
)

type fakeNotifier struct {
	mu  sync.Mutex
	got []notifications.Notification
}

func (f *fakeNotifier) Emit(_ context.Context, n notifications.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, n)
}

// in returns what was emitted for namespace ns: other tests' rows share the database.
func (f *fakeNotifier) in(ns string) []notifications.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []notifications.Notification
	for _, n := range f.got {
		if n.ResourceNS == ns {
			out = append(out, n)
		}
	}
	return out
}

// fakePackage serves one Artifact Hub package whose versions (newest first)
// and availability the test changes between checks.
type fakePackage struct {
	mu       sync.Mutex
	versions []string
	down     bool
	ah       *ArtifactHub
}

func newFakePackage(t *testing.T, repo, name string, versions ...string) *fakePackage {
	t.Helper()
	f := &fakePackage{versions: versions}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/packages/helm/"+repo+"/"+name {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":""}`)
			return
		}
		fmt.Fprint(w, fxPkg{repo: repo, name: name, versions: f.versions}.versionBody(f.versions[0]))
	}))
	t.Cleanup(srv.Close)
	f.ah = NewArtifactHub(srv.URL)
	f.ah.limiter = rate.NewLimiter(rate.Inf, 1)
	return f
}

// set changes what the package serves and drops the client's cache.
func (f *fakePackage) set(down bool, versions ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	if len(versions) > 0 {
		f.versions = versions
	}
	f.ah.cache = newTTLCache(ahCacheTTL, ahCacheEntries, ahCacheBytes)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// seed records a local release deployed at version and, with link, links it.
func seed(t *testing.T, st *Store, ns, name, version string, link *Link) ReleaseKey {
	t.Helper()
	r := rel(ns, name)
	r.ChartVersion = version
	if _, err := st.UpsertSnapshots(t.Context(), "", []ReleaseSummary{r}); err != nil {
		t.Fatal(err)
	}
	k := ReleaseKey{"", ns, name}
	if link != nil {
		if err := st.ReplaceLink(t.Context(), k, link); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = st.PruneSnapshots(context.Background(), "", ns, nil, time.Now().Add(time.Hour)) })
	return k
}

func state(t *testing.T, st *Store, k ReleaseKey) Tracking {
	t.Helper()
	tr, err := st.Tracking(t.Context(), k.ClusterID, []ReleaseKey{k})
	if err != nil {
		t.Fatal(err)
	}
	return tr[k]
}

var ahLink = &Link{Kind: SourceArtifactHub, Ref: "bitnami/nginx", Chart: "nginx", Method: LinkManual, LinkedBy: "u"}

func TestChecker_NotifiesOncePerVersion(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)

	c.checkKey(t.Context(), k)
	c.checkKey(t.Context(), k)
	got := n.in(ns)
	if len(got) != 1 {
		t.Fatalf("two checks emitted %d notifications, want 1: %+v", len(got), got)
	}
	want := notifications.Notification{
		Source: notifications.SourceHelm, Severity: notifications.SeverityInfo,
		Title: "web: chart nginx 1.3.0 available", Message: "Deployed 1.2.3. Source: bitnami/nginx.",
		ResourceKind: "HelmRelease", ResourceNS: ns, ResourceName: "web", ResourceUID: "nginx@1.3.0",
	}
	if got[0] != want {
		t.Errorf("notification = %+v\nwant %+v", got[0], want)
	}
	if s := state(t, st, k).State; s == nil || s.Status != "linked" || s.Latest != "1.3.0" || s.LastNotified != "1.3.0" {
		t.Fatalf("state = %+v", s)
	}

	pkg.set(false, "1.4.0", "1.3.0", "1.2.3")
	c.checkKey(t.Context(), k)
	c.checkKey(t.Context(), k)
	if got = n.in(ns); len(got) != 2 || got[1].ResourceUID != "nginx@1.4.0" {
		t.Fatalf("after 1.4.0: %+v, want one more for 1.4.0", got)
	}
}

// Review Focus 4: after the 1.3.0 alert, an upgrade from the command line to
// 1.3.0 (and a rollback to 1.2.3) sends nothing more.
func TestChecker_CLIUpgradeNoRepeat(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	c.checkKey(t.Context(), k)

	for _, v := range []string{"1.3.0", "1.2.3"} {
		seed(t, st, ns, "web", v, nil)
		c.checkKey(t.Context(), k)
	}
	if got := n.in(ns); len(got) != 1 {
		t.Fatalf("emitted %d notifications, want only the first: %+v", len(got), got)
	}
	if s := state(t, st, k).State; s.LastNotified != "1.3.0" || s.Status != "linked" {
		t.Fatalf("state = %+v", s)
	}
}

// A version pulled from the source and later restored is not announced a
// second time, and an older version showing up meanwhile is not news.
func TestChecker_YankedAndRestoredNotRepeated(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	c.checkKey(t.Context(), k)

	pkg.set(false, "1.2.5", "1.2.3") // 1.3.0 yanked
	c.checkKey(t.Context(), k)
	pkg.set(false, "1.3.0", "1.2.5", "1.2.3") // and restored
	c.checkKey(t.Context(), k)
	if got := n.in(ns); len(got) != 1 {
		t.Fatalf("emitted %d notifications, want only the first 1.3.0: %+v", len(got), got)
	}
	if s := state(t, st, k).State; s.LastNotified != "1.3.0" {
		t.Fatalf("state = %+v, want last notified kept at 1.3.0", s)
	}
}

// Review Focus 3: an outage keeps what is known and announces nothing.
func TestChecker_UnreachableKeepsState(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	c.checkKey(t.Context(), k)

	pkg.set(true)
	c.checkKey(t.Context(), k)
	s := state(t, st, k).State
	if s.Status != "unreachable" || s.Latest != "1.3.0" || s.LastNotified != "1.3.0" {
		t.Fatalf("state = %+v, want unreachable keeping latest and last notified", s)
	}
	pkg.set(false)
	c.checkKey(t.Context(), k)
	if got := n.in(ns); len(got) != 1 {
		t.Fatalf("emitted %d notifications, want 1", len(got))
	}
	if s := state(t, st, k).State; s.Status != "linked" {
		t.Fatalf("state after recovery = %+v", s)
	}
}

func TestChecker_AmbiguousNoAlert(t *testing.T) {
	st := testStore(t)
	_, ah := newFakeAH(t, "nginx", 0,
		fxPkg{repo: "bitnami", name: "nginx", home: "https://bitnami.com", verified: true, versions: []string{"1.3.0", "1.2.3"}},
		fxPkg{repo: "other", name: "nginx", home: "https://other.example", versions: []string{"1.3.0", "1.2.3"}},
	)
	n := &fakeNotifier{}
	c := NewChecker(st, ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", nil)
	c.checkKey(t.Context(), k)

	tr := state(t, st, k)
	if tr.Link != nil || tr.State == nil || tr.State.Status != "ambiguous" || len(tr.State.Candidates) != 2 {
		t.Fatalf("tracking = %+v %+v, want ambiguous with 2 candidates and no link", tr.Link, tr.State)
	}
	if got := n.in(ns); len(got) != 0 {
		t.Fatalf("emitted %+v", got)
	}
}

// A clear winner is linked as matched and checked in the same pass.
func TestChecker_MatchedWinnerLinks(t *testing.T) {
	st := testStore(t)
	_, ah := newFakeAH(t, "nginx", 0,
		fxPkg{repo: "bitnami", name: "nginx", home: "https://h", source: "https://s1", versions: []string{"1.3.0", "1.2.3"}},
		fxPkg{repo: "mirror", name: "nginx", home: "https://mirror.example", versions: []string{"1.2.3"}},
	)
	n := &fakeNotifier{}
	c := NewChecker(st, ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", nil)
	c.checkKey(t.Context(), k)

	tr := state(t, st, k)
	if tr.Link == nil || tr.Link.Ref != "bitnami/nginx" || tr.Link.Method != LinkMatched {
		t.Fatalf("link = %+v, want bitnami/nginx matched", tr.Link)
	}
	if tr.State.Status != "linked" || tr.State.Latest != "1.3.0" {
		t.Fatalf("state = %+v", tr.State)
	}
}

// H8: a release the user unlinked is never matched again by the checker.
func TestChecker_UnlinkedNotRematched(t *testing.T) {
	st := testStore(t)
	f, ah := newFakeAH(t, "nginx", 0, fxPkg{repo: "bitnami", name: "nginx", versions: []string{"1.2.3"}})
	c := NewChecker(st, ah, &fakeNotifier{}, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	if err := st.ReplaceLink(t.Context(), k, nil); err != nil {
		t.Fatal(err)
	}
	c.checkKey(t.Context(), k)
	if f.requests.Load() != 0 {
		t.Fatalf("Artifact Hub was asked %d times about an unlinked release", f.requests.Load())
	}
	if tr := state(t, st, k); tr.Link != nil || tr.State.Status != StatusUnlinked {
		t.Fatalf("tracking = %+v %+v, want still unlinked", tr.Link, tr.State)
	}
}

// A check never overwrites a link the user changed while it ran.
func TestStore_CommitCheckRefusesChangedRelease(t *testing.T) {
	st := testStore(t)
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	seen := state(t, st, k)
	ok, err := st.CommitCheck(t.Context(), k, seen, nil, CheckState{Status: "linked", Latest: "1.3.0", LastNotified: "1.3.0"})
	if err != nil || !ok {
		t.Fatalf("unchanged release: saved=%v err=%v", ok, err)
	}
	// The same seen state is now stale: last_notified moved.
	if ok, _ := st.CommitCheck(t.Context(), k, seen, nil, CheckState{Status: "linked", LastNotified: "1.3.0"}); ok {
		t.Fatal("saved over a changed last_notified")
	}
	seen = state(t, st, k)
	if err := st.ReplaceLink(t.Context(), k, &Link{Kind: SourceRepo, Ref: "https://charts.example", Chart: "nginx", Method: LinkManual}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.CommitCheck(t.Context(), k, seen, nil, CheckState{Status: "linked"}); ok {
		t.Fatal("saved over a relinked release")
	}
	if err := st.ReplaceLink(t.Context(), k, nil); err != nil {
		t.Fatal(err)
	}
	match := &Link{Kind: SourceArtifactHub, Ref: "bitnami/nginx", Chart: "nginx", Method: LinkMatched}
	if ok, _ := st.CommitCheck(t.Context(), k, Tracking{State: &CheckState{LastNotified: "1.3.0"}}, match, CheckState{Status: "linked"}); ok {
		t.Fatal("matched link saved over the user's unlink")
	}
	if tr := state(t, st, k); tr.Link != nil || tr.State.Status != StatusUnlinked {
		t.Fatalf("tracking = %+v %+v", tr.Link, tr.State)
	}
	if ok, _ := st.CommitCheck(t.Context(), ReleaseKey{"", ns, "gone"}, Tracking{}, nil, CheckState{Status: "none"}); ok {
		t.Fatal("saved a check for a release with no snapshot")
	}
}

func TestChecker_UnparseableNoAlert(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "nightly-build", ahLink)
	c.checkKey(t.Context(), k)
	if got := n.in(ns); len(got) != 0 {
		t.Fatalf("emitted %+v", got)
	}
	if s := state(t, st, k).State; s.Status != "linked" || s.Latest != "1.3.0" || s.LastNotified != "" {
		t.Fatalf("state = %+v", s)
	}
}

// A linked repository whose index does not list the chart is a failed check,
// not an up-to-date release.
func TestChecker_SourceWithoutChartIsError(t *testing.T) {
	allowLoopback(t)
	st := testStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "apiVersion: v1\nentries:\n  redis:\n    - version: 9.0.0\n")
	}))
	t.Cleanup(srv.Close)
	n := &fakeNotifier{}
	c := NewChecker(st, NewArtifactHub("http://127.0.0.1:1"), n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", &Link{Kind: SourceRepo, Ref: srv.URL, Chart: "nginx", Method: LinkManual})

	c.checkKey(t.Context(), k)
	s := state(t, st, k).State
	if s == nil || s.Status != StatusError || s.Latest != "" || !strings.Contains(s.Detail, "nginx") {
		t.Fatalf("state = %+v, want error naming the missing chart", s)
	}
	if got := n.in(ns); len(got) != 0 {
		t.Fatalf("emitted %+v", got)
	}
}

func TestChecker_FetchesEachSourceOnce(t *testing.T) {
	allowLoopback(t)
	st := testStore(t)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "apiVersion: v1\nentries:\n  nginx:\n    - version: 1.3.0\n    - version: 1.2.3\n")
	}))
	t.Cleanup(srv.Close)
	n := &fakeNotifier{}
	ah := NewArtifactHub("http://127.0.0.1:1") // unreachable: other tests' unlinked rows fail fast
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	c := NewChecker(st, ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	link := &Link{Kind: SourceRepo, Ref: srv.URL, Chart: "nginx", Method: LinkManual}
	seed(t, st, ns, "one", "1.2.3", link)
	seed(t, st, ns, "two", "1.2.3", link)

	c.checkAll(t.Context())
	if hits.Load() != 1 {
		t.Fatalf("repository index fetched %d times, want once", hits.Load())
	}
	if got := n.in(ns); len(got) != 2 {
		t.Fatalf("emitted %d notifications, want one per release", len(got))
	}
}

func TestChecker_ReaderNamespacesRefreshUsesServiceAccountOnlyThere(t *testing.T) {
	st := testStore(t)
	reader, other := uniqueNS(t, "r"), uniqueNS(t, "o")
	cs := fake.NewClientset()
	store(t, cs, mkRelease(reader, "web", 1, common.StatusDeployed, "1.0.0", "", nil),
		mkRelease(other, "db", 1, common.StatusDeployed, "1.0.0", "", nil))
	seed(t, st, reader, "gone", "1.0.0", nil) // uninstalled since: pruned
	seed(t, st, other, "kept", "1.0.0", nil)  // not a reader namespace: untouched
	seed(t, st, reader, "web", "0.9.0", nil)  // refreshed to 1.0.0
	cs.ClearActions()

	_, ah := newFakeAH(t, "none", 0)
	c := NewChecker(st, ah, &fakeNotifier{}, cs, []string{reader}, quietLogger())
	c.checkAll(t.Context())

	for _, a := range cs.Actions() {
		if a.GetNamespace() != reader {
			t.Errorf("service account %s %s in namespace %q, want only %q", a.GetVerb(), a.GetResource().Resource, a.GetNamespace(), reader)
		}
	}
	names := func(ns string) []string {
		snaps, err := st.Snapshots(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range snaps {
			if s.Namespace == ns {
				out = append(out, s.Release+"@"+s.ChartVersion)
			}
		}
		return out
	}
	if got := names(reader); !slices.Equal(got, []string{"web@1.0.0"}) {
		t.Errorf("reader namespace snapshots = %v, want [web@1.0.0]", got)
	}
	if got := names(other); !slices.Equal(got, []string{"kept@1.0.0"}) {
		t.Errorf("other namespace snapshots = %v, want [kept@1.0.0]", got)
	}

	// A failed list prunes nothing.
	seed(t, st, reader, "stale", "1.0.0", nil)
	cs.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	c.checkAll(t.Context())
	if got := names(reader); !slices.Contains(got, "stale@1.0.0") {
		t.Errorf("after a failed list, reader snapshots = %v, want stale kept", got)
	}
}

// TriggerOne takes the request's cluster id ("local") and checks that release
// on the worker; Trigger never blocks.
func TestChecker_TriggerOneLocal(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	seed(t, st, ns, "web", "1.2.3", ahLink)
	idle := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	for range 3 {
		idle.Trigger() // never started: must not block
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.Start(ctx)
	c.TriggerOne(ReleaseKey{"local", ns, "web"})
	deadline := time.Now().Add(10 * time.Second)
	for len(n.in(ns)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := n.in(ns); len(got) != 1 {
		t.Fatalf("emitted %d notifications after TriggerOne, want 1", len(got))
	}
}

type fakeAccess struct {
	mu    sync.Mutex
	asked []string
}

func (f *fakeAccess) CanAccess(_ context.Context, clusterID, _ string, _ []string, verb, resource, ns string) (bool, error) {
	f.mu.Lock()
	f.asked = append(f.asked, clusterID+" "+verb+" "+resource+" "+ns)
	f.mu.Unlock()
	if ns == "boom" {
		return false, errors.New("SAR failed")
	}
	return ns == "a", nil
}

func TestVisibility_SecretNamespaces(t *testing.T) {
	f := &fakeAccess{}
	v := NewVisibility(f)
	user := &auth.User{KubernetesUsername: "alice", Roles: []string{"user"}}
	got, admin, err := v.SecretNamespaces(t.Context(), user, []string{"a", "b"})
	if err != nil || admin || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("got %v admin=%v err=%v, want [a]", got, admin, err)
	}
	// SecretNamespaces joins all workers before returning. Only the result
	// order is guaranteed, so compare the recorded calls in sorted order.
	slices.Sort(f.asked)
	if !slices.Equal(f.asked, []string{"local list secrets a", "local list secrets b"}) {
		t.Errorf("asked %v", f.asked)
	}
	if _, _, err := v.SecretNamespaces(t.Context(), user, []string{"a", "boom"}); err == nil {
		t.Error("a failed check did not fail the answer")
	}
	if _, admin, _ := v.SecretNamespaces(t.Context(), &auth.User{Roles: []string{"admin"}}, []string{"a"}); !admin {
		t.Error("admin not reported as admin")
	}
}

// lockSnapshot opens a transaction holding k's snapshot row lock, as
// ReplaceLink does, so a CommitCheck started now has to wait for it.
func lockSnapshot(t *testing.T, st *Store, k ReleaseKey) pgx.Tx {
	t.Helper()
	tx, err := st.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var one int
	if err := tx.QueryRow(t.Context(), `SELECT 1 FROM helm_release_snapshots WHERE cluster_id=$1 AND namespace=$2 AND release=$3 FOR UPDATE`,
		k.ClusterID, k.Namespace, k.Release).Scan(&one); err != nil {
		t.Fatal(err)
	}
	return tx
}

type commitResult struct {
	ok  bool
	err error
}

// startCommit runs CommitCheck in the background and gives it time to block
// on the row lock.
func startCommit(st *Store, k ReleaseKey, seen Tracking, link *Link, cs CheckState) <-chan commitResult {
	done := make(chan commitResult, 1)
	go func() {
		ok, err := st.CommitCheck(context.Background(), k, seen, link, cs)
		done <- commitResult{ok, err}
	}()
	time.Sleep(200 * time.Millisecond)
	return done
}

// An unlink that commits while a check waits on the lock wins: the check
// reads the state after the lock, not before it.
func TestStore_CommitCheckSeesUnlinkCommittedWhileWaiting(t *testing.T) {
	st := testStore(t)
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	seen := state(t, st, k)

	tx := lockSnapshot(t, st, k)
	done := startCommit(st, k, seen, nil, CheckState{Status: "linked", Latest: "1.3.0", LastNotified: "1.3.0"})
	if _, err := tx.Exec(t.Context(), `DELETE FROM helm_source_links WHERE cluster_id=$1 AND namespace=$2 AND release=$3`, k.ClusterID, k.Namespace, k.Release); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `UPDATE helm_version_checks SET status=$4 WHERE cluster_id=$1 AND namespace=$2 AND release=$3`, k.ClusterID, k.Namespace, k.Release, StatusUnlinked); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.ok {
		t.Fatalf("CommitCheck over a concurrent unlink: saved=%v err=%v, want refused", r.ok, r.err)
	}
	if tr := state(t, st, k); tr.Link != nil || tr.State.Status != StatusUnlinked {
		t.Fatalf("tracking = %+v %+v, want unlinked with no link", tr.Link, tr.State)
	}
}

// Two checks announcing the same version: exactly one saves.
func TestStore_CommitCheckAnnouncesOnceUnderContention(t *testing.T) {
	st := testStore(t)
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	seen := state(t, st, k)
	cs := CheckState{Status: "linked", Latest: "1.3.0", LastNotified: "1.3.0"}

	tx := lockSnapshot(t, st, k)
	a := startCommit(st, k, seen, nil, cs)
	b := startCommit(st, k, seen, nil, cs)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	ra, rb := <-a, <-b
	if ra.err != nil || rb.err != nil || ra.ok == rb.ok {
		t.Fatalf("saved a=%v (%v), b=%v (%v); want exactly one", ra.ok, ra.err, rb.ok, rb.err)
	}
}

// M6: a version announced as "v1.3.0" (say, from a repo index before a
// relink to Artifact Hub, which drops the "v") is not announced again as "1.3.0".
func TestChecker_VPrefixedNotifiedNotRepeated(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	k := seed(t, st, ns, "web", "1.2.3", ahLink)
	if err := st.SaveCheck(t.Context(), k, CheckState{Status: StatusPending, LastNotified: "v1.3.0"}); err != nil {
		t.Fatal(err)
	}
	c.checkKey(t.Context(), k)
	if got := n.in(ns); len(got) != 0 {
		t.Fatalf("re-announced an already announced version: %+v", got)
	}
	if s := state(t, st, k).State; s == nil || s.Status != "linked" || s.Latest != "1.3.0" {
		t.Fatalf("state = %+v", s)
	}
}

func TestSameVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v1.3.0", "1.3.0", true},
		{"1.3", "1.3.0", true},
		{"1.3.0", "1.3.1", false},
		{"", "1.3.0", false},
		{"nightly", "nightly", true},
		{"vnext", "next", false},
	} {
		if got := sameVersion(c.a, c.b); got != c.want {
			t.Errorf("sameVersion(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// M9: an alert about a remote cluster's release names that cluster and
// carries its id, so the feed can link to it there.
func TestChecker_RemoteAlertNamesCluster(t *testing.T) {
	st := testStore(t)
	pkg := newFakePackage(t, "bitnami", "nginx", "1.3.0", "1.2.3")
	n := &fakeNotifier{}
	c := NewChecker(st, pkg.ah, n, nil, nil, quietLogger())
	ns := uniqueNS(t, "a")
	cid := "rc-" + ns
	registerCluster(t, st, cid)
	if _, err := st.UpsertSnapshots(t.Context(), cid, []ReleaseSummary{rel(ns, "web")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteCluster(context.Background(), cid) })
	k := ReleaseKey{cid, ns, "web"}
	if err := st.ReplaceLink(t.Context(), k, ahLink); err != nil {
		t.Fatal(err)
	}
	c.checkKey(t.Context(), k)
	got := n.in(ns)
	if len(got) != 1 || got[0].ClusterID != cid || got[0].Title != "web: chart nginx 1.3.0 available on cluster "+cid {
		t.Fatalf("notifications = %+v", got)
	}
}

// An admin repository carrying the deployed version is linked before Artifact
// Hub is asked, and its index is fetched once for the match and the check.
func TestChecker_RepositoryMatchedBeforeArtifactHub(t *testing.T) {
	allowLoopback(t)
	st := testStore(t)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "apiVersion: v1\nentries:\n  nginx:\n    - version: 1.3.0\n    - version: 1.2.3\n")
	}))
	t.Cleanup(srv.Close)
	f, ah := newFakeAH(t, "nginx", 0, fxPkg{repo: "bitnami", name: "nginx", home: "https://h", source: "https://s1", versions: []string{"1.2.3"}})
	rs := newFakeRepoStore()
	id, _ := rs.Create(t.Context(), Repository{Name: "internal", Kind: RepoHTTP, URL: srv.URL}, "", "a")
	c := NewChecker(st, ah, &fakeNotifier{}, nil, nil, quietLogger())
	c.repos = rs
	k := seed(t, st, uniqueNS(t, "a"), "web", "1.2.3", nil)
	c.checkKey(t.Context(), k)

	tr := state(t, st, k)
	if tr.Link == nil || tr.Link.Kind != SourceRepository || tr.Link.Ref != fmt.Sprint(id) || tr.Link.Method != LinkMatched {
		t.Fatalf("link = %+v, want the admin repository", tr.Link)
	}
	if tr.State.Status != StatusLinked || tr.State.Latest != "1.3.0" {
		t.Fatalf("state = %+v", tr.State)
	}
	if hits.Load() != 1 || f.requests.Load() != 0 {
		t.Fatalf("index fetched %d times, Artifact Hub asked %d times; want 1 and 0", hits.Load(), f.requests.Load())
	}
}

// Every repository failing and Artifact Hub having no match is unreachable, not none.
func TestChecker_RepositoriesDownAndNoArtifactHubMatchIsUnreachable(t *testing.T) {
	allowLoopback(t)
	st := testStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	_, ah := newFakeAH(t, "nginx", 0)
	rs := newFakeRepoStore()
	_, _ = rs.Create(t.Context(), Repository{Name: "internal", Kind: RepoHTTP, URL: srv.URL}, "", "a")
	c := NewChecker(st, ah, &fakeNotifier{}, nil, nil, quietLogger())
	c.repos = rs
	k := seed(t, st, uniqueNS(t, "a"), "web", "1.2.3", nil)
	c.checkKey(t.Context(), k)
	if tr := state(t, st, k); tr.Link != nil || tr.State == nil || tr.State.Status != StatusUnreachable {
		t.Fatalf("tracking = %+v %+v, want unreachable", tr.Link, tr.State)
	}
}

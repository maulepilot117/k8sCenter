package helm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"helm.sh/helm/v4/pkg/release/common"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

type fakeClients struct {
	cs        *fake.Clientset
	targetErr error
	mapper    meta.RESTMapper
}

func (f *fakeClients) ClientForCluster(context.Context, string, string, []string) (kubernetes.Interface, error) {
	if f.targetErr != nil {
		return nil, f.targetErr
	}
	return f.cs, nil
}

func (f *fakeClients) DynamicClientForCluster(context.Context, string, string, []string) (dynamic.Interface, error) {
	return nil, errors.New("helm does not use the dynamic client")
}

func (f *fakeClients) TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error) {
	if f.mapper == nil {
		return nil, errors.New("no target schema")
	}
	return &k8s.TargetSchema{Mapper: f.mapper}, nil
}

var testUser = &auth.User{Username: "alice@example.com", KubernetesUsername: "alice", KubernetesGroups: []string{"devs"}}

func newTestHandler(t *testing.T, fc *fakeClients) *Handler {
	t.Helper()
	h := NewHandler(fc, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil)
	h.listMeta = fakeListMeta
	return h
}

// fakeListMeta stands in for listSecretMeta: the fake clientset has no REST client.
func fakeListMeta(ctx context.Context, core corev1client.CoreV1Interface, namespace string, opts metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	list, err := core.Secrets(namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := &metav1.PartialObjectMetadataList{ListMeta: list.ListMeta}
	for _, s := range list.Items {
		out.Items = append(out.Items, metav1.PartialObjectMetadata{ObjectMeta: s.ObjectMeta})
	}
	return out, nil
}

func do(t *testing.T, user *auth.User, clusterID, target string, h http.HandlerFunc, params map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, user, clusterID, http.MethodGet, target, "", h, params)
}

func doReq(t *testing.T, user *auth.User, clusterID, method, target, body string, h http.HandlerFunc, params map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	if user != nil {
		ctx = auth.ContextWithUser(ctx, user)
	}
	ctx = middleware.WithClusterID(ctx, clusterID)
	rr := httptest.NewRecorder()
	h(rr, req.WithContext(ctx))
	return rr
}

type listResp struct {
	Data     []ReleaseSummary `json:"data"`
	Metadata struct {
		Total int `json:"total"`
	} `json:"metadata"`
}

func seeded(t *testing.T) *fake.Clientset {
	cs := fake.NewClientset()
	store(t, cs,
		mkRelease("a", "web", 1, common.StatusDeployed, "1", "", nil),
		mkRelease("b", "db", 1, common.StatusDeployed, "1", "", nil),
	)
	return cs
}

// forbidAllNamespaces makes a cluster-wide Secret list Forbidden, as for a
// user who can read Secrets only in some namespaces.
func forbidAllNamespaces(cs *fake.Clientset) {
	cs.PrependReactor("list", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New("no"))
		}
		return false, nil, nil
	})
}

func allNamespaceLists(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() == "list" && a.GetResource().Resource == "secrets" && a.GetNamespace() == "" {
			n++
		}
	}
	return n
}

func TestListReleases_OK(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp listResp
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 2 || resp.Metadata.Total != 2 {
		t.Errorf("got %d releases, total %d", len(resp.Data), resp.Metadata.Total)
	}
}

func TestListForbiddenAllNamespaces_ThenNamespaced(t *testing.T) {
	cs := seeded(t)
	forbidAllNamespaces(cs)
	h := newTestHandler(t, &fakeClients{cs: cs})

	rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("all namespaces: status %d, want 403: %s", rr.Code, rr.Body)
	}
	rr = do(t, testUser, "local", "/helm/releases?namespace=a", h.HandleListReleases, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("namespace a: status %d: %s", rr.Code, rr.Body)
	}
	var resp listResp
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Data) != 1 || resp.Data[0].Name != "web" {
		t.Errorf("namespace a releases = %+v", resp.Data)
	}
}

func TestListCachedPerIdentity(t *testing.T) {
	cs := seeded(t)
	h := newTestHandler(t, &fakeClients{cs: cs})
	lists := func(u *auth.User) int {
		t.Helper()
		before := allNamespaceLists(cs)
		if rr := do(t, u, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusOK {
			t.Fatalf("status %d", rr.Code)
		}
		return allNamespaceLists(cs) - before
	}
	if n := lists(testUser); n == 0 {
		t.Error("first list made no cluster-wide secret list")
	}
	if n := lists(testUser); n != 0 {
		t.Errorf("second list made %d cluster-wide secret lists, want 0 (served from cache)", n)
	}
	if n := lists(&auth.User{Username: "bob@example.com", KubernetesUsername: "bob"}); n == 0 {
		t.Error("another identity was served from the first one's cache")
	}
}

func TestGetRelease_OK(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := do(t, testUser, "local", "/helm/releases/a/web", h.HandleGetRelease, map[string]string{"namespace": "a", "name": "web"})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct{ Data ReleaseDetail }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Data.Name != "web" || len(resp.Data.History) != 1 {
		t.Errorf("detail = %+v", resp.Data)
	}
}

func TestGetRelease_404(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := do(t, testUser, "local", "/helm/releases/a/nope", h.HandleGetRelease, map[string]string{"namespace": "a", "name": "nope"})
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", rr.Code, rr.Body)
	}
}

func TestRemoteTargetError(t *testing.T) {
	targetErr := errors.New("dial refused")
	h := newTestHandler(t, &fakeClients{targetErr: targetErr})
	rr := do(t, testUser, "remote-1", "/helm/releases", h.HandleListReleases, nil)

	want := httptest.NewRecorder()
	// Same answer every other feature gives for this resolve failure.
	httputil.WriteTargetError(want, targetErr)
	if rr.Code != want.Code || rr.Code < 400 {
		t.Fatalf("status %d, want %d", rr.Code, want.Code)
	}
	var resp listResp
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Data) != 0 {
		t.Errorf("remote failure served releases: %+v", resp.Data)
	}
}

func TestNoUser_401(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := do(t, nil, "local", "/helm/releases", h.HandleListReleases, nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rr.Code)
	}
}

func TestGetRelease_ScopesResourcesFromTheTargetSchema(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1", "---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n", nil))
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	h := newTestHandler(t, &fakeClients{cs: cs, mapper: m})
	rr := do(t, testUser, "local", "/helm/releases/a/web", h.HandleGetRelease, map[string]string{"namespace": "a", "name": "web"})
	var resp struct{ Data ReleaseDetail }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Data.Resources) != 1 || resp.Data.Resources[0].Namespace != "a" {
		t.Errorf("resources = %+v, want the Deployment in namespace a", resp.Data.Resources)
	}
}

// fakeStore mirrors Store's semantics in memory, including that ReplaceLink
// on a release with no snapshot fails with ErrNoSnapshot.
type fakeStore struct {
	mu      sync.Mutex
	snaps   map[ReleaseKey]ReleaseSummary
	links   map[ReleaseKey]*Link
	states  map[ReleaseKey]*CheckState
	upserts int
	prunes  []string // namespace scope of each prune
	linkErr error    // when set, ReplaceLink fails with it
	deleted []string // cluster ids passed to DeleteCluster
}

func newFakeStore() *fakeStore {
	return &fakeStore{snaps: map[ReleaseKey]ReleaseSummary{}, links: map[ReleaseKey]*Link{}, states: map[ReleaseKey]*CheckState{}}
}

func fkey(clusterID, ns, name string) ReleaseKey { return ReleaseKey{normCluster(clusterID), ns, name} }

func (f *fakeStore) UpsertSnapshots(_ context.Context, clusterID string, rels []ReleaseSummary) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	inserted := false
	for _, r := range rels {
		k := fkey(clusterID, r.Namespace, r.Name)
		if _, ok := f.snaps[k]; !ok {
			inserted = true
		}
		f.snaps[k] = r
	}
	return inserted, nil
}

func (f *fakeStore) DeleteCluster(_ context.Context, clusterID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, clusterID)
	return nil
}

func (f *fakeStore) DeleteSnapshot(_ context.Context, k ReleaseKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	nk := fkey(k.ClusterID, k.Namespace, k.Release)
	delete(f.snaps, nk)
	delete(f.links, nk)
	delete(f.states, nk)
	return nil
}

func (f *fakeStore) PruneSnapshots(_ context.Context, clusterID, namespace string, keep []ReleaseSummary, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prunes = append(f.prunes, namespace)
	kept := map[ReleaseKey]bool{}
	for _, r := range keep {
		kept[fkey(clusterID, r.Namespace, r.Name)] = true
	}
	for k := range f.snaps {
		if k.ClusterID == normCluster(clusterID) && (namespace == "" || k.Namespace == namespace) && !kept[k] {
			delete(f.snaps, k)
			delete(f.links, k)
			delete(f.states, k)
		}
	}
	return nil
}

func (f *fakeStore) Tracking(_ context.Context, clusterID string, keys []ReleaseKey) (map[ReleaseKey]Tracking, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[ReleaseKey]Tracking{}
	for _, k := range keys {
		nk := fkey(clusterID, k.Namespace, k.Release)
		if _, ok := f.snaps[nk]; ok {
			out[k] = Tracking{Link: f.links[nk], State: f.states[nk]}
		}
	}
	return out, nil
}

func (f *fakeStore) ReplaceLink(_ context.Context, k ReleaseKey, link *Link) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkErr != nil {
		return f.linkErr
	}
	nk := fkey(k.ClusterID, k.Namespace, k.Release)
	if _, ok := f.snaps[nk]; !ok {
		return ErrNoSnapshot
	}
	st := &CheckState{Status: StatusUnlinked}
	if old := f.states[nk]; old != nil {
		st.LastNotified = old.LastNotified
	}
	if link == nil {
		delete(f.links, nk)
	} else {
		l := *link
		f.links[nk], st.Status = &l, StatusPending
	}
	f.states[nk] = st
	return nil
}

type stubAH struct {
	pkgs     []AHPackage
	err      error
	missing  bool
	chartURL string // what ChartURL answers; "" is errChartNotInSource
}

func (f *stubAH) ChartURL(context.Context, string, string) (string, error) {
	if f.chartURL == "" {
		return "", errChartNotInSource
	}
	return f.chartURL, nil
}
func (f *stubAH) Search(context.Context, string) ([]AHPackage, error) { return f.pkgs, f.err }
func (f *stubAH) Package(_ context.Context, ref string) (*AHPackage, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.missing {
		return nil, errors.New("artifact hub package: HTTP 404")
	}
	return &AHPackage{Ref: ref}, nil
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (f *fakeAudit) Log(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return nil
}

// snapshot copies the entries, for tests that read while a goroutine logs.
func (f *fakeAudit) snapshot() []audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.entries)
}

type fakeChecker struct {
	all int
	one []ReleaseKey
}

func (f *fakeChecker) Trigger()                { f.all++ }
func (f *fakeChecker) TriggerOne(k ReleaseKey) { f.one = append(f.one, k) }

func trackedHandler(t *testing.T, cs *fake.Clientset) (*Handler, *fakeStore) {
	t.Helper()
	h := newTestHandler(t, &fakeClients{cs: cs})
	fs := newFakeStore()
	h.store = fs
	return h, fs
}

var webParams = map[string]string{"namespace": "a", "name": "web"}

func TestList_RecordsSnapshotsOnFreshFetchOnly(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	fs.snaps[fkey("local", "gone", "old")] = ReleaseSummary{Namespace: "gone", Name: "old"}
	for range 2 {
		if rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rr.Code, rr.Body)
		}
	}
	if fs.upserts != 1 || len(fs.prunes) != 1 || fs.prunes[0] != "" {
		t.Fatalf("upserts=%d prunes=%v, want one cluster-wide record (second list is a cache hit)", fs.upserts, fs.prunes)
	}
	if _, ok := fs.snaps[fkey("local", "a", "web")]; !ok {
		t.Error("listed release a/web was not recorded")
	}
	if _, ok := fs.snaps[fkey("local", "gone", "old")]; ok {
		t.Error("release missing from a complete cluster-wide list was not pruned")
	}

	do(t, testUser, "local", "/helm/releases?namespace=a", h.HandleListReleases, nil)
	if fs.upserts != 2 || len(fs.prunes) != 2 || fs.prunes[1] != "a" {
		t.Errorf("namespaced list: upserts=%d prunes=%v, want a prune scoped to a", fs.upserts, fs.prunes)
	}
}

func TestList_ErrorDoesNotPrune(t *testing.T) {
	cs := seeded(t)
	forbidAllNamespaces(cs)
	h, fs := trackedHandler(t, cs)
	fs.snaps[fkey("local", "a", "web")] = ReleaseSummary{Namespace: "a", Name: "web"}
	if rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rr.Code)
	}
	if fs.upserts != 0 || len(fs.prunes) != 0 || len(fs.snaps) != 1 {
		t.Errorf("failed list touched the store: upserts=%d prunes=%v snaps=%d", fs.upserts, fs.prunes, len(fs.snaps))
	}
}

func TestList_UnreadableReleaseSkipsPrune(t *testing.T) {
	cs := seeded(t)
	if _, err := cs.CoreV1().Secrets("a").Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.bad.v1", Namespace: "a",
			Labels: map[string]string{"owner": "helm", "name": "bad", "status": "deployed", "version": "1"}},
		Data: map[string][]byte{"release": []byte("not a release")},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h, fs := trackedHandler(t, cs)
	fs.snaps[fkey("local", "gone", "old")] = ReleaseSummary{Namespace: "gone", Name: "old"}
	if rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if len(fs.prunes) != 0 {
		t.Errorf("pruned after a list with an unreadable release: %v", fs.prunes)
	}
	if _, ok := fs.snaps[fkey("local", "a", "bad")]; ok {
		t.Error("unreadable placeholder was recorded as a snapshot")
	}
	if _, ok := fs.snaps[fkey("local", "a", "web")]; !ok {
		t.Error("readable release was not recorded")
	}
}

func TestList_PrunesPastUninstalledRelease(t *testing.T) {
	cs := seeded(t)
	store(t, cs, mkRelease("a", "gone", 1, common.StatusUninstalled, "1.0.0", "", nil))
	h, fs := trackedHandler(t, cs)
	k := fkey("local", "a", "gone")
	fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "gone"}
	fs.links[k] = &Link{Kind: SourceArtifactHub, Ref: "x/gone"}
	if rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if len(fs.prunes) != 1 {
		t.Fatalf("prunes = %v, want one", fs.prunes)
	}
	if _, ok := fs.snaps[k]; ok || fs.links[k] != nil {
		t.Error("uninstalled release kept its snapshot and link")
	}
	if _, ok := fs.snaps[fkey("local", "a", "web")]; !ok {
		t.Error("deployed release was pruned")
	}
}

func TestList_AttachesTracking(t *testing.T) {
	cs := fake.NewClientset()
	store(t, cs, mkRelease("a", "web", 1, common.StatusDeployed, "1.2.0", "", nil))
	h, fs := trackedHandler(t, cs)
	k := fkey("local", "a", "web")
	fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "web"}
	fs.links[k] = &Link{Kind: SourceArtifactHub, Ref: "bitnami/web", Method: LinkMatched}
	fs.states[k] = &CheckState{Status: "linked", Latest: "1.3.0", CheckedAt: time.Now()}

	rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	var resp struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || len(resp.Data) != 1 {
		t.Fatalf("decode: %v %s", err, rr.Body)
	}
	var tv TrackingView
	if err := json.Unmarshal(resp.Data[0]["tracking"], &tv); err != nil {
		t.Fatalf("tracking: %v (%s)", err, rr.Body)
	}
	if !tv.UpdateAvailable || !tv.Comparable || tv.Latest != "1.3.0" || tv.Status != "linked" ||
		tv.Source == nil || tv.Source.Ref != "bitnami/web" || tv.Source.Method != LinkMatched || tv.CheckedAt == nil {
		t.Errorf("tracking = %+v", tv)
	}

	// Not comparable: never an update.
	fs.states[k].Latest = "not-semver"
	h.all.EvictCluster("local")
	rr = do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	_ = json.Unmarshal(resp.Data[0]["tracking"], &tv)
	if tv.UpdateAvailable || tv.Comparable {
		t.Errorf("non-semver latest: tracking = %+v", tv)
	}
}

func TestList_PendingWithoutCheck(t *testing.T) {
	h, _ := trackedHandler(t, seeded(t))
	rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	var resp listResp
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Data) != 2 || resp.Data[0].Tracking == nil || resp.Data[0].Tracking.Status != "pending" {
		t.Fatalf("releases = %+v", resp.Data)
	}
}

func TestList_NoStoreStillWorks(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), `"tracking"`) {
		t.Errorf("tracking field without a store: %s", rr.Body)
	}
}

func TestLinkSource_RequiresReadAccess(t *testing.T) {
	cs := seeded(t)
	cs.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New("no"))
	})
	h, fs := trackedHandler(t, cs)
	h.ah = &stubAH{}
	rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"artifacthub","ref":"bitnami/nginx"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403: %s", rr.Code, rr.Body)
	}
	if len(fs.links) != 0 || len(fs.snaps) != 0 {
		t.Errorf("stored without read access: links=%v snaps=%v", fs.links, fs.snaps)
	}
}

func TestLinkSource_RejectsPrivateRepoURL(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	for _, body := range []string{
		`{"kind":"repo","ref":"https://10.0.0.1/charts"}`,
		`{"kind":"repo","ref":"https://127.0.0.1/charts"}`,
		`{"kind":"repo","ref":"https://93.184.216.34/<!channel>"}`,
		`{"kind":"artifacthub","ref":"Not/A Ref"}`,
		`{"kind":"oci","ref":"x"}`,
	} {
		rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", body, h.HandleLinkSource, webParams)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", body, rr.Code, rr.Body)
		}
	}
	if len(fs.links) != 0 {
		t.Errorf("rejected link stored: %v", fs.links)
	}
}

// I1: an address check failure answers a fixed message: the DNS answer
// (an internal IP) stays in the log, not in the response.
func TestLinkSource_PrivateRepoURLHidesTheAddress(t *testing.T) {
	h, _ := trackedHandler(t, seeded(t))
	rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"repo","ref":"https://10.43.12.7/charts"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Repository URL must be a public http(s) address") ||
		strings.Contains(rr.Body.String(), "10.43") {
		t.Errorf("status %d body %s, want 400 with the fixed message and no address", rr.Code, rr.Body)
	}
	// A shape error reveals nothing and keeps its own message.
	rr = doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"repo","ref":"https://u:p@charts.example.com"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "credentials") {
		t.Errorf("shape error: status %d body %s", rr.Code, rr.Body)
	}
}

func TestLinkSource_UnknownArtifactHubPackage(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	h.ah = &stubAH{missing: true}
	rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"artifacthub","ref":"bitnami/nope"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusBadRequest || len(fs.links) != 0 {
		t.Errorf("status %d links %v, want 400 and nothing stored", rr.Code, fs.links)
	}
}

func TestLinkSource_AuditsAndResetsStateKeepingNotified(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	h.ah = &stubAH{}
	au := &fakeAudit{}
	h.audit = au
	ch := &fakeChecker{}
	h.SetChecker(ch)
	k := fkey("remote-1", "a", "web")
	fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "web"}
	fs.links[k] = &Link{Kind: SourceArtifactHub, Ref: "old/web", Method: LinkMatched}
	fs.states[k] = &CheckState{Status: "linked", Latest: "9.9.9", LastNotified: "9.9.9", Candidates: []Candidate{{Ref: "x/y"}}}

	rr := doReq(t, testUser, "remote-1", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"artifacthub","ref":"bitnami/web"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var resp struct{ Data TrackingView }
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Data.Source == nil || resp.Data.Source.Ref != "bitnami/web" || resp.Data.Source.Method != LinkManual ||
		resp.Data.Status != StatusPending || resp.Data.Latest != "" || resp.Data.CheckedAt != nil || resp.Data.UpdateAvailable {
		t.Errorf("response tracking = %+v", resp.Data)
	}
	l := fs.links[k]
	if l == nil || l.Ref != "bitnami/web" || l.Kind != SourceArtifactHub || l.Method != LinkManual || l.LinkedBy != testUser.Username || l.Chart != "web-chart" {
		t.Errorf("stored link = %+v", l)
	}
	if st := fs.states[k]; st == nil || st.Status != StatusPending || st.Latest != "" || len(st.Candidates) != 0 || st.LastNotified != "9.9.9" {
		t.Errorf("check state = %+v, want pending with last notified kept", st)
	}
	if len(au.entries) != 1 {
		t.Fatalf("audit entries = %+v", au.entries)
	}
	e := au.entries[0]
	if e.Action != "helm_source_link" || e.ResourceKind != "HelmRelease" || e.ResourceNamespace != "a" || e.ResourceName != "web" ||
		e.ClusterID != "remote-1" || e.User != testUser.Username || e.Detail != "bitnami/web" || e.Result != audit.ResultSuccess {
		t.Errorf("audit entry = %+v", e)
	}
	if len(ch.one) != 1 || ch.one[0] != (ReleaseKey{"remote-1", "a", "web"}) {
		t.Errorf("triggered = %+v", ch.one)
	}
}

func TestUnlinkSource_MarksUnlinkedWithoutCheck(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	au := &fakeAudit{}
	h.audit = au
	ch := &fakeChecker{}
	h.SetChecker(ch)
	k := fkey("local", "a", "web")
	fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "web"}
	fs.links[k] = &Link{Kind: SourceArtifactHub, Ref: "bitnami/web", Method: LinkMatched}
	fs.states[k] = &CheckState{Status: "linked", Latest: "9.9.9", LastNotified: "9.9.9"}

	rr := doReq(t, testUser, "local", http.MethodDelete, "/helm/releases/a/web/source", "", h.HandleUnlinkSource, webParams)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("unlink status %d: %s", rr.Code, rr.Body)
	}
	if fs.links[k] != nil {
		t.Error("link survived unlink")
	}
	if st := fs.states[k]; st == nil || st.Status != StatusUnlinked || st.LastNotified != "9.9.9" {
		t.Errorf("state after unlink = %+v", st)
	}
	if len(ch.one) != 0 || ch.all != 0 {
		t.Errorf("unlink triggered a check: %+v", ch)
	}
	if len(au.entries) != 1 || au.entries[0].Action != "helm_source_unlink" || au.entries[0].Detail != "bitnami/web" || au.entries[0].Result != audit.ResultSuccess {
		t.Errorf("unlink audit = %+v", au.entries)
	}

	rr = do(t, testUser, "local", "/helm/releases?namespace=a", h.HandleListReleases, nil)
	var resp listResp
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if len(resp.Data) != 1 || resp.Data[0].Tracking == nil || resp.Data[0].Tracking.Status != StatusUnlinked || resp.Data[0].Tracking.Source != nil {
		t.Errorf("tracking after unlink = %+v", resp.Data)
	}
}

func TestLinkSource_ArtifactHubUnreachable(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	h.ah = &stubAH{err: ErrUnreachable}
	rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"artifacthub","ref":"bitnami/web"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusBadGateway || len(fs.links) != 0 {
		t.Errorf("status %d links %v, want 502 and nothing stored", rr.Code, fs.links)
	}
}

func TestLinkSource_StoreFailureAuditedAndHidden(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	h.ah = &stubAH{}
	au := &fakeAudit{}
	h.audit = au
	fs.linkErr = errors.New("pq: secret internal detail")
	rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/a/web/source", `{"kind":"artifacthub","ref":"bitnami/web"}`, h.HandleLinkSource, webParams)
	if rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "secret internal detail") {
		t.Errorf("status %d body %s, want 500 without the internal error", rr.Code, rr.Body)
	}
	if len(au.entries) != 1 || au.entries[0].Result != audit.ResultFailure || au.entries[0].Action != "helm_source_link" {
		t.Errorf("failure audit = %+v", au.entries)
	}
}

func TestLinkSource_NeverListedReleaseIsStoredAndRelinkKeepsNotified(t *testing.T) {
	st := testStore(t)
	cs := fake.NewClientset()
	ns := uniqueNS(t, "a")
	store(t, cs, mkRelease(ns, "web", 1, common.StatusDeployed, "1.2.0", "", nil))
	h := newTestHandler(t, &fakeClients{cs: cs})
	h.store, h.ah = st, &stubAH{}
	params := map[string]string{"namespace": ns, "name": "web"}
	link := func(ref string) {
		t.Helper()
		rr := doReq(t, testUser, "local", http.MethodPut, "/helm/releases/"+ns+"/web/source", `{"kind":"artifacthub","ref":"`+ref+`"}`, h.HandleLinkSource, params)
		if rr.Code != http.StatusOK {
			t.Fatalf("link %s: status %d: %s", ref, rr.Code, rr.Body)
		}
	}
	k := ReleaseKey{"local", ns, "web"}
	read := func() Tracking {
		t.Helper()
		tr, err := st.Tracking(context.Background(), "local", []ReleaseKey{k})
		if err != nil {
			t.Fatal(err)
		}
		return tr[k]
	}

	link("bitnami/web")
	if l := read().Link; l == nil || l.Ref != "bitnami/web" || l.Method != LinkManual {
		t.Fatalf("link on a never-listed release = %+v", read())
	}
	if err := st.SaveCheck(context.Background(), k, CheckState{Status: "linked", Latest: "2.0.0", LastNotified: "2.0.0"}); err != nil {
		t.Fatal(err)
	}
	link("other/web")
	tr := read()
	if tr.Link == nil || tr.Link.Ref != "other/web" {
		t.Errorf("relink did not replace the link: %+v", tr.Link)
	}
	if tr.State == nil || tr.State.Status != StatusPending || tr.State.Latest != "" || tr.State.LastNotified != "2.0.0" {
		t.Errorf("state after relink = %+v, want pending with last notified 2.0.0", tr.State)
	}
}

func TestGetSource(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	k := fkey("local", "a", "web")
	fs.snaps[k] = ReleaseSummary{Namespace: "a", Name: "web"}
	fs.states[k] = &CheckState{Status: "ambiguous", Candidates: []Candidate{{Ref: "x/web", DisplayName: "X", Verified: true}}}
	rr := do(t, testUser, "local", "/helm/releases/a/web/source", h.HandleGetSource, webParams)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), `"link":null`) || !strings.Contains(rr.Body.String(), `"ref":"x/web"`) {
		t.Errorf("body = %s", rr.Body)
	}
}

func TestArtifactHubSearch_Trimmed(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	p := AHPackage{Ref: "bitnami/nginx", Name: "nginx", Version: "1.2.3", HomeURL: "https://home", Maintainers: []string{"m"}}
	p.Repo.DisplayName, p.Repo.Verified, p.Repo.URL = "Bitnami", true, "https://charts.bitnami.com"
	h.ah = &stubAH{pkgs: []AHPackage{p}}
	rr := do(t, testUser, "local", "/helm/artifacthub/search?chart=nginx", h.HandleSearchArtifactHub, nil)
	want := `{"data":[{"ref":"bitnami/nginx","repo":{"displayName":"Bitnami","verified":true},"version":"1.2.3"}]}`
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != want {
		t.Errorf("status %d body %s, want %s", rr.Code, rr.Body, want)
	}
	h.ah = &stubAH{err: ErrUnreachable}
	if rr := do(t, testUser, "local", "/helm/artifacthub/search?chart=nginx", h.HandleSearchArtifactHub, nil); rr.Code != http.StatusBadGateway {
		t.Errorf("unreachable: status %d", rr.Code)
	}
}

func TestCheckNow_AdminOnlyAndRateLimited(t *testing.T) {
	h := newTestHandler(t, &fakeClients{cs: seeded(t)})
	admin := &auth.User{Username: "root", Roles: []string{"admin"}}
	post := func(u *auth.User) int {
		return doReq(t, u, "local", http.MethodPost, "/helm/check", "", h.HandleCheckNow, nil).Code
	}
	if c := post(admin); c != http.StatusServiceUnavailable {
		t.Errorf("no checker: status %d, want 503", c)
	}
	ch := &fakeChecker{}
	h.SetChecker(ch)
	if c := post(testUser); c != http.StatusForbidden {
		t.Errorf("non-admin: status %d, want 403", c)
	}
	if c := post(admin); c != http.StatusAccepted {
		t.Errorf("admin: status %d, want 202", c)
	}
	if c := post(admin); c != http.StatusTooManyRequests {
		t.Errorf("second call: status %d, want 429", c)
	}
	if ch.all != 1 {
		t.Errorf("Trigger called %d times, want 1", ch.all)
	}
}

// I3: forgetting a deleted cluster deletes its rows; without a store it is a no-op.
func TestForgetCluster(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	h.ForgetCluster(t.Context(), "c-1")
	if len(fs.deleted) != 1 || fs.deleted[0] != "c-1" {
		t.Errorf("DeleteCluster calls = %v, want [c-1]", fs.deleted)
	}
	newTestHandler(t, &fakeClients{cs: seeded(t)}).ForgetCluster(t.Context(), "c-1") // no store: must not panic
}

// I4: a list that sees a release for the first time starts a check; a list
// that sees nothing new does not.
func TestList_NewReleaseTriggersCheck(t *testing.T) {
	h, _ := trackedHandler(t, seeded(t))
	ch := &fakeChecker{}
	h.SetChecker(ch)
	do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	if ch.all != 1 {
		t.Fatalf("first list: Trigger called %d times, want 1", ch.all)
	}
	h.all.EvictCluster("local")
	do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil)
	do(t, testUser, "local", "/helm/releases?namespace=a", h.HandleListReleases, nil)
	if ch.all != 1 {
		t.Errorf("unchanged re-lists: Trigger called %d times, want still 1", ch.all)
	}
	// A release first seen on its detail page is checked on its own.
	store(t, h.clients.(*fakeClients).cs, mkRelease("a", "fresh", 1, common.StatusDeployed, "1", "", nil))
	do(t, testUser, "local", "/helm/releases/a/fresh", h.HandleGetRelease, map[string]string{"namespace": "a", "name": "fresh"})
	if len(ch.one) != 1 || ch.one[0] != (ReleaseKey{"local", "a", "fresh"}) {
		t.Errorf("detail of a new release: TriggerOne %v", ch.one)
	}
	// Without a checker nothing panics.
	h2, _ := trackedHandler(t, seeded(t))
	do(t, testUser, "local", "/helm/releases", h2.HandleListReleases, nil)
}

// M5: a release with no store row has no tracking, not a made-up pending
// state with a zero last-seen time.
func TestAttachTracking_NoRowNoTracking(t *testing.T) {
	h, fs := trackedHandler(t, seeded(t))
	fs.snaps[fkey("local", "a", "web")] = ReleaseSummary{Namespace: "a", Name: "web"}
	rels := []ReleaseSummary{
		{Namespace: "a", Name: "web", Chart: "c", Status: "deployed"},
		{Namespace: "a", Name: "unrecorded", Chart: "c", Status: "deployed"},
	}
	h.attachTracking(t.Context(), "local", rels)
	if rels[0].Tracking == nil {
		t.Error("recorded release has no tracking")
	}
	if rels[1].Tracking != nil {
		t.Errorf("unrecorded release has tracking %+v, want nil", rels[1].Tracking)
	}
}

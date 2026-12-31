package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"helm.sh/helm/v4/pkg/release/common"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

// secretAPI is an API server holding release Secrets. It answers a metadata
// list without data, pages and selects by label as a real one does, and
// counts the Secrets whose data it sent.
type secretAPI struct {
	mu        sync.Mutex
	onByName  func() // runs before a by-name list is answered
	secrets   []*corev1.Secret
	forbidden bool
	failNamed bool // answer 500 to by-name lists
	bodies    int  // Secrets sent with data
	bulk      int  // full lists without a field selector
	verbs     []string
}

func (a *secretAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	a.verbs = append(a.verbs, r.Method+" "+r.URL.Path)
	if a.forbidden {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(apierrors.NewForbidden(corev1.Resource("secrets"), "", fmt.Errorf("no")).Status())
		return
	}
	ns := ""
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/"); ok {
		ns = strings.TrimSuffix(rest, "/secrets")
	}
	name, byName := strings.CutPrefix(r.URL.Query().Get("fieldSelector"), "metadata.name=")
	// Spelled out: a real API server answers 406 to any other version.
	metaOnly := r.Header.Get("Accept") == "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1"
	if byName && a.onByName != nil {
		a.onByName()
	}
	if byName && a.failNamed {
		http.Error(w, "no", http.StatusInternalServerError)
		return
	}
	sel, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	full := corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}}
	metas := metav1.PartialObjectMetadataList{TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"}}
	for _, s := range a.secrets {
		if (ns != "" && s.Namespace != ns) || (byName && s.Name != name) || !sel.Matches(labels.Set(s.Labels)) {
			continue
		}
		full.Items = append(full.Items, *s)
		metas.Items = append(metas.Items, metav1.PartialObjectMetadata{ObjectMeta: s.ObjectMeta})
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("continue"))
	to := len(full.Items)
	if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 && from+limit < to {
		to = from + limit
		full.Continue, metas.Continue = strconv.Itoa(to), strconv.Itoa(to)
	}
	full.Items, metas.Items = full.Items[from:to], metas.Items[from:to]
	if metaOnly {
		_ = json.NewEncoder(w).Encode(metas)
		return
	}
	a.bodies += len(full.Items)
	if !byName {
		a.bulk++
	}
	_ = json.NewEncoder(w).Encode(full)
}

func apiSecret(t *testing.T, ns, name string, rev int, rv, chartVersion string) *corev1.Secret {
	t.Helper()
	s := rawSecret(t, ns, name, rev, fmt.Appendf(nil,
		`{"version":%d,"info":{"status":"deployed"},"chart":{"metadata":{"name":"c","version":%q}}}`, rev, chartVersion))
	s.UID = types.UID(ns + "-" + s.Name)
	s.ResourceVersion = rv
	return s
}

// serveAPI returns a handler and a real clientset talking to api.
func serveAPI(t *testing.T, api *secretAPI) (*Handler, kubernetes.Interface) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil), cs
}

func list(t *testing.T, h *Handler, cs kubernetes.Interface, cluster, ns string) string {
	t.Helper()
	rels, err := h.listReleases(context.Background(), cs.CoreV1(), cluster, ns)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rels {
		out = append(out, fmt.Sprintf("%s/%s@%s", r.Namespace, r.Name, r.ChartVersion))
	}
	return strings.Join(out, " ")
}

func TestListCache_ReadsOnlyNewOrChangedReleases(t *testing.T) {
	api := &secretAPI{secrets: []*corev1.Secret{
		apiSecret(t, "b", "db", 1, "1", "1.0.0"),
		apiSecret(t, "a", "web", 1, "2", "1.0.0"),
	}}
	h, cs := serveAPI(t, api)
	step := func(what, cluster, ns, want string, wantBodies int) {
		t.Helper()
		api.bodies = 0
		if got := list(t, h, cs, cluster, ns); got != want {
			t.Errorf("%s: releases = %q, want %q", what, got, want)
		}
		if api.bodies != wantBodies {
			t.Errorf("%s: read %d release bodies, want %d", what, api.bodies, wantBodies)
		}
	}
	step("cold", "local", "", "a/web@1.0.0 b/db@1.0.0", 2)
	step("warm", "local", "", "a/web@1.0.0 b/db@1.0.0", 0)
	step("warm, one namespace", "local", "a", "a/web@1.0.0", 0)
	step("another cluster shares nothing", "remote-1", "a", "a/web@1.0.0", 1)

	api.secrets = append(api.secrets, apiSecret(t, "a", "web", 2, "3", "2.0.0"))
	step("upgraded", "local", "", "a/web@2.0.0 b/db@1.0.0", 1)
	api.secrets[0] = apiSecret(t, "b", "db", 1, "4", "1.0.1") // same Secret, rewritten
	step("rewritten in place", "local", "", "a/web@2.0.0 b/db@1.0.1", 1)
	api.secrets = api.secrets[1:]
	step("uninstalled", "local", "", "a/web@2.0.0", 0)

	h.EvictRemoteCache("local")
	step("evicted", "local", "", "a/web@2.0.0", 1)
	for _, v := range api.verbs {
		if !strings.HasPrefix(v, "GET ") || !strings.HasSuffix(v, "/secrets") {
			t.Errorf("request %q: the list must need only the list permission", v)
		}
	}
}

func TestListCache_ColdCacheReadsWholePages(t *testing.T) {
	api := &secretAPI{}
	for i := range listPageSize + 1 {
		api.secrets = append(api.secrets, apiSecret(t, "a", fmt.Sprintf("r%02d", i), 1, "1", "1"))
	}
	h, cs := serveAPI(t, api)
	first := list(t, h, cs, "local", "")
	if n := len(strings.Fields(first)); n != listPageSize+1 {
		t.Errorf("listed %d releases, want %d", n, listPageSize+1)
	}
	if api.bulk != 2 || len(api.verbs) != 4 {
		t.Errorf("cold: %d full pages in %d requests, want 2 in 4", api.bulk, len(api.verbs))
	}
	api.bodies = 0
	if again := list(t, h, cs, "local", ""); again != first || api.bodies != 0 {
		t.Errorf("warm: read %d bodies, same answer %v", api.bodies, again == first)
	}
}

// The cache must never answer for a user the API server refuses.
func TestListCache_ForbiddenIsNotServedFromCache(t *testing.T) {
	api := &secretAPI{secrets: []*corev1.Secret{apiSecret(t, "a", "web", 1, "1", "1")}}
	h, cs := serveAPI(t, api)
	list(t, h, cs, "local", "")
	api.forbidden = true
	if _, err := h.listReleases(context.Background(), cs.CoreV1(), "local", ""); !apierrors.IsForbidden(err) {
		t.Fatalf("err = %v, want Forbidden", err)
	}
}

func setStatus(s *corev1.Secret, status common.Status) *corev1.Secret {
	s.Labels["status"] = string(status)
	return s
}

func TestListCache_LeavesOutWhatIsNotALiveRelease(t *testing.T) {
	other := apiSecret(t, "a", "not-helm", 1, "4", "1")
	delete(other.Labels, "owner")
	api := &secretAPI{secrets: []*corev1.Secret{
		apiSecret(t, "a", "gone", 1, "1", "1"),
		setStatus(apiSecret(t, "a", "gone", 2, "2", "1"), common.StatusUninstalled),
		setStatus(apiSecret(t, "a", "old", 1, "3", "1"), common.StatusSuperseded),
		other,
		apiSecret(t, "a", "web", 1, "5", "1"),
	}}
	h, cs := serveAPI(t, api)
	if got := list(t, h, cs, "local", ""); got != "a/web@1" || api.bodies != 1 {
		t.Errorf("releases = %q after reading %d bodies, want only a/web after 1", got, api.bodies)
	}
}

// An API server lists v10 before v9.
// Leaving a live release out of a list that succeeds would prune its tracking.
func TestListCache_NeverDropsALiveRelease(t *testing.T) {
	api := &secretAPI{secrets: []*corev1.Secret{apiSecret(t, "a", "web", 1, "1", "1"), apiSecret(t, "b", "web", 2, "2", "1")}}
	h, cs := serveAPI(t, api)
	if got := list(t, h, cs, "local", ""); got != "a/web@1 b/web@1" {
		t.Errorf("one name in two namespaces: %q", got)
	}
	api.secrets = append(api.secrets, apiSecret(t, "a", "new", 1, "3", "1"))
	api.failNamed = true
	if rels, err := h.listReleases(context.Background(), cs.CoreV1(), "local", ""); err == nil {
		t.Errorf("a failed read gave %d releases and no error", len(rels))
	}
}

func TestListCache_NewestRevisionWinsInAnyOrder(t *testing.T) {
	api := &secretAPI{secrets: []*corev1.Secret{
		apiSecret(t, "a", "web", 10, "2", "10"),
		apiSecret(t, "a", "web", 9, "1", "9"),
	}}
	h, cs := serveAPI(t, api)
	if got := list(t, h, cs, "local", ""); got != "a/web@10" {
		t.Errorf("releases = %q, want revision 10", got)
	}
}

func TestListCache_ReadsTheCheaperWay(t *testing.T) {
	for _, tc := range []struct {
		what                      string
		cached, missing, requests int
		wholePages                bool
	}{
		{"cold", 0, 2, 1 + 1, true},
		{"few changed", 9, 1, 1 + 1, false},
		{"at the single read limit", maxSingleReads, maxSingleReads, 1 + maxSingleReads, false},
		{"over the single read limit", 10, maxSingleReads + 1, 1 + 1, true},
		{"half cached", 25, 25, 2 + 2, true},
		{"large, fewer changed than pages", 250, 10, 11 + 10, false},
		{"large, more changed than pages", 250, 12, 11 + 11, true},
	} {
		t.Run(tc.what, func(t *testing.T) {
			api := &secretAPI{}
			h, cs := serveAPI(t, api)
			add := func(n int) {
				for range n {
					api.secrets = append(api.secrets, apiSecret(t, "a", fmt.Sprintf("r%03d", len(api.secrets)), 1, "1", "1"))
				}
			}
			add(tc.cached)
			list(t, h, cs, "local", "")
			add(tc.missing)
			api.verbs, api.bulk = nil, 0
			if n := len(strings.Fields(list(t, h, cs, "local", ""))); n != len(api.secrets) {
				t.Errorf("listed %d of %d releases", n, len(api.secrets))
			}
			if len(api.verbs) != tc.requests || (api.bulk > 0) != tc.wholePages {
				t.Errorf("%d requests, %d of them whole pages; want %d, whole pages %v", len(api.verbs), api.bulk, tc.requests, tc.wholePages)
			}
		})
	}
}

// A release that changes between the metadata list and the data read must be
// neither dropped (its tracking would be pruned) nor shown in a state the
// list leaves out.
func TestListCache_ChangeBetweenTheTwoReads(t *testing.T) {
	for name, tc := range map[string]struct {
		after []*corev1.Secret
		want  string
	}{
		"replaced by another revision": {[]*corev1.Secret{apiSecret(t, "a", "web", 3, "9", "3")}, "a/web@3"},
		"rewritten as uninstalled":     {[]*corev1.Secret{setStatus(apiSecret(t, "a", "web", 2, "9", "2"), common.StatusUninstalled)}, ""},
		"uninstalled":                  {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			api := &secretAPI{secrets: []*corev1.Secret{apiSecret(t, "a", "web", 2, "1", "2")}}
			api.onByName = func() { api.secrets = tc.after }
			h, cs := serveAPI(t, api)
			if got := list(t, h, cs, "local", ""); got != tc.want {
				t.Errorf("releases = %q, want %q", got, tc.want)
			}
		})
	}
}

// A read cut short fails; it must not cache a label-only summary.
func TestListCache_TimeoutWhileDecodingCachesNothing(t *testing.T) {
	h, cs := serveAPI(t, &secretAPI{secrets: []*corev1.Secret{apiSecret(t, "a", "web", 1, "1", "1")}})
	if !decodeSlots.TryAcquire(decodeSlotCount) {
		t.Fatal("decode slots busy")
	}
	defer decodeSlots.Release(decodeSlotCount)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := h.listReleases(ctx, cs.CoreV1(), "local", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
	if n := len(h.summaries.lru.Keys()); n != 0 {
		t.Errorf("cached %d summaries of an unfinished read", n)
	}
}

// Annotations can be planted, so a page's must be free once it is read.
func TestListReleases_DoesNotKeepSecretMetadata(t *testing.T) {
	const pages, annotation = 20, 100 << 10 // 50 MiB in all
	h := newTestHandler(t, &fakeClients{})
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	var before, last uint64
	page := 0
	h.listMeta = func(context.Context, corev1client.CoreV1Interface, string, metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
		if page++; page == 1 {
			before = heap()
		}
		out := &metav1.PartialObjectMetadataList{}
		if page > pages {
			last = heap()
			return out, nil
		}
		out.Continue = "more"
		for i := range listPageSize {
			out.Items = append(out.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
				Namespace: "a", Name: fmt.Sprintf("s%d-%d", page, i),
				Labels:      map[string]string{"name": fmt.Sprintf("r%d-%d", page, i), "version": "1", "status": "uninstalled"},
				Annotations: map[string]string{"x": strings.Repeat("x", annotation)},
			}})
		}
		return out, nil
	}
	if _, err := h.listReleases(context.Background(), nil, "local", ""); err != nil {
		t.Fatal(err)
	}
	if last > before+10<<20 {
		t.Errorf("list held %d MiB of Secret metadata, want under 10", (last-before)>>20)
	}
}

// realClients serves a real clientset, so the endpoint's own requests count.
type realClients struct {
	fakeClients
	cs kubernetes.Interface
}

func (c *realClients) ClientForCluster(context.Context, string, string, []string) (kubernetes.Interface, error) {
	return c.cs, nil
}

func TestHandleListReleases_UsesTheSummaryCache(t *testing.T) {
	api := &secretAPI{secrets: []*corev1.Secret{apiSecret(t, "a", "web", 1, "1", "1")}}
	h, cs := serveAPI(t, api)
	h.clients = &realClients{cs: cs}
	get := func() {
		t.Helper()
		// One namespace: its lists skip the 30 s cache of whole answers.
		if rr := do(t, testUser, "remote-1", "/helm/releases?namespace=a", h.HandleListReleases, nil); rr.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rr.Code, rr.Body)
		}
	}
	get()
	get()
	if api.bodies != 1 {
		t.Errorf("two lists read %d release bodies, want 1", api.bodies)
	}
	h.EvictRemoteCache("remote-1")
	if get(); api.bodies != 2 {
		t.Errorf("read %d bodies, want 2: the summary was not cached under its own cluster", api.bodies)
	}
}

func TestSummaryCache_EvictsOneCluster(t *testing.T) {
	c := newSummaryCache()
	local, remote := summaryKey{"", "u", "1"}, summaryKey{"remote-1", "u", "1"}
	c.add(local, ReleaseSummary{Name: "web"})
	c.add(remote, ReleaseSummary{Name: "web"})
	c.evictCluster("local")
	if _, ok := c.get(local); ok {
		t.Error("evicted cluster still cached")
	}
	if _, ok := c.get(remote); !ok {
		t.Error("another cluster's summary evicted")
	}
}

// A few KB of gzip can hold megabytes of one letter in any field.
func TestReadsBoundPlantedStrings(t *testing.T) {
	big := strings.Repeat("€", 400<<10) // 3 bytes each, so a cut splits one; all of it fits maxDecodedRelease
	many := strings.Repeat(`"`+strings.Repeat("x", 100)+`",`, maxListField/16) + `"https://example.com"`
	payload := fmt.Sprintf(`{"version":1,"apply_method":%q,"info":{"status":%q,"description":%q},"chart":{"metadata":{`+
		`"name":%q,"version":%q,"appVersion":%q,"icon":%q,"home":%q,"sources":[%q,%s],"maintainers":[{"name":%q},{"name":"ann"}]}}}`,
		big, big, big, big, big, big, big, big, big, many, big)
	d, err := GetRelease(context.Background(), fake.NewClientset(rawSecret(t, "a", "web", 1, []byte(payload))).CoreV1(), "a", "web")
	if err != nil {
		t.Fatal(err)
	}
	if d.UnreadableRevisions != 0 {
		t.Fatal("release not decoded: the test proves nothing")
	}
	b, err := json.Marshal(struct {
		*ReleaseDetail
		M MatchMeta
	}{d, d.Match})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 32<<10 || len(d.Match.Sources) > maxListField/100 {
		t.Errorf("detail is %d bytes with %d sources", len(b), len(d.Match.Sources))
	}
	if d.Chart == "" || !utf8.ValidString(d.Chart) {
		t.Errorf("chart %q: want a valid cut, as a release with no chart stops pruning", d.Chart)
	}
	if d.Icon != "" || len(d.Match.Maintainers) != 1 || d.Match.Maintainers[0] != "ann" {
		t.Errorf("icon %d bytes, maintainers %d; want oversize values dropped", len(d.Icon), len(d.Match.Maintainers))
	}
}

// A short cut that shares the original's memory would keep all of it.
func TestTruncate_CopiesWhatItKeeps(t *testing.T) {
	s := strings.Repeat("a", 1<<10)
	if got := truncate(s, maxField); len(got) != maxField || unsafe.StringData(got) == unsafe.StringData(s) {
		t.Errorf("kept %d bytes, want a copy of %d", len(got), maxField)
	}
}

// Planted release Secrets must not grow the cache past its limit.
func TestSummaryCache_IsBounded(t *testing.T) {
	c := newSummaryCache()
	for i := range maxCachedSummaries + 1 {
		c.add(summaryKey{uid: types.UID(fmt.Sprint(i)), resourceVersion: "1"}, ReleaseSummary{})
	}
	if n := len(c.lru.Keys()); n != maxCachedSummaries {
		t.Errorf("%d entries, want %d", n, maxCachedSummaries)
	}
}

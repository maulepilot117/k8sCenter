package helm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// secretAPI is an API server holding release Secrets. It answers a metadata
// list without data and counts the Secrets whose data it sent.
type secretAPI struct {
	secrets   []*corev1.Secret
	forbidden bool
	bodies    int // Secrets sent with data
	bulk      int // full lists without a field selector
	verbs     []string
}

func (a *secretAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	full := corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}}
	metas := metav1.PartialObjectMetadataList{TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"}}
	for _, s := range a.secrets {
		if (ns != "" && s.Namespace != ns) || (byName && s.Name != name) {
			continue
		}
		full.Items = append(full.Items, *s)
		metas.Items = append(metas.Items, metav1.PartialObjectMetadata{ObjectMeta: s.ObjectMeta})
	}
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
	if api.bulk != 1 || len(api.verbs) != 2 {
		t.Errorf("cold: %d full lists in %d requests, want 1 in 2", api.bulk, len(api.verbs))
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

func TestSummaryCache_RefusesOversizeSummaries(t *testing.T) {
	c := newSummaryCache()
	m := &metav1.ObjectMeta{UID: "u", ResourceVersion: "1"}
	c.add("local", m, ReleaseSummary{Icon: strings.Repeat("x", maxCachedSummary+1)})
	c.add("local", m, ReleaseSummary{Match: MatchMeta{Sources: make([]string, maxCachedSummary)}})
	if _, ok := c.get("local", m); ok {
		t.Error("oversize summary cached")
	}
	c.add("local", m, ReleaseSummary{Name: "web"})
	if _, ok := c.get("", m); !ok {
		t.Error(`summary not found: "local" and "" name the same cluster`)
	}
}

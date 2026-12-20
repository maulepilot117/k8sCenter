package helm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"helm.sh/helm/v4/pkg/release/common"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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
	return NewHandler(fc, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func do(t *testing.T, user *auth.User, clusterID, target string, h http.HandlerFunc, params map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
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
	for range 2 {
		if rr := do(t, testUser, "local", "/helm/releases", h.HandleListReleases, nil); rr.Code != http.StatusOK {
			t.Fatalf("status %d", rr.Code)
		}
	}
	if n := allNamespaceLists(cs); n != 1 {
		t.Errorf("cluster-wide secret lists = %d, want 1 (second served from cache)", n)
	}
	bob := &auth.User{Username: "bob@example.com", KubernetesUsername: "bob"}
	do(t, bob, "local", "/helm/releases", h.HandleListReleases, nil)
	if n := allNamespaceLists(cs); n != 2 {
		t.Errorf("after another identity: lists = %d, want 2", n)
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

package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// fakeAPIServer answers the paths in served with their JSON body and every
// other path with a 404 Status, as an API server does for an unserved
// version. It records each path and query it was asked for.
type fakeAPIServer struct {
	mu      sync.Mutex
	paths   []string
	queries []url.Values
}

func (f *fakeAPIServer) start(t *testing.T, served map[string]string) kubernetes.Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.queries = append(f.queries, r.URL.Query())
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if body, ok := served[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func (f *fakeAPIServer) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// versionedHandler serves every read, local or remote, from the fake server.
func versionedHandler(t *testing.T, served map[string]string) (*Handler, *fakeAPIServer) {
	t.Helper()
	h, _ := testHandler(t)
	f := &fakeAPIServer{}
	cs := f.start(t, served)
	h.remoteClient = func(context.Context, string, *auth.User) (kubernetes.Interface, error) { return cs, nil }
	return h, f
}

const betaDeviceClasses = `{"kind":"DeviceClassList","apiVersion":"resource.k8s.io/v1beta1","metadata":{},
"items":[{"metadata":{"name":"gpu"},"spec":{}}]}`

func TestVersioned_ListFallsBackToOldestServedVersionOnLocalCluster(t *testing.T) {
	h, f := versionedHandler(t, map[string]string{
		"/apis/resource.k8s.io/v1beta1/deviceclasses": betaDeviceClasses,
	})

	rr := listResource(h, "", "deviceclasses", url.Values{"labelSelector": {"tier=gpu"}})
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
	}
	var resp struct {
		Data []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct{ Name string }
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0].Metadata.Name != "gpu" ||
		resp.Data[0].APIVersion != "resource.k8s.io/v1beta1" || resp.Data[0].Kind != "DeviceClass" {
		t.Fatalf("data = %+v", resp.Data)
	}
	want := []string{
		"/apis/resource.k8s.io/v1/deviceclasses",
		"/apis/resource.k8s.io/v1beta2/deviceclasses",
		"/apis/resource.k8s.io/v1beta1/deviceclasses",
	}
	if got := f.seen(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("paths = %v, want %v", got, want)
	}
	if sel := f.queries[2].Get("labelSelector"); sel != "tier=gpu" {
		t.Errorf("labelSelector = %q, want tier=gpu", sel)
	}
}

func TestVersioned_ListNotServedAnswers404WithReason(t *testing.T) {
	h, _ := versionedHandler(t, nil)

	rr := listResource(h, remoteTestClusterID, "mutatingadmissionpolicies", nil)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
	}
	var resp struct {
		Error struct{ Message, Reason string } `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Error.Reason != "resource_not_served" ||
		!strings.Contains(resp.Error.Message, "does not serve MutatingAdmissionPolicy") ||
		!strings.Contains(resp.Error.Message, "v1, v1beta1, v1alpha1") {
		t.Fatalf("error = %+v", resp.Error)
	}
}

func TestVersioned_NamespacedListAndGet(t *testing.T) {
	h, f := versionedHandler(t, map[string]string{
		"/apis/resource.k8s.io/v1/namespaces/team/resourceclaims":     `{"kind":"ResourceClaimList","apiVersion":"resource.k8s.io/v1","metadata":{},"items":[]}`,
		"/apis/resource.k8s.io/v1/namespaces/team/resourceclaims/gpu": `{"kind":"ResourceClaim","apiVersion":"resource.k8s.io/v1","metadata":{"name":"gpu","namespace":"team"}}`,
	})

	if rr := listResource(h, "", "resourceclaims", nil, "team"); rr.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %s", rr.Code, rr.Body)
	}
	rr := getResource(h, "", "resourceclaims", "team", "gpu")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"namespace":"team"`) {
		t.Fatalf("get status = %d, body %s", rr.Code, rr.Body)
	}
	if got := f.seen(); len(got) != 2 {
		t.Fatalf("paths = %v, want one list and one get at v1", got)
	}
}

func TestVersioned_GetMissingEverywhereIsNotFound(t *testing.T) {
	h, f := versionedHandler(t, map[string]string{
		"/apis/storage.k8s.io/v1/volumeattributesclasses/fast": `{"kind":"VolumeAttributesClass","apiVersion":"storage.k8s.io/v1","metadata":{"name":"fast"},"driverName":"csi.example.com"}`,
	})

	if rr := getResource(h, "", "volumeattributesclasses", "fast"); rr.Code != http.StatusOK {
		t.Fatalf("found status = %d, body %s", rr.Code, rr.Body)
	}
	if rr := getResource(h, "", "volumeattributesclasses", "slow"); rr.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, body %s", rr.Code, rr.Body)
	}
	if n := len(f.seen()); n != 1+3 {
		t.Fatalf("requests = %d (%v), want 1 for the hit and 3 for the miss", n, f.seen())
	}
}

func TestVersioned_UnsafeNameNeverReachesTheServer(t *testing.T) {
	h, f := versionedHandler(t, nil)

	if rr := getResource(h, "", "deviceclasses", ".."); rr.Code == http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := f.seen(); len(got) != 0 {
		t.Fatalf("server was asked for %v", got)
	}
}

func TestApiGroupForResource_NewAndCorrectedGroups(t *testing.T) {
	for res, want := range map[string]string{
		"horizontalpodautoscalers":        "autoscaling",
		"endpointslices":                  "discovery.k8s.io",
		"validatingwebhookconfigurations": "admissionregistration.k8s.io",
		"mutatingadmissionpolicybindings": "admissionregistration.k8s.io",
		"volumeattributesclasses":         "storage.k8s.io",
		"podcertificaterequests":          "certificates.k8s.io",
		"storageversionmigrations":        "storagemigration.k8s.io",
		"resourceclaimtemplates":          "resource.k8s.io",
	} {
		if got := apiGroupForResource(res); got != want {
			t.Errorf("apiGroupForResource(%q) = %q, want %q", res, got, want)
		}
	}
	// Every versioned kind must resolve to the group it is read from, or
	// the RBAC check asks about the wrong resource.
	for _, k := range RegisteredKinds() {
		if a, ok := GetAdapter(k).(versionedAdapter); ok && apiGroupForResource(a.kind) != a.group {
			t.Errorf("%s: RBAC group %q, read from %q", k, apiGroupForResource(a.kind), a.group)
		}
	}
}

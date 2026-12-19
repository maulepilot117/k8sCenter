package resources

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

func TestDNSSubdomainRegexp(t *testing.T) {
	valid := []string{
		"cert-manager.io",
		"certificates",
		"a",
		"a1",
		"my-group.example.com",
		"x.y.z",
		"abc123",
		"a-b",
		"0abc",
	}
	for _, s := range valid {
		if !dnsSubdomainRegexp.MatchString(s) {
			t.Errorf("expected %q to be valid, but it was rejected", s)
		}
	}

	invalid := []string{
		"",
		"../etc/passwd",
		"UPPERCASE",
		"has space",
		"-starts-with-dash",
		"ends-with-dash-",
		".starts-with-dot",
		"ends-with-dot.",
		"has/slash",
		"has@symbol",
		"CamelCase",
	}
	for _, s := range invalid {
		if dnsSubdomainRegexp.MatchString(s) {
			t.Errorf("expected %q to be invalid, but it was accepted", s)
		}
	}
}

func TestResolveGVR_RejectsInvalidNames(t *testing.T) {
	// These tests verify that resolveGVR rejects path-traversal and other
	// invalid group/resource names via the dnsSubdomainRegexp. We test the
	// regexp directly since resolveGVR requires a full HTTP handler setup.
	attacks := []string{
		"../etc/passwd",
		"..%2fetc%2fpasswd",
		"",
		"UPPERCASE",
		"-leading-dash",
		"trailing-dash-",
		".leading-dot",
		"trailing-dot.",
		"with/slash",
		"with spaces",
	}

	for _, input := range attacks {
		if dnsSubdomainRegexp.MatchString(input) {
			t.Errorf("resolveGVR should reject %q but dnsSubdomainRegexp matched", input)
		}
	}
}

// The CRD pages read the local cluster's discovery, so a remote selection
// is refused with 501 rather than answered with the local inventory.
func TestCRDRequireLocalCluster(t *testing.T) {
	h := &GenericCRDHandler{}
	reached := false
	guarded := h.RequireLocalCluster(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	for _, tc := range []struct {
		clusterID string
		want      int
	}{
		{"", http.StatusOK},
		{k8s.LocalClusterID, http.StatusOK},
		{remoteTestClusterID, http.StatusNotImplemented},
	} {
		reached = false
		req := httptest.NewRequest(http.MethodGet, "/api/v1/extensions/crds", nil)
		req = req.WithContext(middleware.WithClusterID(req.Context(), tc.clusterID))
		rr := httptest.NewRecorder()
		guarded.ServeHTTP(rr, req)

		if rr.Code != tc.want || reached != (tc.want == http.StatusOK) {
			t.Errorf("cluster %q: status %d, reached %v; want %d", tc.clusterID, rr.Code, reached, tc.want)
		}
		if tc.want != http.StatusOK && !strings.Contains(rr.Body.String(), "remote_extensions_unsupported") {
			t.Errorf("cluster %q: body %s lacks the reason", tc.clusterID, rr.Body.String())
		}
	}
}

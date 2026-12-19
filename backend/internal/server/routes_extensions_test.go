package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// Every /extensions route reads the local cluster's discovery, so each one
// must answer 501 for a remote cluster instead of reaching its handler (the
// zero handler here would panic if it did).
func TestExtensionRoutesRefuseRemoteClusters(t *testing.T) {
	s := &Server{CRDHandler: &resources.GenericCRDHandler{}, RateLimiter: middleware.NewRateLimiter()}
	r := chi.NewRouter()
	s.registerExtensionRoutes(r)

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/extensions/crds"},
		{http.MethodGet, "/extensions/crds/counts"},
		{http.MethodGet, "/extensions/crds/example.com/widgets"},
		{http.MethodGet, "/extensions/resources/example.com/widgets/"},
		{http.MethodPost, "/extensions/resources/example.com/widgets/-/validate"},
		{http.MethodGet, "/extensions/resources/example.com/widgets/ns"},
		{http.MethodGet, "/extensions/resources/example.com/widgets/ns/w"},
		{http.MethodPost, "/extensions/resources/example.com/widgets/ns"},
		{http.MethodPut, "/extensions/resources/example.com/widgets/ns/w"},
		{http.MethodDelete, "/extensions/resources/example.com/widgets/ns/w"},
	} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader("{}"))
		req = req.WithContext(middleware.WithClusterID(req.Context(), "remote-1"))
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotImplemented {
			t.Errorf("%s %s = %d, want 501", route.method, route.path, rr.Code)
		}
	}
}

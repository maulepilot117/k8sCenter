package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBundledDashboardAccess(t *testing.T) {
	srv := grafanaProxyTestServer(t)
	for _, tc := range []struct {
		role string
		want int
	}{{"viewer", http.StatusForbidden}, {"admin", http.StatusOK}} {
		t.Run(tc.role, func(t *testing.T) {
			token := loginUser(t, srv, tc.role, []string{tc.role})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/monitoring/dashboards/bundled", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			srv.Router.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("got %d, want %d", w.Code, tc.want)
			}
		})
	}
}

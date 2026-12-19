package monitoring

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"testing"
)

type grafanaRecorder struct{ got http.Header }

func (rt *grafanaRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.got = r.Header.Clone()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

// k8sCenter's own tokens never reach Grafana: the browser's cookies and
// Authorization header are dropped, and only the configured Grafana token
// (if any) is sent.
func TestGrafanaProxy_DropsK8sCenterTokens(t *testing.T) {
	for _, tc := range []struct {
		token, wantAuth string
	}{
		{"", ""},
		{"grafana-sa", "Bearer grafana-sa"},
	} {
		h, err := newGrafanaProxy("http://grafana.monitoring:3000", tc.token)
		if err != nil {
			t.Fatal(err)
		}
		rt := &grafanaRecorder{}
		h.(*httputil.ReverseProxy).Transport = rt

		req := httptest.NewRequest(http.MethodGet, "/api/v1/monitoring/grafana/proxy/d/x", nil)
		req.Header.Set("Cookie", "refresh_token=secret; grafana_proxy=jwt")
		req.Header.Set("Authorization", "Bearer k8scenter-access-jwt")
		h.ServeHTTP(httptest.NewRecorder(), req)

		if c := rt.got.Get("Cookie"); c != "" {
			t.Errorf("token %q: Cookie forwarded: %q", tc.token, c)
		}
		if a := rt.got.Get("Authorization"); a != tc.wantAuth {
			t.Errorf("token %q: Authorization = %q; want %q", tc.token, a, tc.wantAuth)
		}
	}
}

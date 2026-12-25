package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/config"
)

func TestAIKnowledgePreflight(t *testing.T) {
	const allowed = "https://ui.example.com"
	cfg := &config.Config{}
	cfg.CORS.AllowedOrigins = []string{allowed}
	h := CORS(cfg)(http.NotFoundHandler())
	for _, origin := range []string{allowed, "https://untrusted.example.com"} {
		r := httptest.NewRequest(http.MethodOptions, "/api/v1/ai/memory", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "Content-Type, Idempotency-Key, X-Cluster-ID")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		got := w.Header().Get("Access-Control-Allow-Origin")
		headers := strings.ToLower(w.Header().Get("Access-Control-Allow-Headers"))
		if origin == allowed {
			if got != allowed || !strings.Contains(headers, "idempotency-key") {
				t.Fatalf("retry key blocked for configured origin: %v", w.Header())
			}
		} else if got != "" || headers != "" {
			t.Fatalf("unexpected cross-origin grant: %v", w.Header())
		}
	}
}

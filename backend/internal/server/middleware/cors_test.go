package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/config"
)

func TestAISettingsPreflight(t *testing.T) {
	const origin = "https://ui.example.com"
	cfg := &config.Config{}
	cfg.CORS.AllowedOrigins = []string{origin}
	h := CORS(cfg)(http.NotFoundHandler())
	r := httptest.NewRequest(http.MethodOptions, "/api/v1/ai/me/settings", nil)
	r.Header.Set("Origin", origin)
	r.Header.Set("Access-Control-Request-Method", "GET")
	r.Header.Set("Access-Control-Request-Headers", "Authorization, X-Cluster-ID, X-AI-Target, X-AI-Generation")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	headers := strings.ToLower(w.Header().Get("Access-Control-Allow-Headers"))
	if w.Header().Get("Access-Control-Allow-Origin") != origin || !strings.Contains(headers, "x-ai-target") || !strings.Contains(headers, "x-ai-generation") {
		t.Fatalf("target filter blocked for configured origin: %v", w.Header())
	}
}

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

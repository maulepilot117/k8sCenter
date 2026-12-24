package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIIdentityRefresh(t *testing.T) {
	for _, kind := range []string{"azure-openai", "vertex-ai"} {
		t.Run(kind, func(t *testing.T) {
			spec := recordedCloud(t, kind)
			var issued, sent atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch "https://" + r.Host + r.URL.RequestURI() {
				case spec.authority:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"issued-%d","expires_in":120}`, issued.Add(1))
				case spec.origin + spec.path:
					if r.Header.Get("Authorization") != fmt.Sprintf("Bearer issued-%d", sent.Add(1)) {
						t.Error("stale token")
					}
					w.Header().Set("Content-Type", spec.media)
					w.Write(spec.success)
				default:
					t.Error("unexpected refresh destination")
				}
			}))
			defer server.Close()
			for range 2 {
				d, q := spec.setup(kind, &cloudRecorder{server: server})
				a, err := New(kind, d)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.Stream(t.Context(), d.Route, q, func(contract.Delta) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if issued.Load() != 2 || sent.Load() != 2 {
				t.Fatal("missing fresh exchange")
			}
		})
	}
}

func TestAIEventBounds(t *testing.T) {
	for _, data := range []string{`{"a":1,"a":2}`, `{"candidates":[{"finishReason":"SAFETY","FinishReason":"STOP"}]}`, `{"items":[` + strings.Repeat("{},", 65536) + `{}]}`} {
		if readSSE(strings.NewReader("data: "+data+"\n\n"), func([]byte) error { return nil }) == nil {
			t.Fatal("accepted ambiguous or excessive event")
		}
	}
}

func TestAICloudMatrix(t *testing.T) {
	passed := 0
	for _, kind := range []string{"openai", "anthropic", "gemini", "azure-openai", "bedrock", "vertex-ai"} {
		if t.Run(kind, func(t *testing.T) { checkCloudProtocol(t, kind) }) {
			passed++
		}
	}
	if passed != 6 {
		t.Fatalf("passed %d of 6 cloud protocols", passed)
	}
}

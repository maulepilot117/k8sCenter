package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func TestStreamCRDCounts(t *testing.T) {
	g := schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"}
	for _, tc := range []struct {
		name  string
		calls int32
		want  int
	}{
		{"probe", 1, 12345}, {"full-json", 2, 3}, {"metadata", 2, 3}, {"empty", 3, 3}, {"protobuf-only", 3, 3}, {"late-count", 2, 42},
		{"denied", 2, 0}, {"expired", 2, 0}, {"changed", 2, 0}, {"cycle", 2, 0}, {"unversioned", 1, 0}, {"cancel", 2, 0}, {"null", 2, 0}, {"truncated", 2, 0},
		{"missing", 2, 0}, {"duplicate", 2, 0}, {"status", 2, 0}, {"trailing", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				q := r.URL.Query()
				accept := r.Header.Get("Accept")
				if r.Method != http.MethodGet || r.URL.Path != "/proxy/apis/example.io/v1/widgets" || r.Header.Get("Impersonate-User") != "counter" ||
					!strings.Contains(accept, "PartialObjectMetadataList") || q.Has("resourceVersion") || q.Has("watch") {
					t.Error("wrong request identity, scope or options")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				const header = `{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1",`
				if n == 1 {
					if q.Has("continue") || q.Get("limit") != "1" || !strings.Contains(accept, "protobuf") {
						t.Error("lost metadata probe")
					}
					meta := `{"resourceVersion":"7","continue":"a+/="}`
					switch tc.name {
					case "probe":
						meta = `{"resourceVersion":"7","continue":"a+/=","remainingItemCount":12344}`
					case "unversioned":
						meta = `{"continue":"a+/="}`
					}
					fmt.Fprintf(w, header+`"metadata":%s,"items":[{"metadata":{"name":"test"}}]}`, meta)
					return
				}
				expected := "a+/="
				if tc.name == "empty" && n == 3 {
					expected = "b"
				}
				if n > tc.calls || q.Get("continue") != expected {
					t.Error("unexpected continuation")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.name == "protobuf-only" && n == 3 {
					if q.Get("limit") != "500" || !strings.Contains(accept, "protobuf") {
						t.Error("lost client-go fallback")
					}
				} else if q.Get("limit") != "5000" || strings.Contains(accept, "protobuf") {
					t.Error("expected streamed JSON continuation")
				}
				switch tc.name {
				case "protobuf-only":
					if n == 2 {
						w.WriteHeader(http.StatusNotAcceptable)
						return
					}
				case "empty":
					if n == 2 {
						fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7","continue":"b"},"items":[]}`)
						return
					}
				case "full-json":
					fmt.Fprint(w, `{"kind":"WidgetList","apiVersion":"example.io/v1","items":[{"spec":{"params":[1,2,3]}},{}],"metadata":{"resourceVersion":"7"}}`)
					return
				case "late-count":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7","remainingItemCount":40},"items":[{}]}`)
					return
				case "denied":
					w.WriteHeader(http.StatusForbidden)
					return
				case "expired":
					w.WriteHeader(http.StatusGone)
					return
				case "changed":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"8"},"items":[{}]}`)
					return
				case "cycle":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7","continue":"a+/="},"items":[{}]}`)
					return
				case "null":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7"},"items":[null]}`)
					return
				case "missing":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7"}}`)
					return
				case "duplicate":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7"},"items":[{}],"items":[]}`)
					return
				case "status":
					fmt.Fprint(w, `{"kind":"Status","metadata":{"resourceVersion":"7"},"items":[]}`)
					return
				case "trailing":
					fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7"},"items":[]} {}`)
					return
				case "truncated":
					fmt.Fprint(w, header+`"items":[{},`)
					return
				case "cancel":
					fmt.Fprint(w, header+`"items":[{},`)
					w.(http.Flusher).Flush()
					cancel()
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, header+`"metadata":{"resourceVersion":"7"},"items":[{},{}]}`)
			}))
			defer server.Close()
			d, err := NewCRDDiscovery(&rest.Config{Host: server.URL + "/proxy", Impersonate: rest.ImpersonationConfig{UserName: "counter"}}, nil, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			got, err := d.countInstances(ctx, g)
			if got != tc.want || (err != nil) != (tc.want == 0) || calls.Load() != tc.calls {
				t.Fatalf("count=%d err=%v calls=%d", got, err, calls.Load())
			}
		})
	}
}

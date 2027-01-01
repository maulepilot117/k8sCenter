package k8s

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// Compare both paths against the same serialized, paged LIST. An in-memory
// dynamic fake omits most of the allocation cost of client-go's List decoder.
// Run with -bench BenchmarkControllerInventory -benchmem -benchtime=1x.
func BenchmarkControllerInventory(b *testing.B) {
	for _, count := range []int{5000, 10003} {
		for _, delay := range []time.Duration{0, 50 * time.Millisecond} {
			for _, buffered := range []bool{true, false} {
				mode := "streamed"
				if buffered {
					mode = "buffered"
				}
				b.Run(fmt.Sprintf("%d/%s/%s", count, delay, mode), func(b *testing.B) {
					var calls atomic.Int64
					payload := strings.Repeat("x", 4096)
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						q := r.URL.Query()
						start, _ := strconv.Atoi(q.Get("continue"))
						limit, _ := strconv.Atoi(q.Get("limit"))
						if limit <= 0 || start < 0 || start >= count {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						end := min(start+limit, count)
						time.Sleep(delay)
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, `{"apiVersion":"acme.cert-manager.io/v1","kind":"OrderList","metadata":{"resourceVersion":"42"`)
						if end < count {
							fmt.Fprintf(w, `,"continue":"%d"`, end)
						}
						fmt.Fprint(w, `},"items":[`)
						for i := start; i < end; i++ {
							if i > start {
								fmt.Fprint(w, ",")
							}
							fmt.Fprintf(w, `{"metadata":{"name":"%d","namespace":"demo"},"payload":"%s"}`, i, payload)
						}
						fmt.Fprint(w, `]}`)
					}))
					defer srv.Close()
					cfg := &rest.Config{Host: srv.URL, QPS: -1, DisableCompression: true}
					var client dynamic.Interface
					var err error
					if buffered {
						client, err = dynamic.NewForConfig(cfg)
					} else {
						client, err = newInventoryClient(cfg)
					}
					if err != nil {
						b.Fatal(err)
					}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						n := 0
						err := WalkControllerInventory(b.Context(), client, inventoryTestGVR, "demo", func(obj *unstructured.Unstructured) {
							if obj.GetName() != strconv.Itoa(n) {
								b.Fatal("out of order")
							}
							n++
						})
						if err != nil || n != count {
							b.Fatal(n, err)
						}
					}
					b.StopTimer()
					b.ReportMetric(float64(calls.Load())/float64(b.N), "calls/op")
				})
			}
		}
	}
}

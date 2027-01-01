package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
)

func BenchmarkInventoryCount(b *testing.B) {
	g := schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backupstoragelocations"}
	for _, tc := range []struct {
		rows      int
		remaining bool
		delay     time.Duration
	}{
		{0, false, 0}, {1, false, 0}, {250, false, 0}, {5000, false, 0},
		{5000, false, 110 * time.Millisecond}, {10000, true, 0}, {10000, false, 0},
		{10000, false, 110 * time.Millisecond},
	} {
		for _, method := range []string{"full", "count"} {
			b.Run(fmt.Sprintf("%d/remaining-%t/%s/%s", tc.rows, tc.remaining, tc.delay, method), func(b *testing.B) {
				calls := 0
				pages := map[int]string{}
				for start := 0; ; {
					end := tc.rows
					if method == "count" {
						end = min(end, start+streamedControllerLimit)
					}
					var body strings.Builder
					body.WriteString(`{"kind":"BackupStorageLocationList","apiVersion":"velero.io/v1","metadata":{"resourceVersion":"1"`)
					if end < tc.rows {
						fmt.Fprintf(&body, `,"continue":"%d"`, end)
						if tc.remaining {
							fmt.Fprintf(&body, `,"remainingItemCount":%d`, tc.rows-end)
						}
					}
					body.WriteString(`},"items":[`)
					filler := strings.Repeat("x", 1024)
					for i := start; i < end; i++ {
						if i > start {
							body.WriteByte(',')
						}
						fmt.Fprintf(&body, `{"metadata":{"name":"location-%d"},"payload":"%s"}`, i, filler)
					}
					body.WriteString("]}")
					pages[start] = body.String()
					if end == tc.rows {
						break
					}
					start = end
				}
				transport := fake.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
					calls++
					start, _ := strconv.Atoi(r.URL.Query().Get("continue"))
					if tc.delay > 0 {
						time.Sleep(tc.delay)
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(pages[start]))}, nil
				}).Transport
				client, err := newInventoryClient(&rest.Config{Host: "https://fixture.invalid", Transport: transport, QPS: -1})
				if err != nil {
					b.Fatal(err)
				}
				ctx := b.Context()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					var n int
					if method == "full" {
						list, err := client.Resource(g).Namespace("velero").List(ctx, metav1.ListOptions{})
						if err != nil {
							b.Fatal(err)
						}
						n = len(list.Items)
					} else {
						n, err = CountInventory(ctx, client, g, "velero")
						if err != nil {
							b.Fatal(err)
						}
					}
					if n != tc.rows {
						b.Fatalf("got %d, want %d", n, tc.rows)
					}
				}
				b.ReportMetric(float64(calls)/float64(b.N), "calls/op")
			})
		}
	}
}

func TestNamespacedInventoryCount(t *testing.T) {
	g := schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backupstoragelocations"}
	for _, mode := range []string{"metadata", "fallback", "cancel", "deadline", "denied", "drift", "bad-namespace"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			calls := 0
			transport := fake.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Path != "/proxy/apis/velero.io/v1/namespaces/velero/backupstoragelocations" || r.Header.Get("Impersonate-User") != "reader" || q.Has("resourceVersion") || q.Has("watch") {
					t.Error("unexpected method, path, identity or options")
				}
				if calls > 3 || (calls == 1 && q.Has("continue")) || (calls > 1 && q.Get("continue") != "opaque+/=") {
					return nil, errors.New("unexpected continuation")
				}
				metadata := strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList")
				if calls == 3 {
					if q.Get("limit") != "250" || metadata {
						t.Error("lost client-go fallback")
					}
				} else if q.Get("limit") != "5000" || !metadata {
					t.Error("expected streamed metadata")
				}
				code := 200
				body := `{"kind":"PartialObjectMetadataList","metadata":{"resourceVersion":"1","continue":"opaque+/="},"items":[{}]}`
				if calls > 1 {
					body = `{"kind":"List","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[{},{}]}`
					switch mode {
					case "fallback":
						if calls == 2 {
							code = 406
							body = ""
						}
					case "cancel":
						cancel()
						return nil, r.Context().Err()
					case "deadline":
						<-r.Context().Done()
						return nil, r.Context().Err()
					case "denied":
						code = 403
						body = ""
					case "drift":
						body = `{"kind":"List","metadata":{"resourceVersion":"2"},"items":[]}`
					}
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}).Transport
			client, err := newInventoryClient(&rest.Config{Host: "https://fixture.invalid/proxy", Transport: transport, Impersonate: rest.ImpersonationConfig{UserName: "reader"}})
			if err != nil {
				t.Fatal(err)
			}
			ns := "velero"
			if mode == "bad-namespace" {
				ns = ""
			}
			n, err := CountInventory(ctx, client, g, ns)
			if mode == "metadata" || mode == "fallback" {
				wantCalls := 2
				if mode == "fallback" {
					wantCalls++
				}
				if n != 3 || err != nil || calls != wantCalls {
					t.Fatalf("got %d calls %d err %v", n, calls, err)
				}
				return
			}
			wantCalls := 2
			if mode == "bad-namespace" {
				wantCalls = 0
			}
			if n != 0 || err == nil || calls != wantCalls {
				t.Fatalf("got %d calls %d err %v", n, calls, err)
			}
			if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline: %v", err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
		})
	}
}

//go:build refreshprofile

package k8s_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/notification"
	"github.com/kubecenter/kubecenter/internal/scanning"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
)

type refreshPage struct {
	resource, limit, cursor string
}

// go test -tags refreshprofile -run '^TestConcurrentRefreshProfile$' -count=1 -v ./internal/k8s
// Model distinct cache misses, one scanner namespace and one Flux provider
// collection per source. These are demand-driven reads. Staggering simulates
// arrival times only and never extends the 10s deadline from the initial burst.
// KUBECENTER_SPREAD_FIRST=1 reverses the order for paired trials.
func TestConcurrentRefreshProfile(t *testing.T) {
	pages := map[refreshPage][]byte{}
	for _, src := range []struct {
		resource, kind, version string
		rows, size, padding     int
	}{
		{"vulnerabilityreports", "VulnerabilityReport", "aquasecurity.github.io/v1alpha1", 2048, 250, 8192},
		{"providers", "Provider", notification.FluxProviderGVR.GroupVersion().String(), 10000, 5000, 4096},
	} {
		filler := strings.Repeat("x", src.padding)
		cursor := ""
		for start := 0; start < src.rows; start += src.size {
			end := min(start+src.size, src.rows)
			next := ""
			if end < src.rows {
				next = strconv.Itoa(end)
			}
			var body bytes.Buffer
			fmt.Fprintf(&body, `{"kind":"%sList","apiVersion":"%s","metadata":{"resourceVersion":"42","continue":"%s"},"items":[`, src.kind, src.version, next)
			for i := start; i < end; i++ {
				if i > start {
					body.WriteByte(',')
				}
				name := "item-" + strconv.Itoa(i)
				fmt.Fprintf(&body, `{"kind":"%s","apiVersion":"%s","metadata":{"name":"%s","namespace":"ns","labels":{"trivy-operator.resource.name":"%s"}},"payload":"%s","report":{"summary":{"highCount":2}}}`, src.kind, src.version, name, name, filler)
			}
			body.WriteString("]}")
			pages[refreshPage{src.resource, strconv.Itoa(src.size), cursor}] = body.Bytes()
			cursor = next
		}
	}
	for _, n := range []int{1, 10, 20} {
		t.Run(fmt.Sprintf("sources-%d", n), func(t *testing.T) {
			spreads := []time.Duration{0, 500 * time.Millisecond}
			if n == 1 {
				spreads = spreads[:1]
			} else if os.Getenv("KUBECENTER_SPREAD_FIRST") == "1" {
				spreads[0], spreads[1] = spreads[1], spreads[0]
			}
			for _, spread := range spreads {
				refreshTrial(t, pages, n, spread, false)
			}
		})
	}
	t.Run("cancel-final-pages", func(t *testing.T) { refreshTrial(t, pages, 1, 0, true) })
}

func refreshTrial(t *testing.T, pages map[refreshPage][]byte, n int, spread time.Duration, cancelLast bool) {
	t.Helper()
	var mu sync.Mutex
	var calls, active, peak, overdue, completed int
	var last time.Duration
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	base, high := mem.HeapAlloc, mem.HeapAlloc
	done := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Go(func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&mem)
				high = max(high, mem.HeapAlloc)
			}
		}
	})
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(10 * time.Second)
	for i := range n {
		for _, scanner := range []bool{true, false} {
			wg.Go(func() {
				ctx, cancel := context.WithDeadline(t.Context(), deadline)
				defer cancel()
				user := "reader-" + strconv.Itoa(i)
				transport := fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
					q := req.URL.Query()
					key := refreshPage{path.Base(req.URL.Path), q.Get("limit"), q.Get("continue")}
					body, ok := pages[key]
					if !ok || req.Method != http.MethodGet || req.Header.Get("Impersonate-User") != user || strings.Contains(req.URL.Path, "/namespaces/ns/") != scanner {
						return nil, fmt.Errorf("unexpected fixture request for %v", key)
					}
					mu.Lock()
					calls++
					active++
					peak = max(peak, active)
					mu.Unlock()
					defer func() { mu.Lock(); active--; mu.Unlock() }()
					if cancelLast && (key.cursor == "2000" || key.cursor == "5000") {
						cancel()
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(110 * time.Millisecond):
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
				}).Transport
				client, err := k8s.ProfileInventoryClient(&rest.Config{Host: "https://fixture.invalid", Transport: transport, Impersonate: rest.ImpersonationConfig{UserName: user}, QPS: 50, Burst: 100})
				if err != nil {
					t.Error(err)
					return
				}
				if spread > 0 {
					time.Sleep(time.Until(start.Add(spread * time.Duration(i) / time.Duration(n-1))))
				}
				var count int
				if scanner {
					items, e := scanning.ListTrivyVulnSummaries(ctx, client, "ns")
					count, err = len(items), e
					if err == nil && count != 2048 {
						t.Errorf("scanner: %d items", count)
					}
					for j, item := range items {
						if item.Name != "item-"+strconv.Itoa(j) || item.Total.High != 2 {
							t.Errorf("unexpected scanner summary %d", j)
							return
						}
					}
				} else {
					items, e := notification.ListProviders(ctx, client, notification.FluxProviderGVR)
					count, err = len(items), e
					if err == nil && count != 10000 {
						t.Errorf("Flux: %d items", count)
					}
					for j, item := range items {
						if item.Name != "item-"+strconv.Itoa(j) || item.Namespace != "ns" {
							t.Errorf("unexpected provider %d", j)
							return
						}
					}
				}
				if cancelLast {
					if !errors.Is(err, context.Canceled) || count != 0 {
						t.Errorf("canceled read: %d items, %v", count, err)
					}
					return
				}
				elapsed := time.Since(start)
				mu.Lock()
				defer mu.Unlock()
				if elapsed > 10*time.Second || errors.Is(err, context.DeadlineExceeded) {
					overdue++
				}
				if err != nil {
					t.Error(err)
					return
				}
				completed++
				last = max(last, elapsed)
			})
		}
	}
	wg.Wait()
	close(done)
	sampler.Wait()
	if active != 0 || calls != 11*n || overdue != 0 || (!cancelLast && completed != 2*n) {
		t.Errorf("got %d active requests, %d calls, %d overdue and %d completed reads", active, calls, overdue, completed)
	}
	t.Logf("sources=%d spread_ms=%d cancel=%t calls=%d peak_inflight=%d sampled_heap_KiB=%d last_success_ms=%d completed=%d overdue=%d", n, spread.Milliseconds(), cancelLast, calls, peak, (high-base)/1024, last.Milliseconds(), completed, overdue)
}

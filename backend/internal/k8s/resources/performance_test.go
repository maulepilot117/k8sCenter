package resources

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func benchmarkPods() []any {
	items := make([]any, 5000)
	for i, j := range rand.New(rand.NewSource(1)).Perm(len(items)) {
		items[i] = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: fmt.Sprintf("namespace-%03d", j%51), Name: fmt.Sprintf("app-server-deployment-7fb5d5799c-%05d", j)}}
	}
	return items
}

func BenchmarkPodPage(b *testing.B) {
	pods := benchmarkPods()
	tmp := make([]any, len(pods))
	for b.Loop() {
		copy(tmp, pods)
		paginateAny(tmp, 100, "")
	}
}

func benchmarkSecret() *corev1.Secret {
	s := &corev1.Secret{Data: map[string][]byte{"x": make([]byte, 512<<10)}}
	s.Annotations = map[string]string{lastAppliedConfigAnnotation: "fake", "keep": "label"}
	return s
}

func BenchmarkMaskPayload(b *testing.B) {
	s := benchmarkSecret()
	for b.Loop() {
		runtime.KeepAlive(maskedSecret(s))
	}
}

// Reuse a predecoded page to isolate the cost of aggregation from client-go.
type countFixture struct {
	ResourceAdapter
	page  []any
	calls int
}

func (f *countFixture) ListDirect(_ context.Context, _ kubernetes.Interface, _ string, opts metav1.ListOptions) ([]any, string, error) {
	f.calls++
	next := "more"
	if f.calls == 10 {
		next = ""
	}
	if f.page != nil {
		return f.page, next, nil
	}
	batch := make([]any, opts.Limit)
	for i := range batch {
		batch[i] = new([1024]byte)
	}
	return batch, next, nil
}

func BenchmarkRemoteCount(b *testing.B) {
	h := &Handler{}
	f := &countFixture{page: make([]any, 500)}
	for b.Loop() {
		f.calls = 0
		n, cut, denied, err := h.countRemoteKind(b.Context(), nil, "demo", f, countCheck{kind: "pods"})
		if err != nil || cut || denied || n != 5000 {
			b.Fatal("incorrect count")
		}
	}
}

// Synthetic burst, one page request, eight masked Secret results and ten
// freshly allocated remote pages per user. Run in isolation with -benchtime=1x.
// HeapAlloc includes unreachable objects awaiting GC. It is not container RSS.
func BenchmarkMemoryBurst(b *testing.B) {
	pods, s := benchmarkPods(), benchmarkSecret()
	for _, users := range []int{1, 5, 20} {
		b.Run(fmt.Sprint(users), func(b *testing.B) {
			runtime.GC()
			var start, now runtime.MemStats
			runtime.ReadMemStats(&start)
			peak := start.HeapAlloc
			sample := func() { runtime.ReadMemStats(&now); peak = max(peak, now.HeapAlloc) }
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			b.ResetTimer()
			for range b.N {
				var wg sync.WaitGroup
				done := make(chan struct{})
				for range users {
					wg.Go(func() {
						page, _ := paginateAny(append([]any(nil), pods...), 100, "")
						if len(page) != 100 {
							b.Error("page size")
						}
						for range 8 {
							runtime.KeepAlive(maskedSecret(s))
						}
						n, cut, denied, err := (&Handler{}).countRemoteKind(b.Context(), nil, "demo", &countFixture{}, countCheck{kind: "pods"})
						if err != nil || cut || denied || n != 5000 {
							b.Error("incorrect count")
						}
					})
				}
				go func() { wg.Wait(); close(done) }()
			sampling:
				for {
					select {
					case <-ticker.C:
						sample()
					case <-done:
						sample()
						break sampling
					}
				}
			}
			b.StopTimer()
			// Force collection outside the timed interval, keeping shared
			// fixtures alive so comparisons include the same resident data.
			runtime.GC()
			var retained runtime.MemStats
			runtime.ReadMemStats(&retained)
			runtime.KeepAlive(pods)
			runtime.KeepAlive(s)
			b.ReportMetric(float64(retained.HeapAlloc)/(1<<20), "retained-MiB")
			b.ReportMetric(float64(peak-start.HeapAlloc)/(1<<20), "peakDelta-MiB")
			b.ReportMetric(float64(now.NumGC-start.NumGC), "GCs")
			b.ReportMetric(float64(now.PauseTotalNs-start.PauseTotalNs)/1e6, "pause-ms")
		})
	}
}

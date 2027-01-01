package change

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	kfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	typed "k8s.io/client-go/kubernetes/typed/autoscaling/v2"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
	ktest "k8s.io/client-go/testing"
)

func TestCanaryHPA(t *testing.T) {
	unrelated := &autoscalingv2.HorizontalPodAutoscalerList{Items: []autoscalingv2.HorizontalPodAutoscaler{{Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
		ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "StatefulSet", Name: "web"},
	}}}}
	if err := validateCanaryHPAs(t.Context(), unrelated, "web"); err != nil {
		t.Fatalf("unrelated target without optional API version: %v", err)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if err := validateCanaryHPAs(canceled, unrelated, "web"); err != contract.ErrDispatchUnavailable {
		t.Fatalf("canceled read: %v", err)
	}
	for _, mode := range []string{"continuation", "remaining", "denied", "canceled", "malformed", "last-target"} {
		t.Run(mode, func(t *testing.T) {
			c, p, _, writes := canaryFixture(t, "ok")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sample, err := c.Observe(ctx, p, "trigger")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			// Change only the final ownership read, after a successful
			// observation and authority check. Never reuse a negative result.
			check := func(context.Context) error {
				client := c.Clients.(*canaryRouter).typed.(*kfake.Clientset)
				client.PrependReactor("list", "horizontalpodautoscalers", func(a ktest.Action) (bool, runtime.Object, error) {
					calls++
					if a.GetNamespace() != "team" {
						t.Fatal("wrong namespace")
					}
					hpas := &autoscalingv2.HorizontalPodAutoscalerList{}
					switch mode {
					case "continuation":
						hpas.Continue = "next"
					case "remaining":
						hpas.RemainingItemCount = new(int64(1))
					case "denied":
						return true, nil, contract.ErrDispatchDenied
					case "canceled":
						cancel()
					case "malformed":
						hpas.Items = []autoscalingv2.HorizontalPodAutoscaler{{}}
					case "last-target":
						hpas.Items = make([]autoscalingv2.HorizontalPodAutoscaler, 1001)
						for i := range hpas.Items {
							hpas.Items[i].Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "other"}
						}
						hpas.Items[1000].Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{Kind: "deployment", APIVersion: "extensions/v1beta1", Name: "web"}
					}
					return true, hpas, nil
				})
				return nil
			}
			if err := c.Scale(ctx, p, sample, 2, check, func(context.Context) error { return nil }); err == nil || calls != 1 || writes.Load() != 0 {
				t.Fatalf("error %v, final reads %d, writes %d", err, calls, writes.Load())
			}
		})
	}
}

// Benchmark-only alternative. The guarded path never follows a continuation.
func checkCanaryHPA(ctx context.Context, client typed.HorizontalPodAutoscalerInterface, name string, limit int64) error {
	opts := metav1.ListOptions{Limit: limit}
	var version string
	seen := map[string]bool{}
	for {
		if ctx.Err() != nil {
			return contract.ErrDispatchUnavailable
		}
		page, err := client.List(ctx, opts)
		if err != nil || page == nil || ctx.Err() != nil {
			return contract.ErrDispatchUnavailable
		}
		if opts.Continue != "" && page.ResourceVersion != version {
			return contract.ErrDispatchUnavailable
		}
		for i := range page.Items {
			ref := &page.Items[i].Spec.ScaleTargetRef
			if ref.Name == name && strings.EqualFold(ref.Kind, "Deployment") {
				return contract.ErrConflict
			}
		}
		if page.Continue == "" {
			if page.RemainingItemCount != nil && *page.RemainingItemCount != 0 {
				return contract.ErrDispatchUnavailable
			}
			return nil
		}
		if page.ResourceVersion == "" || seen[page.Continue] {
			return contract.ErrDispatchUnavailable
		}
		seen[page.Continue] = true
		version = page.ResourceVersion
		opts.Continue = page.Continue
	}
}

func TestCheckCanaryHPA(t *testing.T) {
	cs := kfake.NewSimpleClientset()
	calls := 0
	cs.PrependReactor("list", "horizontalpodautoscalers", func(a ktest.Action) (bool, runtime.Object, error) {
		opts := a.(ktest.ListActionImpl).GetListOptions()
		calls++
		page := &autoscalingv2.HorizontalPodAutoscalerList{ListMeta: metav1.ListMeta{ResourceVersion: "42"}}
		if calls == 1 {
			page.Continue = "next"
		} else {
			if calls != 2 || opts.Continue != "next" {
				t.Fatalf("wrong continuation %q", opts.Continue)
			}
			page.Items = []autoscalingv2.HorizontalPodAutoscaler{{Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "web"},
			}}}
		}
		return true, page, nil
	})
	if err := checkCanaryHPA(t.Context(), cs.AutoscalingV2().HorizontalPodAutoscalers("team"), "web", 1000); err != contract.ErrConflict || calls != 2 {
		t.Fatalf("last-page target: %v, calls %d", err, calls)
	}
}

func BenchmarkCanaryHPA(b *testing.B) {
	for _, tc := range []struct {
		rows  int
		delay time.Duration
	}{
		{0, 0}, {1, 0}, {250, 0}, {5000, 0}, {5000, 110 * time.Millisecond},
	} {
		for _, mode := range []string{"original", "indexed", "paged"} {
			b.Run(fmt.Sprintf("rows-%d/%s/%s", tc.rows, tc.delay, mode), func(b *testing.B) {
				limit := 0
				if mode == "paged" {
					limit = 1000
				}
				pages := map[int][]byte{}
				filler := strings.Repeat("x", 1024)
				for start := 0; ; {
					end := tc.rows
					if limit != 0 {
						end = min(start+limit, tc.rows)
					}
					list := &autoscalingv2.HorizontalPodAutoscalerList{
						TypeMeta: metav1.TypeMeta{APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscalerList"},
						ListMeta: metav1.ListMeta{ResourceVersion: "42"},
					}
					if end < tc.rows {
						list.Continue = strconv.Itoa(end)
						list.RemainingItemCount = new(int64(tc.rows - end))
					}
					for i := start; i < end; i++ {
						name := "other-" + strconv.Itoa(i)
						list.Items = append(list.Items, autoscalingv2.HorizontalPodAutoscaler{
							ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", Annotations: map[string]string{"fixture": filler}},
							Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: name}},
						})
					}
					var body bytes.Buffer
					if err := protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(list, &body); err != nil {
						b.Fatal(err)
					}
					pages[start] = body.Bytes()
					if end == tc.rows {
						break
					}
					start = end
				}
				calls := 0
				rt := fake.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
					calls++
					q := r.URL.Query()
					offset, _ := strconv.Atoi(q.Get("continue"))
					requested, _ := strconv.Atoi(q.Get("limit"))
					if requested != limit || r.Method != http.MethodGet || r.URL.Path != "/apis/autoscaling/v2/namespaces/team/horizontalpodautoscalers" || r.Header.Get("Impersonate-User") != "kubecenter-monitor:pilot" {
						return nil, fmt.Errorf("unexpected HPA request")
					}
					if tc.delay != 0 {
						time.Sleep(tc.delay)
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/vnd.kubernetes.protobuf"}}, Body: io.NopCloser(bytes.NewReader(pages[offset]))}, nil
				}).Transport
				api, err := typed.NewForConfig(&rest.Config{Host: "https://fixture.invalid", QPS: -1, Transport: rt, Impersonate: rest.ImpersonationConfig{UserName: "kubecenter-monitor:pilot"}})
				if err != nil {
					b.Fatal(err)
				}
				client := api.HorizontalPodAutoscalers("team")
				ctx := b.Context()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if limit != 0 {
						if err := checkCanaryHPA(ctx, client, "web", int64(limit)); err != nil {
							b.Fatal(err)
						}
						continue
					}
					hpas, err := client.List(ctx, metav1.ListOptions{})
					if err != nil || hpas == nil || hpas.Continue != "" || len(hpas.Items) != tc.rows {
						b.Fatalf("incomplete LIST: %v", err)
					}
					if mode == "indexed" {
						if err := validateCanaryHPAs(ctx, hpas, "web"); err != nil {
							b.Fatal(err)
						}
						continue
					}
					for _, hpa := range hpas.Items {
						ref := hpa.Spec.ScaleTargetRef
						if ref.Name == "web" && strings.EqualFold(ref.Kind, "Deployment") {
							b.Fatal("unexpected match")
						}
					}
				}
				b.ReportMetric(float64(calls)/float64(b.N), "calls/op")
			})
		}
	}
}

// Isolate ownership validation from HTTP and protobuf decoding.
func BenchmarkCanaryHPATargets(b *testing.B) {
	for _, rows := range []int{1, 250, 5000} {
		hpas := &autoscalingv2.HorizontalPodAutoscalerList{Items: make([]autoscalingv2.HorizontalPodAutoscaler, rows)}
		for i := range hpas.Items {
			hpas.Items[i].Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "other"}
		}
		b.Run(fmt.Sprintf("rows-%d/original", rows), func(b *testing.B) {
			for range b.N {
				for _, hpa := range hpas.Items {
					ref := hpa.Spec.ScaleTargetRef
					if ref.Name == "web" && strings.EqualFold(ref.Kind, "Deployment") {
						b.Fatal("match")
					}
				}
			}
		})
		b.Run(fmt.Sprintf("rows-%d/indexed", rows), func(b *testing.B) {
			ctx := b.Context()
			for range b.N {
				if err := validateCanaryHPAs(ctx, hpas, "web"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

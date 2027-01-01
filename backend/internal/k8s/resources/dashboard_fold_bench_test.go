package resources

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Measure the same page as predecoded objects, JSON decode alone, and
// end-to-end through the fold. Four delayed lists share one request budget.
func BenchmarkDashboardFold(b *testing.B) {
	pods := make([]*corev1.Pod, k8s.RemoteListPageSize)
	for i := range pods {
		pods[i] = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"payload": strings.Repeat("x", 16384)}}}
	}
	body, err := json.Marshal(pods)
	if err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"fold", "decode", "combined", "concurrent"} {
		b.Run(mode, func(b *testing.B) {
			list := func(ctx context.Context, o metav1.ListOptions) ([]*corev1.Pod, string, error) {
				if mode == "fold" {
					return pods, "", nil
				}
				if mode == "concurrent" {
					select {
					case <-ctx.Done():
						return nil, "", ctx.Err()
					case <-time.After(5 * time.Millisecond):
					}
				}
				var page []*corev1.Pod
				err := json.Unmarshal(body, &page)
				return page, "", err
			}
			for b.Loop() {
				if mode == "decode" {
					page, _, err := list(b.Context(), metav1.ListOptions{})
					if err != nil || len(page) != len(pods) {
						b.Fatal(err)
					}
					continue
				}
				budget := newDashboardBudget(remoteDashboardBytes)
				run := func() {
					_, count, cause, err := foldPages(b.Context(), budget, list, foldPods)
					if count != len(pods) || cause != "" || err != nil {
						b.Errorf("fold: %d %s %v", count, cause, err)
					}
				}
				if mode == "concurrent" {
					var wg sync.WaitGroup
					for range remoteDashboardWorkers {
						wg.Go(run)
					}
					wg.Wait()
				} else {
					run()
				}
			}
		})
	}
}

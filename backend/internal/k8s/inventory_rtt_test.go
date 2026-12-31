package k8s

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Include transport delay and page memory separately. Compare both small
// and annotation-heavy inventory projections.
func BenchmarkInventoryRTT(b *testing.B) {
	for _, size := range []int{128, 8192} {
		for _, delay := range []time.Duration{0, 5 * time.Millisecond, 50 * time.Millisecond} {
			b.Run(strconv.Itoa(size)+"/"+delay.String(), func(b *testing.B) {
				var calls, peak int
				res := inventoryResource{list: func(o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
					calls++
					time.Sleep(delay)
					start, _ := strconv.Atoi(o.Continue)
					end := min(2048, start+int(o.Limit))
					page := &unstructured.UnstructuredList{Items: make([]unstructured.Unstructured, end-start)}
					for i := range page.Items {
						page.Items[i].Object = map[string]any{"spec": map[string]any{"value": strings.Repeat("x", size)}}
						page.Items[i].SetName(strconv.Itoa(start + i))
					}
					if end < 2048 {
						page.SetContinue(strconv.Itoa(end))
					}
					peak = max(peak, len(page.Items)*size)
					return page, nil
				}}
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					n := 0
					got, err := ProjectInventory(context.Background(), res, func(item *unstructured.Unstructured) string {
						if item.GetName() != strconv.Itoa(n) {
							b.Fatal("wrong order")
						}
						n++
						return item.GetName()
					})
					if err != nil || n != 2048 || len(got) != 2048 {
						b.Fatal(n, err)
					}
				}
				b.ReportMetric(float64(calls)/float64(b.N), "calls/op")
				b.ReportMetric(float64(peak), "peak-payload-B")
			})
		}
	}
}

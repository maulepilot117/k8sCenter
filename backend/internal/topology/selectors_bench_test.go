package topology

import (
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func BenchmarkReviewSelectors(b *testing.B) {
	for _, n := range []int{100, 1500} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			nodes := map[string]*Node{}
			var pods []*v1.Pod
			var svcs []*v1.Service
			for i := 0; i < n; i++ {
				id := fmt.Sprint("pod", i)
				p := &v1.Pod{}
				p.UID = types.UID(id)
				p.Labels = map[string]string{"app": fmt.Sprint(i % 300)}
				nodes[id] = &Node{}
				pods = append(pods, p)
			}
			for i := 0; i < 300; i++ {
				id := fmt.Sprint("svc", i)
				s := &v1.Service{}
				s.UID = types.UID(id)
				s.Spec.Selector = map[string]string{"app": fmt.Sprint(i)}
				nodes[id] = &Node{}
				svcs = append(svcs, s)
			}
			for b.Loop() {
				if len(buildServiceSelectorEdges(svcs, pods, nodes)) != n {
					b.Fatal("edges")
				}
			}
		})
	}
}

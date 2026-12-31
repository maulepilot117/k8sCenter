package topology

import (
	"fmt"
	"testing"
)

func BenchmarkOverlaySizes(b *testing.B) {
	for _, n := range []int{4, 100, 1000} {
		for _, duplicates := range []bool{false, true} {
			b.Run(fmt.Sprintf("%d/duplicates=%t", n, duplicates), func(b *testing.B) {
				snapshot := ESOChainSnapshot{}
				base := make([]Node, n, 2*n)
				for i := range n {
					base[i].ID = fmt.Sprint(i)
					id := i + n
					if duplicates {
						id = i
					}
					snapshot.ExternalSecrets = append(snapshot.ExternalSecrets, ESOChainExternalSecret{Namespace: "ns", Name: fmt.Sprint(i), UID: fmt.Sprint(id)})
				}
				want := n * 2
				if duplicates {
					want = n
				}
				b.ReportAllocs()
				for b.Loop() {
					graph := &Graph{Nodes: base}
					appendESOChainNodes(graph, snapshot, "ns", map[string]string{}, esoChainAccess{})
					if len(graph.Nodes) != want {
						b.Fatal(len(graph.Nodes))
					}
				}
			})
		}
	}
}

package topology

import (
	"fmt"
	"testing"
)

func TestESOAppendPreservesCapAndDuplicateOrder(t *testing.T) {
	g := &Graph{Nodes: make([]Node, maxNodes-1)}
	for i := range g.Nodes {
		g.Nodes[i].ID = fmt.Sprint(i)
	}
	names := map[string]string{}
	snapshot := ESOChainSnapshot{Stores: []ESOChainStore{
		{Name: "dup", Namespace: "ns", UID: "1"}, {Name: "other", Namespace: "other", UID: "other"}, {Name: "last", Namespace: "ns", UID: "last"}, {Name: "overflow", Namespace: "ns", UID: "overflow"},
	}}
	appendESOChainNodes(g, snapshot, "ns", names, esoChainAccess{stores: true})
	if !g.Truncated || len(g.Nodes) != maxNodes || g.Nodes[maxNodes-1].ID != "last" || len(names) != 1 || names["SecretStore/last"] != "last" {
		t.Fatal(names)
	}
	g = &Graph{}
	appendESOChainNodes(g, ESOChainSnapshot{Stores: []ESOChainStore{{Namespace: "ns"}}}, "ns", names, esoChainAccess{stores: true})
	if !g.Truncated || len(g.Nodes) != 0 {
		t.Fatal("missing UID handling changed")
	}
}
func TestNodeProjectionStopsAtCap(t *testing.T) {
	g := &Graph{}
	calls := 0
	items := make([]int, maxNodes*3)
	addResourceNodes(g, "Pod", map[string]string{}, toMetas(items, func(i int) resourceMeta { calls++; return resourceMeta{uid: fmt.Sprint(calls)} }), func(resourceMeta) (Health, string) { return HealthHealthy, "" })
	if !g.Truncated || len(g.Nodes) != maxNodes || calls > maxNodes+1 {
		t.Fatalf("nodes %d projections %d", len(g.Nodes), calls)
	}
}

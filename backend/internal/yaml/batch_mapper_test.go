package yaml

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"testing"
)

func TestBatchMappingResetsAfterDiscovery(t *testing.T) {
	core := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	crd := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
	custom := schema.GroupVersionKind{Group: "example.test", Version: "v1", Kind: "Example"}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(core, meta.RESTScopeNamespace)
	mapper.Add(crd, meta.RESTScopeRoot)
	counter := &countingBatchMapper{RESTMapper: mapper}
	m := &batchMapper{RESTMapper: counter}
	resolve := func(g schema.GroupVersionKind, n int, success bool) {
		t.Helper()
		got, err := m.RESTMapping(g.GroupKind(), g.Version)
		if (err == nil) != success || counter.calls != n {
			t.Fatalf("%v got %v, %d calls", g, err, counter.calls)
		}
		if success {
			got.Resource.Resource = "observer mutation"
		}
	}
	resolve(core, 1, true)
	resolve(core, 1, true)
	resolve(custom, 2, false)
	resolve(core, 3, true)
	resolve(crd, 4, true)
	mapper.Add(custom, meta.RESTScopeNamespace)
	resolve(core, 5, true)
	resolve(custom, 6, true)
	resolve(custom, 7, true)
}

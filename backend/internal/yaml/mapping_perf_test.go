package yaml

import (
	"fmt"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
	"log/slog"
	"testing"
)

type countingBatchMapper struct {
	meta.RESTMapper
	calls int
}

func (m *countingBatchMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	m.calls++
	return m.RESTMapper.RESTMapping(gk, versions...)
}
func BenchmarkP3Mapping(b *testing.B) {
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	base := meta.NewDefaultRESTMapper(nil)
	base.Add(gvk, meta.RESTScopeNamespace)
	m := &countingBatchMapper{RESTMapper: base}
	docs := make([]*unstructured.Unstructured, 100)
	for i := range docs {
		doc := new(unstructured.Unstructured)
		doc.SetGroupVersionKind(gvk)
		doc.SetName(fmt.Sprint("cm-", i))
		docs[i] = doc
	}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("patch", "*", func(a kt.Action) (bool, runtime.Object, error) { return true, docs[0].DeepCopy(), nil })
	for b.Loop() {
		client.ClearActions()
		got := ApplyDocuments(b.Context(), client, m, docs, false, slog.New(slog.DiscardHandler))
		if got.Summary.Failed != 0 || len(client.Actions()) != 200 {
			b.Fatalf("summary %+v actions %d", got.Summary, len(client.Actions()))
		}
	}
	b.ReportMetric(float64(m.calls)/float64(b.N), "mappings/op")
}

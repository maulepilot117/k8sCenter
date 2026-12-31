package k8s

import (
	"context"
	"fmt"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"
)

type countWorkerClient struct{ dynamic.Interface }

func TestCRDCanceledCountsNotCached(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gvr := schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "widgets"}
	d := newTestCRDDiscovery(map[string]*CRDInfo{"test.io/widgets": {Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource}})
	c := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WidgetList"})
	d.dynClient = c
	c.PrependReactor("list", "widgets", func(kt.Action) (bool, runtime.Object, error) {
		cancel()
		return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{}}}, nil
	})
	d.GetCounts(ctx)
	if !d.countUpdated.IsZero() || len(d.countCache) != 0 {
		t.Fatal("published a canceled refresh")
	}
	if got := d.GetCounts(t.Context()); got["test.io/widgets"] != 1 || len(c.Actions()) != 2 {
		t.Fatalf("subsequent call did not refresh: %v", got)
	}
}

func TestCRDDeletionDuringCount(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "widgets"}
	d := newTestCRDDiscovery(map[string]*CRDInfo{"test.io/widgets": {Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource}})
	c := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WidgetList"})
	d.dynClient = c
	c.PrependReactor("list", "widgets", func(kt.Action) (bool, runtime.Object, error) {
		d.onCRDDelete(&apiextensionsv1.CustomResourceDefinition{Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvr.Group, Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: gvr.Resource},
		}})
		return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{}}}, nil
	})
	if got := d.GetCounts(t.Context()); len(got) != 0 || len(d.countCache) != 0 {
		t.Fatalf("deleted CRD reappeared: %v", got)
	}
}

type countWorkerResource struct {
	dynamic.NamespaceableResourceInterface
	gvr schema.GroupVersionResource
}

func (countWorkerClient) Resource(g schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return countWorkerResource{gvr: g}
}
func (r countWorkerResource) List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if r.gvr.Group == "broken" {
		panic("failed CRD")
	}
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{}}}, nil
}
func TestCountWorkersRecoverPerResourceAndStopOnCancellation(t *testing.T) {
	d := newTestCRDDiscovery(nil)
	d.dynClient = countWorkerClient{}
	resources := map[string]schema.GroupVersionResource{}
	for i := range 100 {
		group := fmt.Sprint(i)
		if i%2 == 0 {
			group = "broken"
		}
		resources[fmt.Sprint(i)] = schema.GroupVersionResource{Group: group, Resource: "things"}
	}
	got := d.fetchCounts(t.Context(), resources)
	if len(got) != 50 {
		t.Fatalf("surviving counts = %d, want 50", len(got))
	}
	for i := range 50 {
		if got[fmt.Sprint(i*2+1)] != 1 {
			t.Fatalf("missing count for %d", i*2+1)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := d.fetchCounts(ctx, resources); len(got) != 0 {
		t.Fatal("counted after cancellation")
	}
}

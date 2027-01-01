package k8s

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type countPages struct {
	dynamic.Interface
	dynamic.NamespaceableResourceInterface
	limits  []int64
	largeAt int
}

func (p *countPages) Resource(schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return p
}

func (p *countPages) List(_ context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	p.limits = append(p.limits, o.Limit)
	value := "small"
	if len(p.limits) == p.largeAt {
		value = strings.Repeat("x", 8192)
	}
	page := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: map[string]any{"spec": []any{value}}}}}
	page.SetResourceVersion("7")
	if len(p.limits) < 4 {
		page.SetContinue(strings.Repeat("x", len(p.limits)))
	}
	return page, nil
}

func TestDynamicCountInstancesPageBounds(t *testing.T) {
	for i, want := range [][]int64{{1, 500, 500, 500}, {1, 350, 350, 350}, {1, 500, 350, 350}} {
		p := &countPages{largeAt: i}
		d := CRDDiscovery{dynClient: p}
		got, err := d.countInstances(t.Context(), schema.GroupVersionResource{Resource: "examples"})
		if err != nil || got != 4 || !slices.Equal(p.limits, want) {
			t.Fatalf("count=%d err=%v limits=%v want=%v", got, err, p.limits, want)
		}
	}
}

func TestCanceledInventoryDoesNotStartList(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := inventoryResource{list: func(metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		t.Error("LIST after cancellation")
		return &unstructured.UnstructuredList{}, nil
	}}
	if err := WalkInventory(ctx, res, metav1.ListOptions{}, func(*unstructured.Unstructured) {}); err != context.Canceled {
		t.Fatal(err)
	}
}

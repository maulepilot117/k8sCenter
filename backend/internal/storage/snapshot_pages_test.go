package storage

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

type snapshotPageClient struct {
	dynamic.ResourceInterface
	list func(metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (c snapshotPageClient) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return c.list(opts)
}

func TestSnapshotPageCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := snapshotPageClient{list: func(metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		cancel()
		return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*snapshotClass("a", "one")}}, nil
	}}
	if got, err := snapshotDriverNames(ctx, c); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled page returned %v, %v", got, err)
	}
}

func TestSnapshotDriversRequireCompletePages(t *testing.T) {
	denied := errors.New("denied")
	for _, mode := range []string{"ok", "denied", "repeat", "changed"} {
		t.Run(mode, func(t *testing.T) {
			pages := 0
			c := snapshotPageClient{list: func(opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				pages++
				if opts.Limit != 625 || pages > 2 {
					t.Fatalf("invalid request %d: %+v", pages, opts)
				}
				page := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*snapshotClass("a", "one")}}
				page.SetResourceVersion("1")
				if pages == 1 {
					page.SetContinue("next")
					return page, nil
				}
				if opts.Continue != "next" {
					t.Fatal("missing continuation")
				}
				if mode == "denied" {
					return nil, denied
				}
				if mode == "changed" {
					page.SetResourceVersion("2")
				}
				if mode == "repeat" {
					page.SetContinue("next")
				}
				page.Items[0] = *snapshotClass("b", "two")
				return page, nil
			}}
			got, err := snapshotDriverNames(t.Context(), c)
			if mode == "ok" {
				if err != nil || !got["one"] || !got["two"] {
					t.Fatal(got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("returned partial result %v, %v", got, err)
			}
		})
	}
}

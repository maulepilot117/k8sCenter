package k8s

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

const (
	// Keep large policy and scanner reports on smaller pages. For projected
	// inventories 350 bounds the 8 KiB fixture to <3 MiB of payload per page.
	inventoryPageSize = 250
	projectedPageSize = 350
)

// WalkInventory visits one consistent LIST, without the truncation allowed by
// PageList. Keep results private until it succeeds. An expired cursor or a
// later denial invalidates the entire source, including previously read pages.
func WalkInventory(ctx context.Context, resource dynamic.ResourceInterface, opts metav1.ListOptions, visit func(*unstructured.Unstructured)) error {
	// Pin the limit for the entire walk. A continuation belongs to the
	// original query and is never reused with a different selector.
	if opts.Limit <= 0 {
		opts.Limit = inventoryPageSize
	}
	opts.Limit = min(opts.Limit, projectedPageSize)
	return walkInventory(ctx, resource, opts, visit)
}

// Both buffered and streamed LISTs must stay on the same snapshot.
type inventoryCursor struct {
	version string
	seen    map[string]struct{}
}

func (c *inventoryCursor) advance(opts *metav1.ListOptions, version, next string) error {
	if opts.Continue != "" && version != c.version {
		return errors.New("inventory resource version changed between pages")
	}
	if next != "" {
		if _, ok := c.seen[next]; ok {
			return errors.New("repeated inventory continuation token")
		}
		if c.seen == nil {
			c.seen = make(map[string]struct{})
		}
		c.seen[next] = struct{}{}
	}
	c.version = version
	// The cursor pins the snapshot. A resourceVersion on a continuation
	// request can be rejected by the API server.
	opts.Continue, opts.ResourceVersion, opts.ResourceVersionMatch = next, "", ""
	return nil
}

func walkInventory(ctx context.Context, resource dynamic.ResourceInterface, opts metav1.ListOptions, visit func(*unstructured.Unstructured)) error {
	opts.Continue = ""
	var cursor inventoryCursor
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := resource.List(ctx, opts)
		if err != nil {
			return err
		}
		if err := cursor.advance(&opts, page.GetResourceVersion(), page.GetContinue()); err != nil {
			return err
		}
		for i := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			visit(&page.Items[i])
		}
		if opts.Continue == "" {
			return ctx.Err()
		}
	}
}

// ProjectInventory normalizes a complete collection, one page at a time.
// Successful empty lists serialize as [].
func ProjectInventory[T any](ctx context.Context, resource dynamic.ResourceInterface, project func(*unstructured.Unstructured) T) ([]T, error) {
	items := []T{}
	err := WalkInventory(ctx, resource, metav1.ListOptions{Limit: projectedPageSize}, func(item *unstructured.Unstructured) { items = append(items, project(item)) })
	if err != nil {
		return nil, err
	}
	return items, nil
}

package k8s

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// CountInventory counts an unfiltered namespaced CRD collection. Use the
// supplied client's transport and honor wrappers that implement their own
// List. Without remainingItemCount, finish the same snapshot before returning.
func CountInventory(ctx context.Context, client dynamic.Interface, g schema.GroupVersionResource, namespace string) (int, error) {
	if namespace == "" || len(rest.IsValidPathSegmentName(namespace)) != 0 {
		return 0, errors.New("invalid inventory namespace")
	}
	opts := metav1.ListOptions{Limit: inventoryPageSize}
	stream, ok := client.(*inventoryClient)
	if ok {
		opts.Limit = streamedControllerLimit
	}
	var cursor inventoryCursor
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var n int
		var meta metav1.ListMeta
		if stream != nil {
			var err error
			n, meta, err = streamCountPage(ctx, stream.rest, g, namespace, opts)
			if apierrors.IsNotAcceptable(err) {
				stream = nil
				opts.Limit = inventoryPageSize
				continue
			}
			if err != nil {
				return 0, err
			}
		} else {
			page, err := client.Resource(g).Namespace(namespace).List(ctx, opts)
			if err != nil {
				return 0, err
			}
			n = len(page.Items)
			meta.ResourceVersion = page.GetResourceVersion()
			meta.Continue = page.GetContinue()
			meta.RemainingItemCount = page.GetRemainingItemCount()
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if n > math.MaxInt-total {
			return 0, errors.New("inventory count overflow")
		}
		total += n
		if meta.Continue != "" && meta.ResourceVersion == "" {
			return 0, errors.New("missing inventory snapshot version")
		}
		if err := cursor.advance(&opts, meta.ResourceVersion, meta.Continue); err != nil {
			return 0, err
		}
		if opts.Continue == "" {
			return total, nil
		}
		if left := meta.RemainingItemCount; left != nil && *left > 0 && *left <= int64(math.MaxInt-total) {
			return total + int(*left), nil
		}
	}
}

// streamCRDCountPage continues the probe's snapshot. Prefer metadata, but
// allow the same full-object JSON fallback as client-go's metadata client.
// Discard each object before reading the next one in either format.
func streamCRDCountPage(ctx context.Context, client *rest.RESTClient, g schema.GroupVersionResource, opts metav1.ListOptions) (int, metav1.ListMeta, error) {
	return streamCountPage(ctx, client, g, "", opts)
}

func streamCountPage(ctx context.Context, client *rest.RESTClient, g schema.GroupVersionResource, namespace string, opts metav1.ListOptions) (int, metav1.ListMeta, error) {
	for _, segment := range []string{g.Group, g.Version, g.Resource} {
		if segment == "" || len(rest.IsValidPathSegmentName(segment)) != 0 {
			return 0, metav1.ListMeta{}, fmt.Errorf("invalid CRD count resource path")
		}
	}
	req := client.Get().AbsPath("apis", g.Group, g.Version).
		NamespaceIfScoped(namespace, namespace != "").Resource(g.Resource).
		SetHeader("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1,application/json").
		Param("limit", strconv.FormatInt(opts.Limit, 10))
	if opts.Continue != "" {
		req.Param("continue", opts.Continue)
	}
	body, err := req.Stream(ctx)
	if err != nil {
		return 0, metav1.ListMeta{}, err
	}
	defer body.Close()

	type itemCount int
	var page struct {
		Kind     string          `json:"kind"`
		Metadata metav1.ListMeta `json:"metadata"`
		Items    itemCount       `json:"items"`
	}
	page.Items = -1 // Distinguish a missing array from an empty page.
	counter := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, count *itemCount) error {
		if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '[' {
			return errInvalidControllerList
		}
		*count = 0
		for dec.PeekKind() == '{' {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := dec.SkipValue(); err != nil {
				return errInvalidControllerList
			}
			*count++
		}
		if tok, err := dec.ReadToken(); err != nil || tok.Kind() != ']' {
			return errInvalidControllerList
		}
		return nil
	})
	err = json.UnmarshalRead(body, &page, json.WithUnmarshalers(counter))
	if err := ctx.Err(); err != nil {
		return 0, metav1.ListMeta{}, err
	}
	if err != nil || page.Items < 0 || page.Kind == "" || page.Kind == "Status" {
		return 0, metav1.ListMeta{}, errInvalidControllerList
	}
	return int(page.Items), page.Metadata, nil
}

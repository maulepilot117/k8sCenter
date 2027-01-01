package k8s

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// streamCRDCountPage continues the probe's snapshot. Prefer metadata, but
// allow the same full-object JSON fallback as client-go's metadata client.
// Discard each object before reading the next one in either format.
func streamCRDCountPage(ctx context.Context, client *rest.RESTClient, g schema.GroupVersionResource, opts metav1.ListOptions) (int, metav1.ListMeta, error) {
	for _, segment := range []string{g.Group, g.Version, g.Resource} {
		if segment == "" || len(rest.IsValidPathSegmentName(segment)) != 0 {
			return 0, metav1.ListMeta{}, fmt.Errorf("invalid CRD count resource path")
		}
	}
	body, err := client.Get().AbsPath("apis", g.Group, g.Version, g.Resource).
		SetHeader("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1,application/json").
		Param("limit", strconv.FormatInt(opts.Limit, 10)).Param("continue", opts.Continue).Stream(ctx)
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

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	kjson "sigs.k8s.io/json"
)

// Only use larger pages when we can discard each raw object immediately.
// Ordinary dynamic.List buffers the entire response and decoded collection.
const streamedControllerLimit = 5000

// Keep the exact same REST client for dynamic operations and streamed LISTs.
// In particular, do not reconstruct a client from a cluster or a username.
type inventoryClient struct {
	dynamic.Interface
	rest *rest.RESTClient
}

// CanStreamInventory reports whether WalkControllerInventory can project
// items without buffering a full page. Wrappers retain their own List logic.
func CanStreamInventory(client dynamic.Interface) bool {
	_, ok := client.(*inventoryClient)
	return ok
}

func newInventoryClient(cfg *rest.Config) (*inventoryClient, error) {
	config := dynamic.ConfigFor(cfg)
	config.GroupVersion = nil
	config.APIPath = ""
	client, err := rest.UnversionedRESTClientFor(config)
	if err != nil {
		return nil, err
	}
	return &inventoryClient{Interface: dynamic.New(client), rest: client}, nil
}

// WalkControllerInventory projects controller objects as they arrive. Keep
// projections private until success: metadata may follow items, and a later
// page can be denied, expired, or inconsistent with the initial snapshot.
func WalkControllerInventory(ctx context.Context, client dynamic.Interface, gvr schema.GroupVersionResource, ns string, visit func(*unstructured.Unstructured)) error {
	dc, ok := client.(*inventoryClient)
	if !ok {
		// Preserve the supplied client's behavior, including any wrappers.
		base := client.Resource(gvr)
		var resource dynamic.ResourceInterface = base
		if ns != "" {
			resource = base.Namespace(ns)
		}
		return walkInventory(ctx, resource, metav1.ListOptions{Limit: RemoteListPageSize}, visit)
	}
	for _, segment := range []string{gvr.Group, gvr.Version, gvr.Resource} {
		if segment == "" || len(rest.IsValidPathSegmentName(segment)) != 0 {
			return errors.New("invalid controller resource path")
		}
	}
	var cursor inventoryCursor
	opts := metav1.ListOptions{Limit: streamedControllerLimit}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		req := dc.rest.Get().AbsPath("apis", gvr.Group, gvr.Version).
			NamespaceIfScoped(ns, ns != "").Resource(gvr.Resource).
			SetHeader("Accept", "application/json").Param("limit", strconv.FormatInt(opts.Limit, 10))
		if opts.Continue != "" {
			req.Param("continue", opts.Continue)
		}
		body, err := req.Stream(ctx)
		if err != nil {
			return err
		}
		meta, err := decodeControllerPage(ctx, body, visit)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if err := cursor.advance(&opts, meta.ResourceVersion, meta.Continue); err != nil {
			return err
		}
		if opts.Continue == "" {
			return ctx.Err()
		}
	}
}

var errInvalidControllerList = errors.New("invalid controller LIST response")

func decodeControllerPage(ctx context.Context, body io.ReadCloser, visit func(*unstructured.Unstructured)) (metav1.ListMeta, error) {
	defer body.Close()
	// Match the unstructured codec's int64 semantics for route counts, ASNs, etc.
	dec := kjson.NewDecoderCaseSensitivePreserveInts(body)
	var meta metav1.ListMeta
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return meta, errInvalidControllerList
	}
	var kind string
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		field, ok := key.(string)
		if err != nil || !ok || seen[field] {
			return meta, errInvalidControllerList
		}
		seen[field] = true
		switch field {
		case "kind":
			err = dec.Decode(&kind)
		case "metadata":
			err = dec.Decode(&meta)
		case "items":
			if err := decodeControllerItems(ctx, dec, visit); err != nil {
				return meta, err
			}
		default:
			var ignored any
			err = dec.Decode(&ignored)
		}
		if err != nil {
			return meta, errInvalidControllerList
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || !seen["items"] || kind == "" || kind == "Status" {
		return meta, errInvalidControllerList
	}
	// Two missing versions would compare equal in the cursor check. Require
	// a real snapshot version before following even the first continuation.
	if meta.Continue != "" && meta.ResourceVersion == "" {
		return meta, errInvalidControllerList
	}
	if _, err := dec.Token(); err != io.EOF {
		return meta, errInvalidControllerList
	}
	return meta, nil
}

func decodeControllerItems(ctx context.Context, dec kjson.Decoder, visit func(*unstructured.Unstructured)) error {
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return errInvalidControllerList
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !dec.More() {
			break
		}
		var item unstructured.Unstructured
		if err := dec.Decode(&item.Object); err != nil || item.Object == nil {
			return errInvalidControllerList
		}
		// More and Decode may have blocked waiting for another network read.
		if err := ctx.Err(); err != nil {
			return err
		}
		visit(&item)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim(']') {
		return errInvalidControllerList
	}
	return nil
}

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

type inventoryResource struct {
	dynamic.ResourceInterface
	list func(metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (r inventoryResource) List(_ context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return r.list(opts)
}

func TestWalkInventorySnapshot(t *testing.T) {
	for _, mode := range []string{"complete", "expired", "denied", "cycle", "changed", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			res := inventoryResource{list: func(opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				calls++
				if opts.Limit != projectedPageSize || calls > 3 {
					t.Fatalf("invalid request %d: %+v", calls, opts)
				}
				page := &unstructured.UnstructuredList{}
				page.SetResourceVersion("1")
				switch calls {
				case 1:
					if opts.Continue != "" {
						t.Fatal(opts)
					}
					page.SetContinue("next")
				case 2:
					if opts.Continue != "next" {
						t.Fatal(opts)
					}
					switch mode {
					case "expired":
						return nil, apierrors.NewResourceExpired("expired")
					case "denied":
						return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "reports"}, "", errors.New("denied"))
					case "cycle":
						page.SetContinue("next")
					case "changed":
						page.SetResourceVersion("2")
					case "cancel":
						cancel()
					default:
						page.SetContinue("last")
					}
					return page, nil // an empty page can carry a continuation
				case 3:
					if opts.Continue != "last" {
						t.Fatal(opts)
					}
				}
				obj := unstructured.Unstructured{}
				obj.SetName(fmt.Sprint(calls))
				page.Items = append(page.Items, obj)
				return page, nil
			}}
			items, err := ProjectInventory(ctx, res, (*unstructured.Unstructured).GetName)
			if mode == "complete" {
				if err != nil || !slices.Equal(items, []string{"1", "3"}) {
					t.Fatal(items, err)
				}
			} else if err == nil || items != nil || calls != 2 {
				t.Fatalf("partial result %v err %v calls %d", items, err, calls)
			}
			if mode == "denied" && !apierrors.IsForbidden(err) {
				t.Fatal(err)
			}
			if mode == "expired" && !apierrors.IsResourceExpired(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestCRDMetadataCountMissingRemaining(t *testing.T) {
	for _, mode := range []string{"count", "expired", "full-json", "changed"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") || r.URL.Path != "/apis/example.io/v1/widgets" {
					t.Errorf("unexpected request %v", r)
				}
				kind := "PartialObjectMetadataList"
				version := "meta.k8s.io/v1"
				if mode == "full-json" {
					kind = "WidgetList"
					version = "example.io/v1"
				}
				rv := "1"
				next := "cursor"
				if r.URL.Query().Get("continue") == "" {
					if r.URL.Query().Get("limit") != "1" {
						t.Errorf("first limit %v", r.URL)
					}
				} else {
					if r.URL.Query().Get("continue") != "cursor" || r.URL.Query().Get("limit") != "500" {
						t.Errorf("page %v", r.URL)
					}
					if mode == "expired" {
						w.WriteHeader(http.StatusGone)
						fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}`)
						return
					}
					next = ""
					if mode == "changed" {
						rv = "2"
					}
				}
				fmt.Fprintf(w, `{"kind":%q,"apiVersion":%q,"metadata":{"continue":%q,"resourceVersion":%q},"items":[{"metadata":{"name":"widget"}}]}`, kind, version, next, rv)
			}))
			defer server.Close()
			client, err := metadata.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			d := CRDDiscovery{metadataClient: client, logger: slog.Default()}
			counts := d.fetchCounts(t.Context(), map[string]schema.GroupVersionResource{"widgets": {Group: "example.io", Version: "v1", Resource: "widgets"}})
			if mode == "expired" || mode == "changed" {
				if len(counts) != 0 {
					t.Fatalf("partial count %v", counts)
				}
			} else if counts["widgets"] != 2 {
				t.Fatal(counts)
			}
		})
	}
}

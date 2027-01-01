package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

var inventoryTestGVR = schema.GroupVersionResource{Group: "acme.cert-manager.io", Version: "v1", Resource: "orders"}

func TestControllerInventoryStream(t *testing.T) {
	const token = "opaque+/=&next"
	for _, mode := range []string{"complete", "denied", "expired", "cycle", "changed", "truncated", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var calls atomic.Int32
			visited := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/proxy/apis/acme.cert-manager.io/v1/namespaces/demo/orders" ||
					r.Header.Get("Impersonate-User") != "alice" || r.Header.Get("Impersonate-Group") != "team" ||
					r.Header.Get("Accept") != "application/json" || q.Get("limit") != strconv.Itoa(streamedControllerLimit) ||
					q.Has("resourceVersion") || q.Has("watch") {
					t.Error("incorrect request scope or options")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch calls.Add(1) {
				case 1:
					if q.Has("continue") {
						t.Error("unexpected initial cursor")
					}
					// Block the end of the page until the first projection runs.
					// A regression to buffering the whole page would deadlock.
					fmt.Fprint(w, `{"kind":"OrderList","items":[{"metadata":{"name":"first"},"count":9007199254740993},`)
					w.(http.Flusher).Flush()
					select {
					case <-visited:
					case <-r.Context().Done():
						return
					}
					fmt.Fprintf(w, `{"metadata":{"name":"second"}}],"metadata":{"continue":%q,"resourceVersion":"7"}}`, token)
				case 2:
					if q.Get("continue") != token {
						t.Error("changed continuation")
					}
					switch mode {
					case "denied":
						w.WriteHeader(http.StatusForbidden)
					case "expired":
						w.WriteHeader(http.StatusGone)
					case "cycle":
						fmt.Fprintf(w, `{"kind":"OrderList","metadata":{"resourceVersion":"7","continue":%q},"items":[]}`, token)
					case "changed":
						fmt.Fprint(w, `{"kind":"OrderList","metadata":{"resourceVersion":"8"},"items":[]}`)
					case "truncated":
						fmt.Fprint(w, `{"kind":"OrderList","items":[{}`)
					default:
						fmt.Fprint(w, `{"kind":"OrderList","metadata":{"resourceVersion":"7","continue":"last"},"items":[]}`)
					}
				case 3:
					if q.Get("continue") != "last" {
						t.Error("lost cursor from empty page")
					}
					fmt.Fprint(w, `{"kind":"OrderList","metadata":{"resourceVersion":"7"},"items":[{"metadata":{"name":"last"}}]}`)
				default:
					t.Error("unexpected extra request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			factory := &ClientFactory{baseConfig: &rest.Config{Host: srv.URL + "/proxy"}}
			router := NewClusterRouter(factory, nil, "", slog.Default())
			client, err := router.DynamicClientForCluster(ctx, "local", "alice", []string{"team"})
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			err = WalkControllerInventory(ctx, client, inventoryTestGVR, "demo", func(item *unstructured.Unstructured) {
				if len(names) == 0 {
					if item.Object["count"] != int64(9007199254740993) {
						t.Error("integer lost precision")
					}
					if mode == "cancel" {
						cancel()
					}
					close(visited)
				}
				names = append(names, item.GetName())
			})
			switch mode {
			case "complete":
				if err != nil || !slices.Equal(names, []string{"first", "second", "last"}) || calls.Load() != 3 {
					t.Fatalf("%v %v", names, err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || len(names) != 1 || calls.Load() != 1 {
					t.Fatalf("%v %v", names, err)
				}
			default:
				if err == nil || calls.Load() != 2 || (mode == "denied" && !apierrors.IsForbidden(err)) || (mode == "expired" && !apierrors.IsGone(err)) {
					t.Fatalf("unexpected result: %v", err)
				}
			}
		})
	}
}

func TestControllerInventoryRejectsMalformedPages(t *testing.T) {
	for _, body := range []string{
		`{}`, `{"kind":"Status","items":[]}`, `{"kind":"OrderList","items":[null]}`,
		`{"kind":"OrderList","items":[],"items":[]}`, `{"kind":"OrderList","items":{}}`,
		`{"kind":"OrderList","items":[]} {}`, `{"kind":"OrderList","items":[],"metadata":{"continue":123}}`,
		`{"kind":"OrderList","items":[{}],"metadata":`,
		`{"kind":"OrderList","items":[],"metadata":{"continue":"more"}}`,
	} {
		if _, err := decodeControllerPage(t.Context(), io.NopCloser(strings.NewReader(body)), func(*unstructured.Unstructured) {}); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

type cancelDuringRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelDuringRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestControllerInventoryCancelDuringItem(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The first read includes the opening brace, so More succeeds before
	// cancellation. The object only becomes available in the next read.
	body := io.MultiReader(strings.NewReader(`{"kind":"OrderList","items":[{`),
		cancelDuringRead{strings.NewReader(`"metadata":{"name":"first"}}]}`), cancel})
	_, err := decodeControllerPage(ctx, io.NopCloser(body), func(*unstructured.Unstructured) {
		t.Error("projected an item after cancellation")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestControllerInventoryClientParity(t *testing.T) {
	// Exercise ordinary dynamic operations and the streaming path through
	// the same cached clients, including a base client and distinct users.
	type observation struct {
		path, user, group string
		query             url.Values
	}
	requests := make(chan observation, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- observation{r.URL.Path, r.Header.Get("Impersonate-User"), r.Header.Get("Impersonate-Group"), r.URL.Query()}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"kind":"OrderList","apiVersion":"acme.cert-manager.io/v1","metadata":{"resourceVersion":"1"},"items":[]}`)
	}))
	defer srv.Close()
	f := &ClientFactory{baseConfig: &rest.Config{Host: srv.URL + "/prefix"}}
	router := NewClusterRouter(f, nil, "", slog.Default())
	for _, user := range []string{"alice", "bob", "", "alice"} {
		client := f.BaseDynamicClient()
		group := ""
		if user != "" {
			group = user + "-group"
			var err error
			client, err = router.DynamicClientForCluster(t.Context(), "local", user, []string{group})
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := client.Resource(inventoryTestGVR).Namespace("demo").List(t.Context(), metav1.ListOptions{Limit: 7}); err != nil {
			t.Fatal(err)
		}
		if err := WalkControllerInventory(t.Context(), client, inventoryTestGVR, "demo", func(*unstructured.Unstructured) {
			t.Error("unexpected item")
		}); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{7, streamedControllerLimit} {
			got := <-requests
			if got.path != "/prefix/apis/acme.cert-manager.io/v1/namespaces/demo/orders" || got.user != user ||
				got.group != group || got.query.Get("limit") != strconv.Itoa(limit) {
				t.Fatalf("user %q limit %d: wrong request %+v", user, limit, got)
			}
		}
	}
}

func TestControllerInventoryInvalidScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request") }))
	defer srv.Close()
	client, err := newInventoryClient(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"..", "other/ns", "bad%name"} {
		if err := WalkControllerInventory(t.Context(), client, inventoryTestGVR, ns, func(*unstructured.Unstructured) {}); err == nil {
			t.Errorf("accepted invalid namespace %q", ns)
		}
	}
}

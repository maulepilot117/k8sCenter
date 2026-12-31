package resources

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestMetadataCountChecksAllRemotePaths(t *testing.T) {
	var path atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != path.Load() || r.URL.Query().Get("limit") != "500" || r.Header.Get("Impersonate-User") != "reader" || !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
			http.Error(w, "unexpected scope or request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","metadata":{},"items":[{},{}]}`)
	}))
	defer server.Close()
	// Compare against paths recorded by the original typed adapters.
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: -1, Impersonate: rest.ImpersonationConfig{UserName: "reader"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range countedKinds("scope") {
		adapter := GetAdapter(adapterKindForCount(c.kind))
		reqPath := make(chan string, 1)
		recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reqPath <- r.URL.Path; http.Error(w, "fixture", 403) }))
		ref, err := kubernetes.NewForConfig(&rest.Config{Host: recorder.URL})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _ = adapter.ListDirect(t.Context(), ref, c.ns, metav1.ListOptions{})
		recorder.Close()
		select {
		case actual := <-reqPath:
			path.Store(actual)
		default:
			t.Fatalf("no reference for %s", c.kind)
		}
		n, cut, denied, err := (&Handler{}).countRemoteKind(t.Context(), client, "remote", adapter, c)
		if n != 2 || cut || denied || err != nil {
			t.Fatalf("%s: n=%d cut=%t denied=%t err=%v", c.kind, n, cut, denied, err)
		}
	}
}

func TestMetadataCountRefusalAndBadResponses(t *testing.T) {
	for _, code := range []int{403, 500, 200} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("continue") == "" {
				fmt.Fprint(w, `{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","metadata":{"continue":"next"},"items":[{}]}`)
				return
			}
			w.WriteHeader(code)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","code":`, code, "}")
		}))
		client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
		if err != nil {
			t.Fatal(err)
		}
		n, cut, denied, err := (&Handler{}).countRemoteKind(t.Context(), client, "remote", podAdapter{}, countCheck{kind: "pods"})
		server.Close()
		if n != 0 || cut || denied != (code == 403) || (err == nil) != (code == 403) {
			t.Fatalf("%d: n=%d cut=%t denied=%t err=%v", code, n, cut, denied, err)
		}
	}
}

func TestCountRejectsIncompleteRemoteLists(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"missing items", `{"kind":"PodList","apiVersion":"v1","metadata":{}}`},
		{"null item", `{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","items":[null]}`},
		{"invalid shape", `{"kind":"PodList","apiVersion":"v1","items":{}}`},
		{"wrong resource", `{"kind":"NodeList","apiVersion":"v1","items":[{}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("continue") == "" {
					fmt.Fprint(w, `{"kind":"PodList","apiVersion":"v1","metadata":{"continue":"next"},"items":[{}]}`)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
			if err != nil {
				t.Fatal(err)
			}
			n, cut, denied, err := (&Handler{}).countRemoteKind(t.Context(), cs, "remote", podAdapter{}, countCheck{kind: "pods"})
			if n != 0 || cut || denied || err == nil {
				t.Fatalf("invalid page returned a count: n=%d cut=%t denied=%t err=%v", n, cut, denied, err)
			}
		})
	}
}

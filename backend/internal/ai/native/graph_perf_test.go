package native

import (
	"fmt"
	"github.com/kubecenter/kubecenter/internal/ai"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPinnedGraphRemoteReads(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.Method != "GET" || r.URL.Path == "/api/v1/namespaces/dev/pods" {
			t.Error("unexpected collection read")
		}
		time.Sleep(5 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(403)
		fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
	}))
	defer server.Close()
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	root := new(unstructured.Unstructured)
	root.SetKind("Deployment")
	root.SetAPIVersion("apps/v1")
	root.SetNamespace("dev")
	root.SetName("web")
	root.SetUID("d")
	src := ai.Source{Target: "apps/v1/deployments/dev/web/d", Kind: "graph", Complete: true, ObservedAt: time.Now()}
	for i := range 8 {
		src.Scope.Targets = append(src.Scope.Targets, fmt.Sprintf("core/v1/pods/dev/p-%d/u%d", i, i))
	}
	start := time.Now()
	got, err := graphSource(t.Context(), dyn, root, src)
	t.Logf("K073 %d us reads=%d", time.Since(start).Microseconds(), reads.Load())
	if err != nil || got.Complete || reads.Load() != 8 {
		t.Fatalf("graph result complete=%t err=%v", got.Complete, err)
	}
}

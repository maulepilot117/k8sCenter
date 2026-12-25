package k8s

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

type executionTestRouter struct {
	ClusterClients
	host string
}

func (r executionTestRouter) RESTConfigForCluster(_ context.Context, id, user string, groups []string) (*rest.Config, error) {
	return &rest.Config{Host: r.host, Impersonate: rest.ImpersonationConfig{UserName: user, Groups: groups}}, nil
}

func TestSingleWriteClient(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusTemporaryRedirect, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Impersonate-User") != "alice" || r.Header.Get("Impersonate-Group") != "ops" {
					t.Error("lost impersonation")
				}
				attempts.Add(1)
				w.Header().Set("Retry-After", "1")
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(code)
			}))
			defer srv.Close()
			clients := SingleWriteClients{ClusterClients: executionTestRouter{host: srv.URL}}
			dyn, err := clients.DynamicClientForCluster(t.Context(), "cluster", "alice", []string{"ops"})
			if err != nil {
				t.Fatal(err)
			}
			c := dyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("dev")
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "web"}}}
			ctx := WithSingleWrite(t.Context())
			if _, err := c.Create(ctx, obj, metav1.CreateOptions{}); err == nil {
				t.Fatal("expected rejected write")
			}
			if _, err := c.Update(ctx, obj, metav1.UpdateOptions{}); err == nil {
				t.Fatal("second write allowed")
			}
			if _, err := c.Create(t.Context(), obj, metav1.CreateOptions{}); err == nil {
				t.Fatal("unguarded write allowed")
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("%d attempts", got)
			}
		})
	}
}

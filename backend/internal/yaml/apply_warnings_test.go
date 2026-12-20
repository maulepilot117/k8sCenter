package yaml

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

// A Warning header on the apply PATCH reaches that document's result, so the
// user sees deprecations such as Service spec.externalIPs (Kubernetes 1.36).
func TestApplyDocuments_ReturnsAPIServerWarnings(t *testing.T) {
	k8s.InstallWarningHandler()
	t.Cleanup(func() { rest.SetDefaultWarningHandlerWithContext(rest.WarningLogger{}) })

	const warning = "spec.externalIPs is deprecated"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
			return
		}
		w.Header().Add("Warning", `299 - "`+warning+`"`)
		body, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		obj["metadata"].(map[string]any)["resourceVersion"] = "1"
		_ = json.NewEncoder(w).Encode(obj)
	}))
	defer srv.Close()

	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(gvk, meta.RESTScopeNamespace)
	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "web", "namespace": "default"},
		"spec":     map[string]any{"externalIPs": []any{"192.0.2.10"}},
	}}

	resp := ApplyDocuments(context.Background(), dyn, mapper, []*unstructured.Unstructured{svc}, false, slog.New(slog.DiscardHandler))

	if len(resp.Results) != 1 || resp.Results[0].Action != "created" {
		t.Fatalf("results = %+v; want one created result", resp.Results)
	}
	if got := resp.Results[0].Warnings; !reflect.DeepEqual(got, []string{warning}) {
		t.Fatalf("warnings = %v; want [%q]", got, warning)
	}
}

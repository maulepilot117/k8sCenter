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

	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

const testWarning = "spec.externalIPs is deprecated"

// warningServer is a fake API server whose apply PATCH answers with a Warning
// header, plus the dynamic client, mapper and Service document to apply to it.
func warningServer(t *testing.T) (dynamic.Interface, meta.RESTMapper, []*unstructured.Unstructured) {
	t.Helper()
	k8s.InstallWarningHandler()
	t.Cleanup(func() { rest.SetDefaultWarningHandlerWithContext(rest.WarningLogger{}) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
			return
		}
		w.Header().Add("Warning", `299 - "`+testWarning+`"`)
		body, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		obj["metadata"].(map[string]any)["resourceVersion"] = "1"
		_ = json.NewEncoder(w).Encode(obj)
	}))
	t.Cleanup(srv.Close)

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
	return dyn, mapper, []*unstructured.Unstructured{svc}
}

// A Warning header on the apply PATCH reaches that document's result, so the
// user sees deprecations such as Service spec.externalIPs (Kubernetes 1.36).
func TestApplyDocuments_ReturnsAPIServerWarnings(t *testing.T) {
	dyn, mapper, docs := warningServer(t)

	resp := ApplyDocuments(context.Background(), dyn, mapper, docs, false, slog.New(slog.DiscardHandler))

	if len(resp.Results) != 1 || resp.Results[0].Action != "created" {
		t.Fatalf("results = %+v; want one created result", resp.Results)
	}
	if got := resp.Results[0].Warnings; !reflect.DeepEqual(got, []string{testWarning}) {
		t.Fatalf("warnings = %v; want [%q]", got, testWarning)
	}
}

// The tracked path (the web page's default when PostgreSQL is present) carries
// the same warnings in its observations, which applyTracked copies into the
// response.
func TestTrackedApplyEngine_CarriesAPIServerWarnings(t *testing.T) {
	dyn, mapper, docs := warningServer(t)

	out := trackedApplyEngine(context.Background(), dyn, mapper, docs, false, slog.New(slog.DiscardHandler))(
		func(changes.ApplyObservation) error { return nil })

	if len(out.Attempted) != 1 {
		t.Fatalf("Attempted = %+v; want one observation", out.Attempted)
	}
	if got := out.Attempted[0].Warnings; !reflect.DeepEqual(got, []string{testWarning}) {
		t.Fatalf("warnings = %v; want [%q]", got, testWarning)
	}
}

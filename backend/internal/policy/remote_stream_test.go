package policy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Exercise the actual impersonating client. Fake and wrapped clients must
// retain the smaller buffered pages tested in TestRemotePolicyPagePublication.
func TestRemoteReportStream(t *testing.T) {
	for _, mode := range []string{"complete", "denied", "expired", "gone", "changed", "unversioned", "cycle", "truncated", "cancel", "definition"} {
		t.Run(mode, func(t *testing.T) {
			gvr := PolicyReportGVR
			if mode == "complete" {
				gvr = ClusterPolicyReportGVR
			}
			if mode == "definition" {
				gvr = KyvernoValidatingPolicyGVR
			}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/version" {
					fmt.Fprint(w, `{"gitVersion":"v1.35.0"}`)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/apis/"+gvr.Group+"/"+gvr.Version+"/"+gvr.Resource ||
					r.Header.Get("Impersonate-User") != "reader" || r.Header.Get("Impersonate-Group") != "team" {
					t.Error("unexpected identity or scope")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				q := r.URL.Query()
				n := calls.Add(1)
				if mode == "definition" {
					if q.Get("limit") != "350" {
						t.Error("streamed a policy definition")
					}
					fmt.Fprint(w, `{"kind":"ValidatingPolicyList","apiVersion":"policies.kyverno.io/v1","items":[{"metadata":{"name":"test"}}]}`)
					return
				}
				if q.Get("limit") != "5000" || q.Has("resourceVersion") {
					t.Error("unexpected query")
				}
				if n == 1 {
					if q.Has("continue") {
						t.Error("premature continuation")
					}
					version := "7"
					if mode == "unversioned" {
						version = ""
					}
					fmt.Fprintf(w, `{"kind":"PolicyReportList","items":[{"metadata":{"name":"report"},"results":[{"result":"fail","policy":"example","timestamp":{"seconds":1730000010}}]}],"metadata":{"resourceVersion":%q,"continue":"next"}}`, version)
					return
				}
				if n != 2 || q.Get("continue") != "next" {
					t.Error("unexpected continuation")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch mode {
				case "denied":
					w.WriteHeader(http.StatusForbidden)
				case "expired":
					w.WriteHeader(http.StatusGone)
				case "gone":
					w.WriteHeader(http.StatusNotFound)
				case "changed":
					fmt.Fprint(w, `{"kind":"PolicyReportList","items":[],"metadata":{"resourceVersion":"8"}}`)
				case "cycle":
					fmt.Fprint(w, `{"kind":"PolicyReportList","items":[],"metadata":{"resourceVersion":"7","continue":"next"}}`)
				case "truncated":
					fmt.Fprint(w, `{"kind":"PolicyReportList","items":[{}`)
				default:
					fmt.Fprint(w, `{"kind":"PolicyReportList","items":[],"metadata":{"resourceVersion":"7"}}`)
				}
			}))
			defer srv.Close()
			// Bind the factory to this loopback server even inside a cluster.
			t.Setenv("KUBERNETES_SERVICE_HOST", "")
			config := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","clusters":[{"name":"test","cluster":{"server":%q}}],"contexts":[{"name":"test","context":{"cluster":"test"}}],"current-context":"test"}`, srv.URL)), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KUBECONFIG", config)
			f, err := k8s.NewClientFactory("test", true, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			router := k8s.NewClusterRouter(f, nil, "", slog.Default())
			dyn, err := router.DynamicClientForCluster(t.Context(), "local", "reader", []string{"team"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var dst remoteData
			visited := 0
			src := remoteSource{gvr: gvr, add: func(batch *remoteData, item *unstructured.Unstructured) {
				visited++
				if mode == "definition" {
					if item.GetKind() != "ValidatingPolicy" || item.GetAPIVersion() != "policies.kyverno.io/v1" {
						t.Error("lost inferred type metadata")
					}
					return
				}
				batch.violations = append(batch.violations, extractKyvernoViolations(item)...)
				if mode == "cancel" {
					cancel()
				}
			}}
			err = listRemote(ctx, dyn, src, &sync.Mutex{}, &dst)
			expectedCalls := int32(2)
			if mode == "definition" || mode == "cancel" || mode == "unversioned" {
				expectedCalls = 1
			}
			if calls.Load() != expectedCalls {
				t.Fatalf("calls=%d error=%v", calls.Load(), err)
			}
			switch mode {
			case "complete":
				if err != nil || len(dst.violations) != 1 || dst.violations[0].Timestamp != "2024-10-27T03:33:30Z" {
					t.Fatalf("projection: %+v %v", dst, err)
				}
			case "definition":
				if err != nil || visited != 1 {
					t.Fatalf("definition projection count=%d error=%v", visited, err)
				}
			default:
				if err == nil || len(dst.violations) != 0 {
					t.Fatalf("incomplete page published: %+v %v", dst, err)
				}
				if (mode == "cancel" && !errors.Is(err, context.Canceled)) || (mode == "expired" && !apierrors.IsGone(err)) || (mode == "denied" && !apierrors.IsForbidden(err)) || (mode == "gone" && !k8s.IsResourceGone(err)) {
					t.Fatalf("lost source classification: %v", err)
				}
			}
		})
	}
}

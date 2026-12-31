package native

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestGraphInterruptedPreviewRetainsVerifiedLinks(t *testing.T) {
	root := new(unstructured.Unstructured)
	root.SetAPIVersion("apps/v1")
	root.SetKind("Deployment")
	root.SetNamespace("dev")
	root.SetName("web")
	root.SetUID("d")
	scope := contract.Scope{AgentID: "deployment", ExpiresAt: time.Now().Add(time.Minute), Tools: []string{"dependency-graph"}, Fields: []string{"graph"}, Namespaces: []string{"dev"}, Targets: []string{"apps/v1/deployments/dev/web/d", "apps/v1/replicasets/dev/rs-a/a", "apps/v1/replicasets/dev/rs-b/b"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
	var count atomic.Int32
	dyn.PrependReactor("get", "replicasets", func(action kt.Action) (bool, runtime.Object, error) {
		if count.Add(1) == 2 {
			cancel()
			return true, nil, context.Canceled
		}
		name := action.(kt.GetAction).GetName()
		rs := new(unstructured.Unstructured)
		rs.SetAPIVersion("apps/v1")
		rs.SetKind("ReplicaSet")
		rs.SetName(name)
		rs.SetUID(types.UID(strings.TrimPrefix(name, "rs-")))
		rs.SetNamespace("dev")
		rs.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(root, root.GroupVersionKind())})
		return true, rs, nil
	})
	preview := PreviewDependencies(ctx, contract.Decision{Allowed: true, Level: 2, Scope: scope}, dyn, root)
	if !strings.Contains(preview, "links: 1.") || !strings.Contains(preview, "truncated") {
		t.Fatalf("partial result %q", preview)
	}
	dyn.PrependReactor("get", "replicasets", func(kt.Action) (bool, runtime.Object, error) { panic("worker failure") })
	got, err := graphSource(t.Context(), dyn, root, ai.Source{Kind: "graph", Target: scope.Targets[0], Scope: scope, ObservedAt: time.Now()})
	if err == nil || len(got.Raw) != 0 {
		t.Fatalf("worker failure yielded graph %s", got.Raw)
	}
}

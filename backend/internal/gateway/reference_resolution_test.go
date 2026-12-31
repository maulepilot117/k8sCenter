package gateway

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func TestResolveRelationshipsStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cs := fake.NewSimpleClientset()
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
	h := Handler{Clients: &fakeClients{clusters: map[string]*fakeCluster{k8s.LocalClusterID: {typed: cs}}}, Logger: slog.Default()}
	h.resolveRelationships(ctx, &auth.User{}, dyn, "ns", []ParentRef{{Name: "g"}}, []BackendRef{{Name: "s"}})
	if len(cs.Actions()) != 0 || len(dyn.Actions()) != 0 {
		t.Fatal("started relationship reads after cancellation")
	}
}

func TestResolveRelationshipsSharesOnlyScopedTargets(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns"}})
	cs.PrependReactor("get", "services", func(a kt.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "denied" {
			return true, nil, errors.New("denied")
		}
		return false, nil, nil
	})
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
	dyn.PrependReactor("get", "gateways", func(a kt.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != "ns" {
			return true, nil, errors.New("denied")
		}
		return true, &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Accepted", "status": "True"}}}}}, nil
	})
	h := Handler{Clients: &fakeClients{clusters: map[string]*fakeCluster{k8s.LocalClusterID: {typed: cs}}}, Logger: slog.Default()}
	parents := []ParentRef{{Name: "g"}, {Name: "g", Namespace: "ns"}, {Name: "g", Namespace: "denied"}}
	refs := []BackendRef{{Name: "s"}, {Name: "s", Namespace: "ns", Kind: "Service"}, {Name: "s", Namespace: "denied"}, {Name: "missing"}, {Name: "s", Kind: "Other"}}
	h.resolveRelationships(t.Context(), &auth.User{}, dyn, "ns", parents, refs[:1], refs[1:])
	if len(cs.Actions()) != 3 || len(dyn.Actions()) != 2 {
		t.Fatal(cs.Actions(), dyn.Actions())
	}
	for i, ref := range refs {
		if ref.Resolved != (i < 2) {
			t.Fatal(i, ref)
		}
	}
	for i, ref := range parents {
		if (len(ref.GatewayConditions) > 0) != (i < 2) {
			t.Fatal(i, ref)
		}
	}
}

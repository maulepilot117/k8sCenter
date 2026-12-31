package topology

import (
	"context"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"log/slog"
	"slices"
	"testing"
)

type orderedPrefetch struct {
	fakeLister
	kinds []string
}

func (l *orderedPrefetch) Prefetch(_ context.Context, _ string, kinds ...string) {
	l.kinds = slices.Clone(kinds)
}
func TestPrefetchOnlyAllowedKindsInGraphOrder(t *testing.T) {
	l := &orderedPrefetch{}
	b := NewBuilder(l, nil, slog.Default())
	checker := resources.NewDenyResourcesAccessChecker(KindPods, KindDeployments)
	if _, err := b.BuildNamespaceGraph(t.Context(), "ns", &auth.User{}, checker); err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(slices.Clone(graphKinds), func(k string) bool { return k == KindPods || k == KindDeployments })
	if !slices.Equal(l.kinds, want) {
		t.Fatalf("prefetch %v want %v", l.kinds, want)
	}
}

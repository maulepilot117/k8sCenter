package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

type ruleFactory struct{ kubernetes.Interface }

func (f ruleFactory) ClientForUser(string, []string) (kubernetes.Interface, error) {
	return f.Interface, nil
}

func TestPermissionPoolBoundsAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	started := make(chan struct{}, 4)
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- RunPermissionChecks(ctx, 100, func(work context.Context, i int) error {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			case <-work.Done():
			}
			<-work.Done()
			return work.Err()
		})
	}()
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("independent checks did not overlap")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || calls.Load() != 4 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

func TestSummaryParallelRulesAndFailures(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var calls atomic.Int32
	cs.PrependReactor("create", "selfsubjectrulesreviews", func(a kt.Action) (bool, runtime.Object, error) {
		req := a.(kt.CreateAction).GetObject().(*v1.SelfSubjectRulesReview)
		ns := req.Spec.Namespace
		if calls.Add(1) == 1 && ns != clusterRulesNamespace {
			t.Error("cluster review must run first")
		}
		if ns == "ns-5" {
			return true, nil, errors.New("throttled")
		}
		req.Status.ResourceRules = []v1.ResourceRule{
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{"other"}, Resources: []string{"pods"}, Verbs: []string{"delete"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"one"}, Verbs: []string{"get"}},
		}
		return true, req, nil
	})
	rc := NewRBACChecker(ruleFactory{cs}, slog.Default())
	ns := []string{"kube-system"}
	for i := range 100 {
		ns = append(ns, fmt.Sprintf("ns-%d", i))
	}
	for range 2 {
		got, err := rc.GetSummary(t.Context(), &User{KubernetesUsername: "viewer"}, ns)
		if err != nil || len(got.Namespaces) != 99 || calls.Load() != 101 {
			t.Fatalf("rules=%v err=%v calls=%d", got, err, calls.Load())
		}
		for name, perms := range got.Namespaces {
			if name == "kube-system" || name == "ns-5" || len(perms) != 1 || !slices.Equal(perms["pods"], []string{"get", "list"}) {
				t.Fatalf("unexpected permissions %s: %v", name, perms)
			}
		}
	}
}

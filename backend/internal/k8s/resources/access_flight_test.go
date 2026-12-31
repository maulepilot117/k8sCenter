package resources

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	v1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	az "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

type reviewFactory struct {
	kubernetes.Interface
	review func(context.Context, *v1.ResourceAttributes) (bool, error)
}
type reviewAPI struct {
	az.AuthorizationV1Interface
	factory *reviewFactory
}
type reviewClient struct {
	az.SelfSubjectAccessReviewInterface
	factory *reviewFactory
}

func (c *reviewFactory) ClientForUser(string, []string) (kubernetes.Interface, error) { return c, nil }
func (c *reviewFactory) AuthorizationV1() az.AuthorizationV1Interface                 { return reviewAPI{factory: c} }
func (c reviewAPI) SelfSubjectAccessReviews() az.SelfSubjectAccessReviewInterface {
	return reviewClient{factory: c.factory}
}
func (c reviewClient) Create(ctx context.Context, review *v1.SelfSubjectAccessReview, _ metav1.CreateOptions) (*v1.SelfSubjectAccessReview, error) {
	ok, err := c.factory.review(ctx, review.Spec.ResourceAttributes)
	review.Status.Allowed = ok
	return review, err
}

func TestReviewWaiterCancellationAndEviction(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ac := NewAccessChecker(&reviewFactory{review: func(work context.Context, _ *v1.ResourceAttributes) (bool, error) {
		switch calls.Add(1) {
		case 1:
			close(started)
			select {
			case <-release:
				return true, nil
			case <-work.Done():
				return false, work.Err()
			}
		case 2:
			<-work.Done()
			return true, nil // even a late success must not populate the cache
		}
		return false, nil
	}}, slog.Default())
	cr := k8s.NewClusterRouter(nil, nil, "", slog.Default())
	ac.SetClusterRouter(cr)
	check := func(ctx context.Context) (bool, error) {
		return ac.CanAccess(ctx, "local", "a", []string{"g"}, "list", "pods", "ns")
	}
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	leader := make(chan error, 1)
	go func() { _, err := check(first); leader <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	follower := make(chan bool, 1)
	go func() { ok, err := check(ctx); follower <- ok && err == nil }()
	waitFor := func(n int) {
		t.Helper()
		for ctx.Err() == nil {
			ac.flightMu.Lock()
			count := 0
			for _, f := range ac.flights {
				count += f.waiters
			}
			ac.flightMu.Unlock()
			if count == n {
				return
			}
			runtime.Gosched()
		}
		t.Fatal(ctx.Err())
	}
	waitFor(2)
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	if !<-follower || calls.Load() != 1 {
		t.Fatal("leader canceled shared review")
	}
	cr.EvictCluster("local")
	go func() { ok, err := check(ctx); follower <- !ok && err != nil }()
	waitFor(1)
	cr.EvictCluster("local")
	if !<-follower {
		t.Fatal("stale allow after eviction")
	}
	for range 2 {
		if ok, err := check(ctx); ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("calls %d, want 3 including cached denial", calls.Load())
	}
}

func TestReviewKeyIsolationAndFreshPodDetail(t *testing.T) {
	var n atomic.Int32
	ac := NewAccessChecker(&reviewFactory{review: func(_ context.Context, _ *v1.ResourceAttributes) (bool, error) { return n.Add(1) == 1, nil }}, slog.Default())
	ctx := t.Context()
	groups := []string{"a,b", "c"}
	check := func(cluster, user, group, res, ns string, g []string) (bool, error) {
		return ac.CanAccessGroupResource(ctx, cluster, user, g, "list", group, res, ns)
	}
	if ok, _ := check("local", "u", "pods", "log", "ns", groups); !ok {
		t.Fatal("initial allow")
	}
	if ok, _ := check("local", "u", "pods", "log", "ns", []string{"c", "a,b"}); !ok {
		t.Fatal("group order changed key")
	}
	for _, input := range []struct {
		cluster, user, group, res, ns string
		g                             []string
	}{
		{"local", "u", "pods", "log", "ns", []string{"a", "b,c"}},
		{"local", "u", "pods", "log", "ns", []string{"a,b,c"}},
		{"local", "v", "pods", "log", "ns", groups},
		{"local", "u", "pods", "log", "other", groups},
		{"local", "u", "other", "log", "ns", groups},
		{"remote", "u", "pods", "log", "ns", groups},
	} {
		if ok, _ := check(input.cluster, input.user, input.group, input.res, input.ns, input.g); ok {
			t.Fatalf("key collision: %+v", input)
		}
	}
	if ok, _ := ac.CanAccess(ctx, "local", "u", groups, "list", "pods/log", "ns"); ok {
		t.Fatal("subresource shared explicit group")
	}
	h, _ := testHandler(t, runningPod("ns", "p"))
	n.Store(0)
	h.AccessChecker = ac
	if ok, _ := ac.CanAccess(ctx, "local", "admin", []string{"system:masters"}, "get", "pods", "ns"); !ok {
		t.Fatal("initial get")
	}
	if rr := getResource(h, "local", "pods", "ns", "p"); rr.Code != 403 || n.Load() != 2 {
		t.Fatalf("cached get reused: %d, calls=%d", rr.Code, n.Load())
	}
}

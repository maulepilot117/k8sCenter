package auth

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	types "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	az "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

type expiryClient struct {
	kubernetes.Interface
	reviews *expiryReviews
}
type expiryAuth struct {
	az.AuthorizationV1Interface
	reviews *expiryReviews
}
type expiryReviews struct {
	az.SelfSubjectRulesReviewInterface
	grant atomic.Bool
	calls atomic.Int64
	rtt   time.Duration
}

func (c *expiryClient) ClientForUser(string, []string) (kubernetes.Interface, error) { return c, nil }

func (c *expiryClient) AuthorizationV1() az.AuthorizationV1Interface {
	return expiryAuth{reviews: c.reviews}
}

func (a expiryAuth) SelfSubjectRulesReviews() az.SelfSubjectRulesReviewInterface { return a.reviews }

func (r *expiryReviews) Create(_ context.Context, review *types.SelfSubjectRulesReview, _ metav1.CreateOptions) (*types.SelfSubjectRulesReview, error) {
	r.calls.Add(1)
	time.Sleep(r.rtt)
	if r.grant.Load() {
		review.Status.ResourceRules = []types.ResourceRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}}}
	}
	return review, nil
}

// Expire a synchronized burst without changing production TTL or sleeping
// across it. One client serves all requests, including group rotations.
func BenchmarkSynchronizedExpiry(b *testing.B) {
	benchmarkSummaryExpiry(b, 8, time.Millisecond)
}

func BenchmarkSummaryExpiryWorkers(b *testing.B) {
	for _, workers := range []int{1, 2, 4, 8, 16, 32} {
		b.Run(fmt.Sprint(workers), func(b *testing.B) {
			benchmarkSummaryExpiry(b, workers, 10*time.Millisecond)
		})
	}
}

func benchmarkSummaryExpiry(b *testing.B, workers int, rtt time.Duration) {
	for _, mode := range []string{"warm", "expired", "rotation"} {
		b.Run(mode, func(b *testing.B) {
			reviews := &expiryReviews{rtt: rtt}
			rc := NewRBACChecker(&expiryClient{reviews: reviews}, slog.Default())
			ns := []string{"one", "two", "three", "four", "five", "six", "seven", "eight"}
			users := make([]User, workers)
			reviews.grant.Store(true)
			warming := time.Now()
			for i := range users {
				users[i].KubernetesUsername = fmt.Sprint(i)
				if _, err := rc.GetSummary(b.Context(), &users[i], ns); err != nil {
					b.Fatal(err)
				}
			}
			reviews.calls.Store(0)
			var samples []int64
			for b.Loop() {
				grant := mode == "warm" || len(samples)%2 == 1
				reviews.grant.Store(grant)
				want := 0
				if grant {
					want = len(ns)
				}
				if mode == "expired" {
					rc.mu.Lock()
					for k, e := range rc.cache {
						e.expiresAt = time.Time{}
						rc.cache[k] = e
					}
					rc.mu.Unlock()
				}
				if mode == "rotation" {
					for i := range users {
						users[i].KubernetesGroups = []string{fmt.Sprint(len(samples))}
					}
				}
				var wg sync.WaitGroup
				start := time.Now()
				for i := range users {
					wg.Go(func() {
						s, err := rc.GetSummary(b.Context(), &users[i], ns)
						if err != nil || len(s.Namespaces) != want {
							b.Errorf("incorrect summary after %s: %v", mode, err)
						}
					})
				}
				wg.Wait()
				samples = append(samples, time.Since(start).Nanoseconds())
				if len(rc.cache) > rbacCacheMaxSize {
					b.Fatal("unbounded cache")
				}
			}
			slices.Sort(samples)
			// An expired or rotated identity needs fresh evidence in
			// every namespace and one cluster review. A warm summary
			// should need none. Never trade stale grants for fewer calls.
			wantReviews := int64(0)
			if mode != "warm" {
				wantReviews = int64(b.N) * int64(workers) * int64(len(ns)+1)
			}
			// Long warm replays may legitimately cross the production TTL.
			stillWarm := time.Since(warming) < rbacCacheTTL
			if got := reviews.calls.Load(); got != wantReviews && (mode != "warm" || stillWarm) {
				b.Fatalf("%s: %d reviews, expected %d", mode, got, wantReviews)
			}
			b.ReportMetric(float64(samples[(len(samples)*99-1)/100]), "burst-p99-ns")
			b.ReportMetric(float64(reviews.calls.Load())/float64(b.N), "reviews/op")
			b.ReportMetric(float64(len(rc.cache)), "entries")
		})
	}
}

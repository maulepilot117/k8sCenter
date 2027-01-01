package middleware

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Use the same number of denials for every worker count. A burst is
// long enough to time on hosts with coarse clocks. BenchmarkLimiterSkew
// measures the individual checks without synchronization overhead.
func BenchmarkLimiterContention(b *testing.B) {
	const burst = 32768
	for _, workers := range []int{1, 2, 4, 8, 16, 32} {
		b.Run(fmt.Sprint(workers), func(b *testing.B) {
			limiter := NewRateLimiterWithRate(1, time.Hour)
			const key = "login:hot"
			if ok, retry := limiter.CheckKey(key); !ok || retry != 0 {
				b.Fatal("initial request denied")
			}
			var samples []int64
			for b.Loop() {
				start := make(chan struct{})
				var ready, done sync.WaitGroup
				ready.Add(workers)
				for range workers {
					done.Go(func() {
						ready.Done()
						<-start
						for range burst / workers {
							if ok, retry := limiter.CheckKey(key); ok || retry < 1 || retry > 3601 {
								b.Errorf("unexpected hot key result %t/%d", ok, retry)
								return
							}
						}
					})
				}
				ready.Wait()
				at := time.Now()
				close(start)
				done.Wait()
				samples = append(samples, time.Since(at).Nanoseconds())
			}
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(len(samples)*99-1)/100]), "burst-p99-ns")
			b.ReportMetric(burst, "denials/op")
		})
	}
}

func TestLimiterDenialsDoNotMoveWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewRateLimiterWithRate(1, 2*time.Second)
		check := func(key string, want bool, seconds int) {
			t.Helper()
			if ok, retry := l.CheckKey(key); ok != want || retry != seconds {
				t.Fatalf("%s got %v/%d, want %v/%d", key, ok, retry, want, seconds)
			}
		}
		check("login:one", true, 0)
		for range 1000 {
			check("login:one", false, 3)
		}
		time.Sleep(time.Second)
		check("login:one", false, 2)
		check("setup:one", true, 0)
		time.Sleep(time.Second - time.Nanosecond)
		check("login:one", false, 1)
		time.Sleep(time.Nanosecond)
		check("login:one", true, 0)
		check("login:one", false, 3)
		check("setup:one", false, 2)
	})
}

// One hot principal gets 90% of checks. Rotate the rest through the full set.
func BenchmarkLimiterSkew(b *testing.B) {
	for _, n := range []int{1, 100, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			limiter := NewRateLimiterWithRate(1, time.Hour)
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("login:%d", i)
				limiter.CheckKey(keys[i])
			}
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					key := keys[0]
					if i%10 == 0 {
						key = keys[(i/10)%n]
					}
					limiter.CheckKey(key)
					i++
				}
			})
		})
	}
}

func BenchmarkLimiterReset(b *testing.B) {
	limiter := NewRateLimiterWithRate(1, time.Nanosecond)
	for b.Loop() {
		limiter.CheckKey("login:hot")
	}
}

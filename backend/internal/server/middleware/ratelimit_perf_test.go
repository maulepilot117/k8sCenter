package middleware

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func BenchmarkP4Admission(b *testing.B) {
	for _, size := range []int{1, 100000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			limiter := NewRateLimiterWithRate(5, time.Hour)
			keys := make([]string, size)
			for i := range keys {
				keys[i] = fmt.Sprintf("key-%d", i)
				limiter.CheckKey(keys[i])
			}
			var offset atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := int(offset.Add(997)) % size
				for pb.Next() {
					limiter.CheckKey(keys[i])
					i = (i + 1) % size
				}
			})
		})
	}
}

func BenchmarkP4Cleanup(b *testing.B) {
	l := NewRateLimiterWithRate(5, time.Hour)
	for i := range 100000 {
		l.CheckKey(fmt.Sprint(i))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.cleanup()
	}
}

func TestP4LimiterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewRateLimiterWithRate(3, 10*time.Second)
		for _, step := range []struct {
			elapsed time.Duration
			allowed bool
			retry   int
		}{
			{0, true, 0}, {0, true, 0}, {0, true, 0}, {time.Second, false, 10}, {8500 * time.Millisecond, false, 1}, {500 * time.Millisecond, true, 0}, {20 * time.Second, true, 0},
		} {
			time.Sleep(step.elapsed)
			l.cleanup()
			for i := range 10000 {
				key := fmt.Sprintf("key-%d", i)
				if ok, retry := l.CheckKey(key); ok != step.allowed || retry != step.retry {
					t.Fatalf("%s after %v: got %v/%d, want %v/%d", key, step.elapsed, ok, retry, step.allowed, step.retry)
				}
			}
		}
	})
}

func TestP4ConcurrentBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewRateLimiterWithRate(10, time.Minute)
		for range 2 {
			var allowed atomic.Int32
			for range 100 {
				go func() {
					if ok, retry := l.CheckKey("login:test"); ok {
						allowed.Add(1)
					} else if retry != 61 {
						t.Errorf("retry = %d, want 61", retry)
					}
				}()
				go l.cleanup()
			}
			synctest.Wait()
			if got := allowed.Load(); got != 10 {
				t.Fatalf("got %d allowed, want 10", got)
			}
			time.Sleep(2 * time.Minute)
		}
	})
}

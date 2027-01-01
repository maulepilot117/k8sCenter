package middleware

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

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

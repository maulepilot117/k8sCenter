package auth

import (
	"strconv"
	"testing"
	"time"
)

// Isolate one timer tick with live sessions, the steady state between expirations.
func BenchmarkP4SessionSweep(b *testing.B) {
	for _, n := range []int{100, 10000, 100000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := NewSessionStore()
			expiry := time.Now().Add(time.Hour)
			for i := range n {
				s.Store(RefreshSession{Token: strconv.Itoa(i), ExpiresAt: expiry})
			}
			b.ReportAllocs()
			for b.Loop() {
				s.sweepExpired()
			}
		})
	}
}

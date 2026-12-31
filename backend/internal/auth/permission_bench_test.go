package auth

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

func BenchmarkPermissionTasks(b *testing.B) {
	for _, n := range []int{0, 1, 8, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := RunPermissionChecks(b.Context(), n, func(context.Context, int) error { return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
func BenchmarkCachedSummary(b *testing.B) {
	for _, n := range []int{0, 4, 32} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			u := &User{KubernetesUsername: "reader"}
			for i := range n {
				u.KubernetesGroups = append(u.KubernetesGroups, fmt.Sprint("group-", i))
			}
			rc := NewRBACChecker(nil, slog.Default())
			want := &RBACSummary{}
			rc.cache[rbacCacheKey(u.KubernetesUsername, u.KubernetesGroups)] = rbacCacheEntry{summary: want, expiresAt: time.Now().Add(time.Hour)}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					got, err := rc.GetSummary(b.Context(), u, nil)
					if err != nil || got != want {
						b.Error("cache mismatch")
						return
					}
				}
			})
		})
	}
}

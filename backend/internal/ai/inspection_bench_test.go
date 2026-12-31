package ai

import (
	"strings"
	"testing"
)

func BenchmarkScreeningSizes(b *testing.B) {
	for _, test := range []struct {
		name, line string
		n          int
	}{
		{"small", "service ready", 1},
		{"typical", "2026-12-23T12:23:45Z web restarting after failure\n", 80},
		{"unicode", "東京 bereit — café\n", 120},
	} {
		b.Run(test.name, func(b *testing.B) {
			raw := []byte(strings.Repeat(test.line, test.n))
			b.ReportAllocs()
			for b.Loop() {
				if !safeText(raw) {
					b.Fatal("unexpected rejection")
				}
			}
		})
	}
}

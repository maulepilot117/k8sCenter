package server

import (
	"sync/atomic"
	"testing"
)

func TestLogByteQueue(t *testing.T) {
	q := make(chan string, logChannelSize)
	var n atomic.Int64
	line := make([]byte, logMaxLineBuffer-1)
	for range 16 {
		if !queueLogLine(q, &n, line) {
			t.Fatal("too few lines")
		}
	}
	if queueLogLine(q, &n, line) || n.Load() > logQueueBytes {
		t.Fatal("exceeded cap")
	}
	line[0] = 42
	for len(q) > 0 {
		l := <-q
		if l[0] != 0 {
			t.Fatal("retained scanner buffer")
		}
		n.Add(-int64(len(l)))
	}
	if n.Load() != 0 || !queueLogLine(q, &n, line) {
		t.Fatal("did not recover")
	}
}
func BenchmarkP2LogQueue(b *testing.B) {
	line := make([]byte, logMaxLineBuffer-1)
	for _, style := range []string{"original", "bounded"} {
		b.Run(style, func(b *testing.B) {
			for b.Loop() {
				q := make(chan string, logChannelSize)
				var n atomic.Int64
				for range 384 {
					if style == "original" {
						select {
						case q <- string(line):
						default:
						}
					} else {
						queueLogLine(q, &n, line)
					}
				}
				b.ReportMetric(float64(len(q)*len(line)), "pending-B")
			}
		})
	}
}

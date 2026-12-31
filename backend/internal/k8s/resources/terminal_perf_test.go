package resources

import (
	"bytes"
	"fmt"
	"github.com/gorilla/websocket"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use real loopback WebSockets so the measurement includes frame writes,
// not just the cost of copying a []byte into an in-memory buffer.
func BenchmarkP3Terminal(b *testing.B) {
	for _, size := range []int{1, 128, 4096, 32768} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			srvConn := make(chan *websocket.Conn, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				up := websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096}
				c, err := up.Upgrade(w, r, nil)
				if err != nil {
					b.Error(err)
					return
				}
				srvConn <- c
			}))
			defer server.Close()
			reader, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				b.Fatal(err)
			}
			defer reader.Close()
			conn := <-srvConn
			defer conn.Close()
			stream := newWSStream(conn, nil, nil)
			data := bytes.Repeat([]byte{'x'}, size)
			samples := make([]int64, 0, 10000)
			b.SetBytes(int64(size))
			for b.Loop() {
				start := time.Now()
				if n, err := stream.Write(data); err != nil || n != size {
					b.Fatal(n, err)
				}
				kind, got, err := reader.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(got, data) {
					b.Fatalf("invalid terminal data: %v", err)
				}
				if len(samples) < cap(samples) {
					samples = append(samples, time.Since(start).Nanoseconds())
				}
			}
			slices.Sort(samples)
			b.ReportMetric(float64(samples[len(samples)*95/100]), "ns/p95")
			stream.writeJSON(map[string]string{"type": "end"})
			if kind, _, err := reader.ReadMessage(); err != nil || kind != websocket.TextMessage {
				b.Fatal("missing control frame")
			}
		})
	}
}

package websocket

import (
	"io"
	corev1 "k8s.io/api/core/v1"
	"log/slog"
	"strings"
	"testing"
)

func TestP2WatchByteBudget(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c := NewClient(h, nil, nil, h.logger)
	h.clients[c] = true
	h.subscriptions[subKey{Kind: "pods"}] = map[*Client]string{c: "p"}
	body := strings.Repeat("x", 256<<10)
	for range 64 {
		h.broadcastEvent(ResourceEvent{Kind: "pods", Object: body})
	}
	total := 0
	resync := false
	for len(c.send) > 0 {
		f := <-c.send
		total += len(f.head) + len(f.tail)
		if strings.Contains(string(f.head), MsgTypeResyncRequired) {
			resync = true
		}
	}
	t.Logf("retained=%d resync=%v", total, resync)
	if total > 8<<20 || !resync {
		t.Error("unbounded stalled client or missing resync")
	}
}

func TestBudgetRevocationAndClose(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c := NewClient(h, nil, nil, h.logger)
	h.clients[c] = true
	k := subKey{Kind: "pods"}
	h.applySubChange(subChange{client: c, id: "a", key: k, add: true})
	for len(c.send) < cap(c.send) {
		if !c.enqueue(outboundFrame{head: []byte("z")}) {
			t.Fatal("enqueue")
		}
	}
	h.applyRevocations([]revocation{{client: c, key: k}})
	if h.clients[c] || c.queuedBytes != 0 || c.enqueue(outboundFrame{}) {
		t.Fatal("lost revocation or did not release")
	}
}
func TestCompactAndFullPodWatch(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	clients := []*Client{NewClient(h, nil, nil, h.logger), NewClient(h, nil, nil, h.logger)}
	for i, c := range clients {
		h.clients[c] = true
		h.applySubChange(subChange{client: c, key: subKey{Kind: "pods"}, add: true, id: "a", compact: i == 0})
		c.consumed(<-c.send)
	}
	p := &corev1.Pod{}
	p.Name = "visible"
	p.Spec.Containers = []corev1.Container{{Image: "detail-only"}}
	h.broadcastEvent(ResourceEvent{Kind: "pods", Object: p})
	for i, c := range clients {
		f := <-c.send
		c.consumed(f)
		if !strings.Contains(string(f.tail), "visible") || strings.Contains(string(f.tail), "detail-only") != (i == 1) || c.queuedBytes != 0 {
			t.Fatal("wrong projection or accounting")
		}
	}
}

func TestQueuedWatchRevocation(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c := NewClient(h, nil, nil, h.logger)
	h.clients[c] = true
	key := subKey{Kind: "pods"}
	for _, id := range []string{"table", "detail"} {
		h.applySubChange(subChange{client: c, key: key, id: id, add: true, compact: id == "table"})
		c.consumed(<-c.send)
	}
	p := &corev1.Pod{}
	p.Spec.Containers = []corev1.Container{{Image: "detail-only"}}
	h.broadcastEvent(ResourceEvent{Kind: "pods", Object: p})
	if len(c.send) != 2 {
		t.Fatal("missing overlapping projection")
	}
	h.applyRevocations([]revocation{{client: c, key: key}})
	for range 2 {
		f := <-c.send
		c.consumed(f)
		if strings.Contains(string(f.head), "detail") != strings.Contains(string(f.tail), "detail-only") {
			t.Fatal("mixed projections")
		}
		if err := c.writeFrame(f); err != nil {
			t.Fatal(err)
		} // nil connection must never be touched
	}
}

func TestMixedWatchOverflowDisconnectsOnce(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c := NewClient(h, nil, nil, h.logger)
	h.clients[c] = true
	h.clientCount.Add(1)
	for _, id := range []string{"table", "detail"} {
		h.applySubChange(subChange{client: c, key: subKey{Kind: "pods"}, id: id, add: true, compact: id == "table"})
	}
	for len(c.send) < cap(c.send) {
		if !c.enqueue(outboundFrame{head: []byte("x")}) {
			t.Fatal("could not fill queue")
		}
	}
	h.broadcastEvent(ResourceEvent{Kind: "pods", Object: &corev1.Pod{}})
	if h.ClientCount() != 0 || h.clients[c] || !c.closed || c.queuedBytes != 0 {
		t.Fatalf("active=%d registered=%v closed=%v queued=%d", h.ClientCount(), h.clients[c], c.closed, c.queuedBytes)
	}
}

func TestUnrelatedProjectionPreservesExactMatch(t *testing.T) {
	h := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	c := NewClient(h, nil, nil, h.logger)
	h.clients[c] = true
	for _, ns := range []string{"", "a", "b"} {
		h.applySubChange(subChange{client: c, key: subKey{Kind: "pods", Namespace: ns}, id: "watch-" + ns, add: true, compact: ns == "b"})
		c.consumed(<-c.send)
	}
	h.broadcastEvent(ResourceEvent{Kind: "pods", Namespace: "a", Object: &corev1.Pod{}})
	if len(c.send) != 1 || !strings.Contains(string((<-c.send).head), "watch-a") {
		t.Fatal("unrelated projection changed delivery")
	}
}

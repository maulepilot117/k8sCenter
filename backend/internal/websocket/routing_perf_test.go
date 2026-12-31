package websocket

import (
	"fmt"
	"testing"
)

func BenchmarkP3Disconnect(b *testing.B) {
	h := testHub()
	other := &Client{}
	for i := range 5000 {
		h.subscriptions[subKey{Kind: "pods", Namespace: fmt.Sprint(i)}] = map[*Client]string{other: "shared"}
	}
	for b.Loop() {
		c := &Client{send: make(chan outboundFrame, 2)}
		h.clients[c] = true
		h.clientCount.Add(1)
		for _, id := range []string{"a", "b"} {
			h.applySubChange(subChange{client: c, add: true, id: id, key: subKey{Kind: "pods", Namespace: "mine"}})
		}
		h.removeClient(c)
	}
	if len(h.subscriptions) != 5000 || len(h.clientSubs) != 0 {
		b.Fatal("index drift")
	}
}

func BenchmarkP3Route(b *testing.B) {
	for _, mode := range []string{"none", "namespaced", "cluster", "overlap"} {
		b.Run(mode, func(b *testing.B) {
			h := testHub()
			var clients []*Client
			event := ResourceEvent{Kind: "deployments", Namespace: "a", Object: "value"}
			if mode == "cluster" {
				event.Kind = "nodes"
				event.Namespace = ""
			}
			for range 64 {
				if mode == "none" {
					break
				}
				c := &Client{send: make(chan outboundFrame, 3)}
				clients = append(clients, c)
				h.clients[c] = true
				for _, ns := range []string{event.Namespace, ""} {
					h.applySubChange(subChange{client: c, add: true, id: "id" + ns, key: subKey{Kind: event.Kind, Namespace: ns}})
					c.consumed(<-c.send)
					if mode != "overlap" {
						break
					}
				}
			}
			for b.Loop() {
				h.broadcastEvent(event)
				for _, c := range clients {
					c.consumed(<-c.send)
				}
			}
		})
	}
}

func TestDisconnectReverseIndex(t *testing.T) {
	h := testHub()
	for range 100 {
		c := &Client{send: make(chan outboundFrame, 8)}
		h.clients[c] = true
		h.clientCount.Add(1)
		for _, id := range []string{"a", "b", "c"} {
			h.applySubChange(subChange{client: c, add: true, id: id, key: subKey{Kind: "pods", Namespace: "ns"}})
		}
		h.applySubChange(subChange{client: c, id: "b", add: true, key: subKey{Kind: "nodes"}})
		h.removeSub(c, "a")
		flag := c.invalid["c"]
		h.removeClient(c)
		h.removeClient(c)
		if !flag.Load() || len(h.subscriptions) != 0 || len(h.clientSubs) != 0 || h.ClientCount() != 0 {
			t.Fatal("stale subscriptions after disconnect")
		}
	}
}

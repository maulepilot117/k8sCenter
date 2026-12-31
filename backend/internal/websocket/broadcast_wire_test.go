package websocket

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestBroadcastWritesOneCompleteEscapedMessage(t *testing.T) {
	id := "id\"} , \"scope\":\"<all>\n"
	object := map[string]string{"text": strings.Repeat("Ω<>&", 4096)}
	event := ResourceEvent{Kind: "pods", Namespace: "team", EventType: "MODIFIED", Object: object}
	want, err := json.Marshal(OutgoingMessage{Type: MsgTypeEvent, ID: id, EventType: event.EventType, Object: object})
	if err != nil {
		t.Fatal(err)
	}
	conn := serveClient(t, func(c *Client) {
		h := testHub()
		c.send = NewClient(h, nil, nil, h.logger).send
		h.subscriptions[subKey{Kind: "pods"}] = map[*Client]string{c: "wildcard"}
		h.subscriptions[subKey{Kind: "pods", Namespace: "team"}] = map[*Client]string{c: id}
		h.broadcastEvent(event)
		h.sendTo(c, OutgoingMessage{Type: MsgTypeError, Code: 403})
		close(c.send)
		c.WritePump()
	})
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	typ, got, err := conn.ReadMessage()
	if err != nil || typ != websocket.TextMessage || !bytes.Equal(got, want) {
		t.Fatalf("event framing changed: %d bytes, %v", len(got), err)
	}
	var control OutgoingMessage
	if err := conn.ReadJSON(&control); err != nil || control.Code != 403 {
		t.Fatal("missing or reordered control frame", err)
	}
}

func TestBroadcastSharesOnlyObject(t *testing.T) {
	h := testHub()
	a, b := NewClient(h, nil, nil, h.logger), NewClient(h, nil, nil, h.logger)
	h.subscriptions[subKey{Kind: "pods"}] = map[*Client]string{a: "a", b: "b"}
	h.broadcastEvent(ResourceEvent{Kind: "pods", Object: nil})
	x, y := <-a.send, <-b.send
	if len(x.tail) == 0 || &x.tail[0] != &y.tail[0] || bytes.Equal(x.head, y.head) {
		t.Fatal("per-client IDs and shared payload required")
	}
	if string(x.tail) != `,"object":null}` {
		t.Fatal("null payload omitted")
	}
}

func TestBroadcastStalledSubscriberDoesNotBlockHealthyPeer(t *testing.T) {
	h := testHub()
	slow, fast := NewClient(h, nil, nil, h.logger), NewClient(h, nil, nil, h.logger)
	key := subKey{Kind: "pods"}
	h.clients[slow], h.clients[fast] = true, true
	h.clientCount.Store(2)
	// Use the hub's normal registration path so both indexes and
	// subscription lifetime flags are populated before backpressure.
	for client, id := range map[*Client]string{slow: "slow", fast: "fast"} {
		h.applySubChange(subChange{client: client, id: id, key: key, add: true})
		client.consumed(<-client.send) // subscription acknowledgement
	}
	for i := 0; i < cap(slow.send); i++ {
		if !slow.enqueue(outboundFrame{head: []byte("{}")}) {
			t.Fatal("could not fill queue")
		}
	}
	h.broadcastEvent(ResourceEvent{Kind: "pods", EventType: "MODIFIED", Object: 1})
	if h.clients[slow] || len(h.subscriptions[key]) != 1 || h.ClientCount() != 1 || len(fast.send) != 1 {
		t.Fatal("stalled peer not isolated")
	}
	if got := <-fast.send; !bytes.Contains(got.head, []byte("\"id\":\"fast\"")) || string(got.tail) != ",\"object\":1}" {
		t.Fatal("wrong frame for fast subscriber")
	}
}

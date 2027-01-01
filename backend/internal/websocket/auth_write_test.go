package websocket

import (
	"testing"
	"time"
)

// The peer can receive auth_ok and disconnect before the write has returned.
// The read on the other end of a socket supplies no Go synchronization.
func TestConcurrentAuthClose(t *testing.T) {
	done := make(chan struct{})
	closeQueue := make(chan struct{})
	conn := serveClient(t, func(c *Client) {
		c.send = make(chan outboundFrame)
		go func() { <-closeQueue; c.closeQueue(); c.WritePump(); close(done) }()
		if err := c.writeFrame(outboundFrame{head: mustJSON(OutgoingMessage{Type: MsgTypeAuthOK})}); err != nil {
			t.Errorf("auth response: %v", err)
		}
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var ack OutgoingMessage
	err := conn.ReadJSON(&ack)
	close(closeQueue)
	if err != nil || ack.Type != MsgTypeAuthOK {
		t.Fatalf("auth response: %v %v", ack.Type, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not stop")
	}
}

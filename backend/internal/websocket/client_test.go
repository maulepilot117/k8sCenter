package websocket

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// serveClient upgrades one connection and runs fn on a Client over it,
// returning the browser side's connection.
func serveClient(t *testing.T, fn func(*Client)) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		go fn(&Client{conn: conn, logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// A socket ends when its token expires, with a code the browser client
// does not treat as a permanent auth failure, so it refreshes and
// reconnects instead of going quiet.
func TestClient_ClosesAtTokenExpiry(t *testing.T) {
	conn := serveClient(t, func(c *Client) {
		c.closeAtExpiry(context.Background(), time.Now().Add(50*time.Millisecond))
	})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != closeTokenExpired {
		t.Fatalf("read = %v; want close %d", err, closeTokenExpired)
	}
	if closeTokenExpired == closeInvalidToken {
		t.Fatal("expiry must not reuse the permanent auth-failure code")
	}
}

// A socket that ends first stops the expiry timer without closing anything.
func TestClient_ExpiryWatchStopsWithTheSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	conn := serveClient(t, func(c *Client) {
		c.closeAtExpiry(ctx, time.Now().Add(time.Hour))
		close(done)
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("closeAtExpiry did not return when its context ended")
	}
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := conn.ReadMessage(); websocket.IsCloseError(err, closeTokenExpired) {
		t.Fatal("socket closed for expiry after its context ended")
	}
}

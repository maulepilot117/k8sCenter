package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 64 * 1024
	authTimeout    = 5 * time.Second
	sendBufferSize = 256
	maxWatchBytes  = 8 << 20
	controlReserve = 64 << 10
)

// TokenValidator validates JWT tokens and returns user info, and re-checks
// an open socket's session epoch (*auth.TokenValidator).
type TokenValidator interface {
	ValidateAccessToken(tokenString string) (*auth.TokenClaims, error)
	CheckEpoch(ctx context.Context, provider, userID string, epoch int64) error
}

// SessionEpochRecheckInterval is how often an open socket re-checks its
// local user's session epoch (passkey plan KTD21), so a passkey change or a
// sign-out everywhere stops its events within one interval. Atomic
// nanoseconds so a test can shorten it while an earlier test's socket
// goroutine may still be reading it.
var SessionEpochRecheckInterval atomic.Int64

func init() { SessionEpochRecheckInterval.Store(int64(30 * time.Second)) }

// Close codes the resource socket sends. closeInvalidToken is permanent:
// the web client does not reconnect. CloseTryAgainLater (1013) is not, so a
// database blip while the epoch is read does not stop live updates.
const closeInvalidToken = 4001

// closeTokenExpired ends a socket whose access token expired. It is not one
// of the client's auth-failure codes, so the client refreshes its token and
// reconnects; a revoked user's refresh fails and that reconnect gets 4001.
const closeTokenExpired = 4002

// outboundFrame holds immutable bytes for one text message. Controls use
// head alone. For events only the JSON header varies by subscription.
type outboundFrame struct {
	head, tail []byte
	invalid    *atomic.Bool // unique per subscription lifetime
}

// Client represents a single WebSocket connection.
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan outboundFrame
	// ReadPump writes auth_ok synchronously. Keep its deadline and entire
	// message serialized with queued data, independently of queue accounting.
	writeMu sync.Mutex
	// ReadPump can send errors concurrently with the hub closing the queue.
	sendMu      sync.Mutex
	closed      bool
	queuedBytes int
	invalid     map[string]*atomic.Bool // hub-owned, each flag shared with WritePump
	compact     map[string]bool         // hub goroutine only, keyed by subscription ID
	// user is set once, by ReadPump after the auth message, and read by the
	// hub's goroutine too: the hub registers a client before it authenticates.
	user atomic.Pointer[auth.User]
	// expiresAt is the expiry of the token the socket authenticated with,
	// set by waitForAuth and read only by ReadPump's goroutine.
	expiresAt      time.Time
	tokenValidator TokenValidator
	logger         *slog.Logger
}

// enqueue accounts for the serialized payload, including shared tails, before
// publication. Leave room for resync and revocation controls.
func (c *Client) enqueue(f outboundFrame) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	limit := maxWatchBytes
	if len(f.tail) > 0 {
		limit -= controlReserve
	}
	n := len(f.head) + len(f.tail)
	if c.closed || n > limit-c.queuedBytes {
		return false
	}
	select {
	case c.send <- f:
		c.queuedBytes += n
		return true
	default:
		return false
	}
}

func (c *Client) consumed(f outboundFrame) {
	c.sendMu.Lock()
	c.queuedBytes -= len(f.head) + len(f.tail)
	c.sendMu.Unlock()
}

func (c *Client) closeQueue() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	close(c.send)
	// Discard pending data on revocation or disconnect, even if WritePump
	// has already exited. A frame in progress belongs to its writer.
	for f := range c.send {
		c.queuedBytes -= len(f.head) + len(f.tail)
	}
}

// NewClient creates a new Client for a WebSocket connection.
func NewClient(hub *Hub, conn *websocket.Conn, tv TokenValidator, logger *slog.Logger) *Client {
	return &Client{
		hub:            hub,
		conn:           conn,
		send:           make(chan outboundFrame, sendBufferSize),
		tokenValidator: tv,
		logger:         logger,
	}
}

func (c *Client) username() string {
	if u := c.user.Load(); u != nil {
		return u.Username
	}
	return "unauthenticated"
}

// ReadPump reads messages from the WebSocket connection. Runs in its own goroutine.
func (c *Client) ReadPump() {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("panic in readPump", "recover", r, "user", c.username())
		}
		c.hub.unregister <- c
		c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageSize)
	c.conn.SetReadDeadline(time.Now().Add(authTimeout))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	if !c.waitForAuth() {
		return
	}

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go recoverutil.Safe(c.logger, "ws resources session epoch", func() { c.watchSessionEpoch(watchCtx) })
	if !c.expiresAt.IsZero() {
		go recoverutil.Safe(c.logger, "ws resources token expiry", func() { c.closeAtExpiry(watchCtx, c.expiresAt) })
	}

	c.conn.SetReadDeadline(time.Now().Add(pongWait))

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err,
				websocket.CloseGoingAway,
				websocket.CloseNormalClosure,
			) {
				c.logger.Warn("websocket read error", "error", err, "user", c.username())
			}
			return
		}

		var msg IncomingMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			c.sendError("", 400, "invalid message format")
			continue
		}

		switch msg.Type {
		case MsgTypeSubscribe:
			c.handleSubscribe(msg)
		case MsgTypeUnsubscribe:
			c.handleUnsubscribe(msg)
		default:
			c.sendError("", 400, fmt.Sprintf("unknown message type: %s", msg.Type))
		}
	}
}

// WritePump writes messages from the send channel to the WebSocket. Runs in its own goroutine.
func (c *Client) WritePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("panic in writePump", "recover", r, "user", c.username())
		}
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			if !ok {
				c.conn.WriteControl(websocket.CloseMessage, nil, time.Now().Add(writeWait))
				return
			}
			c.consumed(message)
			if err := c.writeFrame(message); err != nil {
				return
			}

		case <-ticker.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				return
			}
		}
	}
}

// Keep one writer per client. A failed segment ends WritePump and closes
// the connection rather than flushing a partial message as a complete one.
func (c *Client) writeFrame(frame outboundFrame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if frame.invalid != nil && frame.invalid.Load() {
		return nil // revoked, replaced or unsubscribed while queued
	}
	c.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if frame.tail == nil {
		return c.conn.WriteMessage(websocket.TextMessage, frame.head)
	}
	w, err := c.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return err
	}
	if _, err = w.Write(frame.head); err != nil {
		return err
	}
	if _, err = w.Write(frame.tail); err != nil {
		return err
	}
	return w.Close()
}

// waitForAuth reads the first message and validates the JWT token.
func (c *Client) waitForAuth() bool {
	_, message, err := c.conn.ReadMessage()
	if err != nil {
		c.logger.Warn("websocket auth read failed", "error", err)
		return false
	}

	var msg IncomingMessage
	if err := json.Unmarshal(message, &msg); err != nil || msg.Type != MsgTypeAuth || msg.Token == "" {
		c.sendCloseError(closeInvalidToken, "first message must be auth with token")
		return false
	}

	claims, err := c.tokenValidator.ValidateAccessToken(msg.Token)
	if errors.Is(err, auth.ErrSessionCheckUnavailable) {
		c.sendCloseError(websocket.CloseTryAgainLater, "session check unavailable; try again")
		return false
	}
	if err != nil {
		c.sendCloseError(closeInvalidToken, "invalid token")
		return false
	}

	user := auth.UserFromClaims(claims)
	c.user.Store(user)
	if claims.ExpiresAt != nil {
		c.expiresAt = claims.ExpiresAt.Time
	}

	data := mustJSON(OutgoingMessage{Type: MsgTypeAuthOK})
	if err := c.writeFrame(outboundFrame{head: data}); err != nil {
		return false
	}

	c.logger.Info("websocket client authenticated", "user", user.Username)
	return true
}

// closeAtExpiry closes the socket when the token it authenticated with
// expires. Its roles and groups are frozen in that token, and the epoch
// watch covers local accounts only, so without this an LDAP or OIDC user
// removed from a group kept receiving events for as long as the tab stayed
// open (#608 KTD11, as the other streams). It stops when ctx ends.
func (c *Client) closeAtExpiry(ctx context.Context, expiresAt time.Time) {
	timer := time.NewTimer(time.Until(expiresAt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
		c.sendCloseError(closeTokenExpired, "token expired")
		c.conn.Close()
	}
}

// watchSessionEpoch closes the socket once its local user's session epoch
// moves past the one it signed in at (KTD6, AE10): a passkey was enrolled
// or removed, an enrollment link redeemed, or the account deleted or reset.
// An epoch that cannot be read leaves the socket open, as does a check that
// panics. Sockets of other providers carry no epoch and are not watched. It
// stops when ctx ends.
func (c *Client) watchSessionEpoch(ctx context.Context) {
	user := c.user.Load()
	if user == nil || user.Provider != "local" {
		return
	}
	ticker := time.NewTicker(time.Duration(SessionEpochRecheckInterval.Load()))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var revoked bool
		recoverutil.Tick(ctx, c.logger, "ws resources session epoch", func(ctx context.Context) {
			err := c.tokenValidator.CheckEpoch(ctx, user.Provider, user.ID, user.SessionEpoch)
			revoked = errors.Is(err, auth.ErrSessionRevoked)
			if err != nil && !revoked {
				c.logger.Warn("re-checking session epoch; socket kept open", "error", err, "user", user.Username)
			}
		})
		if revoked {
			c.sendCloseError(closeInvalidToken, "session ended")
			c.conn.Close()
			return
		}
	}
}

func (c *Client) handleSubscribe(msg IncomingMessage) {
	if msg.ID == "" || msg.Kind == "" {
		c.sendError(msg.ID, 400, "subscribe requires id and kind")
		return
	}

	// Validate kind against allowlist (P1-071: defense-in-depth, block secrets)
	if !isAllowedKind(msg.Kind) {
		c.sendError(msg.ID, 400, fmt.Sprintf("subscription to %q is not allowed", msg.Kind))
		return
	}

	// Subscribe messages are read only after waitForAuth set the user.
	user := c.user.Load()

	// Normalize kind for informer matching (P1-069: e.g. "pvcs" → "persistentvolumeclaims")
	normalizedKind := normalizeKind(msg.Kind)

	// Skip RBAC for kinds without a k8s resource counterpart (e.g. "alerts")
	if !alwaysAllowKinds[normalizedKind] {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var allowed bool
		var err error
		// WebSocket subscriptions only target the local cluster (informers
		// run on local only). F#20 — pull the canonical local-cluster string
		// from k8s.LocalClusterID so this stays in lockstep with the rest of
		// the codebase; cache-key drift would silently bypass the F#9 SAR
		// cache by storing decisions under a different key.
		if apiGroup := crdAPIGroup(normalizedKind); apiGroup != "" {
			allowed, err = c.hub.accessChecker.CanAccessGroupResource(
				ctx,
				k8s.LocalClusterID,
				user.KubernetesUsername,
				user.KubernetesGroups,
				"list",
				apiGroup,
				normalizedKind,
				msg.Namespace,
			)
		} else {
			allowed, err = c.hub.accessChecker.CanAccess(
				ctx,
				k8s.LocalClusterID,
				user.KubernetesUsername,
				user.KubernetesGroups,
				"list",
				normalizedKind,
				msg.Namespace,
			)
		}
		if err != nil {
			c.logger.Error("RBAC check failed",
				"error", err, "user", user.Username,
				"kind", msg.Kind, "namespace", msg.Namespace)
			c.sendError(msg.ID, 500, "RBAC check failed")
			return
		}
		if !allowed {
			c.sendError(msg.ID, 403, "subscription denied")
			return
		}
	}

	key := subKey{Kind: normalizedKind, Namespace: msg.Namespace}
	c.hub.subChanges <- subChange{client: c, key: key, add: true, id: msg.ID, compact: normalizedKind == "pods" && msg.Projection == "pod-v1"}

	c.logger.Debug("subscription requested",
		"user", user.Username, "id", msg.ID,
		"kind", msg.Kind, "namespace", msg.Namespace)
}

func (c *Client) handleUnsubscribe(msg IncomingMessage) {
	if msg.ID == "" {
		c.sendError(msg.ID, 400, "unsubscribe requires id")
		return
	}

	c.hub.subChanges <- subChange{client: c, id: msg.ID}
}

func (c *Client) sendError(id string, code int, message string) {
	data := mustJSON(OutgoingMessage{
		Type:    MsgTypeError,
		ID:      id,
		Code:    code,
		Message: message,
	})
	if !c.enqueue(outboundFrame{head: data}) && c.conn != nil {
		_ = c.conn.Close()
	}
}

// sendCloseError sends a close frame. WriteControl, unlike WriteMessage, is
// safe while WritePump is writing, which it may be once the socket is open.
func (c *Client) sendCloseError(code int, reason string) {
	c.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason), time.Now().Add(writeWait))
}

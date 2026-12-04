package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
)

// TokenValidator validates JWT tokens and returns user info, and re-checks
// an open socket's session epoch (*auth.TokenValidator).
type TokenValidator interface {
	ValidateAccessToken(tokenString string) (*auth.TokenClaims, error)
	CheckEpoch(ctx context.Context, provider, userID string, epoch int64) error
}

// SessionEpochRecheckInterval is how often an open socket re-checks its
// local user's session epoch (passkey plan KTD21), so a passkey change or a
// sign-out everywhere stops its events within one interval. A variable so
// tests can shorten it.
var SessionEpochRecheckInterval = 30 * time.Second

// Close codes the resource socket sends. closeInvalidToken is permanent:
// the web client does not reconnect. CloseTryAgainLater (1013) is not, so a
// database blip while the epoch is read does not stop live updates.
const closeInvalidToken = 4001

// Client represents a single WebSocket connection.
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
	// user is set once, by ReadPump after the auth message, and read by the
	// hub's goroutine too: the hub registers a client before it authenticates.
	user           atomic.Pointer[auth.User]
	tokenValidator TokenValidator
	logger         *slog.Logger
}

// NewClient creates a new Client for a WebSocket connection.
func NewClient(hub *Hub, conn *websocket.Conn, tv TokenValidator, logger *slog.Logger) *Client {
	return &Client{
		hub:            hub,
		conn:           conn,
		send:           make(chan []byte, sendBufferSize),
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
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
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

	data := mustJSON(OutgoingMessage{Type: MsgTypeAuthOK})
	c.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return false
	}

	c.logger.Info("websocket client authenticated", "user", user.Username)
	return true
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
	ticker := time.NewTicker(SessionEpochRecheckInterval)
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
	c.hub.subChanges <- subChange{client: c, key: key, add: true, id: msg.ID}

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
	select {
	case c.send <- data:
	default:
	}
}

// sendCloseError sends a close frame. WriteControl, unlike WriteMessage, is
// safe while WritePump is writing, which it may be once the socket is open.
func (c *Client) sendCloseError(code int, reason string) {
	c.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason), time.Now().Add(writeWait))
}

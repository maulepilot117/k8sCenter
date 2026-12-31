package websocket

import (
	"context"
	"encoding/json"
	corev1 "k8s.io/api/core/v1"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

// AccessChecker verifies RBAC permissions for WebSocket subscriptions.
// clusterID matches the signatures on *resources.AccessChecker (F#9). WS
// fan-out is local-cluster only — callers pass "local" — but the interface
// must agree with the concrete checker.
type AccessChecker interface {
	CanAccess(ctx context.Context, clusterID, username string, groups []string, verb, resource, namespace string) (bool, error)
	CanAccessGroupResource(ctx context.Context, clusterID, username string, groups []string, verb, apiGroup, resource, namespace string) (bool, error)
}

type subChange struct {
	compact bool
	client  *Client
	key     subKey
	add     bool
	id      string
}

// MaxClients is the maximum number of concurrent WebSocket connections.
const MaxClients = 1000

const maxSubscriptions = 25

// Hub maintains active clients and fans out informer events
// to clients based on their subscriptions. All map mutations
// happen in the single Run goroutine via channels.
//
// Design note: the single-goroutine event loop is intentional. It avoids
// concurrent map access without locks and keeps ordering guarantees simple.
// The events channel is buffered (1024) to absorb bursts from informer
// callbacks. Broadcast uses non-blocking sends with resync_required
// fallback for slow clients, so a blocked consumer cannot stall the loop.
// If throughput becomes a bottleneck under very high event rates, consider
// a worker pool for serialization + send, but the current design is
// sufficient for typical cluster sizes.
type Hub struct {
	clients       map[*Client]bool
	subscriptions map[subKey]map[*Client]string
	clientSubs    map[*Client]map[string]subKey
	clientCount   atomic.Int32

	register   chan *Client
	unregister chan *Client
	events     chan ResourceEvent
	subChanges chan subChange
	// revoked carries a finished revalidation's results back to Run. The
	// checks themselves run off the loop: a slow API server must not stall
	// event fan-out or connects (see startRevalidation).
	revoked      chan []revocation
	revalidating bool
	// revalidateEvery is how often subscriptions are re-checked.
	revalidateEvery time.Duration

	accessChecker AccessChecker
	logger        *slog.Logger
}

// ClientCount returns the current number of connected WebSocket clients (thread-safe).
func (h *Hub) ClientCount() int32 {
	return h.clientCount.Load()
}

// NewHub creates a new Hub.
func NewHub(logger *slog.Logger, accessChecker AccessChecker) *Hub {
	return &Hub{
		clients:         make(map[*Client]bool),
		subscriptions:   make(map[subKey]map[*Client]string),
		clientSubs:      make(map[*Client]map[string]subKey),
		register:        make(chan *Client),
		unregister:      make(chan *Client),
		events:          make(chan ResourceEvent, 1024),
		subChanges:      make(chan subChange, 256),
		revoked:         make(chan []revocation, 1),
		accessChecker:   accessChecker,
		revalidateEvery: rbacRevalidateInterval,
		logger:          logger,
	}
}

// Events returns the channel for feeding informer events into the hub.
func (h *Hub) Events() chan<- ResourceEvent {
	return h.events
}

// HandleEvent is an EventCallback-compatible function that feeds events into the hub.
// It performs a non-blocking send to the events channel.
func (h *Hub) HandleEvent(eventType, kind, namespace, name string, obj any) {
	event := ResourceEvent{
		EventType: eventType,
		Kind:      kind,
		Namespace: namespace,
		Name:      name,
		Object:    obj,
	}
	select {
	case h.events <- event:
	default:
		h.logger.Warn("event channel full, dropping event",
			"kind", kind, "name", name, "eventType", eventType)
	}
}

// Register adds a client to the hub.
func (h *Hub) Register(client *Client) {
	h.register <- client
}

// rbacRevalidateInterval is how often the hub rechecks RBAC for active subscriptions.
// A 5-minute interval balances security (revoked access continues for up to 5 min)
// against API server load (one SelfSubjectAccessReview per active subscription per tick).
// For higher-security deployments, this can be reduced to 1-2 minutes.
const rbacRevalidateInterval = 5 * time.Minute

// alwaysAllowKinds are subscription kinds that bypass RBAC revalidation.
// These are not Kubernetes resources — JWT auth alone is sufficient.
// Both broadcast stripped payloads with no namespace or resource fields;
// full details are fetched via the REST API, which enforces RBAC.
var alwaysAllowKinds = map[string]bool{
	"alerts":        true,
	"notifications": true,
}

// Run is the main hub goroutine. Call as `go hub.Run(ctx)`.
func (h *Hub) Run(ctx context.Context) {
	h.logger.Info("websocket hub started")
	defer h.logger.Info("websocket hub stopped")

	rbacTicker := time.NewTicker(h.revalidateEvery)
	defer rbacTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			h.shutdown()
			return

		case <-rbacTicker.C:
			h.startRevalidation(ctx)

		case rs := <-h.revoked:
			h.revalidating = false
			h.applyRevocations(rs)

		case client := <-h.register:
			h.clients[client] = true
			h.clientCount.Add(1)
			h.logger.Info("client connected",
				"user", client.username(),
				"clients", len(h.clients),
			)

		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				h.removeClient(client)
				h.logger.Info("client disconnected",
					"user", client.username(),
					"clients", len(h.clients),
				)
			}

		case change := <-h.subChanges:
			h.applySubChange(change)

		case event := <-h.events:
			h.broadcastEvent(event)
		}
	}
}

func (h *Hub) applySubChange(change subChange) {
	if !h.clients[change.client] {
		return
	}
	if !change.add {
		h.removeSub(change.client, change.id)
		return
	}

	subs := h.clientSubs[change.client]
	if _, resubscribe := subs[change.id]; resubscribe {
		h.removeSub(change.client, change.id)
	} else if len(subs) >= maxSubscriptions {
		h.sendTo(change.client, OutgoingMessage{
			Type: MsgTypeError, ID: change.id, Code: 429, Message: "too many subscriptions",
		})
		return
	}
	if subs == nil {
		subs = make(map[string]subKey)
		h.clientSubs[change.client] = subs
	}
	subs[change.id] = change.key
	if change.client.invalid == nil {
		change.client.invalid = make(map[string]*atomic.Bool)
	}
	change.client.invalid[change.id] = new(atomic.Bool)
	if change.compact {
		if change.client.compact == nil {
			change.client.compact = make(map[string]bool)
		}
		change.client.compact[change.id] = true
	}
	if h.subscriptions[change.key] == nil {
		h.subscriptions[change.key] = make(map[*Client]string)
	}
	h.subscriptions[change.key][change.client] = change.id
	h.sendTo(change.client, OutgoingMessage{Type: MsgTypeSubscribed, ID: change.id})
}

func (h *Hub) removeSub(client *Client, id string) {
	key, ok := h.clientSubs[client][id]
	if !ok {
		return
	}
	delete(h.clientSubs[client], id)
	delete(client.compact, id)
	if flag := client.invalid[id]; flag != nil {
		flag.Store(true)
		delete(client.invalid, id)
	}

	subs := h.subscriptions[key]
	if subs[client] != id {
		return
	}
	for otherID, otherKey := range h.clientSubs[client] {
		if otherKey == key {
			subs[client] = otherID
			return
		}
	}
	delete(subs, client)
	if len(subs) == 0 {
		delete(h.subscriptions, key)
	}
}

// sendTo queues msg for a connected client without blocking the hub loop. A
// full buffer requires disconnect to avoid losing an authorization change. Run has no recover, so this checks the marshal error
// rather than using mustJSON.
func (h *Hub) sendTo(client *Client, msg OutgoingMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		h.logger.Error("marshal message", "error", err, "type", msg.Type)
		return
	}
	if !client.enqueue(outboundFrame{head: data}) {
		h.removeClient(client)
	}
}

// broadcastEvent sends an event to all clients subscribed to the event's kind+namespace.
func (h *Hub) broadcastEvent(event ResourceEvent) {
	// Collect target clients with their subscription IDs.
	// A client may match via exact namespace or all-namespace subscription;
	// prefer the exact match.
	type target struct {
		client *Client
		subID  string
	}
	exactKey := subKey{Kind: event.Kind, Namespace: event.Namespace}
	allNsKey := subKey{Kind: event.Kind}
	targets := h.subscriptions[exactKey]
	wild := h.subscriptions[allNsKey]
	switch {
	case len(targets) == 0:
		targets = wild
	case exactKey != allNsKey && len(wild) > 0:
		// Only overlapping routes need a merged set. Never mutate the index.
		targets = maps.Clone(wild)
		maps.Copy(targets, h.subscriptions[exactKey])
	}
	if len(targets) == 0 {
		return
	}

	// Marshal both halves as objects so all values (including IDs) use
	// encoding/json escaping. Replace the second opening brace with a comma
	// once, before publishing. No client owns or modifies the shared tail.
	// Preserve exact-over-wildcard delivery for legacy callers. A table and
	// detail sharing a socket must each receive their own representation.
	var mixed []target
	if event.Kind == "pods" {
		for c, selected := range targets {
			if len(c.compact) == 0 {
				continue
			}
			// Select at most one ID for the other representation, preferring
			// an exact namespace just as for the primary subscription.
			var alternate target
			for id, key := range h.clientSubs[c] {
				if c.compact[id] == c.compact[selected] {
					continue
				}
				if key == exactKey {
					alternate = target{c, id}
					break
				}
				if key == allNsKey {
					alternate = target{c, id}
				}
			}
			if alternate.client != nil {
				mixed = append(mixed, alternate)
			}
		}
	}
	var full, compact []byte
	deliver := func(t target) {
		dst := &full
		obj := event.Object
		if t.client.compact[t.subID] {
			dst = &compact
			if compact == nil {
				pod, ok := obj.(*corev1.Pod)
				if !ok || pod == nil {
					h.sendResync(t.client, t.subID, event.Kind)
					return
				}
				obj = k8s.PodTableRow(pod)
			}
		}
		if *dst == nil {
			encoded, err := json.Marshal(struct {
				Object any `json:"object"`
			}{obj})
			if err != nil {
				h.logger.Error("failed to marshal event object", "error", err, "kind", event.Kind)
				return
			}
			encoded[0] = ','
			*dst = encoded
		}
		tail := *dst
		head, err := json.Marshal(OutgoingMessage{
			Type: MsgTypeEvent, ID: t.subID, EventType: event.EventType,
		})
		if err != nil {
			h.logger.Error("failed to marshal event wrapper", "error", err, "kind", event.Kind)
			return
		}
		frame := outboundFrame{head: head[:len(head)-1], tail: tail, invalid: t.client.invalid[t.subID]}

		// Non-blocking send — if the client's buffer is full, send a resync
		// notification instead of disconnecting (P2-078).
		if !t.client.enqueue(frame) {
			h.sendResync(t.client, t.subID, event.Kind)
			h.logger.Warn("event buffer full, sent resync_required",
				"user", t.client.username(), "kind", event.Kind, "subID", t.subID)
		}
	}
	for c, id := range targets {
		deliver(target{c, id})
	}
	for _, t := range mixed {
		// A failed resync on the first projection can evict this client.
		if h.clients[t.client] {
			deliver(t)
		}
	}
}

// revalidationTarget is one subscription key held by one client, with the
// identity it was granted to.
type revalidationTarget struct {
	key    subKey
	client *Client
	user   *auth.User
}

// revocation is a subscription key a client may no longer list.
type revocation struct {
	key    subKey
	client *Client
}

// revalidationWorkers bounds the access checks one revalidation runs at once.
const revalidationWorkers = 8

// startRevalidation re-checks RBAC for active subscriptions and revokes any
// the user may no longer list (P2-082). It snapshots the subscriptions on
// the Run goroutine and checks them on another, which hands the revocations
// back through h.revoked. A tick while one is still running is skipped.
func (h *Hub) startRevalidation(ctx context.Context) {
	if h.accessChecker == nil || h.revalidating {
		return
	}
	targets := h.revalidationTargets()
	if len(targets) == 0 {
		return
	}
	h.revalidating = true
	go func() {
		var rs []revocation
		recoverutil.Safe(h.logger, "websocket rbac revalidation", func() {
			rs = h.checkTargets(ctx, targets)
		})
		select {
		case h.revoked <- rs:
		case <-ctx.Done():
		}
	}()
}

// revalidationTargets lists every (key, client) subscription with a
// Kubernetes resource behind it. Called on the Run goroutine.
func (h *Hub) revalidationTargets() []revalidationTarget {
	var out []revalidationTarget
	for key, subs := range h.subscriptions {
		// Skip RBAC revalidation for kinds without a k8s resource counterpart
		if alwaysAllowKinds[key.Kind] {
			continue
		}
		for client := range subs {
			if user := client.user.Load(); user != nil {
				out = append(out, revalidationTarget{key: key, client: client, user: user})
			}
		}
	}
	return out
}

// checkTargets asks the access checker about each target, once per
// (identity, key), with at most revalidationWorkers checks in flight. A check
// that errors keeps the subscription. Safe off the Run goroutine: it reads
// only its arguments.
func (h *Hub) checkTargets(ctx context.Context, targets []revalidationTarget) []revocation {
	type question struct {
		identity string
		key      subKey
	}
	byQuestion := map[question][]revalidationTarget{}
	for _, t := range targets {
		q := question{t.user.KubernetesUsername + "\x00" + strings.Join(t.user.KubernetesGroups, "\x00"), t.key}
		byQuestion[q] = append(byQuestion[q], t)
	}

	var (
		mu  sync.Mutex
		out []revocation
		wg  sync.WaitGroup
		sem = make(chan struct{}, revalidationWorkers)
	)
	for _, group := range byQuestion {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			recoverutil.Safe(h.logger, "websocket rbac check", func() {
				if !h.stillAllowed(ctx, group[0]) {
					mu.Lock()
					for _, t := range group {
						out = append(out, revocation{key: t.key, client: t.client})
					}
					mu.Unlock()
				}
			})
		}()
	}
	wg.Wait()
	return out
}

// stillAllowed reports whether t's user may still list t's key. An error
// answers true: a failed check keeps the subscription.
func (h *Hub) stillAllowed(ctx context.Context, t revalidationTarget) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var allowed bool
	var err error
	// WebSocket fan-out is local-cluster only — informers don't run on
	// remote clusters. F#20 — pull the canonical local-cluster string
	// from k8s.LocalClusterID so this stays in lockstep with
	// counts.go and client.go cache keys.
	if apiGroup := crdAPIGroup(t.key.Kind); apiGroup != "" {
		allowed, err = h.accessChecker.CanAccessGroupResource(checkCtx, k8s.LocalClusterID,
			t.user.KubernetesUsername, t.user.KubernetesGroups, "list", apiGroup, t.key.Kind, t.key.Namespace)
	} else {
		allowed, err = h.accessChecker.CanAccess(checkCtx, k8s.LocalClusterID,
			t.user.KubernetesUsername, t.user.KubernetesGroups, "list", t.key.Kind, t.key.Namespace)
	}
	if err != nil {
		h.logger.Warn("RBAC revalidation failed, keeping subscription",
			"error", err, "user", t.client.username(),
			"kind", t.key.Kind, "namespace", t.key.Namespace)
		return true
	}
	return allowed
}

// applyRevocations removes each revoked key from its client and tells it.
// Called on the Run goroutine; a client gone since the snapshot holds no
// subscriptions and is skipped.
func (h *Hub) applyRevocations(rs []revocation) {
	for _, r := range rs {
		for subID, key := range h.clientSubs[r.client] {
			if key != r.key {
				continue
			}
			h.removeSub(r.client, subID)
			h.sendTo(r.client, OutgoingMessage{
				Type:    MsgTypeError,
				ID:      subID,
				Code:    403,
				Message: "subscription revoked: access denied",
			})
			h.logger.Info("subscription revoked by RBAC revalidation",
				"user", r.client.username(), "kind", r.key.Kind,
				"namespace", r.key.Namespace, "subID", subID)
		}
	}
}

// sendResync sends a resync_required message to a slow client, telling it to re-fetch via REST.
// If even this message cannot be buffered, the client is disconnected as a last resort.
func (h *Hub) sendResync(client *Client, subID, kind string) {
	msg := OutgoingMessage{
		Type:    MsgTypeResyncRequired,
		ID:      subID,
		Message: kind,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	if !client.enqueue(outboundFrame{head: data}) {
		// Client is completely stuck — disconnect
		h.removeClient(client)
		h.logger.Warn("client unresponsive after resync attempt, disconnected",
			"user", client.username())
	}
}

// removeClient removes a client from all subscriptions and closes its send channel.
func (h *Hub) removeClient(client *Client) {
	if !h.clients[client] {
		return
	}
	for _, key := range h.clientSubs[client] {
		subs := h.subscriptions[key]
		delete(subs, client)
		if len(subs) == 0 {
			delete(h.subscriptions, key)
		}
	}
	delete(h.clientSubs, client)
	delete(h.clients, client)
	h.clientCount.Add(-1)
	for _, flag := range client.invalid {
		flag.Store(true)
	}
	client.closeQueue()
}

// shutdown gracefully closes all client connections.
func (h *Hub) shutdown() {
	for client := range h.clients {
		h.removeClient(client)
	}
}

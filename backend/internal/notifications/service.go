package notifications

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/websocket"
)

const (
	dedupWindow     = 15 * time.Minute
	queueSize       = 1000
	semaphoreSize   = 20
	dispatchTimeout = 10 * time.Second
)

// httpClient is a dedicated client for outbound Slack/webhook dispatch.
// It has explicit timeouts and disables automatic redirects.
var httpClient = &http.Client{
	Timeout: dispatchTimeout,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		MaxIdleConns:        50,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout: 5 * time.Second,
		}).DialContext,
	},
}

// blockedHeaders are HTTP headers that custom webhook headers cannot override.
var blockedHeaders = map[string]bool{
	"host":              true,
	"authorization":     true,
	"cookie":            true,
	"x-signature-256":   true,
	"x-forwarded-for":   true,
	"x-forwarded-host":  true,
	"x-forwarded-proto": true,
	"content-type":      true,
	"user-agent":        true,
}

// EmailSender abstracts email sending so the service doesn't depend on *alerting.Notifier directly.
type EmailSender interface {
	QueueEmail(recipients []string, subject, htmlBody string) error
	SMTPConfigured() bool
}

// webhookPayload defines the external-facing payload for webhook dispatch.
// Excludes internal fields like ClusterID.
type webhookPayload struct {
	ID           string    `json:"id"`
	Source       Source    `json:"source"`
	Severity     Severity  `json:"severity"`
	Title        string    `json:"title"`
	Message      string    `json:"message"`
	ResourceKind string    `json:"resourceKind,omitempty"`
	ResourceNS   string    `json:"resourceNamespace,omitempty"`
	ResourceName string    `json:"resourceName,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// eventBroadcaster is the one hub operation the service uses. *websocket.Hub
// satisfies it; tests substitute a recorder so the exact broadcast a
// notification produces can be asserted rather than recomputed.
type eventBroadcaster interface {
	HandleEvent(eventType, kind, namespace, name string, obj any)
}

// NotificationService is the core notification center.
// It persists notifications, broadcasts via WebSocket, and dispatches to external channels.
type NotificationService struct {
	store       *Store
	hub         eventBroadcaster
	emailSender EmailSender
	// dispatchHook replaces channel dispatch; set only by tests.
	dispatchHook func(ctx context.Context, ch Channel, n Notification) error
	fcm          *FCMClient
	queue        chan Notification
	sem          chan struct{} // dispatch semaphore
	rules        []Rule
	channels     []Channel
	mu           sync.RWMutex
	logger       *slog.Logger
}

// NewService creates a notification service. fcm may be nil — when nil, the
// mobile-push dispatch arm logs a warning and returns "not configured" so
// non-mobile deployments boot without FCM credentials.
func NewService(store *Store, hub *websocket.Hub, emailSender EmailSender, fcm *FCMClient, logger *slog.Logger) *NotificationService {
	return &NotificationService{
		store:       store,
		hub:         hub,
		emailSender: normalizeEmailSender(emailSender),
		fcm:         fcm,
		queue:       make(chan Notification, queueSize),
		sem:         make(chan struct{}, semaphoreSize),
		logger:      logger,
	}
}

// normalizeEmailSender turns a typed-nil pointer stored in the EmailSender
// interface (e.g. a nil *alerting.Notifier) into a true nil interface. A typed
// nil is non-nil to `== nil`, so the guards in sendDigests/sendTestEmail would
// otherwise pass and call a method on a nil receiver.
func normalizeEmailSender(es EmailSender) EmailSender {
	if es == nil {
		return nil
	}
	if v := reflect.ValueOf(es); v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return es
}

// Start loads cached rules/channels and launches the dispatch and digest goroutines.
func (s *NotificationService) Start(ctx context.Context) {
	s.refreshCache(ctx)
	go recoverutil.Safe(s.logger, "notifications dispatcher", func() { s.runDispatcher(ctx) })
	go recoverutil.Safe(s.logger, "notifications digest", func() { s.runDigest(ctx) })
	go recoverutil.Safe(s.logger, "notifications retention", func() { s.runRetention(ctx) })
}

// RefreshCache reloads rules and channels from the database.
// Called on startup and after channel/rule CRUD.
func (s *NotificationService) RefreshCache(ctx context.Context) {
	s.refreshCache(ctx)
}

func (s *NotificationService) refreshCache(ctx context.Context) {
	rules, err := s.store.ListRules(ctx)
	if err != nil {
		s.logger.Error("failed to load notification rules", "error", err)
		return
	}
	channels, err := s.store.ListChannels(ctx)
	if err != nil {
		s.logger.Error("failed to load notification channels", "error", err)
		return
	}
	s.mu.Lock()
	s.rules = rules
	s.channels = channels
	s.mu.Unlock()
}

// Emit persists a notification, broadcasts via WebSocket, and enqueues for external dispatch.
// Safe to call from any goroutine. Non-blocking.
//
// Emit is the fire-and-forget path every existing emit site uses. It is
// EmitSync with the outcome discarded and the error logged; callers that
// must know whether the feed carries the notification use EmitSync.
func (s *NotificationService) Emit(ctx context.Context, n Notification) {
	if _, err := s.EmitSync(ctx, n); err != nil {
		s.logger.Error("emit notification", "error", err)
	}
}

// EmitSync is Emit with a reported outcome. It exists for callers holding a
// durable delivery intent (Release F backup assurance) that must decide
// whether to mark the intent delivered or retry: EmitPersisted, EmitDeduped
// and EmitSkipped all mean the in-app feed carries the notification
// (EmitResult.Delivered), EmitFailed with a non-nil error means nothing was
// written. The result is never EmitFailed with a nil error.
//
// A dedup lookup failure is logged and emission continues ("better to
// duplicate than to drop"), so a flaky dedup query yields EmitPersisted, not
// an error. A full dispatch queue drops only the external leg and still
// yields EmitPersisted: persisted is not dispatched.
func (s *NotificationService) EmitSync(ctx context.Context, n Notification) (EmitResult, error) {
	// A security alert (KTD12) is for its one reader. Every event is its own
	// row, so it skips the dedup window (two passkeys added within 15
	// minutes are two alerts), and it is never dispatched.
	if n.Source == SourceSecurity {
		if n.TargetUserID == "" {
			return EmitFailed, errors.New("security notification has no target user")
		}
		if err := s.persistAndBroadcast(ctx, n); err != nil {
			return EmitFailed, err
		}
		return EmitSkipped, nil
	}

	// Guard: skip audit-source to prevent circular audit → Emit → audit loop.
	// Audit notifications are persisted and broadcast but never externally dispatched.
	if n.Source == SourceAudit {
		if err := s.persistAndBroadcast(ctx, n); err != nil {
			return EmitFailed, err
		}
		return EmitSkipped, nil
	}

	// Dedup: suppress if same (source, kind, ns, name, title, cluster, UID)
	// within 15 min. See dedupExistsQuery for how '' and "local" fold, and
	// InsertDeduped for why concurrent emits of one identity persist once.
	id, inserted, err := s.store.InsertDeduped(ctx, n, dedupWindow)
	if errors.Is(err, errDedupUnavailable) {
		s.logger.Error("dedup check failed", "error", err)
		// Continue — better to duplicate than to drop
		id, err = s.store.InsertNotification(ctx, n)
		inserted = err == nil
	}
	if err != nil {
		return EmitFailed, fmt.Errorf("persist: %w", err)
	}
	if !inserted {
		return EmitDeduped, nil
	}
	s.broadcast(n, id)

	// Enqueue for external dispatch (non-blocking)
	select {
	case s.queue <- n:
	default:
		s.logger.Warn("notification dispatch queue full, dropping external dispatch",
			"source", n.Source, "title", n.Title)
	}
	return EmitPersisted, nil
}

// SecurityEvent is a change to a local account that its owner is told about
// in the app (passkey plan R20, KTD12).
type SecurityEvent string

const (
	// SecurityPasskeyAdded: the user added a passkey, or one was registered
	// for them through an enrollment link.
	SecurityPasskeyAdded SecurityEvent = "passkey_added"
	// SecurityPasskeyRemoved: the user removed one of their passkeys.
	SecurityPasskeyRemoved SecurityEvent = "passkey_removed"
	// SecurityPasskeyRemovedByAdmin: an administrator removed one.
	SecurityPasskeyRemovedByAdmin SecurityEvent = "passkey_removed_by_admin"
	// SecurityEnrollmentLinkUsed: an enrollment link for the account was
	// redeemed.
	SecurityEnrollmentLinkUsed SecurityEvent = "enrollment_link_used"
	// SecurityPasswordRemoved: the account's password was turned off, so it
	// signs in with a passkey only.
	SecurityPasswordRemoved SecurityEvent = "password_removed"
)

// securityAlertText is each event's fixed severity, title and message. The
// text names no other person or system: the alert is read by its target
// only, but it is also the record of what changed on the account.
var securityAlertText = map[SecurityEvent]struct {
	severity       Severity
	title, message string
}{
	SecurityPasskeyAdded: {SeverityWarning, "A passkey was added to your account",
		"If you did not add it, remove it from your account page and tell an administrator."},
	SecurityPasskeyRemoved: {SeverityWarning, "A passkey was removed from your account",
		"If you did not remove it, tell an administrator."},
	SecurityPasskeyRemovedByAdmin: {SeverityWarning, "An administrator removed a passkey from your account",
		"Ask an administrator if you do not know why."},
	SecurityEnrollmentLinkUsed: {SeverityWarning, "An enrollment link was used on your account",
		"A passkey was registered with a link an administrator issued. If it was not you, tell an administrator."},
	SecurityPasswordRemoved: {SeverityInfo, "Your password was turned off",
		"You now sign in with a passkey."},
}

// EmitSecurityAlert tells local user userID that event happened to their
// account (R20). passkeyName, when set, names the passkey concerned. Call it
// after the change has committed (KTD20): a failed alert is logged by the
// caller and never undoes the change. The alert is persisted for userID
// alone, never deduplicated and never dispatched; an empty userID is
// refused by EmitSync.
func (s *NotificationService) EmitSecurityAlert(ctx context.Context, userID string, event SecurityEvent, passkeyName string) error {
	text, ok := securityAlertText[event]
	if !ok {
		return fmt.Errorf("unknown security event %q", event)
	}
	message := text.message
	if passkeyName != "" {
		message = "Passkey: " + passkeyName + ". " + message
	}
	_, err := s.EmitSync(ctx, Notification{
		Source:       SourceSecurity,
		Severity:     text.severity,
		Title:        text.title,
		Message:      message,
		TargetUserID: userID,
	})
	return err
}

func (s *NotificationService) persistAndBroadcast(ctx context.Context, n Notification) error {
	id, err := s.store.InsertNotification(ctx, n)
	if err != nil {
		return fmt.Errorf("persist: %w", err)
	}
	s.broadcast(n, id)
	return nil
}

// broadcast announces the persisted row id to WebSocket subscribers. n is a
// copy, so the caller's (queued) notification keeps an empty ID.
func (s *NotificationService) broadcast(n Notification, id string) {
	n.ID = id
	s.hub.HandleEvent("ADDED", "notifications", "", n.ID, broadcastPayload(n))
}

// broadcastPayload is the WebSocket payload for a persisted notification:
// only id, source, severity and title. No resource fields, so an
// unauthorized WS subscriber learns nothing about namespaces; clients fetch
// full details via REST, which enforces RBAC. Kept as a pure function so the
// exact bytes can be pinned by test.
//
// A Rubrik row's payload is the id alone (KTD11). The hub sends every frame
// to every subscriber, while KTD11 limits a Rubrik row in the feed to admins
// and holders of its namespace's Rubrik read grant, so even the fixed title
// and severity would tell everyone else that a backup event happened. The id
// carries nothing; the frame only tells clients to refetch, and the feed's
// Rubrik filter decides what they get back. A security row's payload is the
// id alone for the same reason: the feed shows it to one user (KTD12), and
// its title would tell everyone else that someone's account changed. A Helm
// row's payload is the id alone too: its title names a release, and the feed
// shows it only to those who can read that release's namespace.
func broadcastPayload(n Notification) json.RawMessage {
	if n.Source == SourceRubrik || n.Source == SourceSecurity || n.Source == SourceHelm {
		refresh, _ := json.Marshal(map[string]any{"id": n.ID})
		return json.RawMessage(refresh)
	}
	stripped := map[string]any{
		"id":       n.ID,
		"source":   n.Source,
		"severity": n.Severity,
		"title":    n.Title,
	}
	strippedJSON, _ := json.Marshal(stripped)
	return json.RawMessage(strippedJSON)
}

// --- Dispatch goroutine ---

func (s *NotificationService) runDispatcher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-s.queue:
			recoverutil.Tick(ctx, s.logger, "notifications dispatch", func(ctx context.Context) {
				s.dispatchToChannels(ctx, n)
			})
		}
	}
}

func (s *NotificationService) dispatchToChannels(ctx context.Context, n Notification) {
	s.mu.RLock()
	rules := s.rules
	channels := s.channels
	s.mu.RUnlock()

	channelMap := make(map[string]Channel, len(channels))
	for _, ch := range channels {
		channelMap[ch.ID] = ch
	}

	for _, rule := range rules {
		if !rule.Enabled || !ruleMatches(rule, n) {
			continue
		}
		ch, ok := channelMap[rule.ChannelID]
		if !ok || ch.Type == ChannelEmail {
			continue // email is digest-only
		}

		// Acquire semaphore with ctx guard to prevent goroutine hang on shutdown
		select {
		case s.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func(ch Channel, n Notification) {
			// The semaphore release stays OUTSIDE the recovered closure so a
			// panicking send still frees its slot.
			defer func() { <-s.sem }()
			// This goroutine is outside chi's recovery and outside the Tick
			// around dispatchToChannels, so it needs its own recovery.
			recoverutil.Safe(s.logger, "notifications channel dispatch", func() {
				dctx, cancel := context.WithTimeout(context.Background(), dispatchTimeout)
				defer cancel()
				if err := s.dispatch(dctx, ch, n); err != nil {
					s.logger.Error("dispatch failed",
						"channel", ch.Name, "type", ch.Type, "error", err)
					_ = s.store.UpdateChannelError(dctx, ch.ID, err.Error())
				}
			})
		}(ch, n)
	}
}

func ruleMatches(rule Rule, n Notification) bool {
	if len(rule.SourceFilter) > 0 && !slices.Contains(rule.SourceFilter, n.Source) {
		return false
	}
	if len(rule.SeverityFilter) > 0 && !slices.Contains(rule.SeverityFilter, n.Severity) {
		return false
	}
	return true
}

// --- Channel dispatch (switch, no interface) ---

func (s *NotificationService) dispatch(ctx context.Context, ch Channel, n Notification) error {
	// Emit never queues a security alert; refusing here as well keeps any
	// future path from sending one to a channel (KTD12).
	if n.Source == SourceSecurity {
		return errors.New("security notifications are never sent to channels")
	}
	// Every external leg below honours the flag, so forcing it here covers
	// Slack, webhook and mobile push for each suppressed source (R26).
	if suppressResourceFieldsBySource[n.Source] {
		n.SuppressResourceFields = true
	}
	if s.dispatchHook != nil {
		return s.dispatchHook(ctx, ch, n)
	}
	switch ch.Type {
	case ChannelSlack:
		return s.sendSlack(ctx, ch, n)
	case ChannelWebhook:
		return s.sendWebhook(ctx, ch, n)
	case ChannelMobilePush:
		return s.sendMobilePush(ctx, ch, n)
	default:
		return fmt.Errorf("unsupported channel type: %s", ch.Type)
	}
}

// TestChannel sends a test notification to a channel.
func (s *NotificationService) TestChannel(ctx context.Context, ch Channel) error {
	test := Notification{
		Source:   SourceCluster,
		Severity: SeverityInfo,
		Title:    "Test notification from k8sCenter",
		Message:  "This is a test notification to verify channel connectivity.",
	}
	switch ch.Type {
	case ChannelSlack:
		return s.sendSlack(ctx, ch, test)
	case ChannelWebhook:
		return s.sendWebhook(ctx, ch, test)
	case ChannelEmail:
		return s.sendTestEmail(ch)
	case ChannelMobilePush:
		return s.sendMobilePush(ctx, ch, test)
	default:
		return fmt.Errorf("unsupported channel type: %s", ch.Type)
	}
}

// --- Slack dispatch ---

func (s *NotificationService) sendSlack(ctx context.Context, ch Channel, n Notification) error {
	webhookURL, _ := ch.Config["webhookUrl"].(string)
	if webhookURL == "" {
		return fmt.Errorf("slack channel %q has no webhookUrl configured", ch.Name)
	}

	color := severityColor(n.Severity)
	// Suppress resource fields when the source has flagged the event as
	// cross-tenant-sensitive (ESO). Slack channels don't honor in-app RBAC,
	// so leaking namespace/name to a shared channel would defeat the
	// RBAC-generic title.
	contextLine := fmt.Sprintf("*Severity:* %s %s\n*Source:* %s", color, n.Severity, n.Source)
	if !n.SuppressResourceFields {
		contextLine += fmt.Sprintf("\n*Resource:* %s/%s/%s", n.ResourceKind, n.ResourceNS, n.ResourceName)
	}
	payload := map[string]any{
		"text": fmt.Sprintf("[%s] %s", n.Severity, n.Title),
		"blocks": []map[string]any{
			{"type": "header", "text": map[string]string{"type": "plain_text", "text": n.Title}},
			{"type": "section", "text": map[string]string{
				"type": "mrkdwn",
				"text": contextLine,
			}},
		},
	}
	if n.Message != "" {
		blocks := payload["blocks"].([]map[string]any)
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]string{"type": "mrkdwn", "text": n.Message},
		})
		payload["blocks"] = blocks
	}

	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, "POST", webhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create slack request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("slack request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("slack error %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

func severityColor(sev Severity) string {
	switch sev {
	case SeverityCritical:
		return ":red_circle:"
	case SeverityWarning:
		return ":large_orange_circle:"
	default:
		return ":large_blue_circle:"
	}
}

// --- Webhook dispatch ---

func (s *NotificationService) sendWebhook(ctx context.Context, ch Channel, n Notification) error {
	url, _ := ch.Config["url"].(string)
	if url == "" {
		return fmt.Errorf("webhook channel %q has no url configured", ch.Name)
	}

	// Build external-facing payload (excludes ClusterID and other internal fields).
	// SuppressResourceFields strips namespace/name for cross-tenant-sensitive
	// events; the omitempty JSON tags drop them from the wire payload.
	wp := webhookPayload{
		ID:           n.ID,
		Source:       n.Source,
		Severity:     n.Severity,
		Title:        n.Title,
		Message:      n.Message,
		ResourceKind: n.ResourceKind,
		CreatedAt:    n.CreatedAt,
	}
	if !n.SuppressResourceFields {
		wp.ResourceNS = n.ResourceNS
		wp.ResourceName = n.ResourceName
	}
	payload, _ := json.Marshal(wp)

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "k8sCenter-Webhook/1.0")

	// HMAC-SHA256 signature if secret is configured
	if secret, _ := ch.Config["secret"].(string); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		req.Header.Set("X-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	// Custom headers — blocklist prevents overriding security-sensitive headers
	if headers, ok := ch.Config["headers"].(map[string]any); ok {
		for k, v := range headers {
			if blockedHeaders[strings.ToLower(k)] {
				continue
			}
			if sv, ok := v.(string); ok {
				req.Header.Set(k, sv)
			}
		}
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("webhook request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("webhook error %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// --- Email digest ---

func (s *NotificationService) sendTestEmail(ch Channel) error {
	if s.emailSender == nil || !s.emailSender.SMTPConfigured() {
		return fmt.Errorf("SMTP not configured")
	}
	recipients := channelRecipients(ch)
	if len(recipients) == 0 {
		return fmt.Errorf("email channel %q has no recipients", ch.Name)
	}
	return s.emailSender.QueueEmail(recipients, "[k8sCenter] Test Notification", "<p>This is a test notification from k8sCenter.</p>")
}

func (s *NotificationService) runDigest(ctx context.Context) {
	for {
		next := nextDigestTime(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
			s.safeSendDigests(ctx)
		}
	}
}

// safeSendDigests runs one digest pass with panic recovery so a bad iteration
// is logged and the loop survives to the next 08:00 UTC.
func (s *NotificationService) safeSendDigests(ctx context.Context) {
	recoverutil.Tick(ctx, s.logger, "notifications digest", s.sendDigests)
}

func nextDigestTime(now time.Time) time.Time {
	// Next 08:00 UTC
	t := time.Date(now.Year(), now.Month(), now.Day(), 8, 0, 0, 0, time.UTC)
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t
}

type digestFilters struct {
	sources, severities []string
}

// Preserve rule order, duplicate filters, and the existing unfiltered
// behavior of a channel with no enabled rules. Never share delivery state.
func groupDigestFilters(channels []Channel, rules []Rule) map[string]digestFilters {
	filters := make(map[string]digestFilters, len(channels))
	for i := range channels {
		if channels[i].Type == ChannelEmail {
			filters[channels[i].ID] = digestFilters{}
		}
	}
	for i := range rules {
		r := &rules[i]
		if !r.Enabled {
			continue
		}
		f, ok := filters[r.ChannelID]
		if !ok {
			continue
		}
		for _, src := range r.SourceFilter {
			f.sources = append(f.sources, string(src))
		}
		for _, sev := range r.SeverityFilter {
			f.severities = append(f.severities, string(sev))
		}
		filters[r.ChannelID] = f
	}
	return filters
}

func (s *NotificationService) sendDigests(ctx context.Context) {
	if s.emailSender == nil || !s.emailSender.SMTPConfigured() {
		return
	}

	s.mu.RLock()
	channels := s.channels
	rules := s.rules
	s.mu.RUnlock()

	filters := groupDigestFilters(channels, rules)
	for _, ch := range channels {
		if ch.Type != ChannelEmail {
			continue
		}

		recipients := channelRecipients(ch)
		if len(recipients) == 0 {
			continue
		}

		since := time.Now().Add(-24 * time.Hour) // default: last 24h
		if ch.LastSentAt != nil {
			since = *ch.LastSentAt
		}

		f := filters[ch.ID]
		notifications, err := s.store.NotificationsSince(ctx, since, nil, f.sources, f.severities)
		if err != nil {
			s.logger.Error("digest query failed", "channel", ch.Name, "error", err)
			continue
		}

		if len(notifications) == 0 {
			continue
		}
		// Newest first (ORDER BY created_at DESC): the cursor moves here, and
		// only once the email is queued, so a failed send is retried.
		newest := notifications[0].CreatedAt

		// Strip resource identity from sources flagged for cross-tenant
		// suppression (currently ESO). SuppressResourceFields on the runtime
		// Notification struct is json:"-" and not persisted, so the rows
		// returned by NotificationsSince above don't carry the flag —
		// applying it source-side is the simplest cross-tenant defense for
		// the email path. Slack and webhook dispatch already strip these
		// fields at send time via the in-flight flag; email digests need
		// the same treatment one layer earlier in the pipeline.
		sanitizeForEmailDigest(notifications)

		htmlBody, err := renderDigestEmail(notifications)
		if err != nil {
			s.logger.Error("render digest", "channel", ch.Name, "error", err)
			continue
		}

		subject := fmt.Sprintf("k8sCenter Notification Digest — %s — %d notifications",
			time.Now().UTC().Format("Jan 2, 2006"), len(notifications))

		if err := s.emailSender.QueueEmail(recipients, subject, htmlBody); err != nil {
			s.logger.Error("queue digest email", "channel", ch.Name, "error", err)
			_ = s.store.UpdateChannelError(ctx, ch.ID, err.Error())
			continue
		}
		if err := s.store.UpdateChannelLastSent(ctx, ch.ID, newest); err != nil {
			s.logger.Error("update last_sent_at", "channel", ch.Name, "error", err)
		}
	}
	// Reload the channels so the next digest starts from the last_sent_at
	// just written; the cached copy otherwise kept the old one and every
	// digest resent everything since it.
	s.refreshCache(ctx)
}

// suppressResourceFieldsBySource lists sources whose notifications must have
// their resource_kind / resource_ns / resource_name stripped before reaching
// any external dispatch channel (Slack, webhook, email). These sources emit
// cross-tenant events that the in-app feed RBAC-filters by namespace; shared
// external channels do not honor that scope and would otherwise leak tenant
// resource identity.
//
// dispatch forces SuppressResourceFields on for these sources, so Slack,
// webhook and mobile push strip the fields whether or not the emitter set
// the flag. The email digest reads this list directly because
// SuppressResourceFields is not persisted (json:"-").
var suppressResourceFieldsBySource = map[Source]bool{
	SourceExternalSecrets: true,
	// Release F: backup-assurance exceptions are collected with the platform
	// ServiceAccount and cover namespaces the digest recipient may not read.
	// This entry covers the email digest only; a Velero emitter that sets
	// resource fields must also set SuppressResourceFields: true so Slack,
	// webhook and mobile push strip them at send time (see the rule above).
	// The pre-existing velero.Handler.afterWrite notification carries no
	// resource fields, so for it this entry is a no-op (pinned by
	// TestSanitizeForEmailDigest_ExistingVeleroCacheNotificationUnaffected).
	SourceVelero: true,
	// Rubrik (R26): the feed shows a Rubrik row only to holders of its
	// namespace's Rubrik read grant, and no external channel can honour that.
	SourceRubrik: true,
}

// sanitizeForEmailDigest mutates the slice in place, zeroing resource
// identity fields for any notification whose Source is configured for
// cross-tenant suppression. Applied just before template rendering.
func sanitizeForEmailDigest(ns []Notification) {
	for i := range ns {
		if suppressResourceFieldsBySource[ns[i].Source] {
			ns[i].ResourceKind = ""
			ns[i].ResourceNS = ""
			ns[i].ResourceName = ""
			ns[i].ResourceUID = ""
		}
	}
}

func channelRecipients(ch Channel) []string {
	raw, ok := ch.Config["recipients"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	default:
		return nil
	}
}

var digestTemplate = template.Must(template.New("digest").Funcs(template.FuncMap{
	"severityEmoji": func(sev Severity) string {
		switch sev {
		case SeverityCritical:
			return "🔴"
		case SeverityWarning:
			return "🟡"
		default:
			return "🔵"
		}
	},
}).Parse(`<!DOCTYPE html>
<html><body>
<table width="600" style="margin:0 auto;font-family:sans-serif;border-collapse:collapse;">
  <tr><td style="background:#1a1b26;color:#c0caf5;padding:20px;">
    <h2 style="margin:0;">k8sCenter — Notification Digest</h2>
    <p style="margin:8px 0 0;">{{len .}} notifications since last digest</p>
  </td></tr>
  {{range .}}
  <tr><td style="padding:12px;border-bottom:1px solid #333;">
    <strong>{{severityEmoji .Severity}} {{.Title}}</strong><br>
    <span style="color:#888;font-size:13px;">{{.Source}} · {{.ResourceKind}}/{{.ResourceNS}}/{{.ResourceName}} · {{.CreatedAt.Format "Jan 2, 15:04 UTC"}}</span>
    {{if .Message}}<br><span style="font-size:13px;">{{.Message}}</span>{{end}}
  </td></tr>
  {{end}}
  <tr><td style="padding:16px;text-align:center;font-size:13px;color:#888;">
    All times UTC · <a href="#" style="color:#7aa2f7;">Open k8sCenter</a>
  </td></tr>
</table>
</body></html>`))

func renderDigestEmail(notifications []Notification) (string, error) {
	var buf bytes.Buffer
	if err := digestTemplate.Execute(&buf, notifications); err != nil {
		return "", fmt.Errorf("render digest template: %w", err)
	}
	return buf.String(), nil
}

// --- Retention ---

// runRetention prunes once at start, then daily: pods restart on every
// deploy, so a prune that only ran 24h after start never ran.
func (s *NotificationService) runRetention(ctx context.Context) {
	prune := func(ctx context.Context) {
		count, err := s.store.PruneOlderThan(ctx, 90*24*time.Hour)
		if err != nil {
			s.logger.Error("prune notifications", "error", err)
		} else if count > 0 {
			s.logger.Info("pruned old notifications", "count", count)
		}
	}
	recoverutil.Tick(ctx, s.logger, "notifications retention prune", prune)
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recoverutil.Tick(ctx, s.logger, "notifications retention prune", prune)
		}
	}
}

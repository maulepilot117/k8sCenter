package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubecenter/kubecenter/internal/seek"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// maxRequestBody limits JSON request body size to 64KB.
const maxRequestBody = 64 * 1024

// Handler handles HTTP requests for the notification center.
// The handler accesses the store directly via h.Service.store because both
// handler and service are in the same package. The service layer owns Emit,
// dispatch, and caching logic; the handler owns HTTP concerns and RBAC.
type Handler struct {
	Service     *NotificationService
	RBACChecker *auth.RBACChecker
	// Namespaces lists the local cluster's namespaces (the informer cache),
	// which the RBAC summary narrows to a non-admin's feed scope.
	Namespaces corev1listers.NamespaceLister
	// Rubrik decides which namespaces' Rubrik rows a non-admin may see
	// (KTD11). Without it, Rubrik rows are admin-only.
	Rubrik RubrikVisibility
	// Helm decides which namespaces' Helm rows a non-admin may see. Without
	// it, Helm rows are admin-only.
	Helm        HelmVisibility
	AuditLogger audit.Logger
	Logger      *slog.Logger
}

// RubrikVisibility is the Rubrik package's answer to which namespaces'
// Rubrik rows a user may see (KTD11). It is defined here so this package
// does not import the Rubrik one.
//
// AllowedNamespaces returns which of candidates user may see on clusterID,
// each with the creation time of the namespace that exists now. admin is
// true for a user who sees every row. One failed check fails the whole
// answer.
type RubrikVisibility interface {
	AllowedNamespaces(ctx context.Context, user *auth.User, clusterID string, candidates []string) (allowed map[string]time.Time, admin bool, err error)
}

// HelmVisibility is the Helm package's answer to which local namespaces'
// Helm rows a user may see: those where they can list Secrets, as the
// release list requires. Defined here so this package does not import helm.
// admin is true for a user who sees every row; one failed check fails the
// whole answer.
type HelmVisibility interface {
	SecretNamespaces(ctx context.Context, user *auth.User, candidates []string) (allowed []string, admin bool, err error)
}

// --- Feed endpoints (all authenticated users) ---

// HandleList returns paginated, RBAC-filtered notifications for the current user.
func (h *Handler) HandleList(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	namespaces, all, err := h.accessibleNamespaces(r, user)
	if err != nil {
		h.Logger.Error("notification feed RBAC scope failed", "user", user.KubernetesUsername, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to check RBAC", "")
		return
	}

	opts := ListOpts{
		UserID:        user.KubernetesUsername,
		Namespaces:    namespaces,
		AllNamespaces: all,
		Rubrik:        h.rubrikScope(r, user),
		Helm:          h.helmScope(r, user),
		SecurityUser:  securityUser(user),
		Source:        Source(r.URL.Query().Get("source")),
		Severity:      Severity(r.URL.Query().Get("severity")),
		ReadFilter:    r.URL.Query().Get("read"),
	}
	if limit := r.URL.Query().Get("limit"); limit != "" {
		if v, err := strconv.Atoi(limit); err == nil {
			opts.Limit = v
		}
	}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		if v, err := strconv.Atoi(offset); err == nil {
			opts.Offset = v
		}
	}
	if since := r.URL.Query().Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			opts.Since = t
		}
	}
	if until := r.URL.Query().Get("until"); until != "" {
		if t, err := time.Parse(time.RFC3339, until); err == nil {
			opts.Until = t
		}
	}

	if q := r.URL.Query(); q.Has("cursor") {
		page, err := seek.Parse(q.Get("cursor"), true)
		if err != nil || q.Has("offset") || len(q["cursor"]) != 1 {
			httputil.WriteError(w, 400, "invalid notification cursor", "")
			return
		}
		opts.Cursor = page
	}
	notifications, total, err := h.Service.store.ListNotifications(r.Context(), opts)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list notifications", "")
		return
	}

	metadata := map[string]any{"total": total}
	if opts.Cursor != nil {
		metadata = map[string]any{"continue": opts.Cursor.Next}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"data":     notifications,
		"metadata": metadata,
	})
}

// securityUser is the local user id whose security alerts the caller sees
// (KTD12): their own, and only for a local account. OIDC and LDAP callers
// have no local user row, so they see none.
func securityUser(user *auth.User) string {
	if user.Provider != "local" {
		return ""
	}
	return user.ID
}

// HandleUnreadCount returns the unread notification count for the current user.
func (h *Handler) HandleUnreadCount(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	namespaces, all, err := h.accessibleNamespaces(r, user)
	if err != nil {
		h.Logger.Error("notification unread RBAC scope failed", "user", user.KubernetesUsername, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to check RBAC", "")
		return
	}

	scope := FeedScope{Namespaces: namespaces, AllNamespaces: all, Rubrik: h.rubrikScope(r, user), Helm: h.helmScope(r, user), SecurityUser: securityUser(user)}
	count, err := h.Service.store.UnreadCount(r.Context(), user.KubernetesUsername, scope)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to count unread", "")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"data": map[string]int{"count": count},
	})
}

// HandleMarkRead marks a single notification as read.
func (h *Handler) HandleMarkRead(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		httputil.WriteError(w, http.StatusBadRequest, "notification id required", "")
		return
	}

	if err := h.Service.store.MarkRead(r.Context(), user.KubernetesUsername, id, h.rubrikScope(r, user), h.helmScope(r, user), securityUser(user)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to mark read", "")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleMarkAllRead marks all notifications as read for the current user.
func (h *Handler) HandleMarkAllRead(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	if err := h.Service.store.MarkAllRead(r.Context(), user.KubernetesUsername, h.rubrikScope(r, user), h.helmScope(r, user), securityUser(user)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to mark all read", "")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// --- Channel management (admin only) ---

// HandleListChannels returns all notification channels with masked config.
func (h *Handler) HandleListChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := h.Service.store.ListChannels(r.Context())
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list channels", "")
		return
	}

	for i := range channels {
		channels[i].Config = maskConfig(channels[i].Config)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{"data": channels})
}

// HandleCreateChannel creates a new notification channel.
func (h *Handler) HandleCreateChannel(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	var ch Channel
	if err := decodeJSON(r, &ch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	if ch.Name == "" || ch.Type == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name and type are required", "")
		return
	}
	if !isValidChannelType(ch.Type) {
		httputil.WriteError(w, http.StatusBadRequest, "type must be slack, email, or webhook", "")
		return
	}
	if err := validateChannelURLs(ch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error(), "")
		return
	}

	ch.CreatedBy = user.KubernetesUsername
	id, err := h.Service.store.CreateChannel(r.Context(), ch)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create channel", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionCreate, "notification-channel", ch.Name)

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": id}})
}

// HandleUpdateChannel updates a notification channel.
func (h *Handler) HandleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")

	// Fetch existing channel to validate URL against its type (not the request body type)
	existing, err := h.Service.store.GetChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "channel not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get channel", "")
		return
	}

	var ch Channel
	if err := decodeJSON(r, &ch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	// Use existing type for SSRF validation if not provided in request
	if ch.Type == "" {
		ch.Type = existing.Type
	}
	if err := validateChannelURLs(ch); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error(), "")
		return
	}

	ch.ID = id
	ch.UpdatedBy = user.KubernetesUsername
	if err := h.Service.store.UpdateChannel(r.Context(), ch); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "channel not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update channel", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionUpdate, "notification-channel", ch.Name)

	w.WriteHeader(http.StatusNoContent)
}

// HandleDeleteChannel deletes a notification channel (cascades to rules).
func (h *Handler) HandleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	if err := h.Service.store.DeleteChannel(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "channel not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete channel", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionDelete, "notification-channel", id)

	w.WriteHeader(http.StatusNoContent)
}

// HandleTestChannel sends a test notification to a channel.
func (h *Handler) HandleTestChannel(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	ch, err := h.Service.store.GetChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "channel not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to get channel", "")
		return
	}

	if err := h.Service.TestChannel(r.Context(), ch); err != nil {
		h.Logger.Error("channel test failed", "channel", ch.Name, "type", ch.Type, "error", err)
		httputil.WriteError(w, http.StatusBadGateway, "channel test failed", "")
		return
	}

	h.auditLog(r, user, audit.ActionUpdate, "notification-channel-test", ch.Name)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"status": "ok"}})
}

// --- Rule management (admin only) ---

// HandleListRules returns all notification routing rules.
func (h *Handler) HandleListRules(w http.ResponseWriter, r *http.Request) {
	rules, err := h.Service.store.ListRules(r.Context())
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list rules", "")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{"data": rules})
}

// validateRuleFilters checks that every Source in rule.SourceFilter and
// every Severity in rule.SeverityFilter is a known enum value. Returns an
// empty string when valid, or a 400-suitable error message naming the bad
// value. nc_rules.source_filter is TEXT[] with no DB-level CHECK, so this
// application-layer guard is the only barrier — without it, a typo'd
// source string persists silently and matches no notification at dispatch
// time, leaving the rule a no-op.
func validateRuleFilters(rule Rule) string {
	for _, src := range rule.SourceFilter {
		if !src.Valid() {
			return "unknown source in sourceFilter: " + string(src)
		}
		if !src.Dispatchable() {
			return "source " + string(src) + " is never sent to channels"
		}
	}
	for _, sev := range rule.SeverityFilter {
		if !sev.Valid() {
			return "unknown severity in severityFilter: " + string(sev)
		}
	}
	return ""
}

// HandleCreateRule creates a new notification routing rule.
func (h *Handler) HandleCreateRule(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	var rule Rule
	if err := decodeJSON(r, &rule); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	if rule.Name == "" || rule.ChannelID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name and channelId are required", "")
		return
	}
	if msg := validateRuleFilters(rule); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg, "")
		return
	}

	rule.CreatedBy = user.KubernetesUsername
	id, err := h.Service.store.CreateRule(r.Context(), rule)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create rule", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionCreate, "notification-rule", rule.Name)

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": id}})
}

// HandleUpdateRule updates a notification routing rule.
func (h *Handler) HandleUpdateRule(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	var rule Rule
	if err := decodeJSON(r, &rule); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}
	if msg := validateRuleFilters(rule); msg != "" {
		httputil.WriteError(w, http.StatusBadRequest, msg, "")
		return
	}

	rule.ID = id
	rule.UpdatedBy = user.KubernetesUsername
	if err := h.Service.store.UpdateRule(r.Context(), rule); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "rule not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to update rule", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionUpdate, "notification-rule", rule.Name)

	w.WriteHeader(http.StatusNoContent)
}

// HandleDeleteRule deletes a notification routing rule.
func (h *Handler) HandleDeleteRule(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	if err := h.Service.store.DeleteRule(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "rule not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to delete rule", "")
		return
	}

	h.Service.RefreshCache(r.Context())
	h.auditLog(r, user, audit.ActionDelete, "notification-rule", id)

	w.WriteHeader(http.StatusNoContent)
}

// --- Helpers ---

// decodeJSON decodes a JSON request body with a 64KB size limit.
func decodeJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, maxRequestBody)
	return json.NewDecoder(r.Body).Decode(v)
}

// isValidChannelType checks if the channel type is one of the known types.
func isValidChannelType(t ChannelType) bool {
	return t == ChannelSlack || t == ChannelEmail || t == ChannelWebhook || t == ChannelMobilePush
}

// --- Mobile push device endpoints ---

// HandleRegisterDevice upserts a mobile push device for the calling user.
// Body: {"deviceToken": "<fcm token>", "platform": "ios" | "android"}.
// Re-registering the same token bumps last_seen_at without creating a row.
func (h *Handler) HandleRegisterDevice(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	var body struct {
		DeviceToken string `json:"deviceToken"`
		Platform    string `json:"platform"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}
	if body.DeviceToken == "" {
		httputil.WriteError(w, http.StatusBadRequest, "deviceToken required", "")
		return
	}
	if body.Platform != "ios" && body.Platform != "android" {
		httputil.WriteError(w, http.StatusBadRequest, "platform must be ios or android", "")
		return
	}
	// Cap token length defensively — FCM tokens are <300 chars; APNS <200.
	if len(body.DeviceToken) > 4096 {
		httputil.WriteError(w, http.StatusBadRequest, "deviceToken too long", "")
		return
	}

	d, err := h.Service.store.RegisterDevice(r.Context(), user.KubernetesUsername, body.DeviceToken, body.Platform)
	if err != nil {
		h.Logger.Error("register device failed", "user", user.KubernetesUsername, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to register device", "")
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"data": d})
}

// HandleUnregisterDevice deletes a device by id. Scoped to the calling user.
func (h *Handler) HandleUnregisterDevice(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	id := chi.URLParam(r, "id")
	if err := h.Service.store.UnregisterDevice(r.Context(), user.KubernetesUsername, id); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, "device not found", "")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "failed to unregister device", "")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleListDevices returns all devices for the calling user.
func (h *Handler) HandleListDevices(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized", "")
		return
	}

	devices, err := h.Service.store.ListDevicesForUser(r.Context(), user.KubernetesUsername)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list devices", "")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"data": devices})
}

// accessibleNamespaces returns the feed scope for user (auth.ReadableNamespaces).
func (h *Handler) accessibleNamespaces(r *http.Request, user *auth.User) (namespaces []string, all bool, err error) {
	return auth.ReadableNamespaces(r.Context(), h.RBACChecker, h.Namespaces, user)
}

// rubrikScope returns the Rubrik rows user may see in the feed (KTD11). It
// never fails: when the scope cannot be computed, Rubrik rows are hidden
// and the rest of the feed is still served.
func (h *Handler) rubrikScope(r *http.Request, user *auth.User) RubrikScope {
	return h.rubrikScopeFrom(r.Context(), user, h.Service.store.RubrikFeedNamespaces)
}

// rubrikScopeFrom is rubrikScope with the candidate namespaces taken from
// candidates. Admins see every Rubrik row. Anyone else sees the local
// cluster's rows in the candidates the provider allows, from each
// namespace's creation time on. Without a provider, or when candidates or
// the provider fail, the scope is the zero value, which admits no Rubrik
// row.
func (h *Handler) rubrikScopeFrom(ctx context.Context, user *auth.User, candidates func(context.Context) ([]string, error)) RubrikScope {
	if auth.IsAdmin(user) {
		return RubrikScope{All: true}
	}
	if !providerSet(h.Rubrik) {
		return RubrikScope{}
	}
	names, err := candidates(ctx)
	if err != nil {
		h.Logger.Warn("rubrik feed namespaces failed; hiding Rubrik rows", "user", user.KubernetesUsername, "error", err)
		return RubrikScope{}
	}
	if len(names) == 0 {
		return RubrikScope{}
	}
	allowed, admin, err := h.Rubrik.AllowedNamespaces(ctx, user, k8s.LocalClusterID, names)
	if err != nil {
		h.Logger.Warn("rubrik feed visibility failed; hiding Rubrik rows", "user", user.KubernetesUsername, "error", err)
		return RubrikScope{}
	}
	// The admin check above already ran on the same rule. A provider that
	// calls a non-admin an admin is out of step with it, and fails closed
	// rather than widening the feed.
	if admin {
		return RubrikScope{}
	}
	scope := RubrikScope{Namespaces: make([]RubrikNamespace, 0, len(allowed))}
	for name, since := range allowed {
		scope.Namespaces = append(scope.Namespaces, RubrikNamespace{Name: name, Since: since})
	}
	slices.SortFunc(scope.Namespaces, func(a, b RubrikNamespace) int { return strings.Compare(a.Name, b.Name) })
	return scope
}

// helmScope returns the Helm rows user may see in the feed. Like rubrikScope
// it never fails: when the scope cannot be computed, Helm rows are hidden.
func (h *Handler) helmScope(r *http.Request, user *auth.User) HelmScope {
	return h.helmScopeFrom(r.Context(), user, h.Service.store.HelmFeedNamespaces)
}

// helmScopeFrom is helmScope with the candidate namespaces taken from
// candidates. Admins see every Helm row; anyone else sees the local
// cluster's rows in the candidates where the provider says they can list
// Secrets. Without a provider, or when candidates or the provider fail, or
// the provider calls a non-admin an admin, no Helm row is admitted.
func (h *Handler) helmScopeFrom(ctx context.Context, user *auth.User, candidates func(context.Context) ([]string, error)) HelmScope {
	if auth.IsAdmin(user) {
		return HelmScope{All: true}
	}
	if !providerSet(h.Helm) {
		return HelmScope{}
	}
	names, err := candidates(ctx)
	if err != nil {
		h.Logger.Warn("helm feed namespaces failed; hiding Helm rows", "user", user.KubernetesUsername, "error", err)
		return HelmScope{}
	}
	if len(names) == 0 {
		return HelmScope{}
	}
	allowed, admin, err := h.Helm.SecretNamespaces(ctx, user, names)
	if err != nil {
		h.Logger.Warn("helm feed visibility failed; hiding Helm rows", "user", user.KubernetesUsername, "error", err)
		return HelmScope{}
	}
	if admin {
		return HelmScope{}
	}
	return HelmScope{Namespaces: allowed}
}

// providerSet reports whether p is a usable provider. An interface
// holding a nil pointer is not nil, and calling it would panic.
func providerSet(p any) bool {
	if p == nil {
		return false
	}
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return !v.IsNil()
	}
	return true
}

// validateChannelURLs validates webhook/Slack URLs against the SSRF blocklist.
// Requires URL to be non-empty for Slack and Webhook channel types.
func validateChannelURLs(ch Channel) error {
	switch ch.Type {
	case ChannelSlack:
		url, _ := ch.Config["webhookUrl"].(string)
		if url == "" {
			return fmt.Errorf("Slack channel requires a webhookUrl")
		}
		if err := k8s.ValidateRemoteURL(url); err != nil {
			return fmt.Errorf("invalid Slack webhook URL: %w", err)
		}
	case ChannelWebhook:
		url, _ := ch.Config["url"].(string)
		if url == "" {
			return fmt.Errorf("Webhook channel requires a url")
		}
		if err := k8s.ValidateRemoteURL(url); err != nil {
			return fmt.Errorf("invalid webhook URL: %w", err)
		}
	}
	return nil
}

// sensitiveKeys are config key patterns that should be masked in API responses.
var sensitiveKeys = []string{"url", "secret", "password", "token", "key", "authorization"}

// maskConfig replaces sensitive values with "****" for API responses.
// Nested maps (like headers) are deep-masked.
func maskConfig(cfg ChannelConfig) ChannelConfig {
	masked := make(ChannelConfig, len(cfg))
	for k, v := range cfg {
		if isSensitiveKey(k) {
			switch val := v.(type) {
			case string:
				if len(val) > 4 {
					masked[k] = "****" + val[len(val)-4:]
				} else {
					masked[k] = "****"
				}
			case map[string]any:
				// Deep-mask all values in nested maps (e.g., headers with Authorization)
				maskedMap := make(map[string]any, len(val))
				for hk := range val {
					maskedMap[hk] = "****"
				}
				masked[k] = maskedMap
			default:
				masked[k] = "****"
			}
		} else {
			masked[k] = v
		}
	}
	return masked
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, s := range sensitiveKeys {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

func (h *Handler) auditLog(r *http.Request, user *auth.User, action audit.Action, kind, name string) {
	if h.AuditLogger == nil {
		return
	}
	h.AuditLogger.Log(r.Context(), audit.Entry{
		Action:       action,
		ResourceKind: kind,
		ResourceName: name,
		User:         user.KubernetesUsername,
		SourceIP:     r.RemoteAddr,
		Result:       audit.ResultSuccess,
	})
}

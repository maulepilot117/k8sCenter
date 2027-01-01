package resources

import (
	"context"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// ErrNoMetricsBinding is returned by the Prometheus-backed providers below
// when the selected remote cluster has no metrics binding (no Prometheus URL
// registered for it). Callers map it to the "metrics are not configured"
// state, never to a failure. Defined here (not in monitoring) because
// monitoring imports this package; monitoring aliases it.
var ErrNoMetricsBinding = errors.New("metrics are not configured for the selected cluster")

// UtilizationProvider abstracts Prometheus metric queries for CPU/memory.
// Used by the dashboard summary endpoint. Can be nil if monitoring is unavailable.
// clusterID selects whose Prometheus answers: the local cluster's discovered
// Prometheus, or a remote cluster's metrics binding (ErrNoMetricsBinding when
// it has none). Implementations never answer a remote id from the local
// Prometheus.
type UtilizationProvider interface {
	CPUPercent(ctx context.Context, clusterID string) (float64, error)
	MemoryPercent(ctx context.Context, clusterID string) (float64, error)
}

// HeartbeatAlertNames are always-firing alerts that signal a healthy alerting
// pipeline, not a problem. Local health excludes them while the local alert
// tile reports the raw total. Remote tiles and health also exclude
// RemoteOnlyHeartbeatAlertNames.
var HeartbeatAlertNames = []string{"Watchdog", "DeadMansSwitch"}

// RemoteOnlyHeartbeatAlertNames are heartbeat alerts only a remote read sees.
// kube-prometheus-stack routes InfoInhibitor to its null receiver, so it never
// reaches the local webhook store; the remote path reads the Alertmanager's
// alerts API directly, which lists it, always firing.
var RemoteOnlyHeartbeatAlertNames = []string{"InfoInhibitor"}

// AlertCounter abstracts counting active alerts without importing the alerting package.
// Used by the dashboard summary endpoint. Can be nil if alerting is unavailable.
type AlertCounter interface {
	ActiveAlertCounts(ctx context.Context) (active int, critical int, err error)
	// ActiveAlertCountsExcluding returns the same counts as ActiveAlertCounts but
	// skips any alert whose AlertName matches one of the provided excludeAlertNames.
	// Used by the health signal to filter the always-firing HeartbeatAlertNames
	// so they don't depress the cluster health score.
	ActiveAlertCountsExcluding(ctx context.Context, excludeAlertNames ...string) (active int, critical int, err error)
}

// RemoteAlertCounter abstracts counting a selected remote cluster's active
// alerts from its own Alertmanager. It is separate from AlertCounter, which
// stays the local webhook-store source. Errors keep the monitoring package's
// Alertmanager classes so the dashboard can pick a fixed detail per class.
// Can be nil if monitoring is unavailable.
type RemoteAlertCounter interface {
	RemoteAlertCounts(ctx context.Context, clusterID string) (active int, critical int, err error)
}

// TrendProvider abstracts short historical time-series for the dashboard metric
// cards (node/pod/service/alert counts). Used by the dashboard trends endpoint.
// Can be nil if monitoring is unavailable.
type TrendProvider interface {
	// DashboardTrends range-queries the metric-card series over the given window
	// at the given step resolution. The handler maps the ?range= tab to these
	// durations so the dashboard's time-range selector drives every sparkline.
	// clusterID selects the Prometheus exactly as for UtilizationProvider.
	DashboardTrends(ctx context.Context, clusterID string, window, step time.Duration) (DashboardTrends, error)
}

// ErrCertManagerNotInstalled is returned by CertExpiryCounter implementations
// when discovery reports cert-manager absent from the cluster. Callers map it
// to a non-fatal skipped signal. Defined here (not in certmanager) because
// certmanager imports this package — providers alias these sentinels.
var ErrCertManagerNotInstalled = errors.New("cert-manager not installed")

// ErrCertCacheNotWarm is returned by CertExpiryCounter implementations when
// the certificate cache has not been populated yet (startup window). Callers
// map it to a non-fatal skipped signal.
var ErrCertCacheNotWarm = errors.New("cert cache warming")

// CertExpiryState says how far a cluster's certificate read got.
type CertExpiryState int

const (
	// CertExpiryComplete means every list the buckets depend on was read.
	CertExpiryComplete CertExpiryState = iota
	// CertExpiryNotInstalled means cert-manager is not installed on the
	// cluster: a valid, empty read.
	CertExpiryNotInstalled
	// CertExpiryDenied means the user may not read the certificates: the
	// cluster-wide list check was denied, or a cert-manager list returned
	// Forbidden.
	CertExpiryDenied
	// CertExpiryIncomplete means a read the user is allowed did not complete
	// (a failed list, an unreachable cluster, no recent snapshot yet). Cause
	// names why; it is for classification and logs, never for a client.
	CertExpiryIncomplete
)

// CertExpiry is a cluster's expiring-certificate counts and how complete the
// read behind them is. Warning and Critical are meaningful only when State is
// CertExpiryComplete.
type CertExpiry struct {
	Warning  int
	Critical int
	State    CertExpiryState
	Cause    error
}

// CertExpiryCounter abstracts cert-manager expiring-certificate counts for the
// cluster health score. The calling user is passed so RBAC filtering can be
// applied before bucketing. Can be nil if cert-manager is unavailable.
//
// The verdict is always in the result's State, for the local cluster and a
// remote one alike: CertExpiryNotInstalled when cert-manager is absent, and
// CertExpiryIncomplete with a Cause (ErrCertCacheNotWarm for a cold local
// cache or a remote snapshot not yet filled) when the read did not complete.
// Each caller decides what an incomplete read means for its own score.
type CertExpiryCounter interface {
	ExpiringCountsForCluster(ctx context.Context, clusterID string, user *auth.User) CertExpiry
}

// ControlPlaneChecker abstracts best-effort control-plane component availability
// from Prometheus for the cluster health score. Can be nil if monitoring is
// unavailable. Errors propagate to the caller, which maps them to
// SignalStatusUnknown ("prometheus unavailable" or query timeout).
// Components absent from the Prometheus result (e.g. k3s embedded control plane,
// managed-cloud control planes with no scrape config) map to ComponentUnscraped —
// the caller treats unscraped as a skipped sub-signal, not a penalty.
// clusterID selects the Prometheus exactly as for UtilizationProvider.
type ControlPlaneChecker interface {
	ControlPlaneStatus(ctx context.Context, clusterID string) (ControlPlaneStates, error)
}

// Handler provides HTTP handler methods for Kubernetes resource operations.
type Handler struct {
	pagingCipher  cipher.AEAD
	K8sClient     *k8s.ClientFactory
	ClusterRouter *k8s.ClusterRouter
	Informers     *k8s.InformerManager
	AccessChecker *AccessChecker
	AuditLogger   audit.Logger
	Logger        *slog.Logger
	TaskManager   *TaskManager
	ClusterID     string
	Utilization   UtilizationProvider // Optional — nil if monitoring unavailable
	Alerts        AlertCounter        // Optional — nil if alerting unavailable
	RemoteAlerts  RemoteAlertCounter  // Optional — nil if monitoring unavailable
	Trends        TrendProvider       // Optional — nil if monitoring unavailable
	CertExpiry    CertExpiryCounter   // Optional — nil if cert-manager unavailable
	ControlPlane  ControlPlaneChecker // Optional — nil if monitoring unavailable
	// isSynced overrides the default h.Informers.IsSynced for tests. When nil,
	// gatherHealthInputs uses h.Informers.IsSynced.
	isSynced func(string) bool
	// remoteClient overrides remote-cluster client resolution for tests of every
	// remote read path. When nil, h.ClusterRouter.ClientForCluster is used.
	remoteClient func(ctx context.Context, clusterID string, user *auth.User) (kubernetes.Interface, error)
	// ExecExecutor overrides how an exec session builds its executors; tests
	// substitute a fake. When nil, each session builds SPDY executors that
	// impersonate the user against the local API server.
	ExecExecutor ExecExecutorFunc
}

// ListParams holds query parameters for list operations.
type ListParams struct {
	Namespace     string
	LabelSelector string
	Limit         int
	Continue      string
}

// parseListParams extracts list query parameters from the request.
func parseListParams(r *http.Request) ListParams {
	return listParamsFromQuery(r, r.URL.Query())
}

// The generic list handler also needs the original, possibly repeated
// values for paging and resource-specific filters. Treat them as read-only.
func listParamsFromQuery(r *http.Request, query url.Values) ListParams {
	limit, _ := strconv.Atoi(query.Get("limit"))
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	return ListParams{
		Namespace:     chi.URLParam(r, "namespace"),
		LabelSelector: query.Get("labelSelector"),
		Limit:         limit,
		Continue:      query.Get("continue"),
	}
}

// requireUser extracts the authenticated user from context or writes a 401 error.
func requireUser(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required", "")
		return nil, false
	}
	return user, true
}

// impersonatingClient returns a k8s clientset impersonating the authenticated user,
// routed to the correct cluster based on the X-Cluster-ID request context.
func (h *Handler) impersonatingClient(r *http.Request, user *auth.User) (kubernetes.Interface, error) {
	clusterID := middleware.ClusterIDFromContext(r.Context())
	return h.ClusterRouter.ClientForCluster(r.Context(), clusterID, user.KubernetesUsername, user.KubernetesGroups)
}

// impersonatingDynamic returns a dynamic client impersonating the authenticated user,
// routed to the correct cluster based on the X-Cluster-ID request context.
// Used for CRD resources (e.g., CiliumNetworkPolicy) that have no typed client.
func (h *Handler) impersonatingDynamic(r *http.Request, user *auth.User) (dynamic.Interface, error) {
	clusterID := middleware.ClusterIDFromContext(r.Context())
	return h.ClusterRouter.DynamicClientForCluster(r.Context(), clusterID, user.KubernetesUsername, user.KubernetesGroups)
}

// checkAccess verifies the user can perform the verb on the resource in the namespace.
// Returns true if allowed, writes 403 and returns false if denied.
func (h *Handler) checkAccess(w http.ResponseWriter, r *http.Request, user *auth.User, verb, resource, namespace string) bool {
	clusterID := middleware.ClusterIDFromContext(r.Context())
	allowed, err := h.AccessChecker.CanAccess(r.Context(), clusterID, user.KubernetesUsername, user.KubernetesGroups, verb, resource, namespace)
	if err != nil {
		h.Logger.Error("access check failed", "error", err, "user", user.Username, "verb", verb, "resource", resource)
		writeError(w, http.StatusInternalServerError, "failed to check permissions", err.Error())
		return false
	}
	if !allowed {
		writeError(w, http.StatusForbidden,
			"you do not have permission to "+verb+" "+resource+" in namespace "+namespace,
			"RBAC: user '"+user.KubernetesUsername+"' lacks '"+verb+"' on '"+resource+"'",
		)
		return false
	}
	return true
}

// auditWrite logs an audit entry for a write operation.
func (h *Handler) auditWrite(r *http.Request, user *auth.User, action audit.Action, kind, namespace, name string, result audit.Result) {
	h.AuditLogger.Log(r.Context(), audit.Entry{
		Timestamp:         timeNow(),
		ClusterID:         middleware.ClusterIDFromContext(r.Context()),
		User:              user.Username,
		SourceIP:          r.RemoteAddr,
		Action:            action,
		ResourceKind:      kind,
		ResourceNamespace: namespace,
		ResourceName:      name,
		Result:            result,
	})
}

// restartWorkload performs a rolling restart by patching the pod template annotation.
// This is the shared logic used by Deployments, StatefulSets, and DaemonSets.
// The patchFn receives the impersonating clientset so it can call the correct API.
func (h *Handler) restartWorkload(w http.ResponseWriter, r *http.Request, kind, displayKind string,
	patchFn func(cs kubernetes.Interface, ctx context.Context, ns, name string) (any, error),
) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	ns := chi.URLParam(r, "namespace")
	name := chi.URLParam(r, "name")
	if !h.checkAccess(w, r, user, "update", kind, ns) {
		return
	}

	cs, err := h.impersonatingClient(r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create client", err.Error())
		return
	}

	result, err := patchFn(cs, r.Context(), ns, name)
	if err != nil {
		h.auditWrite(r, user, audit.ActionUpdate, displayKind, ns, name, audit.ResultFailure)
		mapK8sError(w, err, "restart", displayKind, ns, name)
		return
	}

	h.auditWrite(r, user, audit.ActionUpdate, displayKind, ns, name, audit.ResultSuccess)
	writeData(w, result)
}

// restartPatch returns the JSON patch for a rolling restart annotation.
func restartPatch() []byte {
	return []byte(fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"%s"}}}}}`, timeNow().Format("2006-01-02T15:04:05Z")))
}

// maxRequestBodySize is the maximum allowed request body for create/update operations (1 MB).
const maxRequestBodySize = 1 << 20

// decodeBody decodes a JSON request body into the given value.
// The body is limited to maxRequestBodySize to prevent OOM from oversized payloads.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	return json.NewDecoder(r.Body).Decode(v)
}

// writeJSON writes a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

// writeError writes a JSON error response.
// Internal error details are logged server-side but not exposed to the client
// to prevent information disclosure (CLAUDE.md: "never expose internal errors to users").
func writeError(w http.ResponseWriter, status int, message, detail string) {
	if detail != "" && status >= 500 {
		slog.Error("internal error detail", "status", status, "message", message, "detail", detail)
		detail = "" // strip internal details from 5xx responses
	}
	writeJSON(w, status, api.Response{
		Error: &api.APIError{
			Code:    status,
			Message: message,
			Detail:  detail,
		},
	})
}

// writeList writes a paginated list response over a complete read.
func writeList(w http.ResponseWriter, items any, total int, continueToken string) {
	writeListPage(w, items, total, continueToken, false)
}

// writeListPage writes a paginated list response. truncated reports that the
// read behind it stopped at a cap (a remote list past k8s.RemoteListMaxPages), so
// total counts only what was read; it is omitted from the body when false.
func writeListPage(w http.ResponseWriter, items any, total int, continueToken string, truncated bool) {
	writeJSON(w, http.StatusOK, api.Response{
		Data: items,
		Metadata: &api.Metadata{
			Total:     total,
			Continue:  continueToken,
			Truncated: truncated,
		},
	})
}

// writeData writes a single data item response.
func writeData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, api.Response{Data: data})
}

// writeCreated writes a 201 Created response with the standard envelope.
func writeCreated(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusCreated, api.Response{Data: data})
}

// k8sNameRegexp matches valid RFC 1123 DNS labels used by Kubernetes for resource names.
// Must be lowercase alphanumeric, may contain '-' and '.', max 253 chars.
var k8sNameRegexp = regexp.MustCompile(`^[a-z0-9]([a-z0-9.\-]{0,251}[a-z0-9])?$`)

// ValidateK8sName checks whether s is a valid Kubernetes resource name (RFC 1123 DNS label).
func ValidateK8sName(s string) bool {
	return s == "" || k8sNameRegexp.MatchString(s)
}

// ValidateURLParams is a chi middleware that validates {name} and {namespace} URL params
// against RFC 1123 DNS label rules, returning 400 before invalid values reach the k8s API.
func ValidateURLParams(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		ns := chi.URLParam(r, "namespace")
		if !ValidateK8sName(name) {
			writeError(w, http.StatusBadRequest, "invalid resource name: "+name, "")
			return
		}
		if !ValidateK8sName(ns) {
			writeError(w, http.StatusBadRequest, "invalid namespace: "+ns, "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

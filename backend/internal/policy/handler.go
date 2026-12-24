package policy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/client-go/dynamic"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/k8s/remotecache"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Handler serves policy HTTP endpoints for the cluster each request selects.
// The local cluster is read through the service-account cache below; a
// remote cluster is read as the requesting identity through Clients and
// cached per (cluster, identity) in remote.go (R-8).
type Handler struct {
	K8sClient       *k8s.ClientFactory
	Discoverer      *PolicyDiscoverer
	AccessChecker   *resources.AccessChecker
	ComplianceStore *store.ComplianceStore
	// History overrides ComplianceStore as the history reader (a test seam).
	History ComplianceHistoryReader
	// ComplianceIdentities answers whether a remote cluster has a named
	// background identity. Nil means remote history is unavailable. Assign it
	// only from a non-nil store: a nil pointer in an interface is not nil.
	ComplianceIdentities ComplianceIdentityReader
	NotifService         *notifications.NotificationService
	Logger               *slog.Logger
	// Clients resolves per-user clients and schema for a remote cluster.
	Clients k8s.ClusterClients
	// Presence answers whether an engine's API is served on a remote
	// cluster, as the requesting identity sees its discovery.
	Presence *k8s.Presence

	fetchGroup singleflight.Group
	cacheMu    sync.RWMutex
	cachedData *cachedPolicyData
	cacheGen   uint64 // incremented on invalidation; prevents stale writes

	remoteOnce       sync.Once
	remote           *remotecache.Cache[*remoteData]
	remoteDiscovered *remotecache.Cache[*discovered]
}

type cachedPolicyData struct {
	policies   []NormalizedPolicy
	violations []NormalizedViolation
	fetchedAt  time.Time
}

const (
	policyCacheTTL     = 30 * time.Second
	policyFetchTimeout = 30 * time.Second
)

// errFetchPanicked is an engine fetch's result until it finishes, so a
// recovered panic reads as a failure rather than as an engine with no policies.
var errFetchPanicked = errors.New("policy engine fetch panicked")

var errEnginesUnknown = errors.New("policy engines could not be detected")

// populateViolationCounts returns a copy of policies with ViolationCount
// populated from the given violations, using MatchKey as the join key. Policies
// and violations are expected to already be RBAC-filtered for the requesting
// user so the resulting counts reflect only what that user can see. The input
// slice is not mutated — callers must use the returned slice.
func populateViolationCounts(policies []NormalizedPolicy, violations []NormalizedViolation) []NormalizedPolicy {
	counts := make(map[string]int, len(policies))
	for _, v := range violations {
		counts[v.Policy]++
	}
	out := make([]NormalizedPolicy, len(policies))
	copy(out, policies)
	for i := range out {
		out[i].ViolationCount = counts[out[i].MatchKey]
	}
	return out
}

// fetchPoliciesAndViolations returns cached policy/violation data, refreshing
// if the cache is stale. Concurrent callers are coalesced via singleflight.
// The cache is populated using the service account (full visibility); callers
// must filter results by RBAC before returning to users.
func (h *Handler) fetchPoliciesAndViolations(ctx context.Context) ([]NormalizedPolicy, []NormalizedViolation, error) {
	h.cacheMu.RLock()
	if h.cachedData != nil && time.Since(h.cachedData.fetchedAt) < policyCacheTTL {
		p, v := h.cachedData.policies, h.cachedData.violations
		h.cacheMu.RUnlock()
		return p, v, nil
	}
	h.cacheMu.RUnlock()

	result, err, _ := h.fetchGroup.Do("fetch", func() (any, error) {
		// The result is shared, so one caller going away must not fail the rest.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), policyFetchTimeout)
		defer cancel()
		// At startup this runs before the discovery loop's first probe is done.
		if !h.Discoverer.known() {
			recoverutil.Safe(h.Logger, "policy discovery", func() { h.Discoverer.Discover(fetchCtx) })
			if !h.Discoverer.known() {
				return nil, errEnginesUnknown
			}
		}
		// nolint:cluster-routing local path: this client backs the local-cluster cache and the local compliance recorder; remote reads go through fetchRemote as the user.
		return h.doFetch(fetchCtx, h.K8sClient.BaseDynamicClient())
	})
	if err != nil {
		return nil, nil, err
	}
	data := result.(*cachedPolicyData)
	return data.policies, data.violations, nil
}

// InvalidateCache clears the cached policy/violation data so the next REST call re-fetches.
func (h *Handler) InvalidateCache() {
	h.cacheMu.Lock()
	h.cachedData = nil
	h.cacheGen++
	h.cacheMu.Unlock()
	if h.NotifService != nil {
		go recoverutil.Safe(h.Logger, "policy notify", func() {
			h.NotifService.Emit(context.Background(), notifications.Notification{
				Source:   notifications.SourcePolicy,
				Severity: notifications.SeverityInfo,
				Title:    "Policy engine change detected",
				Message:  "Policy engine reported changes. Check the policy dashboard for details.",
			})
		})
	}
}

// doFetch queries both engines of the local cluster based on discovery status
// and merges results. dynClient is the service account's, for full cluster
// visibility. An engine that cannot be read fails the fetch: leaving it out
// would score the cluster on fewer policies and violations than it has.
func (h *Handler) doFetch(ctx context.Context, dynClient dynamic.Interface) (*cachedPolicyData, error) {
	// Capture current generation to detect concurrent invalidations.
	h.cacheMu.RLock()
	gen := h.cacheGen
	h.cacheMu.RUnlock()

	status := h.Discoverer.Status()

	type fetchResult struct {
		policies   []NormalizedPolicy
		violations []NormalizedViolation
		err        error
	}

	var wg sync.WaitGroup
	kyvernoCh := make(chan fetchResult, 1)
	gatekeeperCh := make(chan fetchResult, 1)

	// Fetch Kyverno policies/violations
	if status.Kyverno != nil && status.Kyverno.Available {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := fetchResult{err: errFetchPanicked}
			recoverutil.Safe(h.Logger, "policy kyverno-fetch", func() {
				policies, err := listKyvernoPolicies(ctx, dynClient)
				if err != nil {
					r.err = err
					return
				}
				violations, err := listKyvernoViolations(ctx, dynClient)
				r = fetchResult{policies: policies, violations: violations, err: err}
			})
			kyvernoCh <- r
		}()
	} else {
		kyvernoCh <- fetchResult{}
	}

	// Fetch Gatekeeper policies/violations
	if status.Gatekeeper != nil && status.Gatekeeper.Available {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := fetchResult{err: errFetchPanicked}
			recoverutil.Safe(h.Logger, "policy gatekeeper-fetch", func() {
				constraintCRDs := h.Discoverer.GatekeeperConstraintCRDs()
				r.policies, r.violations, r.err = listGatekeeperPoliciesAndViolations(ctx, dynClient, constraintCRDs)
			})
			gatekeeperCh <- r
		}()
	} else {
		gatekeeperCh <- fetchResult{}
	}

	wg.Wait()

	kr := <-kyvernoCh
	gr := <-gatekeeperCh

	// Gatekeeper drops the constraint lists it had no time left for.
	if err := errors.Join(kr.err, gr.err, ctx.Err()); err != nil {
		return nil, err
	}

	data := &cachedPolicyData{
		policies:   append(kr.policies, gr.policies...),
		violations: append(kr.violations, gr.violations...),
		fetchedAt:  time.Now(),
	}

	// Only write cache if no invalidation occurred during fetch.
	h.cacheMu.Lock()
	if h.cacheGen == gen {
		h.cachedData = data
	}
	h.cacheMu.Unlock()

	return data, nil
}

// FetchUnfiltered returns all policies and violations using the service account.
// This implements the PolicyFetcher interface for the ComplianceRecorder.
func (h *Handler) FetchUnfiltered(ctx context.Context) ([]NormalizedPolicy, []NormalizedViolation, error) {
	return h.fetchPoliciesAndViolations(ctx)
}

// HandleStatus returns the policy engine discovery status of the request's
// cluster. A remote cluster whose engines cannot be told keeps the negative
// detected value and names why in reason (R-8 KTD5).
// GET /api/v1/policies/status
func (h *Handler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}

	status, err := h.clusterStatus(r.Context(), user)
	if err != nil {
		reason := k8s.RemoteReason(err)
		h.Logger.Warn("remote policy engine status unknown",
			"cluster", middleware.ClusterIDFromContext(r.Context()), "reason", reason, "error", err)
		status = EngineStatus{
			Detected:    EngineNone,
			Reason:      string(reason),
			LastChecked: time.Now().UTC().Format(time.RFC3339),
		}
	}

	// Strip namespace details for non-admin users
	if !auth.IsAdmin(user) {
		if status.Kyverno != nil {
			stripped := *status.Kyverno
			stripped.Namespace = ""
			status.Kyverno = &stripped
		}
		if status.Gatekeeper != nil {
			stripped := *status.Gatekeeper
			stripped.Namespace = ""
			status.Gatekeeper = &stripped
		}
	}

	httputil.WriteData(w, status)
}

// HandleListPolicies returns all normalized policies sorted by severity (desc).
// GET /api/v1/policies
func (h *Handler) HandleListPolicies(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}

	policies, violations, err := h.load(r.Context(), user)
	if err != nil {
		h.writeLoadError(w, r, err, "failed to fetch policies")
		return
	}

	// Filter both slices by RBAC, then aggregate ViolationCount from the
	// user's visible violations. populateViolationCounts returns a copy so the
	// cached slice is never mutated.
	policies, ferr := h.filterPoliciesByRBAC(r.Context(), user, policies)
	if ferr != nil {
		h.Logger.Error("policy RBAC filter failed", "user", user.KubernetesUsername, "error", ferr)
		httputil.WriteError(w, http.StatusInternalServerError, "permission check failed", "")
		return
	}
	violations, ferr = h.filterViolationsByRBAC(r.Context(), user, violations)
	if ferr != nil {
		h.Logger.Error("policy RBAC filter failed", "user", user.KubernetesUsername, "error", ferr)
		httputil.WriteError(w, http.StatusInternalServerError, "permission check failed", "")
		return
	}
	sorted := populateViolationCounts(policies, violations)
	sort.Slice(sorted, func(i, j int) bool {
		wi := severityWeights[sorted[i].Severity]
		wj := severityWeights[sorted[j].Severity]
		if wi != wj {
			return wi > wj
		}
		return sorted[i].Name < sorted[j].Name
	})

	httputil.WriteData(w, sorted)
}

// HandleListViolations returns violations filtered by the user's namespace RBAC.
// GET /api/v1/policies/violations
func (h *Handler) HandleListViolations(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}

	_, violations, err := h.load(r.Context(), user)
	if err != nil {
		h.writeLoadError(w, r, err, "failed to fetch violations")
		return
	}

	// Filter violations by RBAC — user must be able to list pods in the namespace
	filtered, ferr := h.filterViolationsByRBAC(r.Context(), user, violations)
	if ferr != nil {
		h.Logger.Error("policy RBAC filter failed", "user", user.KubernetesUsername, "error", ferr)
		httputil.WriteError(w, http.StatusInternalServerError, "permission check failed", "")
		return
	}

	// Sort by severity weight descending
	sort.Slice(filtered, func(i, j int) bool {
		wi := severityWeights[filtered[i].Severity]
		wj := severityWeights[filtered[j].Severity]
		if wi != wj {
			return wi > wj
		}
		return filtered[i].Policy < filtered[j].Policy
	})

	httputil.WriteData(w, filtered)
}

// HandleCompliance returns a weighted compliance score.
// GET /api/v1/policies/compliance?namespace=
func (h *Handler) HandleCompliance(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}

	policies, violations, err := h.load(r.Context(), user)
	if err != nil {
		h.writeLoadError(w, r, err, "failed to compute compliance")
		return
	}

	// Filter by RBAC
	policies, ferr := h.filterPoliciesByRBAC(r.Context(), user, policies)
	if ferr != nil {
		h.Logger.Error("policy RBAC filter failed", "user", user.KubernetesUsername, "error", ferr)
		httputil.WriteError(w, http.StatusInternalServerError, "permission check failed", "")
		return
	}
	filtered, ferr := h.filterViolationsByRBAC(r.Context(), user, violations)
	if ferr != nil {
		h.Logger.Error("policy RBAC filter failed", "user", user.KubernetesUsername, "error", ferr)
		httputil.WriteError(w, http.StatusInternalServerError, "permission check failed", "")
		return
	}

	scope := r.URL.Query().Get("namespace")
	score := computeCompliance(policies, filtered, scope)

	httputil.WriteData(w, score)
}

// ComplianceHistoryReader reads stored compliance points and gaps. The
// concrete *store.ComplianceStore satisfies it.
type ComplianceHistoryReader interface {
	QueryHistory(ctx context.Context, clusterID string, days int) ([]store.ComplianceSnapshot, error)
	QueryGaps(ctx context.Context, clusterID string, days int) ([]store.ComplianceGap, error)
}

// ComplianceIdentityReader reads a remote cluster's background identity.
// *store.ComplianceIdentityStore satisfies it.
type ComplianceIdentityReader interface {
	Get(ctx context.Context, clusterID string) (store.ComplianceIdentity, error)
}

const (
	// ReasonHistoryNotConfigured and MsgHistoryNotConfigured are shared with
	// the compliance-identity routes, which answer the same 404.
	ReasonHistoryNotConfigured = "compliance_history_not_configured"
	MsgHistoryNotConfigured    = "compliance history is not configured for this cluster"
)

// historyReader returns the history reader, or nil. It checks the concrete
// pointer first so a nil *store.ComplianceStore never becomes a non-nil
// interface.
func (h *Handler) historyReader() ComplianceHistoryReader {
	if h.History != nil {
		return h.History
	}
	if h.ComplianceStore != nil {
		return h.ComplianceStore
	}
	return nil
}

// identityReader returns the identity reader, treating a typed-nil store as unset.
func (h *Handler) identityReader() ComplianceIdentityReader {
	if s, ok := h.ComplianceIdentities.(*store.ComplianceIdentityStore); ok && s == nil {
		return nil
	}
	return h.ComplianceIdentities
}

// historyPoint is one day of the history response. The remote-only fields
// are omitted when empty, so the local response keeps its original shape.
type historyPoint struct {
	Date            string   `json:"date"`
	Score           float64  `json:"score"`
	Pass            int      `json:"pass"`
	Fail            int      `json:"fail"`
	Warn            int      `json:"warn"`
	Total           int      `json:"total"`
	Partial         bool     `json:"partial,omitempty"`
	Unreadable      []string `json:"unreadable,omitempty"`
	IdentityChanged bool     `json:"identityChanged,omitempty"`
}

type historyGap struct {
	Date   string `json:"date"`
	Reason string `json:"reason"`
}

// remoteHistoryResponse keeps data a bare points array and puts gaps beside it.
type remoteHistoryResponse struct {
	Data []historyPoint `json:"data"`
	Gaps []historyGap   `json:"gaps"`
}

// HandleComplianceHistory returns historical compliance score snapshots.
// The local cluster is recorded by the ComplianceRecorder; a remote cluster
// is served from its own rows and only when it has a named identity (R4).
// GET /api/v1/policies/compliance/history?days=30
func (h *Handler) HandleComplianceHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := httputil.RequireUser(w, r); !ok {
		return
	}

	remote := !isLocal(r.Context())
	identities := h.identityReader()
	if remote && identities == nil {
		httputil.WriteErrorWithReason(w, http.StatusNotImplemented,
			"compliance history is recorded for the local cluster only",
			"remote_history_unsupported", nil)
		return
	}

	reader := h.historyReader()
	if reader == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "compliance history requires a database", "")
		return
	}

	clusterID := k8s.NormalizedClusterID(middleware.ClusterIDFromContext(r.Context()))
	if remote {
		_, err := identities.Get(r.Context(), clusterID)
		if errors.Is(err, store.ErrComplianceIdentityNotFound) {
			httputil.WriteErrorWithReason(w, http.StatusNotFound, MsgHistoryNotConfigured, ReasonHistoryNotConfigured, nil)
			return
		}
		if err != nil {
			h.Logger.Error("failed to read compliance identity", "cluster", clusterID, "error", err)
			httputil.WriteError(w, http.StatusServiceUnavailable, "compliance history is temporarily unavailable", "")
			return
		}
	}

	days := 30
	if d := r.URL.Query().Get("days"); d != "" {
		if n, err := strconv.Atoi(d); err == nil {
			days = n
		}
	}
	if days < 1 {
		days = 1
	}
	if days > 90 {
		days = 90
	}

	snapshots, err := reader.QueryHistory(r.Context(), clusterID, days)
	if err != nil {
		h.Logger.Error("failed to query compliance history", "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to query compliance history", "")
		return
	}

	points := make([]historyPoint, len(snapshots))
	for i, s := range snapshots {
		points[i] = historyPoint{
			Date:       s.Date.Format(time.DateOnly),
			Score:      s.OverallScore,
			Pass:       s.Pass,
			Fail:       s.Fail,
			Warn:       s.Warn,
			Total:      s.Total,
			Partial:    s.Partial,
			Unreadable: s.Unreadable,
		}
		if remote && i > 0 && s.IdentityRevision != snapshots[i-1].IdentityRevision {
			points[i].IdentityChanged = true
		}
	}

	if !remote {
		httputil.WriteData(w, points)
		return
	}

	gaps, err := reader.QueryGaps(r.Context(), clusterID, days)
	if err != nil {
		h.Logger.Error("failed to query compliance gaps", "cluster", clusterID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to query compliance history", "")
		return
	}
	out := make([]historyGap, len(gaps))
	for i, g := range gaps {
		out[i] = historyGap{Date: g.Date.Format(time.DateOnly), Reason: g.Reason}
	}
	httputil.WriteJSON(w, http.StatusOK, remoteHistoryResponse{Data: points, Gaps: out})
}

// filterViolationsByRBAC removes violations the user cannot see. Uses "list pods"
// as a namespace access proxy — the same pattern used by dashboard-summary.
//
// An access-review ERROR is returned, never folded into a denial. The two are
// opposite facts: "you may not see this namespace" is an answer, and "I could
// not find out" is the absence of one. Dropping a namespace on the second
// produces a SHORTER list that is indistinguishable from a complete one, and
// the cards built on this route — policy violations and the compliance score —
// render that as a clean, compliant cluster. A security card reporting good
// news because its own permission check broke is the exact failure this
// release exists to prevent.
//
// The whole request fails rather than returning a partial list, matching
// HandleMTLSPosture in internal/servicemesh/handler.go, whose comment states
// the same rule: conflating a checker fault with a denial masks an
// infrastructure outage as an access decision. A 500 reaches the widget as a
// failure and the card shows an error instead of a score.
func (h *Handler) filterViolationsByRBAC(ctx context.Context, user *auth.User, violations []NormalizedViolation) ([]NormalizedViolation, error) {
	// Cache RBAC decisions per namespace within this request
	nsAccess := make(map[string]bool)
	var filtered []NormalizedViolation

	for _, v := range violations {
		ns := v.Namespace
		if ns == "" {
			// Cluster-scoped violations: only admins see them
			if auth.IsAdmin(user) {
				filtered = append(filtered, v)
			}
			continue
		}

		allowed, checked := nsAccess[ns]
		if !checked {
			clusterID := middleware.ClusterIDFromContext(ctx)
			can, err := h.AccessChecker.CanAccess(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups, "list", "pods", ns)
			if err != nil {
				return nil, fmt.Errorf("access review failed for namespace %q: %w", ns, err)
			}
			allowed = can
			nsAccess[ns] = allowed
		}

		if allowed {
			filtered = append(filtered, v)
		}
	}

	return filtered, nil
}

// filterPoliciesByRBAC removes policies the user cannot see based on namespace access.
// Cluster-scoped policies are visible to all authenticated users (they apply globally).
func (h *Handler) filterPoliciesByRBAC(ctx context.Context, user *auth.User, policies []NormalizedPolicy) ([]NormalizedPolicy, error) {
	nsAccess := make(map[string]bool)
	var filtered []NormalizedPolicy

	for _, p := range policies {
		if p.Namespace == "" {
			// Cluster-scoped policies visible to all (they apply globally)
			filtered = append(filtered, p)
			continue
		}

		allowed, checked := nsAccess[p.Namespace]
		if !checked {
			clusterID := middleware.ClusterIDFromContext(ctx)
			can, err := h.AccessChecker.CanAccess(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups, "list", "pods", p.Namespace)
			if err != nil {
				// See filterViolationsByRBAC: a check that did not answer is
				// not a denial, and silently dropping the namespace would
				// shorten the list with nothing to say so.
				return nil, fmt.Errorf("access review failed for namespace %q: %w", p.Namespace, err)
			}
			allowed = can
			nsAccess[p.Namespace] = allowed
		}

		if allowed {
			filtered = append(filtered, p)
		}
	}

	return filtered, nil
}

// computeCompliance calculates a weighted compliance score from policies and violations.
func computeCompliance(policies []NormalizedPolicy, violations []NormalizedViolation, scope string) ComplianceScore {
	// Filter violations to scope
	var scopedViolations []NormalizedViolation
	for _, v := range violations {
		if scope == "" || v.Namespace == scope {
			scopedViolations = append(scopedViolations, v)
		}
	}

	bySeverity := make(map[string]SeverityCounts)
	var totalWeightedPass, totalWeightedAll float64
	passCount, failCount, warnCount := 0, 0, 0

	// Build violation lookup: policy name -> count of blocking violations
	violationsByPolicy := make(map[string]int)
	for _, v := range scopedViolations {
		if v.Blocking {
			failCount++
		} else {
			warnCount++
		}
		violationsByPolicy[v.Policy]++
	}

	for _, p := range policies {
		weight := float64(severityWeights[p.Severity])
		if weight == 0 {
			weight = float64(severityWeights[defaultSeverity])
		}

		vCount := violationsByPolicy[p.MatchKey]
		sev := p.Severity
		sc := bySeverity[sev]
		sc.Total++

		if vCount == 0 {
			passCount++
			sc.Pass++
			totalWeightedPass += weight
		} else {
			sc.Fail++
		}
		totalWeightedAll += weight
		bySeverity[sev] = sc
	}

	score := float64(100)
	if totalWeightedAll > 0 {
		score = (totalWeightedPass / totalWeightedAll) * 100
	}

	return ComplianceScore{
		Scope:      scope,
		Score:      score,
		Pass:       passCount,
		Fail:       failCount,
		Warn:       warnCount,
		Total:      len(policies),
		BySeverity: bySeverity,
	}
}

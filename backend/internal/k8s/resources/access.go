package resources

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

const accessCacheTTL = 60 * time.Second

// accessCacheKey identifies one cached SAR decision. clusterID is part of
// the key because a user may have entirely different RBAC on the local
// cluster vs a remote one — without it, a local "allow" decision would
// silently leak into a remote check that should have denied. F#9 security
// audit 2026-05-22.
type accessCacheKey struct {
	clusterID   string // "" / "local" for the local cluster, otherwise the remote ID
	username    string
	groups      string // sorted, length-prefixed for deterministic keying
	revision    uint64
	apiGroup    string
	subresource string
	resource    string
	namespace   string
	verb        string
}

type accessCacheEntry struct {
	allowed   bool
	expiresAt time.Time
}

// AccessChecker provides per-request RBAC filtering for informer cache reads.
// It uses SelfSubjectAccessReview to verify individual verb+resource+namespace
// permissions, cached for 60 seconds per user.
// AccessPredicate decides whether a user should be granted a specific
// (verb, apiGroup, resource, namespace) tuple. Used only by the
// predicate test fake — production never sets it.
type AccessPredicate func(verb, apiGroup, resource, namespace string) bool

type AccessChecker struct {
	clientFactory interface {
		ClientForUser(username string, groups []string) (kubernetes.Interface, error)
	}
	// clusterRouter routes SAR clients to remote clusters when a non-local
	// clusterID is supplied. nil is fine — callers always passing local
	// clusterID get the pre-F#9 behavior. F#9 security audit 2026-05-22.
	clusterRouter *k8s.ClusterRouter
	flightMu      sync.Mutex
	revisions     map[string]uint64
	flights       map[accessCacheKey]*accessFlight
	cache         sync.Map // map[accessCacheKey]accessCacheEntry
	logger        *slog.Logger
	alwaysAllow   bool            // for testing only
	alwaysDeny    bool            // for testing only
	predicate     AccessPredicate // for testing only
	// checkFn answers CanAccessGroupResource with a decision or an error per
	// call; for testing only (NewCheckFuncAccessChecker).
	checkFn       func(verb, apiGroup, resource, namespace string) (bool, error)
	denyResources map[string]bool // for testing only — denies CanAccess for named resources
	forcedErr     error           // for testing only — every check fails with this
	// observe sees every CanAccess call before it is answered; for testing
	// only (NewRecordingAccessChecker).
	observe func(clusterID, username string, groups []string, verb, resource, namespace string)
}

// NewAccessChecker creates an AccessChecker that verifies user permissions.
// clientFactory is the local cluster's ClientFactory (used when clusterID is
// "" or "local"). Use SetClusterRouter to wire the multi-cluster router for
// non-local SARs once ClusterRouter is constructed (it depends on the cluster
// store, which is built after the AccessChecker in main.go).
func NewAccessChecker(clientFactory interface {
	ClientForUser(username string, groups []string) (kubernetes.Interface, error)
}, logger *slog.Logger) *AccessChecker {
	return &AccessChecker{
		clientFactory: clientFactory,
		logger:        logger,
	}
}

// SetClusterRouter wires a *k8s.ClusterRouter into the AccessChecker so SARs
// against non-local clusterIDs route through the right remote API server. Safe
// to call once at startup before any HTTP traffic; not safe to call
// concurrently with CanAccess. F#9 security audit 2026-05-22.
func (ac *AccessChecker) SetClusterRouter(cr *k8s.ClusterRouter) {
	ac.clusterRouter = cr
	if cr != nil {
		cr.RegisterEvictHook(ac.invalidateCluster)
	}
}

// CanAccess checks if a user has a specific verb permission on a resource in a namespace.
// Empty namespace means cluster-scoped check.
// The resource can include a subresource separated by "/" (e.g., "pods/log", "pods/exec").
// The API group is inferred from the resource name via apiGroupForResource.
// For CRD resources with custom API groups, use CanAccessGroupResource instead.
//
// clusterID selects which cluster's API server runs the SAR. Pass
// middleware.ClusterIDFromContext(r.Context()) at every call site so remote
// clusters are checked against their own RBAC rather than the local
// cluster's. F#9 security audit 2026-05-22.
func (ac *AccessChecker) CanAccess(ctx context.Context, clusterID, username string, groups []string, verb, resource, namespace string) (bool, error) {
	if ac.observe != nil {
		ac.observe(clusterID, username, groups, verb, resource, namespace)
	}
	if ac.forcedErr != nil {
		return false, ac.forcedErr
	}
	// denyResources is checked first so tests can selectively deny specific
	// resources even when alwaysAllow is set (NewDenyResourcesAccessChecker).
	if ac.denyResources != nil && ac.denyResources[resource] {
		return false, nil
	}
	if ac.alwaysAllow {
		return true, nil
	}
	if ac.alwaysDeny {
		return false, nil
	}
	// In predicate-fake mode, CanAccess short-circuits to allow so tests
	// targeting CanAccessGroupResource (the CRD path) aren't forced to
	// supply rules for every core resource the base graph touches. The
	// predicate is consulted directly by CanAccessGroupResource.
	if ac.predicate != nil || ac.checkFn != nil {
		return true, nil
	}
	res, sub, _ := strings.Cut(resource, "/")
	return ac.check(ctx, accessCacheKey{clusterID: clusterID, username: username, verb: verb, resource: res, subresource: sub, apiGroup: apiGroupForResource(res), namespace: namespace}, groups)
}

// CanAccessGroupResource checks if a user has a specific verb permission on a
// resource in a given API group and namespace. Use this for CRD resources where
// the API group is not in the hardcoded apiGroupForResource map.
// For core API resources, pass apiGroup="".
//
// clusterID selects which cluster's API server runs the SAR — see CanAccess.
// F#9 security audit 2026-05-22.
func (ac *AccessChecker) CanAccessGroupResource(ctx context.Context, clusterID, username string, groups []string, verb, apiGroup, resource, namespace string) (bool, error) {
	if ac.forcedErr != nil {
		return false, ac.forcedErr
	}
	if ac.alwaysAllow {
		return true, nil
	}
	if ac.alwaysDeny {
		return false, nil
	}
	if ac.predicate != nil {
		return ac.predicate(verb, apiGroup, resource, namespace), nil
	}
	if ac.checkFn != nil {
		return ac.checkFn(verb, apiGroup, resource, namespace)
	}

	return ac.check(ctx, accessCacheKey{clusterID: clusterID, username: username, verb: verb, resource: resource, apiGroup: apiGroup, namespace: namespace}, groups)
}

// A flight lasts until the review finishes or the last caller leaves. No
// caller owns another caller's cancellation or deadline.
type accessFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	allowed bool
	err     error
}

func (ac *AccessChecker) invalidateCluster(clusterID string) {
	ac.flightMu.Lock()
	defer ac.flightMu.Unlock()
	if ac.revisions == nil {
		ac.revisions = make(map[string]uint64)
	}
	ac.revisions[clusterID]++
	for key, f := range ac.flights {
		if key.clusterID == clusterID {
			f.cancel()
		}
	}
	// Prior-revision cache entries become unreachable and the ordinary
	// sweeper reclaims them at TTL, without scanning the cache on eviction.
}

func (ac *AccessChecker) revision(clusterID string) uint64 {
	ac.flightMu.Lock()
	defer ac.flightMu.Unlock()
	return ac.revisions[clusterID]
}

type freshAccessKey struct{}

func (ac *AccessChecker) check(ctx context.Context, key accessCacheKey, groups []string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if fresh, _ := ctx.Value(freshAccessKey{}).(bool); fresh {
		return ac.review(ctx, key, groups)
	}
	key.groups = sortedGroups(groups)
	ac.flightMu.Lock()
	key.revision = ac.revisions[key.clusterID]
	if val, ok := ac.cache.Load(key); ok {
		entry := val.(accessCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			ac.flightMu.Unlock()
			return entry.allowed, nil
		}
	}
	f := ac.flights[key]
	if f == nil {
		if ac.flights == nil {
			ac.flights = make(map[accessCacheKey]*accessFlight)
		}
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), accessCacheTTL)
		f = &accessFlight{done: make(chan struct{}), cancel: cancel}
		ac.flights[key] = f
		go ac.runReview(work, key, slices.Clone(groups), f)
	}
	f.waiters++
	ac.flightMu.Unlock()
	select {
	case <-ctx.Done():
		ac.flightMu.Lock()
		f.waiters--
		if f.waiters == 0 && ac.flights[key] == f {
			delete(ac.flights, key)
			f.cancel()
		}
		ac.flightMu.Unlock()
		return false, ctx.Err()
	case <-f.done:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if ac.revision(key.clusterID) != key.revision {
			return false, context.Canceled
		}
		return f.allowed, f.err
	}
}

func (ac *AccessChecker) runReview(ctx context.Context, key accessCacheKey, groups []string, f *accessFlight) {
	defer f.cancel()
	f.err = fmt.Errorf("access review failed")
	recoverutil.Safe(ac.logger, "access review", func() {
		f.allowed, f.err = ac.review(ctx, key, groups)
	})
	ac.flightMu.Lock()
	defer ac.flightMu.Unlock()
	if ac.flights[key] == f {
		delete(ac.flights, key)
	}
	if ctx.Err() != nil || ac.revisions[key.clusterID] != key.revision {
		f.allowed, f.err = false, context.Canceled
	} else if f.err == nil {
		ac.cache.Store(key, accessCacheEntry{allowed: f.allowed, expiresAt: time.Now().Add(accessCacheTTL)})
	}
	close(f.done)
}

func (ac *AccessChecker) review(ctx context.Context, key accessCacheKey, groups []string) (bool, error) {
	cs, err := ac.clientForCluster(ctx, key.clusterID, key.username, groups)
	if err != nil {
		return false, fmt.Errorf("creating client for access check: %w", err)
	}
	review := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: key.namespace, Verb: key.verb, Group: key.apiGroup, Resource: key.resource, Subresource: key.subresource,
			},
		},
	}
	result, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("SelfSubjectAccessReview for %s %s/%s in %q on cluster %q: %w", key.verb, key.apiGroup, key.resource, key.namespace, key.clusterID, err)
	}
	allowed := result.Status.Allowed
	ac.logger.Debug("access check", "cluster", key.clusterID, "user", key.username, "verb", key.verb, "group", key.apiGroup, "resource", key.resource, "subresource", key.subresource, "namespace", key.namespace, "allowed", allowed)
	return allowed, nil
}

// clientForCluster picks the SAR-issuing clientset for the given cluster.
// Local cluster ("", "local") routes through the local clientFactory;
// non-local routes through clusterRouter. F#9 security audit 2026-05-22.
func (ac *AccessChecker) clientForCluster(ctx context.Context, clusterID, username string, groups []string) (kubernetes.Interface, error) {
	if k8s.IsLocalClusterID(clusterID) {
		// nolint:cluster-routing local branch of this cluster-aware helper; remote clusters take clusterRouter below.
		return ac.clientFactory.ClientForUser(username, groups)
	}
	if ac.clusterRouter == nil {
		return nil, fmt.Errorf("non-local clusterID %q requested but AccessChecker has no ClusterRouter — RBAC for remote clusters unavailable", clusterID)
	}
	return ac.clusterRouter.ClientForCluster(ctx, clusterID, username, groups)
}

// NewAlwaysAllowAccessChecker returns an AccessChecker that permits every request.
// Intended for unit tests where RBAC is not under test.
func NewAlwaysAllowAccessChecker() *AccessChecker {
	return &AccessChecker{
		clientFactory: nil, // never used — CanAccess is short-circuited via alwaysAllow
		logger:        slog.Default(),
		alwaysAllow:   true,
	}
}

// NewAlwaysDenyAccessChecker returns an AccessChecker that denies every request.
// Intended for unit tests where RBAC denial is under test.
func NewAlwaysDenyAccessChecker() *AccessChecker {
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		alwaysDeny:    true,
	}
}

// NewDenyResourcesAccessChecker returns an AccessChecker that allows all
// requests except CanAccess calls for the named core resources (e.g.
// "poddisruptionbudgets"). Intended for tests covering selective RBAC
// denial on core resources while leaving everything else allowed.
func NewDenyResourcesAccessChecker(denied ...string) *AccessChecker {
	deny := make(map[string]bool, len(denied))
	for _, r := range denied {
		deny[r] = true
	}
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		alwaysAllow:   true, // allow everything not in denyResources
		denyResources: deny, // checked before alwaysAllow in CanAccess
	}
}

// NewPredicateAccessChecker returns an AccessChecker that consults the
// supplied predicate for every CanAccessGroupResource call. Intended for
// tests covering partial-RBAC scenarios (e.g., "user can list one CRD
// group but not another"). The predicate isn't consulted by the basic
// CanAccess method because no current test scenario needs it.
// NewErroringAccessChecker returns an AccessChecker whose every check fails
// with the supplied error, without denying anything.
//
// It exists because "denied" and "could not be determined" are different
// facts that a bool alone cannot carry, and callers have repeatedly collapsed
// the second into the first — producing a shortened list, or a refusal, that
// nothing distinguishes from a real answer. A caller that treats a broken
// check as a denial passes every test written with the always-deny fake; only
// this one tells them apart.
func NewErroringAccessChecker(err error) *AccessChecker {
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		forcedErr:     err,
	}
}

// NewRecordingAccessChecker returns an AccessChecker that allows every
// CanAccess call and passes each one's arguments to observe first. observe
// may be called concurrently. Intended for tests asserting which cluster and
// identity a permission check runs as; the deny fakes ignore both.
func NewRecordingAccessChecker(observe func(clusterID, username string, groups []string, verb, resource, namespace string)) *AccessChecker {
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		alwaysAllow:   true,
		observe:       observe,
	}
}

// NewCheckFuncAccessChecker returns an AccessChecker whose
// CanAccessGroupResource answers come from fn, an error included, so a test
// can fail some checks and answer others (a cluster-wide denial with
// per-namespace checks that cannot be made). CanAccess allows, as with the
// predicate fake. For testing only.
func NewCheckFuncAccessChecker(fn func(verb, apiGroup, resource, namespace string) (bool, error)) *AccessChecker {
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		checkFn:       fn,
	}
}

func NewPredicateAccessChecker(fn AccessPredicate) *AccessChecker {
	return &AccessChecker{
		clientFactory: nil,
		logger:        slog.Default(),
		predicate:     fn,
	}
}

// StartCacheSweeper runs a background goroutine that periodically removes
// expired entries from the access cache. Stops when ctx is cancelled.
func (ac *AccessChecker) StartCacheSweeper(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(accessCacheTTL)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				ac.cache.Range(func(key, val any) bool {
					if entry, ok := val.(accessCacheEntry); ok && now.After(entry.expiresAt) {
						ac.cache.Delete(key)
					}
					return true
				})
			}
		}
	}()
}

// sortedGroups returns a deterministic string representation of a groups slice
// for use as a cache key. Groups are sorted to ensure consistent keying.
func sortedGroups(groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	sorted := make([]string, len(groups))
	copy(sorted, groups)
	sort.Strings(sorted)
	var key strings.Builder
	for _, group := range sorted {
		key.WriteString(strconv.Itoa(len(group)))
		key.WriteByte(':')
		key.WriteString(group)
	}
	return key.String()
}

// apiGroupForResource returns the API group for common resource types.
func apiGroupForResource(resource string) string {
	switch resource {
	case "deployments", "statefulsets", "daemonsets", "replicasets":
		return "apps"
	case "jobs", "cronjobs":
		return "batch"
	case "ingresses", "networkpolicies":
		return "networking.k8s.io"
	case "poddisruptionbudgets":
		return "policy"
	case "storageclasses", "volumeattributesclasses":
		return "storage.k8s.io"
	case "horizontalpodautoscalers":
		return "autoscaling"
	case "endpointslices":
		return "discovery.k8s.io"
	case "validatingwebhookconfigurations", "mutatingwebhookconfigurations",
		"validatingadmissionpolicies", "validatingadmissionpolicybindings",
		"mutatingadmissionpolicies", "mutatingadmissionpolicybindings":
		return "admissionregistration.k8s.io"
	case "clustertrustbundles", "podcertificaterequests":
		return "certificates.k8s.io"
	case "storageversionmigrations":
		return "storagemigration.k8s.io"
	case "deviceclasses", "resourceslices", "devicetaintrules", "resourceclaims", "resourceclaimtemplates":
		return "resource.k8s.io"
	case "roles", "clusterroles", "rolebindings", "clusterrolebindings":
		return "rbac.authorization.k8s.io"
	case "prometheusrules", "servicemonitors", "podmonitors", "alertmanagers", "alertmanagerconfigs":
		return "monitoring.coreos.com"
	case "ciliumnetworkpolicies", "ciliumclusterwidenetworkpolicies": // clusterwide prepared for future use
		return "cilium.io"
	default:
		return "" // core API group
	}
}

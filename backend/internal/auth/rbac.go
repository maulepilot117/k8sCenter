package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	rbacCacheTTL     = 60 * time.Second
	rbacCacheMaxSize = 1000
)

// RBACSummary describes a user's permissions across the cluster.
type RBACSummary struct {
	ClusterScoped map[string][]string            `json:"clusterScoped"`
	Namespaces    map[string]map[string][]string `json:"namespaces"`
}

type rbacCacheEntry struct {
	summary   *RBACSummary
	expiresAt time.Time
}

// systemNamespacePrefixes are namespaces filtered from RBAC summaries.
var systemNamespacePrefixes = []string{"kube-"}

// resourceScope says whether a tracked kind lives in a namespace. It has no
// valid zero value, so an entry that leaves it unset is caught by
// TestTrackedResourcesAreClassified rather than read as namespaced.
type resourceScope int

const (
	namespaced resourceScope = iota + 1
	clusterScoped
)

// trackedKind is one resource type the RBAC summary reports on.
type trackedKind struct {
	// groups are the API groups that serve this resource; "" is the core
	// group. A rule grants the resource only when it names one of them (or
	// "*"), so a same-named resource in another group, such as
	// metrics.k8s.io pods, is not mistaken for it.
	groups []string
	scope  resourceScope
}

// servedBy reports whether a rule naming apiGroups covers this kind.
func (k trackedKind) servedBy(apiGroups []string) bool {
	for _, g := range apiGroups {
		if g == "*" || slices.Contains(k.groups, g) {
			return true
		}
	}
	return false
}

var (
	coreGroup       = []string{""}
	appsGroup       = []string{"apps"}
	batchGroup      = []string{"batch"}
	networkingGroup = []string{"networking.k8s.io"}
	rbacGroup       = []string{"rbac.authorization.k8s.io"}
)

// trackedResources are the resource types we check permissions for, keyed by
// plural resource name. Must include every kind the frontend renders in
// RESOURCE_COLUMNS and ACTIONS_BY_KIND.
var trackedResources = map[string]trackedKind{
	// Core
	"pods":                   {coreGroup, namespaced},
	"services":               {coreGroup, namespaced},
	"configmaps":             {coreGroup, namespaced},
	"secrets":                {coreGroup, namespaced},
	"persistentvolumeclaims": {coreGroup, namespaced},
	"endpoints":              {coreGroup, namespaced},
	"events":                 {[]string{"", "events.k8s.io"}, namespaced},
	"resourcequotas":         {coreGroup, namespaced},
	"limitranges":            {coreGroup, namespaced},
	"serviceaccounts":        {coreGroup, namespaced},
	"namespaces":             {coreGroup, clusterScoped},
	"nodes":                  {coreGroup, clusterScoped},
	"persistentvolumes":      {coreGroup, clusterScoped},
	// Apps
	"deployments":  {appsGroup, namespaced},
	"statefulsets": {appsGroup, namespaced},
	"daemonsets":   {appsGroup, namespaced},
	"replicasets":  {appsGroup, namespaced},
	// Batch
	"jobs":     {batchGroup, namespaced},
	"cronjobs": {batchGroup, namespaced},
	// Networking
	"ingresses":       {networkingGroup, namespaced},
	"networkpolicies": {networkingGroup, namespaced},
	// Policy
	"poddisruptionbudgets": {[]string{"policy"}, namespaced},
	// Autoscaling
	"horizontalpodautoscalers": {[]string{"autoscaling"}, namespaced},
	// Storage
	"storageclasses": {[]string{"storage.k8s.io"}, clusterScoped},
	// RBAC
	"roles":               {rbacGroup, namespaced},
	"rolebindings":        {rbacGroup, namespaced},
	"clusterroles":        {rbacGroup, clusterScoped},
	"clusterrolebindings": {rbacGroup, clusterScoped},
	// Discovery
	"endpointslices": {[]string{"discovery.k8s.io"}, namespaced},
}

// CanReadInNamespace reports whether perms, one namespace's entry in
// RBACSummary.Namespaces, grant get or list on at least one namespaced kind.
//
// Use it to decide whether a namespace's own data is readable. The mere
// presence of the namespace in the summary is not enough. A
// SelfSubjectRulesReview for a namespace also returns every
// ClusterRoleBinding rule, so the entry holds cluster-wide grants on
// cluster-scoped kinds (a namespace picker's "list namespaces", "get
// nodes"), which grant nothing in the namespace, and write-only grants.
func CanReadInNamespace(perms map[string][]string) bool {
	for resource, verbs := range perms {
		if kind, ok := trackedResources[resource]; !ok || kind.scope != namespaced {
			continue
		}
		for _, verb := range verbs {
			if verb == "get" || verb == "list" || verb == "*" {
				return true
			}
		}
	}
	return false
}

// clusterRulesNamespace is where the cluster-wide rules are asked for. A
// SelfSubjectRulesReview needs a namespace (an empty one is refused with "no
// namespace on request"), and its answer is the namespace's RoleBindings plus
// every ClusterRoleBinding. Asked of a namespace that holds no RoleBindings,
// it returns the ClusterRoleBinding rules alone: the grants that apply in
// every namespace and to cluster-scoped resources. The name holds a colon, so
// it is not a valid namespace name and no namespace (or RoleBinding in one)
// can ever exist under it; the API server does not validate the review's
// namespace (checked against v1.35), only that it is not empty.
const clusterRulesNamespace = "kubecenter:cluster-wide"

// RBACChecker queries Kubernetes RBAC permissions for users.
type RBACChecker struct {
	clientFactory interface {
		ClientForUser(username string, groups []string) (kubernetes.Interface, error)
	}
	mu     sync.RWMutex
	cache  map[string]rbacCacheEntry // keyed by username
	logger *slog.Logger
}

// NewRBACChecker creates a new RBACChecker.
func NewRBACChecker(clientFactory interface {
	ClientForUser(username string, groups []string) (kubernetes.Interface, error)
}, logger *slog.Logger) *RBACChecker {
	return &RBACChecker{
		clientFactory: clientFactory,
		cache:         make(map[string]rbacCacheEntry),
		logger:        logger,
	}
}

// GetSummary returns a RBAC permission summary for the given user.
// Uses SelfSubjectRulesReview (1 API call per namespace) instead of
// SelfSubjectAccessReview (1 call per resource per verb per namespace).
// Results are cached for 60 seconds per user.
func (rc *RBACChecker) GetSummary(ctx context.Context, user *User, namespaces []string) (*RBACSummary, error) {
	cacheKey := rbacCacheKey(user.KubernetesUsername, user.KubernetesGroups)
	rc.mu.RLock()
	entry, hit := rc.cache[cacheKey]
	fresh := hit && time.Now().Before(entry.expiresAt)
	rc.mu.RUnlock()
	if fresh {
		return entry.summary, nil
	}
	if hit {
		rc.mu.Lock()
		if current, ok := rc.cache[cacheKey]; ok && !time.Now().Before(current.expiresAt) {
			delete(rc.cache, cacheKey)
		}
		rc.mu.Unlock()
	}

	cs, err := rc.clientFactory.ClientForUser(user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		return nil, fmt.Errorf("creating client for RBAC check: %w", err)
	}

	summary := &RBACSummary{
		ClusterScoped: make(map[string][]string),
		Namespaces:    make(map[string]map[string][]string),
	}

	clusterRules, err := rc.getRulesForNamespace(ctx, cs, clusterRulesNamespace)
	if err != nil {
		rc.logger.Warn("failed to get cluster-scoped rules", "error", err, "user", user.Username)
	} else {
		for resource, verbs := range clusterRules {
			if len(verbs) > 0 {
				summary.ClusterScoped[resource] = verbs
			}
		}
	}

	// Keep the cluster review first. Each worker writes only its own slot.
	// A failed namespace is omitted. Never cache a cancelled partial walk.
	results := make([]map[string][]string, len(namespaces))
	err = RunPermissionChecks(ctx, len(namespaces), func(ctx context.Context, i int) error {
		ns := namespaces[i]
		if isSystemNamespace(ns) {
			return nil
		}
		rules, err := rc.getRulesForNamespace(ctx, cs, ns)
		if err != nil {
			rc.logger.Debug("failed to get rules for namespace", "namespace", ns, "error", err)
			return nil
		}
		results[i] = rules
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, perms := range results {
		if len(perms) > 0 {
			summary.Namespaces[namespaces[i]] = perms
		}
	}

	rc.mu.Lock()
	// Sample a bounded number of entries in Go's unspecified map order.
	// Prefer the earliest expiry in the sample. Global FIFO eviction thrashes
	// when a recurring scan is just larger than the cache. A concurrent fill
	// of this same key needs no eviction.
	if _, exists := rc.cache[cacheKey]; !exists && len(rc.cache) >= rbacCacheMaxSize {
		var victim string
		var earliest time.Time
		checked := 0
		for k, entry := range rc.cache {
			if checked == 0 || entry.expiresAt.Before(earliest) {
				victim, earliest = k, entry.expiresAt
			}
			checked++
			if checked == 8 {
				break
			}
		}
		delete(rc.cache, victim)
	}
	rc.cache[cacheKey] = rbacCacheEntry{
		summary:   summary,
		expiresAt: time.Now().Add(rbacCacheTTL),
	}
	rc.mu.Unlock()

	return summary, nil
}

// getRulesForNamespace uses SelfSubjectRulesReview to get all permissions
// in a single API call per namespace.
func (rc *RBACChecker) getRulesForNamespace(ctx context.Context, cs kubernetes.Interface, namespace string) (map[string][]string, error) {
	review := &authorizationv1.SelfSubjectRulesReview{
		Spec: authorizationv1.SelfSubjectRulesReviewSpec{
			Namespace: namespace,
		},
	}

	result, err := cs.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("SelfSubjectRulesReview for namespace %q: %w", namespace, err)
	}

	perms := make(map[string][]string)

	grant := func(resource string, verbs []string) {
		for _, verb := range verbs {
			perms[resource] = appendUnique(perms[resource], verb)
		}
	}
	// A rule grants a tracked resource only when it also names one of the
	// API groups that serve it: "list pods" in metrics.k8s.io is not core
	// pods, and resources ["*"] in node.k8s.io covers no tracked kind.
	for _, rule := range result.Status.ResourceRules {
		// A rule limited to named objects grants those objects only. The
		// summary is per kind, so recording it would claim the whole kind:
		// "get" on one ConfigMap would read as "get configmaps" in the UI
		// and admit the namespace to the notification feed.
		if len(rule.ResourceNames) > 0 {
			continue
		}
		for _, resource := range rule.Resources {
			if resource == "*" {
				for name, kind := range trackedResources {
					if kind.servedBy(rule.APIGroups) {
						grant(name, rule.Verbs)
					}
				}
				continue
			}
			if kind, ok := trackedResources[resource]; ok && kind.servedBy(rule.APIGroups) {
				grant(resource, rule.Verbs)
			}
		}
	}

	return perms, nil
}

func isSystemNamespace(ns string) bool {
	for _, prefix := range systemNamespacePrefixes {
		if strings.HasPrefix(ns, prefix) {
			return true
		}
	}
	return false
}

func appendUnique(slice []string, val string) []string {
	for _, v := range slice {
		if v == val {
			return slice
		}
	}
	return append(slice, val)
}

// rbacCacheKey produces a cache key from username + groups to avoid serving
// stale permissions when groups change (e.g., OIDC token refresh with new groups).
func rbacCacheKey(username string, groups []string) string {
	sorted := groups
	if !sort.StringsAreSorted(groups) {
		sorted = slices.Clone(groups)
		sort.Strings(sorted)
	}
	h := sha256.Sum256([]byte(username + "\x00" + strings.Join(sorted, "\x00")))
	return hex.EncodeToString(h[:16])
}

// GetNamespacePermissions returns permissions for a single namespace plus cluster-scoped.
// This is more efficient than GetSummary for the common case (frontend requesting permissions
// for the currently selected namespace). Checks the full-summary cache first to avoid
// redundant API calls; falls back to fresh SelfSubjectRulesReview if not cached.
func (rc *RBACChecker) GetNamespacePermissions(ctx context.Context, user *User, namespace string) (*RBACSummary, error) {
	// Check existing full-summary cache — if we have a warm entry, extract the subset
	cacheKey := rbacCacheKey(user.KubernetesUsername, user.KubernetesGroups)
	rc.mu.RLock()
	if entry, ok := rc.cache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		rc.mu.RUnlock()
		// Extract requested namespace + cluster-scoped from cached full summary
		result := &RBACSummary{
			ClusterScoped: entry.summary.ClusterScoped,
			Namespaces:    make(map[string]map[string][]string),
		}
		if nsPerms, ok := entry.summary.Namespaces[namespace]; ok {
			result.Namespaces[namespace] = nsPerms
		}
		return result, nil
	}
	rc.mu.RUnlock()

	cs, err := rc.clientFactory.ClientForUser(user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		return nil, fmt.Errorf("creating client for RBAC check: %w", err)
	}

	summary := &RBACSummary{
		ClusterScoped: make(map[string][]string),
		Namespaces:    make(map[string]map[string][]string),
	}

	clusterRules, err := rc.getRulesForNamespace(ctx, cs, clusterRulesNamespace)
	if err != nil {
		rc.logger.Warn("failed to get cluster-scoped rules", "error", err, "user", user.Username)
	} else {
		for resource, verbs := range clusterRules {
			if len(verbs) > 0 {
				summary.ClusterScoped[resource] = verbs
			}
		}
	}

	// Single namespace permissions
	if namespace != "" && !isSystemNamespace(namespace) {
		nsRules, err := rc.getRulesForNamespace(ctx, cs, namespace)
		if err != nil {
			rc.logger.Debug("failed to get rules for namespace", "namespace", namespace, "error", err)
		} else {
			nsPerms := make(map[string][]string)
			for resource, verbs := range nsRules {
				if len(verbs) > 0 {
					nsPerms[resource] = verbs
				}
			}
			if len(nsPerms) > 0 {
				summary.Namespaces[namespace] = nsPerms
			}
		}
	}

	return summary, nil
}

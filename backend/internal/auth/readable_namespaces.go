package auth

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/labels"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// ReadableNamespaces returns the namespaces user may see rows from: all is
// true for an admin, otherwise namespaces lists those where the user can get
// or list a namespaced kind (CanReadInNamespace). A namespace's summary entry
// alone is not enough: it also carries cluster-wide grants on cluster-scoped
// kinds, such as "list namespaces", which would admit every namespace.
//
// GetSummary only reviews the namespaces it is handed, so the cluster's
// namespace list comes from the informer cache. Called with nil it reviews
// none, and an empty result read as "no filter" once showed every non-admin
// every notification. So this returns a non-nil list for every non-admin,
// and callers must treat an empty list as "no namespaced rows".
//
// The summary skips kube-* namespaces, as it does for /auth/me, so a
// non-admin sees nothing from them.
func ReadableNamespaces(ctx context.Context, checker *RBACChecker, lister corev1listers.NamespaceLister, user *User) (namespaces []string, all bool, err error) {
	if IsAdmin(user) {
		return nil, true, nil
	}
	if lister == nil {
		return nil, false, errors.New("namespace lister not configured")
	}

	nsList, err := lister.List(labels.Everything())
	if err != nil {
		return nil, false, fmt.Errorf("list namespaces: %w", err)
	}
	clusterNamespaces := make([]string, len(nsList))
	for i, ns := range nsList {
		clusterNamespaces[i] = ns.Name
	}

	summary, err := checker.GetSummary(ctx, user, clusterNamespaces)
	if err != nil {
		return nil, false, fmt.Errorf("get RBAC summary: %w", err)
	}

	namespaces = make([]string, 0, len(summary.Namespaces))
	for ns, perms := range summary.Namespaces {
		if CanReadInNamespace(perms) {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces, false, nil
}

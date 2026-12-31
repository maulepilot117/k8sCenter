package helm

import (
	"context"
	"slices"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

// secretAccess is the part of resources.AccessChecker visibility uses.
type secretAccess interface {
	CanAccess(ctx context.Context, clusterID, username string, groups []string, verb, resource, namespace string) (bool, error)
}

// Visibility tells the notification feed which Helm alerts a user may see:
// those of local namespaces where they can list Secrets, as reading the
// release list there requires. It implements notifications.HelmVisibility.
type Visibility struct{ access secretAccess }

func NewVisibility(access secretAccess) *Visibility { return &Visibility{access: access} }

// SecretNamespaces returns the candidates where user can list Secrets on the
// local cluster. An admin is reported as such and asked nothing; one failed
// check fails the whole answer.
func (v *Visibility) SecretNamespaces(ctx context.Context, user *auth.User, candidates []string) ([]string, bool, error) {
	if auth.IsAdmin(user) {
		return nil, true, nil
	}
	// Check a bounded group at a time. Fold both results and errors in
	// candidate order so a fast later error cannot mask an earlier one.
	const width = 4
	var allowed []string
	for batch := range slices.Chunk(candidates, width) {
		var results [width]struct {
			visible bool
			err     error
		}
		err := auth.RunPermissionChecks(ctx, len(batch), func(ctx context.Context, i int) error {
			results[i].visible, results[i].err = v.access.CanAccess(ctx, k8s.LocalClusterID, user.KubernetesUsername, user.KubernetesGroups, "list", "secrets", batch[i])
			return nil
		})
		if err != nil {
			return nil, false, err
		}
		for i, ns := range batch {
			if results[i].err != nil {
				return nil, false, results[i].err
			}
			if results[i].visible {
				allowed = append(allowed, ns)
			}
		}
	}
	return allowed, false, nil
}

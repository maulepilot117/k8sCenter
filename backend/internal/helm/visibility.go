package helm

import (
	"context"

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
	var allowed []string
	for _, ns := range candidates {
		ok, err := v.access.CanAccess(ctx, k8s.LocalClusterID, user.KubernetesUsername, user.KubernetesGroups, "list", "secrets", ns)
		if err != nil {
			return nil, false, err
		}
		if ok {
			allowed = append(allowed, ns)
		}
	}
	return allowed, false, nil
}

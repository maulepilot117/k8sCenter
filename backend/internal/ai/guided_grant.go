package ai

import (
	"context"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CheckGuidedGrant verifies the shared allow pins selected or inherited by
// guided setup. Run after ValidPolicies and immediately before PutPolicies.
func (a *Service) CheckGuidedGrant(ctx context.Context, u *auth.User, p contract.PolicySet, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	i := slices.IndexFunc(p.Grants, func(g contract.ExportGrant) bool { return g.ID == id })
	if i < 0 || u == nil || !validIdentity(u.KubernetesUsername) {
		return contract.ErrDispatchDenied
	}
	current, err := a.Store.Policies(ctx, p.ClusterID)
	if err != nil {
		return err
	}
	if current.BindingID != p.BindingID || current.Generation != p.Generation || current.Revision < p.Revision {
		return contract.ErrConflict
	}
	if current.Revision > p.Revision {
		// This revision can no longer write. Let PutPolicies check the
		// original operation receipt or return a conflict under its lock.
		return nil
	}
	var pins []target
	for _, rule := range p.Grants[i].Rules {
		if rule.Effect != "allow" {
			continue
		}
		for _, raw := range rule.Targets {
			t, ok := parseTarget(raw)
			if !ok || t.uid == "absent" || t.gvr.Version != "v1" ||
				!(t.gvr.Group == "" && t.gvr.Resource == "pods" || t.gvr.Group == "apps" && t.gvr.Resource == "deployments") {
				return contract.ErrDispatchDenied
			}
			if !slices.Contains(pins, t) {
				if len(pins) >= 32 {
					return contract.ErrDispatchDenied
				}
				pins = append(pins, t)
			}
		}
	}
	if len(pins) == 0 {
		return contract.ErrDispatchDenied
	}
	if a.Clients == nil {
		return contract.ErrDispatchUnavailable
	}
	if ok, err := a.checkRegistration(ctx, u, contract.Scope{ClusterID: p.ClusterID, Generation: p.Generation}); err != nil {
		return err
	} else if !ok {
		return contract.ErrConflict
	}
	dyn, err := a.Clients.DynamicClientForCluster(ctx, p.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil || dyn == nil {
		return contract.ErrDispatchUnavailable
	}
	for _, pin := range pins {
		obj, err := dyn.Resource(pin.gvr).Namespace(pin.namespace).Get(ctx, pin.name, metav1.GetOptions{})
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) {
			return contract.ErrDispatchDenied
		}
		if err != nil {
			return contract.ErrDispatchUnavailable
		}
		if obj == nil || obj.GetNamespace() != pin.namespace || obj.GetName() != pin.name ||
			string(obj.GetUID()) != pin.uid || obj.GetDeletionTimestamp() != nil {
			return contract.ErrDispatchDenied
		}
		if pin.gvr.Resource == "pods" {
			containers, _, err := unstructured.NestedSlice(obj.Object, "spec", "containers")
			if err != nil || len(containers) != 1 {
				return contract.ErrDispatchDenied
			}
		}
	}
	return ctx.Err()
}

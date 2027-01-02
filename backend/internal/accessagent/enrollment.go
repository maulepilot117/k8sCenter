// Package accessagent reconciles only the slots provisioned by the target operator.
package accessagent

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	"golang.org/x/sync/errgroup"
	admission "k8s.io/api/admissionregistration/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

const (
	prefix       = "access.k8scenter.io/"
	guard        = "kc-access-guard"
	impersonator = "kc-impersonator"
)

var (
	errConfig    = errors.New("invalid target configuration")
	errOwnership = errors.New("unverified target ownership or role catalog")
	errGuard     = errors.New("admission guard missing or inactive")
	uuid         = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
)

type Config struct {
	InstallationID, TargetID, Generation, Marker string
	Origin, HubURL, ClientCert, ClientKey, HubCA string
	Namespaces                                   []string
	ClusterScope                                 bool
}

// Agent is driven serially. The hub leases each complete snapshot and
// persists pins across agent restarts. No credentials are persisted here.
type Agent struct {
	cfg            Config
	kube           kubernetes.Interface
	scopes         []string
	observedDigest string
	nextRenewal    time.Time
	revision       int64
	digest         string
}

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && raw == "https://"+u.Host
}

func New(cfg Config, kube kubernetes.Interface) (*Agent, error) {
	if kube == nil || !uuid.MatchString(cfg.InstallationID) || !uuid.MatchString(cfg.Marker) ||
		cfg.TargetID == "" || len(validation.IsValidLabelValue(cfg.TargetID)) > 0 || !validOrigin(cfg.HubURL) ||
		!validOrigin(cfg.Origin) || cfg.ClientCert == "" || cfg.ClientKey == "" || cfg.HubCA == "" {
		return nil, errConfig
	}
	if cfg.Generation != "local" {
		g, err := time.Parse(time.RFC3339Nano, cfg.Generation)
		if err != nil || g.UTC().Format(time.RFC3339Nano) != cfg.Generation {
			return nil, errConfig
		}
	}
	scopes := slices.Clone(cfg.Namespaces)
	slices.Sort(scopes)
	for i, ns := range scopes {
		if ns == "kc-access" || strings.HasPrefix(ns, "kube-") || len(validation.IsDNS1123Label(ns)) != 0 || i > 0 && ns == scopes[i-1] {
			return nil, errConfig
		}
	}
	if cfg.ClusterScope || len(scopes) == 0 || 2*len(scopes) > accesswire.MaxEntries {
		return nil, errConfig
	}
	return &Agent{cfg: cfg, kube: kube, scopes: scopes}, nil
}

func (a *Agent) owned(m metav1.ObjectMeta, dynamic bool) bool {
	if m.UID == "" || m.ResourceVersion == "" || m.DeletionTimestamp != nil ||
		m.Labels[prefix+"installation"] != a.cfg.InstallationID || m.Labels[prefix+"target"] != a.cfg.TargetID ||
		m.Annotations[prefix+"generation"] != a.cfg.Generation {
		return false
	}
	if !dynamic {
		return true
	}
	// Runtime objects are created once, outside the Helm release. Any other
	// controller or tracking metadata requires explicit operator review.
	if len(m.Labels) != 2 || len(m.Annotations) != 1 || len(m.OwnerReferences) != 0 || len(m.Finalizers) != 0 {
		return false
	}
	for _, f := range m.ManagedFields {
		manager := strings.ToLower(f.Manager)
		for _, name := range []string{"argocd", "flux", "helm", "kustomize-controller"} {
			if strings.Contains(manager, name) {
				return false
			}
		}
	}
	return true
}

func roleRef(name string) rbac.RoleRef {
	return rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: name}
}

func catalogRules(role string) []rbac.PolicyRule {
	read := []string{"get", "list", "watch"}
	rules := []rbac.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods", "services"}, Verbs: read},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets", "statefulsets", "daemonsets"}, Verbs: read},
	}
	if role == "kc-editor" {
		rules = append(rules, rbac.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale", "statefulsets/scale"}, Verbs: []string{"get", "update", "patch"}})
	}
	return rules
}

type observed struct {
	role        *rbac.ClusterRole
	guardDigest string
	entries     []accesswire.Entry
	slots       []slot
}

type slot struct {
	subjects []rbac.Subject
	update   func(context.Context, []rbac.Subject, bool, metav1.UpdateOptions) error
}

func (a *Agent) observe(ctx context.Context) (*observed, error) {
	marker, err := a.namespaceUID(ctx, "kube-system")
	if err != nil || marker != a.cfg.Marker {
		return nil, errOwnership
	}
	adm := a.kube.AdmissionregistrationV1()
	p, err := adm.ValidatingAdmissionPolicies().Get(ctx, guard, metav1.GetOptions{})
	if err != nil || !a.owned(p.ObjectMeta, false) || p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admission.Fail || len(p.Spec.Validations) == 0 {
		return nil, errGuard
	}
	pb, err := adm.ValidatingAdmissionPolicyBindings().Get(ctx, guard, metav1.GetOptions{})
	if err != nil || !a.owned(pb.ObjectMeta, false) || pb.Spec.PolicyName != guard || !slices.Contains(pb.Spec.ValidationActions, admission.Deny) {
		return nil, errGuard
	}
	api := a.kube.RbacV1()
	r, err := api.ClusterRoles().Get(ctx, impersonator, metav1.GetOptions{})
	if err != nil || !a.owned(r.ObjectMeta, true) || r.AggregationRule != nil || !safeRules(r.Rules) {
		return nil, errOwnership
	}
	b, err := api.ClusterRoleBindings().Get(ctx, impersonator, metav1.GetOptions{})
	sa := rbac.Subject{Kind: "ServiceAccount", Namespace: "kc-access", Name: "kc-request"}
	if err != nil || !a.owned(b.ObjectMeta, false) || b.RoleRef != roleRef(impersonator) || !slices.Equal(b.Subjects, []rbac.Subject{sa}) {
		return nil, errOwnership
	}
	o := &observed{
		role: r, guardDigest: accesswire.GuardDigest(string(r.UID), string(b.UID), string(p.UID), string(pb.UID)),
		entries: make([]accesswire.Entry, len(a.scopes)*2), slots: make([]slot, len(a.scopes)*2),
	}
	var roles [2]accesswire.Entry
	for i, name := range []string{"kc-editor", "kc-reader"} {
		obj, err := api.ClusterRoles().Get(ctx, name, metav1.GetOptions{})
		if err != nil || !a.owned(obj.ObjectMeta, false) || obj.AggregationRule != nil || obj.Annotations[prefix+"catalog"] != "v1" ||
			accesswire.RulesDigest(obj.Rules) != accesswire.RulesDigest(catalogRules(name)) {
			return nil, errOwnership
		}
		roles[i] = accesswire.Entry{Role: name, RoleUID: string(obj.UID), RulesDigest: accesswire.RulesDigest(obj.Rules), BindingName: name}
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for i, ns := range a.scopes {
		group.Go(func() error {
			var uid string
			if ns != "" {
				id, e := a.namespaceUID(ctx, ns)
				if e != nil {
					return e
				}
				uid = id
			}
			for j, e := range roles {
				e.Namespace, e.NamespaceUID = ns, uid
				s, err := a.readSlot(ctx, &e)
				if err != nil {
					return err
				}
				o.entries[2*i+j], o.slots[2*i+j] = e, s
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return o, nil
}

func (a *Agent) namespaceUID(ctx context.Context, name string) (string, error) {
	ns, err := a.kube.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil || ns.UID == "" || ns.DeletionTimestamp != nil {
		return "", errOwnership
	}
	return string(ns.UID), nil
}

// Capture the exact object read, including resourceVersion. The hub never
// chooses a Kubernetes object name, namespace, role reference or UID.
func (a *Agent) readSlot(ctx context.Context, e *accesswire.Entry) (slot, error) {
	var s slot
	client := a.kube.RbacV1().RoleBindings(e.Namespace)
	obj, err := client.Get(ctx, e.Role, metav1.GetOptions{})
	if err != nil {
		return s, errOwnership
	}
	meta, ref := obj.ObjectMeta, obj.RoleRef
	s.subjects = obj.Subjects
	s.update = func(ctx context.Context, subjects []rbac.Subject, probe bool, opt metav1.UpdateOptions) error {
		clone := obj.DeepCopy()
		clone.Subjects = subjects
		if probe {
			clone.Labels[prefix+"probe"] = "test"
		}
		_, err := client.Update(ctx, clone, opt)
		return err
	}
	if !a.owned(meta, true) || meta.Name != e.Role || meta.Namespace != e.Namespace || ref != roleRef(e.Role) || !safeSubjects(s.subjects) {
		return slot{}, errOwnership
	}
	e.BindingUID = string(meta.UID)
	return s, nil
}

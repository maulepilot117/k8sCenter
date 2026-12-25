package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	authz "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
)

// The operator mounts a JSON array in the backend only. A delegate is a
// fixed impersonated User, never a bearer token or an arbitrary subject.
type monitorApproval struct {
	ID            string                   `json:"id"`
	OwnerID       string                   `json:"ownerId"`
	OwnerUsername string                   `json:"ownerUsername"`
	ClusterID     string                   `json:"clusterId"`
	Generation    string                   `json:"generation"`
	BindingID     string                   `json:"bindingId"`
	GrantID       string                   `json:"grantId"`
	AssignmentID  string                   `json:"assignmentId,omitempty"`
	RouteID       string                   `json:"routeId"`
	RouteRev      int64                    `json:"routeRev"`
	Source        string                   `json:"source"`
	Target        string                   `json:"target"`
	Budget        contract.Usage           `json:"budget"`
	Unattended    bool                     `json:"unattended"`
	ExpiresAt     time.Time                `json:"expiresAt"`
	Collection    *contract.CollectionRule `json:"collection,omitempty"`
	Delivery      contract.DeliveryRule    `json:"delivery,omitzero"`
}

func monitorTool(source string) (string, string) {
	switch source {
	case "continuous":
		return "logs", "logs"
	case "scheduled":
		return "deployment-status", "status"
	default:
		return "metadata", "metadata"
	}
}

func readMonitorApproval(path string, m contract.Monitor) (monitorApproval, error) {
	var zero, selected monitorApproval
	deny := contract.ErrDispatchDenied
	file, err := os.Open(path)
	if err != nil {
		return zero, deny
	}
	defer file.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return zero, deny
	}
	var approvals []monitorApproval
	if strict, err := kjson.UnmarshalStrict(raw, &approvals); err != nil || len(strict) != 0 {
		return zero, deny
	}
	canonical := func(id string) bool {
		v, err := uuid.Parse(id)
		return err == nil && v != uuid.Nil && v.String() == id
	}
	seen := map[string]bool{}
	for _, a := range approvals {
		_, _, _, uid, kind := ai.NativeTarget(a.Target)
		_, field := monitorTool(a.Source)
		config := contract.MonitorConfig{Target: a.Target, Source: a.Source, Collection: a.Collection, Budget: a.Budget, Fields: []string{field, "output"}}
		slices.Sort(config.Fields)
		if len(validation.IsDNS1123Label(a.ID)) != 0 || seen[a.ID] || !canonical(a.GrantID) || !canonical(a.RouteID) || a.RouteRev < 1 ||
			a.AssignmentID != "" && !canonical(a.AssignmentID) || a.ExpiresAt.IsZero() || !a.Budget.ValidMaximum() || !a.Budget.CostKnown ||
			kind == "" || uid == "absent" || a.Source == "rollout" && kind != "Deployment" || !ValidCollection(config) ||
			!a.Delivery.Valid() || a.Delivery.RecipientID != "" && a.Delivery.RecipientID != a.OwnerID ||
			strings.HasPrefix(a.OwnerUsername, "kubecenter-monitor:") {
			return zero, deny
		}
		for _, id := range []string{a.OwnerID, a.OwnerUsername, a.ClusterID, a.Generation, a.BindingID} {
			if id == "" || len(id) > 1024 || strings.TrimSpace(id) != id || strings.ContainsAny(id, "\r\n\x00") {
				return zero, deny
			}
		}
		seen[a.ID] = true
		if a.ID == m.Config.IdentityID {
			a.ExpiresAt = a.ExpiresAt.UTC()
			selected = a
		}
	}
	// Reservations must match the operator's estimate exactly. A smaller
	// declared cost would let the same request reserve less than approved.
	c := m.Config
	if !selected.ExpiresAt.After(time.Now()) || selected.ClusterID != m.ClusterID || selected.OwnerID != m.OwnerID ||
		selected.Source != c.Source || selected.Target != c.Target || selected.GrantID != c.GrantID || selected.AssignmentID != c.AssignmentID ||
		c.Unattended && !selected.Unattended || c.Budget != selected.Budget ||
		!ValidCollection(c) || !reflect.DeepEqual(c.Collection, selected.Collection) || c.Delivery != selected.Delivery {
		return zero, deny
	}
	return selected, nil
}

// Eligible checks each effective target with Kubernetes. Narrow the first
// allow before those reads so even a broad grant cannot cause background
// access to unrelated objects. All denies and assignment rules still apply.
type monitorPolicyStore struct {
	ai.PolicyStore
	approval monitorApproval
}

func (s monitorPolicyStore) Policies(ctx context.Context, cluster string) (contract.PolicySet, error) {
	p, err := s.PolicyStore.Policies(ctx, cluster)
	a := s.approval
	if err != nil || cluster != a.ClusterID || p.ClusterID != a.ClusterID || p.BindingID != a.BindingID || p.Generation != a.Generation || !ai.ValidPolicies(p) {
		return contract.PolicySet{}, contract.ErrDispatchDenied
	}
	_, ns, _, _, _ := ai.NativeTarget(a.Target)
	tool, field := monitorTool(a.Source)
	for _, g := range p.Grants {
		if g.ID != a.GrantID || g.RouteID != a.RouteID || g.RouteRev != a.RouteRev {
			continue
		}
		for i, r := range g.Rules {
			if r.Effect != "allow" {
				continue
			}
			if !slices.Contains(r.Namespaces, ns) || !slices.Contains(r.Targets, a.Target) || !slices.Contains(r.Tools, tool) ||
				!slices.Contains(r.Fields, field) || !slices.Contains(r.Fields, "output") {
				break
			}
			r.Targets = []string{a.Target}
			r.Namespaces = []string{ns}
			r.Tools = []string{tool}
			r.Fields = []string{field, "output"}
			slices.Sort(r.Fields)
			g.Rules = slices.Clone(g.Rules)
			g.Rules[i] = r
			p.Grants = []contract.ExportGrant{g}
			return p, nil
		}
	}
	return contract.PolicySet{}, contract.ErrDispatchDenied
}

func checkMonitorTarget(ctx context.Context, clients k8s.ClusterClients, a monitorApproval, owner *auth.User) error {
	deny := contract.ErrDispatchDenied
	gvr, ns, name, uid, kind := ai.NativeTarget(a.Target)
	delegate := "kubecenter-monitor:" + a.ID
	for _, subject := range []auth.User{*owner, {KubernetesUsername: delegate}} {
		user, groups := subject.KubernetesUsername, subject.KubernetesGroups
		c, err := clients.ClientForCluster(ctx, a.ClusterID, user, groups)
		if err != nil || c == nil {
			return deny
		}
		subs := []string{""}
		if a.Source == "continuous" {
			subs = append(subs, "log")
		}
		for _, sub := range subs {
			review, err := c.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authz.SelfSubjectAccessReview{
				Spec: authz.SelfSubjectAccessReviewSpec{ResourceAttributes: &authz.ResourceAttributes{
					Verb: "get", Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Namespace: ns, Name: name, Subresource: sub,
				}},
			}, metav1.CreateOptions{})
			if err != nil || review == nil || !review.Status.Allowed || review.Status.Denied || review.Status.EvaluationError != "" {
				return deny
			}
		}
	}
	// Eligible already read the pinned UID as the owner. The delegated user
	// must independently be able to read that exact resource and generation.
	client, err := clients.DynamicClientForCluster(ctx, a.ClusterID, delegate, nil)
	if err != nil || client == nil {
		return deny
	}
	obj, err := client.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil || obj == nil || obj.GetAPIVersion() != gvr.GroupVersion().String() || obj.GetKind() != kind ||
		obj.GetNamespace() != ns || obj.GetName() != name || string(obj.GetUID()) != uid {
		return deny
	}
	schema, err := clients.TargetSchemaFor(ctx, a.ClusterID, delegate, nil)
	if err != nil || schema == nil || schema.ClusterID != a.ClusterID || schema.Generation != a.Generation {
		return deny
	}
	return nil
}

// NewAuthority returns a fresh, read-only decision on every call. The pin
// identifies the approval and live membership. It grants no login authority.
func NewAuthority(service *ai.Service, path string, owner func(context.Context, string, string) (*auth.User, error)) Authority {
	return func(ctx context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
		var zero contract.Decision
		deny := contract.ErrDispatchDenied
		if service == nil || service.Store == nil || service.Clients == nil || service.Router == nil || service.Router.Store == nil ||
			service.Agents == nil || owner == nil || ctx.Err() != nil {
			return nil, zero, deny
		}
		a, err := readMonitorApproval(path, m)
		if err != nil {
			return nil, zero, deny
		}
		u, err := owner(ctx, a.OwnerID, a.OwnerUsername)
		if err != nil || u == nil || u.Scope != "" || u.ID != a.OwnerID || u.KubernetesUsername != a.OwnerUsername || u.SessionID != "" ||
			u.Provider != "local" {
			return nil, zero, deny
		}
		current := auth.User{ID: u.ID, Provider: u.Provider, KubernetesUsername: u.KubernetesUsername,
			KubernetesGroups: slices.Clone(u.KubernetesGroups)}
		slices.Sort(current.KubernetesGroups)
		raw, err := json.Marshal([]any{a, current.KubernetesGroups})
		if err != nil {
			return nil, zero, deny
		}
		current.SessionID = fmt.Sprintf("monitor:%x", sha256.Sum256(raw))

		scoped := *service
		scoped.Store = monitorPolicyStore{service.Store, a}
		d, err := scoped.Eligible(ctx, &current, a.ClusterID, a.GrantID, a.AssignmentID)
		tool, _ := monitorTool(a.Source)
		if err != nil || !d.Allowed || d.Level < 1 || !slices.Equal(d.Scope.Tools, []string{tool}) ||
			a.Source == "continuous" && (d.Scope.Profile != "extended" && (d.Scope.Profile != "balanced" || a.Collection.MaxBytes > 16<<10)) ||
			!slices.Equal(d.Scope.Fields, m.Config.Fields) || !slices.Equal(d.Scope.Targets, []string{a.Target}) ||
			checkMonitorTarget(ctx, service.Clients, a, &current) != nil {
			return nil, zero, deny
		}
		c, err := service.Router.Store.Connection(ctx, a.OwnerID, a.RouteID, a.RouteRev)
		if err != nil || !c.Shared || c.Revoked || !c.HasCredential || c.ID != a.RouteID || c.Revision != a.RouteRev {
			return nil, zero, deny
		}
		agent, err := service.Agents.Pinned(ctx, d.Scope.AgentID, d.Scope.AgentRev)
		if err != nil {
			return nil, zero, deny
		}
		d.Level = 1
		d.Scope.MaxBytes = min(agent.Config.MaxBytes, m.Config.Budget.Bytes)
		if a.ExpiresAt.Before(d.Scope.ExpiresAt) {
			d.Scope.ExpiresAt = a.ExpiresAt
		}
		// A slow cluster read can outlive a group or directory change.
		refreshed, err := owner(ctx, a.OwnerID, a.OwnerUsername)
		if err != nil || refreshed == nil || refreshed.Scope != "" || refreshed.SessionID != "" ||
			refreshed.ID != current.ID || refreshed.KubernetesUsername != current.KubernetesUsername || refreshed.Provider != current.Provider ||
			!slices.Equal(slices.Sorted(slices.Values(refreshed.KubernetesGroups)), current.KubernetesGroups) {
			return nil, zero, deny
		}
		live, err := readMonitorApproval(path, m)
		if err != nil || !reflect.DeepEqual(live, a) || ctx.Err() != nil || !d.Scope.ExpiresAt.After(time.Now()) {
			return nil, zero, deny
		}
		return &current, d, nil
	}
}

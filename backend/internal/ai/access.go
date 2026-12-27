package ai

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// readSelectors is the complete set of permissions for one interactive read.
// Related resources are evidence sources, never additional selectable roots.
func readSelectors(intent, raw string) (contract.Scope, bool) {
	q := contract.Scope{Intent: intent, ContextTarget: raw, AgentRev: 1, Profile: "restricted", MaxBytes: 1 << 20,
		Fields: []string{"prompt", "instructions", "output"}}
	switch intent {
	case "chat":
		q.AgentID = "general"
		return q, raw == ""
	case "investigate":
		if !AnalysisTarget("metadata", raw) {
			return contract.Scope{}, false
		}
		_, ns, _, _, kind := NativeTarget(raw)
		q.AgentID = "sre"
		q.Namespaces = []string{ns}
		q.Targets = []string{raw}
		q.Tools = []string{"metadata", "events"}
		q.Fields = append(q.Fields, "metadata", "event")
		if kind == "Deployment" {
			q.Tools = append(q.Tools, "deployment-status")
			q.Fields = append(q.Fields, "status")
		}
		if kind == "Deployment" || kind == "Pod" {
			q.Tools = append(q.Tools, "dependency-graph")
			q.Fields = append(q.Fields, "graph")
		}
		return q, true
	default:
		return contract.Scope{}, false
	}
}

func validReadShape(q contract.Scope) bool {
	expected, ok := readSelectors(q.Intent, q.ContextTarget)
	return ok && validModelReference(q) && validIdentity(q.ReadPrincipal) &&
		validUUID(q.BindingID) && validUUID(q.RouteID) && q.LogUntil.IsZero() &&
		q.AgentID == expected.AgentID && q.AgentRev == expected.AgentRev && q.Profile == expected.Profile &&
		q.MaxBytes > 0 && q.MaxBytes <= expected.MaxBytes &&
		slices.Equal(q.Namespaces, expected.Namespaces) && slices.Equal(q.Targets, expected.Targets) &&
		slices.Equal(q.Tools, expected.Tools) && slices.Equal(q.Fields, expected.Fields)
}

// ResolveRead authorizes only the selected model and an optional exact root.
// A read decision is neither a transfer consent nor a grant for a background job.
func (s *Service) ResolveRead(ctx context.Context, u *auth.User, cluster string, in InvestigationInput) (contract.Decision, error) {
	if in.GrantID != "" || in.AssignmentID != "" || in.PolicyRev != 0 || in.Tool != "" || in.MemoryID != "" ||
		in.Since != "" || in.Until != "" || in.Resume || in.JobID != "" || in.Intent == "investigate" && in.Generation == "" {
		return denied(), contract.ErrDispatchDenied
	}
	q, ok := readSelectors(in.Intent, in.Target)
	if !ok || u == nil {
		return denied(), contract.ErrDispatchDenied
	}
	q.ActorID, q.SessionID, q.ReadPrincipal = u.ID, u.SessionID, u.KubernetesUsername
	q.ClusterID, q.Generation = cluster, in.Generation
	q.AccessID, q.AccessRev = in.AccessID, in.AccessRev
	return s.resolveLiveRead(ctx, u, q, true)
}

func sameReadIdentity(a, b *auth.User) bool {
	return a != nil && b != nil && a.Scope == "" && b.Scope == "" &&
		a.ID == b.ID && a.SessionID == b.SessionID && a.SessionEpoch == b.SessionEpoch &&
		a.KubernetesUsername == b.KubernetesUsername && slices.Equal(a.KubernetesGroups, b.KubernetesGroups)
}

// RecheckRead preserves the original session and deadline for work in flight.
func (s *Service) RecheckRead(ctx context.Context, u *auth.User, q contract.Scope) error {
	if !validModelReference(q) || !validScope(q, time.Now()) || q.Since.IsZero() || !q.Until.Equal(q.ExpiresAt) {
		return contract.ErrDispatchDenied
	}
	// Native collectors may impersonate the context user after this check.
	if caller, ok := auth.UserFromContext(ctx); ok && !sameReadIdentity(caller, u) {
		return contract.ErrDispatchDenied
	}
	_, err := s.resolveLiveRead(ctx, u, q, false)
	return err
}

// History requires a new live session decision. The original destination,
// principal and resource pins still apply. This cannot resume an agent run.
func (s *Service) recheckHistoryRead(ctx context.Context, u *auth.User, q contract.Scope) (contract.Decision, error) {
	if u == nil || !validReadShape(q) {
		return denied(), contract.ErrDispatchDenied
	}
	q.SessionID, q.AgentPin = u.SessionID, ""
	q.ExpiresAt = time.Time{}
	return s.resolveLiveRead(ctx, u, q, false)
}

func (s *Service) resolveLiveRead(ctx context.Context, u *auth.User, q contract.Scope, initial bool) (contract.Decision, error) {
	if s == nil || s.Session == nil || s.Router == nil || s.Store == nil {
		return denied(), contract.ErrDispatchUnavailable
	}
	store, ok := s.Router.Store.(interface {
		ModelAccess(context.Context, string, string, string) (contract.ModelAccess, error)
	})
	if !ok {
		return denied(), contract.ErrDispatchUnavailable
	}
	if u == nil || u.Scope != "" || !validIdentity(q.ActorID) || !validIdentity(q.SessionID) ||
		!validIdentity(q.ClusterID) || !validIdentity(q.ReadPrincipal) || !validModelReference(q) ||
		u.ID != q.ActorID || u.SessionID != q.SessionID || u.KubernetesUsername != q.ReadPrincipal {
		return denied(), contract.ErrDispatchDenied
	}
	live, end, err := s.Session(ctx, q.ActorID, q.SessionID)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err != nil || !sameReadIdentity(live, u) || !end.After(now) {
		return denied(), contract.ErrDispatchDenied
	}
	q.Groups = slices.Clone(live.KubernetesGroups)
	limit := now.Add(15 * time.Minute)
	if end.Before(limit) {
		limit = end.UTC().Truncate(time.Microsecond)
	}
	if q.ExpiresAt.IsZero() {
		q.Since, q.Until, q.ExpiresAt = now.Add(-time.Hour), limit, limit
	} else if q.ExpiresAt.After(limit) {
		return denied(), contract.ErrDispatchDenied
	}

	// ModelAccess checks explicit audience and resolves the effective payer
	// transactionally. Its audience list is redacted for non-owners.
	a, err := store.ModelAccess(ctx, q.ActorID, q.ClusterID, q.AccessID)
	if err != nil {
		return denied(), dispatchError(err)
	}
	if a.ID != q.AccessID || a.Revision != q.AccessRev || a.ClusterID != q.ClusterID ||
		a.Governed || !validUUID(a.PolicyID) || a.DataScope != contract.ModelSummaries && !(q.Intent == "chat" && a.DataScope == contract.ModelChat) {
		return denied(), contract.ErrDispatchDenied
	}
	p, err := s.Store.Policies(ctx, q.ClusterID)
	if err != nil {
		return denied(), dispatchError(err)
	}
	// Explicit policies stay on the grant path until an administrator migrates them.
	if !ValidPolicies(p) || len(p.Grants) != 0 || p.ClusterID != q.ClusterID || p.Generation != a.Generation ||
		p.BindingID != a.BindingID || p.Revision != a.PolicyRev {
		return denied(), contract.ErrDispatchDenied
	}
	if initial {
		if q.Generation != "" && q.Generation != a.Generation {
			return denied(), contract.ErrDispatchDenied
		}
		q.Generation, q.BindingID, q.PolicyRev = a.Generation, a.BindingID, a.PolicyRev
		q.Model, q.RouteID, q.RouteRev = a.Model, a.RouteID, a.RouteRev
	} else if q.Generation != a.Generation || q.BindingID != a.BindingID || q.PolicyRev != a.PolicyRev ||
		q.Model != a.Model || q.RouteID != a.RouteID || q.RouteRev != a.RouteRev {
		return denied(), contract.ErrDispatchDenied
	}
	if !validScope(q, time.Now()) || !s.readDestination(ctx, q.ActorID, a) || ctx.Err() != nil || !q.ExpiresAt.After(time.Now()) {
		return denied(), contract.ErrDispatchDenied
	}
	d := contract.Decision{Allowed: true, Level: 1, Scope: q}
	if q.Intent == "chat" {
		return d, nil
	}
	if s.Clients == nil {
		return denied(), contract.ErrDispatchUnavailable
	}
	d, err = s.checkTargets(ctx, live, d)
	if err != nil {
		return denied(), dispatchError(err)
	}
	if !d.Allowed {
		return denied(), contract.ErrDispatchDenied
	}
	// checkTargets fences registration and policy changes. A model can also
	// be unshared or its payer changed independently during the Kubernetes GET.
	current, err := store.ModelAccess(ctx, q.ActorID, q.ClusterID, q.AccessID)
	if err != nil {
		return denied(), dispatchError(err)
	}
	if !reflect.DeepEqual(current, a) || ctx.Err() != nil || !q.ExpiresAt.After(time.Now()) {
		return denied(), contract.ErrDispatchDenied
	}
	return d, nil
}

// Enforce installation routing restrictions without decrypting a credential.
func (s *Service) readDestination(ctx context.Context, actor string, a contract.ModelAccess) bool {
	c, err := s.Router.Store.Connection(ctx, actor, a.RouteID, a.RouteRev)
	if err != nil || c.ID != a.RouteID || c.Revision != a.RouteRev || c.Revoked || !c.HasCredential ||
		!validUUID(a.TemplateID) || a.TemplateRev < 1 || !validIdentity(a.OwnerID) {
		return false
	}
	if approved, err := s.Router.Prepare(c); err != nil || approved != c {
		return false
	}
	switch a.Billing {
	case contract.SharedCredential:
		return c.Shared && c.OwnerID == a.OwnerID && c.ID == a.TemplateID && c.Revision == a.TemplateRev
	case contract.PersonalKey:
		return !c.Shared && c.OwnerID == actor && c.TemplateID == a.TemplateID && c.TemplateRev == a.TemplateRev
	default:
		return false
	}
}

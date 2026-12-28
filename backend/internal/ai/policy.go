// Package ai owns export authorization. Eligibility is neither user consent
// nor authorization to contact a provider.
package ai

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
)

type PolicyStore interface {
	Policies(context.Context, string) (contract.PolicySet, error)
	PutPolicies(context.Context, string, contract.PolicySet) error
}

type Service struct {
	Pause          *PauseController
	Operations     func(context.Context) (Operations, error)
	Session        func(context.Context, string, string) (*auth.User, time.Time, error)
	Investigations *Investigations
	Agents         *Registry
	Transfers      Transfers
	Router         *Router
	Store          PolicyStore
	Clients        k8s.ClusterClients
	Audit          AuditStore
	Usage          UsageReader
}

func denied() contract.Decision { return contract.Decision{Reason: "export_denied"} }

func subset(want, allowed []string) bool {
	return !slices.Contains(want, "") && sets.New(allowed...).HasAll(want...)
}

func knownProfile(profile string) bool {
	return profile == "restricted" || profile == "balanced" || profile == "extended"
}

func intersect(a, b []string) []string {
	return sets.List(sets.New(a...).Intersection(sets.New(b...)))
}

func matchesSubject(r contract.Policy, s contract.Scope) bool {
	return (len(r.ActorIDs) == 0 || slices.Contains(r.ActorIDs, s.ActorID)) &&
		(len(r.Groups) == 0 || slices.ContainsFunc(r.Groups, func(g string) bool {
			return g != "" && slices.Contains(s.Groups, g)
		}))
}

// Validate before matching. An omitted deny selector is a wildcard, but a
// malformed element must never silently turn a restriction into a non-match.
func validSelectors(r contract.Policy) bool {
	if r.Profile != "" && !knownProfile(r.Profile) {
		return false
	}
	for _, namespace := range r.Namespaces {
		if len(validation.IsDNS1123Label(namespace)) != 0 {
			return false
		}
	}
	for _, values := range [][]string{r.ActorIDs, r.Groups, r.Tools, r.Fields} {
		for _, value := range values {
			if value == "" || strings.TrimSpace(value) != value {
				return false
			}
		}
	}
	for _, raw := range r.Targets {
		t, ok := parseTarget(raw)
		if !ok || (r.Effect == "allow" || len(r.Namespaces) != 0) && !slices.Contains(r.Namespaces, t.namespace) {
			return false
		}
	}
	return true
}

// An omitted deny selector matches everything. Any overlap inside each
// specified dimension blocks the request as a whole.
func denyApplies(r contract.Policy, s contract.Scope) bool {
	return matchesSubject(r, s) && r.DenyMatchesData(s)
}

// Snapshot every mutable selector. Later changes to a collector's request
// or to a loaded policy must not expand a decision or its evidence.
func cloneScope(s contract.Scope) contract.Scope {
	s.Groups = slices.Clone(s.Groups)
	s.Namespaces = slices.Clone(s.Namespaces)
	s.Targets = slices.Clone(s.Targets)
	s.Fields = slices.Clone(s.Fields)
	s.Tools = slices.Clone(s.Tools)
	return s
}

func validScope(s contract.Scope, now time.Time) bool {
	if !validIdentity(s.ActorID) || !validIdentity(s.SessionID) ||
		!validIdentity(s.ClusterID) || !validIdentity(s.Generation) || !validIdentity(s.BindingID) ||
		s.PolicyRev < 1 || !validIdentity(s.RouteID) || s.RouteRev < 1 || s.AssignmentID != "" && !validUUID(s.AssignmentID) ||
		!validIdentity(s.Model) || !validIdentity(s.AgentID) || s.AgentRev < 1 ||
		!knownProfile(s.Profile) || len(s.Fields) == 0 || !s.ExpiresAt.After(now) ||
		s.MaxBytes < 0 || (!s.Until.IsZero() && s.Until.Before(s.Since)) {
		return false
	}
	if s.AccessID != "" || s.AccessRev != 0 || s.ReadPrincipal != "" {
		if !validReadShape(s) {
			return false
		}
	} else if s.Intent == "chat" || len(s.Namespaces) == 0 || len(s.Targets) == 0 {
		return false
	}
	for _, raw := range s.Targets {
		t, ok := parseTarget(raw)
		if !ok || !slices.Contains(s.Namespaces, t.namespace) {
			return false
		}
	}
	return true
}

// Decide admits a requested scope only if it fits entirely inside the
// intersection. Never quietly drop a requested target or field.
func Decide(s contract.Scope, rules []contract.Policy) contract.Decision {
	now := time.Now()
	if len(rules) == 0 || s.AccessID != "" || !validScope(s, now) {
		return denied()
	}
	d := contract.Decision{Scope: cloneScope(s), Level: 3}
	for _, r := range rules {
		if !validSelectors(r) {
			return denied()
		}
		if r.Effect == "deny" {
			if (r.ExpiresAt.IsZero() || r.ExpiresAt.After(now)) && denyApplies(r, s) {
				return denied()
			}
			continue
		}
		if r.Effect != "allow" || r.Profile != s.Profile || !r.ExpiresAt.After(now) ||
			len(r.ActorIDs)+len(r.Groups) == 0 || !matchesSubject(r, s) ||
			!subset(s.Namespaces, r.Namespaces) || !subset(s.Targets, r.Targets) ||
			!subset(s.Tools, r.Tools) || !subset(s.Fields, r.Fields) {
			return denied()
		}
		level := 1
		if r.MaxLevel != nil {
			level = *r.MaxLevel
		}
		if level <= 0 || level > 3 {
			return denied()
		}
		d.Allowed = true
		d.Level = min(d.Level, level)
		d.Strict = d.Strict || r.Strict
		if r.ExpiresAt.Before(d.Scope.ExpiresAt) {
			d.Scope.ExpiresAt = r.ExpiresAt
		}
	}
	if !d.Allowed {
		return denied()
	}
	return d
}

type target struct {
	gvr                  schema.GroupVersionResource
	namespace, name, uid string
}

// Pins name a single namespaced object. The final component is its UID,
// or the reserved "absent" marker for a creation preview only.
func parseTarget(raw string) (target, bool) {
	p := strings.Split(raw, "/")
	if len(p) != 6 || len(validation.IsDNS1123Subdomain(p[0])) != 0 ||
		len(validation.IsDNS1123Label(p[1])) != 0 || len(validation.IsDNS1123Label(p[2])) != 0 ||
		len(validation.IsDNS1123Label(p[3])) != 0 || len(validation.IsDNS1123Subdomain(p[4])) != 0 ||
		len(validation.IsDNS1123Subdomain(p[5])) != 0 || p[2] == "secrets" {
		return target{}, false
	}
	if p[0] == "core" {
		p[0] = ""
	}
	return target{schema.GroupVersionResource{Group: p[0], Version: p[1], Resource: p[2]}, p[3], p[4], p[5]}, true
}

func validIdentity(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func validRules(rules []contract.Policy) bool {
	if len(rules) > 32 {
		return false
	}
	for _, r := range rules {
		if !validSelectors(r) {
			return false
		}
		if r.Effect == "deny" {
			continue
		}
		if r.Effect != "allow" || len(r.ActorIDs)+len(r.Groups) == 0 || r.ExpiresAt.IsZero() ||
			r.MaxLevel != nil && (*r.MaxLevel < 0 || *r.MaxLevel > 3) || r.Profile == "" ||
			len(r.Targets) == 0 || len(r.Targets) > 32 || len(r.Fields) == 0 {
			return false
		}
	}
	return true
}

func validAssignments(g contract.ExportGrant) bool {
	if g.Assignments == nil {
		return validIdentity(g.AgentID) && g.AgentRev > 0 && validIdentity(g.Model)
	}
	if len(g.Assignments) == 0 || len(g.Assignments) > 64 || g.AgentID != "" || g.AgentRev != 0 || g.Model != "" {
		return false
	}
	type binding struct {
		agent string
		rev   int64
		model string
	}
	ids := make(map[string]bool)
	seen := make(map[binding]bool)
	for _, a := range g.Assignments {
		if a.AutoReadWorkload && !allowsAutomaticWorkload(g, a) {
			return false
		}
		key := binding{a.AgentID, a.AgentRev, a.Model}
		if !validUUID(a.ID) || ids[a.ID] || seen[key] ||
			!validIdentity(a.AgentID) || a.AgentRev < 1 || !validIdentity(a.Model) || !validRules(a.Rules) {
			return false
		}
		ids[a.ID], seen[key] = true, true
	}
	return true
}

// ValidWorkloadConstraints keeps Kubernetes validation on the backend.
// The wire contract is shared with the isolated worker.
func ValidWorkloadConstraints(c contract.WorkloadConstraints) bool {
	if len(validation.IsDNS1123Label(c.Namespace)) != 0 || len(validation.IsDNS1123Label(c.Deployment)) != 0 ||
		c.Service != "" && len(validation.IsDNS1035Label(c.Service)) != 0 ||
		len(validation.IsDNS1123Subdomain(c.ServiceAccount)) != 0 ||
		c.MaxReplicas < 1 || c.MaxCPUMillis < 1 || c.MaxMemoryBytes < 1 ||
		len(c.Images) == 0 || len(c.Images) > 64 || len(c.Ports) == 0 || len(c.Ports) > 64 {
		return false
	}
	for _, img := range c.Images {
		if img == "" || len(img) > 512 || strings.ContainsAny(img, " *?\r\n\t") {
			return false
		}
	}
	for _, port := range c.Ports {
		if port < 1 || port > 65535 {
			return false
		}
	}
	return true
}

// ValidPolicies accepts a complete admin replacement. A non-nil empty
// grant list explicitly revokes every route for this registration.
func ValidPolicies(p contract.PolicySet) bool {
	if p.Revision < 0 || p.Grants == nil || len(p.Grants) > 64 {
		return false
	}
	type destination struct {
		route string
		rev   int64
	}
	seen := make(map[destination]bool)
	ids := make(map[string]bool)
	defaults := make(map[string]bool)
	for _, g := range p.Grants {
		dest := destination{g.RouteID, g.RouteRev}
		if !validUUID(g.ID) || ids[g.ID] || seen[dest] || g.Workload != nil && !ValidWorkloadConstraints(*g.Workload) ||
			!validIdentity(g.RouteID) || g.RouteRev < 1 || len(g.Rules) == 0 || !validRules(g.Rules) || !validAssignments(g) {
			return false
		}
		seen[dest], ids[g.ID] = true, true
		for _, assignment := range g.Assignments {
			for _, purpose := range assignment.DefaultFor {
				if defaults[purpose] || !supportsDefault(g, assignment, purpose, nil) {
					return false
				}
				defaults[purpose] = true
			}
		}
	}
	return true
}

func selectAssignment(g contract.ExportGrant, id string) (contract.Assignment, bool) {
	if id == "" && g.Assignments == nil {
		return contract.Assignment{AgentID: g.AgentID, AgentRev: g.AgentRev, Model: g.Model}, true
	}
	for _, assignment := range g.Assignments {
		if assignment.ID == id {
			return assignment, true
		}
	}
	return contract.Assignment{}, false
}

// Eligible checks a grant and its selected assignment against the current
// registration and caller. All model and agent details come from policy.
func (a *Service) Eligible(ctx context.Context, u *auth.User, cluster, id, assignmentID string) (contract.Decision, error) {
	return a.eligible(ctx, u, cluster, id, assignmentID, "")
}

// PlanDecision authorizes local preview only. The planner must still check
// each exact UID or expected absence as the caller before dry-run admission.
// Level 3 here means the plan can be submitted for approval.
func (a *Service) PlanDecision(ctx context.Context, u *auth.User, cluster, generation, grantID, assignmentID string) (contract.Decision, contract.WorkloadConstraints, error) {
	var zero contract.WorkloadConstraints
	if a == nil || a.Store == nil || a.Agents == nil || a.Router == nil || a.Clients == nil {
		return denied(), zero, contract.ErrDispatchUnavailable
	}
	if !validIdentity(generation) {
		return denied(), zero, nil
	}
	d, c, err := a.grantDecision(ctx, u, cluster, grantID, assignmentID, "")
	if err != nil || !d.Allowed || d.Level < 2 || d.Scope.AgentID != "deployment" || c == nil {
		return denied(), zero, err
	}
	approvalLevel := d.Level
	d, err = a.Agents.Constrain(ctx, d)
	if err != nil || d.Level != 2 || !planTargets(&d.Scope, *c) {
		return denied(), zero, err
	}
	d, err = a.checkDestination(ctx, d)
	if err != nil || !d.Allowed {
		return denied(), zero, err
	}
	// Only an authorized applicant can distinguish a stale pin from a
	// denial. Check before opening a client to the selected cluster.
	if generation != d.Scope.Generation {
		return denied(), zero, contract.ErrConflict
	}
	if ok, err := a.checkRegistration(ctx, u, d.Scope); err != nil {
		return denied(), zero, err
	} else if !ok {
		return denied(), zero, contract.ErrConflict
	}
	d.Level = approvalLevel
	constraints := *c
	constraints.Images = slices.Clone(c.Images)
	constraints.Ports = slices.Clone(c.Ports)
	return d, constraints, nil
}

// A shared grant may include unrelated targets. Retain only pins for this
// workload. Two different pins for one name are ambiguous, including a
// grant for both an update and a create.
func planTargets(s *contract.Scope, c contract.WorkloadConstraints) bool {
	deployment := "apps/v1/deployments/" + c.Namespace + "/" + c.Deployment + "/"
	service := "core/v1/services/" + c.Namespace + "/" + c.Service + "/"
	var pins []string
	var hasDeployment, hasService bool
	for _, raw := range s.Targets {
		switch {
		case strings.HasPrefix(raw, deployment):
			if hasDeployment {
				return false
			}
			hasDeployment = true
		case c.Service != "" && strings.HasPrefix(raw, service):
			if hasService {
				return false
			}
			hasService = true
		default:
			// Related pins can contribute read-only dependency counts.
			// They can never become operations in a plan.
			_, ns, _, uid, kind := NativeTarget(raw)
			if ns != c.Namespace || uid == "absent" || (kind != "ReplicaSet" && kind != "Pod") ||
				!slices.Contains(s.Tools, "dependency-graph") || !slices.Contains(s.Fields, "graph") {
				continue
			}
		}
		pins = append(pins, raw)
	}
	s.Namespaces = []string{c.Namespace}
	s.Targets = pins
	return hasDeployment
}

// A contextual start has already selected a registration. Reject a
// replacement before issuing even the reads needed to verify target UIDs.
func (a *Service) eligible(ctx context.Context, u *auth.User, cluster, id, assignmentID, generation string) (contract.Decision, error) {
	d, _, err := a.grantDecision(ctx, u, cluster, id, assignmentID, generation)
	if err != nil || !d.Allowed {
		return denied(), err
	}
	if a.Agents != nil {
		d, err = a.Agents.Constrain(ctx, d)
		if err != nil {
			return denied(), err
		}
	}
	d, err = a.checkTargets(ctx, u, d)
	if err != nil || !d.Allowed || a.Router == nil {
		return d, err
	}
	return a.checkDestination(ctx, d)
}

// grantDecision resolves the policy intersection only. Both callers must
// still enforce the agent ceiling, registration and destination checks.
func (a *Service) grantDecision(ctx context.Context, u *auth.User, cluster, id, assignmentID, generation string) (contract.Decision, *contract.WorkloadConstraints, error) {
	if u == nil || u.KubernetesUsername == "" {
		return denied(), nil, nil
	}
	p, err := a.Store.Policies(ctx, cluster)
	if err != nil {
		return denied(), nil, err
	}
	if p.ClusterID != cluster || generation != "" && p.Generation != generation || !ValidPolicies(p) {
		return denied(), nil, nil
	}
	for _, g := range p.Grants {
		if g.ID != id {
			continue
		}
		assignment, ok := selectAssignment(g, assignmentID)
		if !ok {
			return denied(), nil, nil
		}
		// Only the destination can establish access. An assignment's allow
		// cannot turn a deny-only destination into an authorized one.
		firstAllow := slices.IndexFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" })
		if firstAllow < 0 {
			return denied(), nil, nil
		}
		first := g.Rules[firstAllow]
		rules := slices.Concat(g.Rules, assignment.Rules)
		s := contract.Scope{
			ActorID: u.ID, Groups: u.KubernetesGroups, SessionID: u.SessionID, ClusterID: cluster,
			BindingID: p.BindingID, Generation: p.Generation, PolicyRev: p.Revision,
			RouteID: g.RouteID, RouteRev: g.RouteRev, AssignmentID: assignment.ID,
			AgentID: assignment.AgentID, AgentRev: assignment.AgentRev, Model: assignment.Model,
			Profile: first.Profile, Namespaces: first.Namespaces, Targets: first.Targets,
			Fields: first.Fields, Tools: first.Tools, ExpiresAt: first.ExpiresAt,
		}
		// Eligibility has no explicit requested scope. Compute the common
		// scope before applying the same checks as an explicit request.
		for _, r := range rules[firstAllow+1:] {
			if r.Effect != "allow" {
				continue
			}
			s.Namespaces = intersect(s.Namespaces, r.Namespaces)
			s.Targets = intersect(s.Targets, r.Targets)
			s.Fields = intersect(s.Fields, r.Fields)
			s.Tools = intersect(s.Tools, r.Tools)
		}
		// A broad installation grant may cover several agents. Narrow the
		// implicit eligibility scope before processing denies or issuing reads.
		var agentName string
		if a.Agents != nil {
			agent, err := a.Agents.Pinned(ctx, s.AgentID, s.AgentRev)
			if err != nil && !errors.Is(err, contract.ErrAgentNotFound) {
				return denied(), nil, dispatchError(err)
			}
			if err != nil {
				return denied(), nil, contract.ErrDispatchDenied
			}
			c := agent.Config
			if _, builtin := contract.BuiltinAgent(agent.ID); !builtin {
				agentName = c.Name
				s.Namespaces = intersect(s.Namespaces, c.Namespaces)
				s.Fields = intersect(s.Fields, c.Fields)
			}
			s.Targets = slices.DeleteFunc(slices.Clone(s.Targets), func(raw string) bool {
				target, ok := parseTarget(raw)
				return !ok || !slices.Contains(s.Namespaces, target.namespace)
			})
			s.Tools = a.Agents.eligibleTools(c, s.Tools, s.Fields)
		}
		d := Decide(s, rules)
		if d.Allowed {
			d.AutoReadWorkload = assignment.AutoReadWorkload && allowsAutomaticWorkload(g, assignment)
			d.DefaultFor = slices.Clone(assignment.DefaultFor)
			d.AgentName = agentName
		}
		return d, g.Workload, nil
	}
	return denied(), nil, nil
}

// TransitionChecks binds the review to the live registry used by grantDecision.
func (reg *Registry) TransitionChecks() contract.TransitionChecks {
	if reg == nil {
		return contract.TransitionChecks{}
	}
	return contract.TransitionChecks{ValidPolicies: ValidPolicies, Tools: reg.eligibleTools}
}

func (reg *Registry) eligibleTools(c contract.AgentConfig, tools, fields []string) []string {
	tools = intersect(tools, agentToolIDs(c))
	return slices.DeleteFunc(tools, func(id string) bool {
		for _, ref := range c.Tools {
			if ref.ID == id {
				tool, ok := reg.catalogTool(ref)
				return !ok || !slices.Contains(fields, tool.Field)
			}
		}
		return true
	})
}

func (a *Service) checkDestination(ctx context.Context, d contract.Decision) (contract.Decision, error) {
	if _, err := a.Router.Resolve(ctx, d.Scope); err != nil {
		if errors.Is(err, contract.ErrConnectionNotFound) || errors.Is(err, contract.ErrConflict) {
			return denied(), nil
		}
		return denied(), err
	}
	return d, nil
}

func (a *Service) checkRegistration(ctx context.Context, u *auth.User, s contract.Scope) (bool, error) {
	targetSchema, err := a.Clients.TargetSchemaFor(ctx, s.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	return targetSchema != nil && targetSchema.ClusterID == s.ClusterID && targetSchema.Generation == s.Generation, err
}

func (a *Service) checkTargets(ctx context.Context, u *auth.User, d contract.Decision) (contract.Decision, error) {
	s := d.Scope
	if slices.ContainsFunc(s.Targets, func(raw string) bool { return strings.HasSuffix(raw, "/absent") }) {
		return denied(), nil
	}
	if ok, err := a.checkRegistration(ctx, u, s); err != nil || !ok {
		return denied(), err
	}
	dyn, err := a.Clients.DynamicClientForCluster(ctx, s.ClusterID, u.KubernetesUsername, u.KubernetesGroups)
	if err != nil {
		return denied(), err
	}
	if dyn == nil {
		return denied(), errors.New("AI cluster client unavailable")
	}
	for _, raw := range s.Targets {
		t, ok := parseTarget(raw)
		if !ok {
			return denied(), nil
		}
		obj, err := dyn.Resource(t.gvr).Namespace(t.namespace).Get(ctx, t.name, metav1.GetOptions{})
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) {
			return denied(), nil
		}
		if err != nil {
			return denied(), err
		}
		if obj == nil || obj.GetNamespace() != t.namespace || obj.GetName() != t.name || string(obj.GetUID()) != t.uid {
			return denied(), nil
		}
	}
	// A deletion or policy change while waiting for Kubernetes invalidates
	// the result, even if the schema cache still reflects an old registration.
	live, err := a.Store.Policies(ctx, s.ClusterID)
	if err != nil {
		return denied(), err
	}
	if live.ClusterID != s.ClusterID || live.BindingID != s.BindingID || live.Generation != s.Generation ||
		live.Revision != s.PolicyRev || !s.ExpiresAt.After(time.Now()) {
		return denied(), nil
	}
	return d, nil
}

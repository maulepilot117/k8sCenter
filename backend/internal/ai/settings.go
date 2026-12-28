package ai

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// ModelChoice is deliberately smaller than a grant, agent revision or
// Decision. Never expose targets, principals, instructions or session IDs.
type ModelChoice struct {
	ReviewedEndpoint string `json:"reviewedEndpoint,omitempty"`
	PolicyRev        int64     `json:"policyRev"`
	AutoReadWorkload bool      `json:"autoReadWorkload,omitempty"`
	DefaultFor       []string  `json:"defaultFor,omitempty"`
	AgentName        string    `json:"agentName,omitempty"`
	GrantID          string    `json:"grantId"`
	AssignmentID     string    `json:"assignmentId,omitempty"`
	RouteID          string    `json:"routeId"`
	RouteRev         int64     `json:"routeRev"`
	Model            string    `json:"model"`
	AgentID          string    `json:"agentId"`
	AgentRev         int64     `json:"agentRev"`
	Tools            []string  `json:"tools"`
	Fields           []string  `json:"fields"`
	Profile          string    `json:"profile"`
	Strict           bool      `json:"strict"`
	Level            int       `json:"level"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

type PersonalSettings struct {
	GatewayOnly bool          `json:"gatewayOnly"`
	Models      []ModelChoice `json:"models"`
	Incomplete  bool          `json:"incomplete"`
}

// PersonalSettings reuses the full eligibility path, including live target
// reads as the caller. Listing choices grants neither consent nor authority.
func (s *Service) PersonalSettings(ctx context.Context, u *auth.User, cluster string) (PersonalSettings, error) {
	return s.SettingsForTarget(ctx, u, cluster, "", "")
}

// Contextual pickers can only narrow the usual catalog. Never return pin lists.
func (s *Service) SettingsForTarget(ctx context.Context, u *auth.User, cluster, generation, target string) (PersonalSettings, error) {
	var zero PersonalSettings
	if s.Router == nil || s.Router.Store == nil || s.Agents == nil || s.Agents.Store == nil || u == nil || u.ID == "" || u.SessionID == "" {
		return zero, contract.ErrDispatchUnavailable
	}
	out := PersonalSettings{GatewayOnly: s.Router.GatewayOnly, Models: []ModelChoice{}}
	p, err := s.Store.Policies(ctx, cluster)
	if err != nil {
		return zero, err
	}
	if p.ClusterID != cluster || p.BindingID == "" || !ValidPolicies(p) || target != "" && (generation == "" || p.Generation != generation) {
		return zero, contract.ErrConflict
	}
	choices, incomplete := personalCandidates(p, contract.Scope{ActorID: u.ID, Groups: u.KubernetesGroups})
	out.Incomplete = incomplete
	for _, choice := range choices {
		d, err := s.Eligible(ctx, u, cluster, choice.grant, choice.assignment)
		if errors.Is(err, contract.ErrDispatchDenied) {
			continue
		}
		if err != nil {
			return zero, err
		}
		if !d.Allowed {
			continue
		}
		q := d.Scope
		if q.BindingID != p.BindingID || q.Generation != p.Generation || q.PolicyRev != p.Revision {
			return zero, contract.ErrConflict
		}
		if target != "" && !slices.Contains(q.Targets, target) {
			continue
		}
		out.Models = append(out.Models, ModelChoice{
			PolicyRev: q.PolicyRev, DefaultFor: d.DefaultFor, AgentName: d.AgentName, AutoReadWorkload: d.AutoReadWorkload,
			GrantID: choice.grant, AssignmentID: q.AssignmentID, RouteID: q.RouteID, RouteRev: q.RouteRev,
			Model: q.Model, AgentID: q.AgentID, AgentRev: q.AgentRev, Profile: q.Profile,
			Fields: q.Fields, Tools: append([]string{}, q.Tools...), Strict: d.Strict, Level: d.Level, ExpiresAt: q.ExpiresAt.UTC(),
		})
	}
	// Never combine entries across a concurrent policy replacement.
	if len(out.Models) > 0 {
		live, err := s.Store.Policies(ctx, cluster)
		if err != nil {
			return zero, err
		}
		if live.ClusterID != cluster || live.BindingID != p.BindingID || live.Generation != p.Generation || live.Revision != p.Revision {
			return zero, contract.ErrConflict
		}
		now := time.Now()
		out.Models = slices.DeleteFunc(out.Models, func(c ModelChoice) bool { return !c.ExpiresAt.After(now) })
	}
	return out, nil
}

type personalCandidate struct{ grant, assignment string }

// Bound the picker and readiness to the same ordered set, without repeating
// the live authorization reads for every unrelated assignment during setup.
func personalCandidates(p contract.PolicySet, subject contract.Scope) ([]personalCandidate, bool) {
	checks, reads := 32, 128
	var candidates []personalCandidate
	for _, g := range p.Grants {
		first := slices.IndexFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" })
		if first < 0 || !matchesSubject(g.Rules[first], subject) {
			continue
		}
		choices := g.Assignments
		if choices == nil {
			choices = []contract.Assignment{{}}
		}
		for _, a := range choices {
			if checks == 0 || reads < len(g.Rules[first].Targets) {
				return candidates, true
			}
			checks--
			reads -= len(g.Rules[first].Targets)
			candidates = append(candidates, personalCandidate{g.ID, a.ID})
		}
	}
	return candidates, false
}

// InPersonalCatalog checks only the picker limits for an already eligible scope.
func InPersonalCatalog(p contract.PolicySet, q contract.Scope, grantID string) bool {
	candidates, _ := personalCandidates(p, q)
	return slices.Contains(candidates, personalCandidate{grantID, q.AssignmentID})
}

// TestPersonalConnection is a local configuration check. Connections joins
// the current template and credential metadata. Never load the key or open a
// socket here. A provider probe still requires its own preview and consent.
func (r *Router) TestPersonalConnection(ctx context.Context, actor, id string, rev int64) error {
	if r == nil || r.Store == nil || actor == "" {
		return contract.ErrDispatchUnavailable
	}
	// Read the bounded personal list. A lookup by ID also sees shared
	// routes and could disclose their existence through a revision conflict.
	rows, err := r.Store.Connections(ctx, actor, false)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(rows, func(c contract.Connection) bool { return c.ID == id && !c.Shared && c.OwnerID == actor })
	if index < 0 {
		return contract.ErrConnectionNotFound
	}
	c := rows[index]
	if c.Revoked || !c.HasCredential || !validUUID(c.TemplateID) || c.TemplateRev < 1 {
		return contract.ErrConnectionNotFound
	}
	if c.Revision != rev {
		return contract.ErrConflict
	}
	if prepared, err := r.Prepare(c); err != nil || prepared != c {
		return contract.ErrDispatchDenied
	}
	return nil
}

package ai

import (
	"context"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type AgentModelReader interface {
	AgentModel(ctx context.Context, route string, revision int64, model string, needsTools bool) (bool, error)
}

func agentToolIDs(c contract.AgentConfig) []string {
	ids := make([]string, 0, len(c.Tools))
	for _, t := range c.Tools {
		ids = append(ids, t.ID)
	}
	return ids
}

// A publisher may stage grants for the candidate revision. This check never
// creates a grant or turns a model capability supplied by the browser into
// verified evidence. Do not read credentials or contact the provider here.
func (s *Service) ValidateAgentPublication(ctx context.Context, a AgentRevision) (contract.Scope, error) {
	q, _, err := s.candidateScope(ctx, a)
	return q, err
}

func (s *Service) candidateScope(ctx context.Context, a AgentRevision) (contract.Scope, []contract.Policy, error) {
	var zero contract.Scope
	models, ok := s.Store.(AgentModelReader)
	if !ok || s.Router == nil || s.Router.Store == nil || s.Agents == nil {
		return zero, nil, contract.ErrDispatchUnavailable
	}
	c := a.Config
	if err := s.Agents.ValidateConfig(c); err != nil || !validUUID(c.RouteID) || !validUUID(a.ID) || a.Revision < 1 {
		return zero, nil, contract.ErrInvalidAgent
	}
	p, err := s.Store.Policies(ctx, c.ClusterID)
	if err != nil {
		return zero, nil, err
	}
	if p.ClusterID != c.ClusterID || p.BindingID != c.BindingID || p.Revision <= 0 || !ValidPolicies(p) {
		return zero, nil, contract.ErrDispatchDenied
	}
	scope, rules, ok := candidateGrant(a, p)
	if !ok {
		return zero, nil, contract.ErrDispatchDenied
	}
	// Shared agents cannot confer access to a publisher's personal connection.
	conn, err := s.Router.Store.Connection(ctx, a.PublisherID, c.RouteID, c.RouteRev)
	if err != nil {
		return zero, nil, err
	}
	prepared, err := s.Router.Prepare(conn)
	if err != nil || prepared != conn || conn.ID != c.RouteID || conn.Revision != c.RouteRev || !conn.Shared || conn.Revoked || !conn.HasCredential {
		return zero, nil, contract.ErrDispatchDenied
	}
	compatible, err := models.AgentModel(ctx, c.RouteID, c.RouteRev, c.Model, len(c.Tools) > 0)
	if err != nil {
		return zero, nil, err
	}
	if !compatible {
		return zero, nil, contract.ErrInvalidAgent
	}
	return scope, rules, nil
}

func candidateGrant(a AgentRevision, p contract.PolicySet) (contract.Scope, []contract.Policy, bool) {
	c := a.Config
	for _, g := range p.Grants {
		if g.RouteID != c.RouteID || g.RouteRev != c.RouteRev {
			continue
		}
		choices := g.Assignments
		if choices == nil {
			legacy, _ := selectAssignment(g, "")
			choices = []contract.Assignment{legacy}
		}
		for _, choice := range choices {
			if choice.AgentID != a.ID || choice.AgentRev != a.Revision || choice.Model != c.Model {
				continue
			}
			rules := slices.Concat(g.Rules, choice.Rules)
			s := contract.Scope{ClusterID: p.ClusterID, BindingID: p.BindingID, Generation: p.Generation, PolicyRev: p.Revision, RouteID: c.RouteID, RouteRev: c.RouteRev, AssignmentID: choice.ID, AgentID: a.ID, AgentRev: a.Revision, Model: c.Model, Profile: c.Profile, Namespaces: c.Namespaces, Fields: c.Fields, Tools: agentToolIDs(c), MaxBytes: c.MaxBytes}
			if !slices.ContainsFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" }) {
				break
			}
			// Require coverage of every configured actor and group, not just one
			// representative. Runtime Decide still checks the tester's actual groups.
			for _, r := range rules {
				if r.Effect != "allow" {
					continue
				}
				level := 1
				if r.MaxLevel != nil {
					level = *r.MaxLevel
				}
				if level < c.MaxLevel || r.Profile != c.Profile || !r.ExpiresAt.After(time.Now()) ||
					len(r.ActorIDs) > 0 && (len(c.ActorIDs) == 0 || !subset(c.ActorIDs, r.ActorIDs)) ||
					len(r.Groups) > 0 && (len(c.Groups) == 0 || !subset(c.Groups, r.Groups)) ||
					!subset(c.Namespaces, r.Namespaces) || !subset(c.Fields, r.Fields) || !subset(s.Tools, r.Tools) {
					return contract.Scope{}, nil, false
				}
				if s.ExpiresAt.IsZero() {
					s.Targets = slices.Clone(r.Targets)
				} else {
					s.Targets = intersect(s.Targets, r.Targets)
				}
				if s.ExpiresAt.IsZero() || r.ExpiresAt.Before(s.ExpiresAt) {
					s.ExpiresAt = r.ExpiresAt
				}
			}
			s.Targets = slices.DeleteFunc(s.Targets, func(raw string) bool {
				t, ok := parseTarget(raw)
				return !ok || !slices.Contains(c.Namespaces, t.namespace)
			})
			if len(s.Targets) == 0 {
				break
			}
			for _, r := range rules {
				if r.Effect != "deny" || !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(time.Now()) {
					continue
				}
				if len(c.ActorIDs) > 0 && len(r.ActorIDs) > 0 && len(intersect(c.ActorIDs, r.ActorIDs)) == 0 {
					continue
				}
				if len(c.Groups) > 0 && len(r.Groups) > 0 && len(intersect(c.Groups, r.Groups)) == 0 {
					continue
				}
				r.ActorIDs = nil
				r.Groups = nil
				if denyApplies(r, s) {
					return contract.Scope{}, nil, false
				}
			}
			return s, rules, true
		}
	}
	return contract.Scope{}, nil, false
}

type AgentPreview struct {
	Live           bool                 `json:"live"`
	Config         contract.AgentConfig `json:"config"`
	CheckedTargets int                  `json:"checkedTargets"`
	Level          int                  `json:"testLevel"`
	Strict         bool                 `json:"strict"`
}

// TestAgent runs a local synthetic scope check by default. A live preview
// performs only exact target reads as the tester. Neither path invokes tools,
// persists a grant or sends the draft to a provider.
func (s *Service) TestAgent(ctx context.Context, u *auth.User, a AgentRevision, live bool) (AgentPreview, error) {
	var zero AgentPreview
	if s.Agents == nil || u == nil || !auth.IsAdmin(u) || u.ID == "" || u.SessionID == "" {
		return zero, contract.ErrDispatchDenied
	}
	c := a.Config
	if err := s.Agents.ValidateConfig(c); err != nil {
		return zero, err
	}
	out := AgentPreview{Live: live, Config: c, Level: 1}
	if !live {
		// Use an isolated example with no real principal or cluster binding.
		scope := contract.Scope{ActorID: "example", SessionID: "example", ClusterID: "example", BindingID: "example", Generation: "example", PolicyRev: 1, RouteID: "example", RouteRev: 1, Model: "example", AgentID: "example", AgentRev: 1, Namespaces: []string{"example"}, Targets: []string{"apps/v1/deployments/example/api/uid"}, Fields: c.Fields, Tools: agentToolIDs(c), Profile: c.Profile, ExpiresAt: time.Now().Add(time.Minute), MaxBytes: c.MaxBytes}
		example := contract.Policy{Effect: "allow", ActorIDs: []string{scope.ActorID}, Profile: c.Profile, Namespaces: scope.Namespaces, Targets: scope.Targets, Tools: scope.Tools, Fields: c.Fields, ExpiresAt: scope.ExpiresAt}
		if !Decide(scope, []contract.Policy{example}).Allowed {
			return zero, contract.ErrInvalidAgent
		}
		return out, nil
	}
	if s.Clients == nil || u.KubernetesUsername == "" {
		return zero, contract.ErrDispatchDenied
	}
	a.PublisherID = u.ID
	q, rules, err := s.candidateScope(ctx, a)
	if err != nil {
		return zero, err
	}
	q.ActorID, q.SessionID, q.Groups = u.ID, u.SessionID, u.KubernetesGroups
	d := Decide(q, rules)
	if !d.Allowed || !matchesSubject(contract.Policy{ActorIDs: c.ActorIDs, Groups: c.Groups}, q) {
		return zero, contract.ErrDispatchDenied
	}
	d.Level = 1
	if _, err = s.Router.Resolve(ctx, q); err != nil {
		return zero, err
	}
	d, err = s.checkTargets(ctx, u, d)
	if err != nil {
		return zero, err
	}
	if !d.Allowed {
		return zero, contract.ErrDispatchDenied
	}
	out.Strict = d.Strict
	out.CheckedTargets = len(q.Targets)
	return out, nil
}

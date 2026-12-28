package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const (
	automaticWorkload = "automatic-workload"
	parentTargets     = "parent-targets"
	optionalBudget    = "optional-budget"
	previewLife       = 5 * time.Minute
)

type accessKey struct{ Grant, Assignment string }
type accessReview struct{ Changes, BudgetIDs []string }
type accessReviews map[accessKey]accessReview

// Markers derive from authenticated grants, never from the audit log.
// Keep unavailable assignments reversible. The server also checks eligibility
// before displaying an endpoint outside the admin settings.
func (s *AIStore) ListAccessTransitions(ctx context.Context, cluster string) ([]contract.AccessTransitionMarker, error) {
	out := []contract.AccessTransitionMarker{}
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		p, err := s.registration(ctx, tx, cluster, false)
		if err != nil || p.Revision == 0 {
			return err
		}
		keys, err := s.keyring()
		if err != nil {
			return err
		}
		reviews := accessReviews{}
		if err := readGrants(ctx, tx, keys, &p, reviews); err != nil || len(reviews) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT g.id::text,coalesce(c.endpoint,'')
 FROM ai_export_grants g JOIN ai_policies p ON p.id=g.policy_id
 LEFT JOIN ai_connections c ON c.id::text=g.route_id AND c.revision=g.route_revision AND c.shared AND NOT c.revoked
 WHERE p.binding_id=$1 AND p.generation=$2 ORDER BY g.id`, p.BindingID, p.Generation)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var grant, endpoint string
			if err := rows.Scan(&grant, &endpoint); err != nil {
				return err
			}
			for k := range reviews {
				if k.Grant == grant {
					out = append(out, contract.AccessTransitionMarker{GrantID: grant, AssignmentID: k.Assignment, PolicyRev: p.Revision, Endpoint: endpoint})
				}
			}
		}
		return rows.Err()
	})
	return out, err
}

func transitionPins(g contract.ExportGrant, a contract.Assignment) []string {
	var pins []string
	for _, r := range g.Rules {
		if r.Effect != "allow" {
			continue
		}
		if pins == nil {
			pins = slices.Clone(r.Targets)
		} else {
			pins = commonAccess(pins, r.Targets)
		}
	}
	// Never introduce a create pin or a namespace outside an assignment.
	return slices.DeleteFunc(pins, func(raw string) bool {
		parts := strings.Split(raw, "/")
		if len(parts) != 6 || parts[5] == "absent" {
			return true
		}
		for _, r := range a.Rules {
			if r.Effect == "allow" && !slices.Contains(r.Namespaces, parts[3]) {
				return true
			}
		}
		return false
	})
}

func reviewedPolicies(p contract.PolicySet, reviews accessReviews) (contract.PolicySet, error) {
	if len(reviews) == 0 {
		return p, nil
	}
	p.Grants = slices.Clone(p.Grants)
	for i := range p.Grants {
		g := &p.Grants[i]
		g.Assignments = slices.Clone(g.Assignments)
		for j := range g.Assignments {
			a := &g.Assignments[j]
			review, ok := reviews[accessKey{g.ID, a.ID}]
			if !ok {
				continue
			}
			for _, change := range review.Changes {
				switch change {
				case automaticWorkload:
					a.AutoReadWorkload = true
					if !slices.Contains(a.DefaultFor, "workload") {
						a.DefaultFor = append(slices.Clone(a.DefaultFor), "workload")
					}
				case parentTargets:
					pins := transitionPins(*g, *a)
					if len(pins) == 0 {
						return p, contract.ErrConflict
					}
					a.Rules = slices.Clone(a.Rules)
					for n := range a.Rules {
						if a.Rules[n].Effect == "allow" {
							a.Rules[n].Targets = pins
						}
					}
				case optionalBudget: // enforced at reservation
				default:
					return p, contract.ErrConflict
				}
			}
		}
	}
	return p, nil
}

func commonAccess(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(v string) bool { return !slices.Contains(b, v) })
}

func selectedAccess(p contract.PolicySet, k accessKey) (contract.ExportGrant, contract.Assignment, error) {
	for _, g := range p.Grants {
		if g.ID != k.Grant {
			continue
		}
		if g.Assignments == nil && k.Assignment == "" {
			return g, contract.Assignment{Model: g.Model, AgentID: g.AgentID, AgentRev: g.AgentRev}, nil
		}
		for _, a := range g.Assignments {
			if a.ID == k.Assignment {
				return g, a, nil
			}
		}
	}
	return contract.ExportGrant{}, contract.Assignment{}, contract.ErrConflict
}

// Snapshot the intersection. Group lists are AND clauses, with OR within each
// list. Denies are retained verbatim in the encrypted policy and re-evaluated
// for each caller, including Kubernetes group and object changes.
func accessScope(p contract.PolicySet, g contract.ExportGrant, a contract.Assignment, c contract.Connection, agent contract.AgentRevision, budgets []contract.TransitionBudget, optional bool, checks contract.TransitionChecks, now time.Time) contract.AccessTransitionScope {
	s := contract.AccessTransitionScope{RouteID: g.RouteID, RouteRev: g.RouteRev, Endpoint: c.Endpoint, Provider: c.Kind, Model: a.Model, AgentID: a.AgentID, AgentRev: a.AgentRev, Level: 3, ActorIDs: []string{}, Groups: [][]string{}, AutomaticWorkload: a.AutoReadWorkload, Budgets: budgets, BudgetRequired: !optional, Blocked: !c.HasCredential || agent.ID == ""}
	subjects := func(actors, groups []string) {
		if len(actors) > 0 {
			if len(s.ActorIDs) == 0 {
				s.ActorIDs = actors
			} else {
				s.ActorIDs = commonAccess(s.ActorIDs, actors)
				if len(s.ActorIDs) == 0 {
					s.Blocked = true
				}
			}
		}
		if len(groups) > 0 {
			s.Groups = append(s.Groups, groups)
		}
	}
	rules := slices.Concat(g.Rules, a.Rules)
	for _, r := range rules {
		if r.Effect == "deny" {
			s.Denies++
			continue
		}
		if s.Profile == "" {
			s.Profile, s.ExpiresAt, s.Namespaces, s.Targets, s.Tools, s.Fields = r.Profile, r.ExpiresAt, r.Namespaces, r.Targets, r.Tools, r.Fields
		} else {
			s.Blocked = s.Blocked || r.Profile != s.Profile
			if r.ExpiresAt.Before(s.ExpiresAt) {
				s.ExpiresAt = r.ExpiresAt
			}
			s.Namespaces, s.Targets = commonAccess(s.Namespaces, r.Namespaces), commonAccess(s.Targets, r.Targets)
			s.Tools, s.Fields = commonAccess(s.Tools, r.Tools), commonAccess(s.Fields, r.Fields)
		}
		subjects(r.ActorIDs, r.Groups)
		s.Strict = s.Strict || r.Strict
		if r.MaxLevel == nil {
			s.Level = min(s.Level, 1)
		} else {
			s.Level = min(s.Level, *r.MaxLevel)
		}
	}
	if agent.ID != "" {
		cfg := agent.Config
		s.Level = min(s.Level, cfg.MaxLevel)
		if _, builtin := contract.BuiltinAgent(a.AgentID); !builtin {
			s.Blocked = s.Blocked || cfg.ClusterID != p.ClusterID || cfg.BindingID != p.BindingID || cfg.RouteID != g.RouteID || cfg.RouteRev != g.RouteRev || cfg.Model != a.Model || cfg.Profile != s.Profile
			subjects(cfg.ActorIDs, cfg.Groups)
			s.Namespaces, s.Fields = commonAccess(s.Namespaces, cfg.Namespaces), commonAccess(s.Fields, cfg.Fields)
		}
		s.Tools = checks.Tools(cfg, s.Tools, s.Fields)
	}
	s.Targets = slices.DeleteFunc(slices.Clone(s.Targets), func(raw string) bool {
		parts := strings.Split(raw, "/")
		return len(parts) != 6 || !slices.Contains(s.Namespaces, parts[3])
	})
	for _, r := range rules {
		if len(r.ActorIDs) == 0 && len(r.Groups) == 0 && transitionDenyMatches(r, s, now) {
			s.Blocked = true
		}
	}
	s.Blocked = s.Blocked || !s.ExpiresAt.After(now) || s.Level < 1 || len(s.Targets) == 0 || len(s.Fields) == 0
	return s
}

// A group selector may match any reader because group memberships can
// overlap. Only disjoint, pinned actor lists rule out a subject match.
func transitionDenyMatches(r contract.Policy, s contract.AccessTransitionScope, now time.Time) bool {
	if r.Effect != "deny" || (!r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now)) {
		return false
	}
	if len(r.ActorIDs) > 0 && len(s.ActorIDs) > 0 && len(commonAccess(r.ActorIDs, s.ActorIDs)) == 0 {
		return false
	}
	return r.DenyMatchesData(contract.Scope{Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Tools: s.Tools, Fields: s.Fields})
}

func newlyDenied(rules []contract.Policy, before, after contract.AccessTransitionScope, now time.Time) bool {
	return slices.ContainsFunc(rules, func(r contract.Policy) bool {
		return transitionDenyMatches(r, after, now) && !transitionDenyMatches(r, before, now)
	})
}

// Active windows are never optional. Only the absence of a window may be
// reviewed. Any unreviewed matching budget, even expired, restores the gate.
func (s *AIStore) reviewedBudgetOptional(ctx context.Context, tx pgx.Tx, c contract.Consent) (bool, error) {
	q := c.Scope
	if !c.GrantBacked() {
		return false, contract.ErrDispatchDenied
	}
	// Fence concurrent reviews and policy replacements through reservation.
	tag, err := tx.Exec(ctx, `SELECT FROM ai_policies WHERE binding_id=$1 AND generation=$2 AND revision=$3 FOR SHARE`, q.BindingID, q.Generation, q.PolicyRev)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, contract.ErrConsentRequired
	}
	if c.Purpose != "investigation" || q.Intent != "investigate" || q.AgentPin == "" || q.AssignmentID == "" {
		return false, nil
	}
	// Authenticate both the selection and the exact reviewed windows. The
	// receipt table is audit history only, never a source of permissions.
	var row encryptedGrant
	err = tx.QueryRow(ctx, `SELECT `+grantFields+` FROM ai_export_grants g JOIN ai_policies p ON p.id=g.policy_id
 WHERE p.binding_id=$1 AND p.revision=$2 AND g.id=$3 AND g.route_id=$4 AND g.route_revision=$5`, q.BindingID, q.PolicyRev, c.GrantID, q.RouteID, q.RouteRev).Scan(&row.owner, &row.id, &row.route, &row.binding, &row.generation, &row.revision, &row.routeRev, &row.version, &row.ciphertext)
	if err != nil {
		return false, err
	}
	keys, err := s.keyring()
	if err != nil {
		return false, err
	}
	stored, err := keys.openGrant(row)
	if err != nil {
		return false, err
	}
	review := stored.Reviews[q.AssignmentID]
	if !slices.Contains(review.Changes, optionalBudget) || !slices.ContainsFunc(stored.Grant.Assignments, func(a contract.Assignment) bool {
		return a.ID == q.AssignmentID && a.Model == q.Model && a.AgentID == q.AgentID && a.AgentRev == q.AgentRev
	}) {
		return false, nil
	}
	var optional bool
	err = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM ai_budgets WHERE `+matchingBudgets+`
 AND NOT (id::text=ANY($6::text[])))`, q.ActorID, q.BindingID, q.RouteID, q.AgentID, q.Model, review.BudgetIDs).Scan(&optional)
	return optional, err
}

func transitionLimits(ctx context.Context, tx pgx.Tx, p contract.PolicySet, g contract.ExportGrant, a contract.Assignment, actors []string) ([]contract.TransitionBudget, []string, error) {
	if _, err := tx.Exec(ctx, "LOCK TABLE ai_budgets IN SHARE MODE"); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text,actor_id,binding_id,route_id,agent_id,model,starts_at,ends_at,calls,bytes,tokens,cost_micros,currency
 FROM ai_budgets WHERE (binding_id='' OR binding_id=$1) AND (route_id='' OR route_id=$2)
 AND (agent_id='' OR agent_id=$3) AND (model='' OR model=$4)
 AND (actor_id='' OR coalesce(cardinality($5::text[]),0)=0 OR actor_id=ANY($5)) ORDER BY id`, p.BindingID, g.RouteID, a.AgentID, a.Model, actors)
	if err != nil {
		return nil, nil, err
	}
	limits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[contract.TransitionBudget])
	if err != nil {
		return nil, nil, err
	}
	ids := []string{}
	for _, b := range limits {
		// A personal cap always requires a window for that actor. It does
		// not cancel another actor's previously reviewed exception.
		if b.ActorID != "" {
			continue
		}
		if b.BindingID != p.BindingID || b.RouteID != "" || b.AgentID != "" || b.Model != "" {
			return limits, nil, nil
		}
		ids = append(ids, b.ID)
	}
	return limits, ids, nil
}

// Recompute both sides under the same locks at apply. Never trust the posted
// "after" state, selectors, availability, or a claim that a rule was removed.
func (s *AIStore) buildTransition(ctx context.Context, tx pgx.Tx, actor string, p contract.PolicySet, keys aiKeyring, reviews accessReviews, req contract.AccessTransitionRequest, expires time.Time, checks contract.TransitionChecks) (contract.AccessTransitionPreview, error) {
	var zero contract.AccessTransitionPreview
	if actor == "" || checks.ValidPolicies == nil || checks.Tools == nil || p.Revision <= 0 || !validConnectionID(req.GrantID) || req.AssignmentID != "" && !validConnectionID(req.AssignmentID) {
		return zero, contract.ErrConflict
	}
	k := accessKey{req.GrantID, req.AssignmentID}
	g, a, err := selectedAccess(p, k)
	if err != nil {
		return zero, err
	}
	prior, exists := reviews[k]
	if req.Reverse != exists {
		return zero, contract.ErrConflict
	}
	c, err := loadConnection(ctx, tx, actor, g.RouteID, g.RouteRev, nil)
	if err != nil {
		if !errors.Is(err, contract.ErrConnectionNotFound) && !errors.Is(err, contract.ErrConflict) {
			return zero, err
		}
		if !req.Reverse {
			return zero, contract.ErrConflict
		}
	}
	if !c.Shared || !c.HasCredential {
		if !req.Reverse {
			return zero, contract.ErrConflict
		}
		c = contract.Connection{}
	}
	agent, err := s.scanAgent(tx.QueryRow(ctx, agentColumns+`WHERE a.id=$1 AND r.revision=$2 AND r.state='published'
 AND a.active>=r.revision AND r.disable_epoch=a.disable_epoch FOR SHARE OF a`, a.AgentID, a.AgentRev))
	if err != nil {
		if !errors.Is(err, contract.ErrAgentNotFound) {
			return zero, err
		}
		if !req.Reverse {
			return zero, contract.ErrConflict
		}
	}
	if _, builtin := contract.BuiltinAgent(agent.ID); !builtin && agent.ID != "" {
		compatible, err := agentModel(ctx, tx, g.RouteID, g.RouteRev, a.Model, len(agent.Config.Tools) > 0)
		if err != nil {
			return zero, err
		}
		if !compatible {
			agent = contract.AgentRevision{}
		}
	}
	// None of the review options change the intersection of allowed actors.
	now := time.Now()
	audience := accessScope(p, g, a, c, agent, nil, false, checks, now).ActorIDs
	budgets, ids, err := transitionLimits(ctx, tx, p, g, a, audience)
	if err != nil {
		return zero, err
	}
	personal := make(map[string]bool)
	for _, b := range budgets {
		if b.ActorID != "" {
			personal[b.ActorID] = true
		}
	}
	v := contract.AccessTransitionPreview{AccessTransitionRequest: req, Available: []string{}, BindingID: p.BindingID, Generation: p.Generation, PolicyRev: p.Revision, RouteRev: g.RouteRev, ExpiresAt: expires.UTC()}
	snapshot := func() (contract.AccessTransitionScope, error) {
		current, err := reviewedPolicies(p, reviews)
		if err != nil || !checks.ValidPolicies(current) {
			return contract.AccessTransitionScope{}, contract.ErrConflict
		}
		_, choice, err := selectedAccess(current, k)
		r := reviews[k]
		optional := slices.Contains(r.Changes, optionalBudget) && ids != nil && slices.Equal(ids, r.BudgetIDs) &&
			(len(audience) == 0 || len(personal) < len(audience))
		return accessScope(p, g, choice, c, agent, budgets, optional, checks, now), err
	}
	v.Before, err = snapshot()
	if err != nil {
		return zero, err
	}
	if req.Reverse {
		v.Changes = append([]string{"restore"}, prior.Changes...)
		delete(reviews, k)
	} else {
		if v.Before.Blocked || !slices.ContainsFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" }) {
			return zero, contract.ErrConflict
		}
		// Rule changes apply to read-only assignments only. They cannot widen
		// a write, a higher-level permission or a default on another assignment.
		if a.ID != "" && g.Workload == nil && v.Before.Level == 1 {
			if ids != nil && len(personal) == 0 {
				v.Available = append(v.Available, optionalBudget)
			}
			if !a.AutoReadWorkload {
				reviews[k] = accessReview{Changes: []string{automaticWorkload}}
				if candidate, e := snapshot(); e == nil && !candidate.Blocked && slices.Contains(candidate.Tools, "dependency-graph") && slices.Contains(candidate.Fields, "graph") && slices.Contains(candidate.Fields, "prompt") && slices.Contains(candidate.Fields, "instructions") && slices.Contains(candidate.Fields, "output") && slices.ContainsFunc(candidate.Targets, workloadAccessPin) {
					v.Available = append(v.Available, automaticWorkload)
				}
			}
			reviews[k] = accessReview{Changes: []string{parentTargets}}
			if candidate, e := snapshot(); e == nil && !candidate.Blocked && len(candidate.Targets) > len(v.Before.Targets) && len(commonAccess(v.Before.Targets, candidate.Targets)) == len(v.Before.Targets) &&
				!newlyDenied(slices.Concat(g.Rules, a.Rules), v.Before, candidate, now) {
				v.Available = append(v.Available, parentTargets)
			}
		}
		v.Changes = append([]string{}, req.Changes...)
		for i, change := range v.Changes {
			if !slices.Contains(v.Available, change) || slices.Contains(v.Changes[:i], change) {
				return zero, contract.ErrConflict
			}
		}
		reviews[k] = accessReview{Changes: v.Changes, BudgetIDs: ids}
	}
	v.After, err = snapshot()
	if err != nil {
		return zero, err
	}
	mac := hmac.New(sha256.New, []byte(keys.Keys[keys.Active]))
	if err := json.NewEncoder(mac).Encode([]any{"k8sCenter/ai/access-review/v1", actor, p.ClusterID, v, c, agent, prior}); err != nil {
		return zero, err
	}
	v.Digest = hex.EncodeToString(mac.Sum(nil))
	return v, nil
}

func workloadAccessPin(pin string) bool {
	parts := strings.Split(pin, "/")
	return len(parts) == 6 && parts[5] != "absent" && (strings.HasPrefix(pin, "apps/v1/deployments/") || strings.HasPrefix(pin, "core/v1/pods/"))
}

func (s *AIStore) PreviewAccessTransition(ctx context.Context, actor, cluster string, req contract.AccessTransitionRequest, checks contract.TransitionChecks) (contract.AccessTransitionPreview, error) {
	var preview contract.AccessTransitionPreview
	if req.Reverse && len(req.Changes) != 0 {
		return preview, contract.ErrConflict
	}
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		p, err := s.registration(ctx, tx, cluster, false)
		if err != nil {
			return err
		}
		keys, err := s.keyring()
		if err != nil {
			return err
		}
		reviews := accessReviews{}
		if err := readGrants(ctx, tx, keys, &p, reviews); err != nil {
			return err
		}
		preview, err = s.buildTransition(ctx, tx, actor, p, keys, reviews, req, time.Now().UTC().Add(previewLife).Truncate(time.Second), checks)
		return err
	})
	return preview, err
}

// A receipt commits with the review and policy fence. Retrying a lost response
// returns the recorded revision without ever reapplying the review.
func (s *AIStore) ApplyAccessTransition(ctx context.Context, actor, cluster string, req contract.AccessTransitionApply, checks contract.TransitionChecks) (contract.AccessTransitionResult, error) {
	var result contract.AccessTransitionResult
	if actor == "" || !validConnectionID(string(req.OperationID)) || !validConnectionID(req.GrantID) || req.Confirmed == nil || len(req.Changes) > 4 || len(req.Changes) != len(req.Confirmed) {
		return result, contract.ErrConflict
	}
	for i, id := range req.Confirmed {
		if !slices.Contains(req.Changes, id) || slices.Contains(req.Confirmed[:i], id) {
			return result, contract.ErrConflict
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	digest := sha256.Sum256(body)
	err = pgx.BeginFunc(ctx, s.db.Pool, func(tx pgx.Tx) error {
		keys, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		p, err := s.registration(ctx, tx, cluster, true)
		if err != nil {
			return err
		}
		var same bool
		err = tx.QueryRow(ctx, `SELECT request_hash=$4,result_revision,reverse FROM ai_access_transition_receipts WHERE binding_id=$1 AND actor_id=$2 AND operation_id=$3`, p.BindingID, actor, string(req.OperationID), digest[:]).Scan(&same, &result.PolicyRev, &result.Reverse)
		if err == nil {
			if !same {
				return contract.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if p.Revision != req.PolicyRev || !req.ExpiresAt.After(time.Now()) {
			return contract.ErrConflict
		}
		reviews := accessReviews{}
		if err := readGrants(ctx, tx, keys, &p, reviews); err != nil {
			return err
		}
		v, err := s.buildTransition(ctx, tx, actor, p, keys, reviews, req.AccessTransitionRequest, req.ExpiresAt, checks)
		if err != nil {
			return err
		}
		if !hmac.Equal([]byte(v.Digest), []byte(req.Digest)) || req.RouteRev != v.RouteRev || !slices.Equal(req.Changes, v.Changes) || !v.ExpiresAt.After(time.Now()) {
			return contract.ErrConflict
		}
		if err := advanceAccessRevision(ctx, tx, p, keys, reviews); err != nil {
			return err
		}
		if !v.ExpiresAt.After(time.Now()) || !req.Reverse && !v.After.ExpiresAt.After(time.Now()) {
			return contract.ErrConflict
		}
		result = contract.AccessTransitionResult{PolicyRev: p.Revision + 1, Reverse: req.Reverse}
		tag, err := tx.Exec(ctx, `INSERT INTO ai_access_transition_receipts(binding_id,actor_id,operation_id,request_hash,grant_id,assignment_id,reverse,changes,result_revision)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, p.BindingID, actor, string(req.OperationID), digest[:], req.GrantID, req.AssignmentID, req.Reverse, v.Changes, result.PolicyRev)
		if err == nil && tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		return err
	})
	if err != nil {
		return contract.AccessTransitionResult{}, err
	}
	return result, nil
}

// The revision is authenticated in each ciphertext. Preserve the owner,
// original rules, generation, grant and route IDs, and unrelated reviews.
func advanceAccessRevision(ctx context.Context, tx pgx.Tx, p contract.PolicySet, keys aiKeyring, reviews accessReviews) error {
	var id, owner string
	err := tx.QueryRow(ctx, `UPDATE ai_policies SET revision=revision+1,updated_at=now()
 WHERE binding_id=$1 AND generation=$2 AND revision=$3 RETURNING id::text,owner_id`, p.BindingID, p.Generation, p.Revision).Scan(&id, &owner)
	if err != nil {
		return err
	}
	for _, g := range p.Grants {
		byAssignment := map[string]accessReview{}
		for k, r := range reviews {
			if k.Grant == g.ID {
				byAssignment[k.Assignment] = r
			}
		}
		cipher, version, err := keys.sealGrant(owner, p.BindingID, p.Generation, p.Revision+1, g, byAssignment)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_export_grants SET ciphertext=$1,key_version=$2 WHERE id=$3 AND policy_id=$4`, cipher, version, g.ID, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
	}
	return nil
}

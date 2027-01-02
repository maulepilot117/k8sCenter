package access

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrInvalidChange = errors.New("invalid shadow access change")

type MemberEdit struct {
	PrincipalID, GroupID string
	Add                  bool
}
type Suspension struct {
	PrincipalID string
	Suspend     bool
}

// Change is the complete operator intent. Group and grant IDs are allocated
// during preview. A role replacement revokes the old grant and adds a new one.
type Change struct {
	Reason       string
	CreateGroups []Group
	Members      []MemberEdit
	Suspend      []Suspension
	Revoke       []string
	Add          []Grant
}

type Impact struct {
	PrincipalID   string
	Before, After []Source
}

type Review struct {
	ID, Actor string
	Revision  int64
	ExpiresAt time.Time
	Change    Change
	Effects   []Impact
	// A target is included even when its group has no members yet.
	Targets []Target
}

// PreviewShadow validates an atomic batch and computes the proposed diff on
// copies. No caller-supplied IDs can revive a previously retired grant.
func PreviewShadow(s Snapshot, actor string, change Change, at time.Time) (Review, error) {
	c := change
	n := len(c.CreateGroups) + len(c.Members) + len(c.Suspend) + len(c.Revoke) + len(c.Add)
	if n == 0 || n > 100 || actor == "" || !validName(c.Reason) || at.IsZero() {
		return Review{}, ErrInvalidChange
	}
	c.Reason = strings.TrimSpace(c.Reason)
	c.CreateGroups = slices.Clone(c.CreateGroups)
	c.Add = slices.Clone(c.Add)
	next := s
	next.Principals = slices.Clone(s.Principals)
	next.Memberships = slices.Clone(s.Memberships)
	next.Grants = slices.Clone(s.Grants)
	expires := at.Add(5 * time.Minute)
	bound := func(deadline *time.Time) {
		if deadline != nil && deadline.After(at) && deadline.Before(expires) {
			expires = *deadline
		}
	}
	for _, p := range s.Principals {
		bound(p.ExpiresAt)
	}
	groups := make(map[string]Group)
	for _, g := range s.Groups {
		groups[g.ID] = g
	}
	for i, g := range c.CreateGroups {
		if g.ID != "" || !validProvider(g.Provider, g.Instance) || !validName(g.Name) {
			return Review{}, ErrInvalidChange
		}
		for _, other := range groups {
			if other.Provider == g.Provider && other.Instance == g.Instance && other.Name == g.Name {
				return Review{}, ErrInvalidChange
			}
		}
		g.ID = uuid.NewString()
		c.CreateGroups[i] = g
		groups[g.ID] = g
	}
	seenMembers := map[Membership]bool{}
	for _, m := range c.Members {
		pair := Membership{m.PrincipalID, m.GroupID}
		p, ok := findPrincipal(s, m.PrincipalID)
		if !ok || groups[m.GroupID].Provider != "local" || seenMembers[pair] || m.Add && p.Suspended {
			return Review{}, ErrInvalidChange
		}
		seenMembers[pair] = true
		idx := slices.Index(next.Memberships, pair)
		if m.Add == (idx >= 0) {
			return Review{}, ErrInvalidChange
		}
		if m.Add {
			next.Memberships = append(next.Memberships, pair)
		} else {
			next.Memberships = slices.Delete(next.Memberships, idx, idx+1)
		}
	}
	seenSubjects := map[string]bool{}
	for _, edit := range c.Suspend {
		idx := slices.IndexFunc(next.Principals, func(p Principal) bool { return p.ID == edit.PrincipalID })
		if idx < 0 || seenSubjects[edit.PrincipalID] || next.Principals[idx].Suspended == edit.Suspend {
			return Review{}, ErrInvalidChange
		}
		// A stale directory snapshot would show no rights on reactivation
		// even when the next sign-in restores a direct or group grant.
		p := next.Principals[idx]
		if !edit.Suspend && p.Provider != "local" && (p.ObservedAt.IsZero() ||
			p.ObservedAt.After(at) || p.ExpiresAt == nil || !at.Before(*p.ExpiresAt)) {
			return Review{}, ErrInvalidChange
		}
		seenSubjects[edit.PrincipalID] = true
		next.Principals[idx].Suspended = edit.Suspend
	}
	changed := map[string]bool{}
	for _, id := range c.Revoke {
		i := slices.IndexFunc(next.Grants, func(g Grant) bool { return g.ID == id })
		if i < 0 || next.Grants[i].RevokedAt != nil {
			return Review{}, ErrInvalidChange
		}
		next.Grants[i].RevokedAt = &at
		changed[next.Grants[i].EntryID] = true
	}
	for _, g := range s.Grants {
		if g.RevokedAt == nil {
			bound(&g.StartsAt)
			bound(g.ExpiresAt)
		}
	}
	for i, g := range c.Add {
		if g.ID != "" || g.RevokedAt != nil || g.Version != 0 || (g.PrincipalID == "") == (g.GroupID == "") {
			return Review{}, ErrInvalidChange
		}
		if g.GroupID != "" {
			if _, ok := groups[g.GroupID]; !ok {
				return Review{}, ErrInvalidChange
			}
		} else if p, ok := findPrincipal(next, g.PrincipalID); !ok || p.Suspended {
			return Review{}, ErrInvalidChange
		}
		if !slices.ContainsFunc(s.Catalog, func(e Entry) bool {
			return e.ID == g.EntryID && e.Valid() && slices.ContainsFunc(s.Targets, func(t Target) bool {
				return t.Current && t.ID == e.TargetID && t.Generation == e.Generation && t.Marker != ""
			})
		}) {
			return Review{}, ErrInvalidChange
		}
		if slices.ContainsFunc(next.Grants, func(old Grant) bool {
			return old.RevokedAt == nil && old.EntryID == g.EntryID && old.GroupID == g.GroupID && old.PrincipalID == g.PrincipalID
		}) {
			return Review{}, ErrInvalidChange
		}
		g.ID = uuid.NewString()
		g.Version = s.Revision + 1
		if g.StartsAt.IsZero() {
			g.StartsAt = at
		}
		if g.ExpiresAt != nil && (!g.ExpiresAt.After(at) || !g.ExpiresAt.After(g.StartsAt)) {
			return Review{}, ErrInvalidChange
		}
		bound(&g.StartsAt)
		bound(g.ExpiresAt)
		c.Add[i] = g
		next.Grants = append(next.Grants, g)
		changed[g.EntryID] = true
	}
	review := Review{ID: uuid.NewString(), Actor: actor, Revision: s.Revision, ExpiresAt: expires, Change: c}
	baseline, proposed := ResolveAllShadow(s, at), ResolveAllShadow(next, at)
	for _, p := range s.Principals {
		before, after := baseline[p.ID], proposed[p.ID]
		if slices.Equal(before, after) {
			continue
		}
		if len(review.Effects) >= 1000 {
			return Review{}, ErrInvalidChange
		}
		review.Effects = append(review.Effects, Impact{p.ID, before, after})
		for _, side := range [][]Source{before, after} {
			for _, src := range side {
				changed[src.EntryID] = true
			}
		}
	}
	for _, t := range s.Targets {
		for _, e := range s.Catalog {
			if changed[e.ID] && e.TargetID == t.ID && e.Generation == t.Generation {
				review.Targets = append(review.Targets, t)
				break
			}
		}
	}
	return review, nil
}

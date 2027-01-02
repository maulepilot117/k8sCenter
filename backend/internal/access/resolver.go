// Package access evaluates proposed cluster access. Shadow results are inventory
// only: they never establish permission to use a cluster.
package access

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Identity comes from a verified sign-in. Subject is immutable within Instance.
// Groups holds exact external directory keys before any Kubernetes prefix.
type Identity struct {
	Provider, Instance, Subject, DisplayName string
	// Last observed legacy mapping, used only to inventory alias collisions.
	KubernetesUsername    string
	Groups                []string
	ObservedAt, ExpiresAt time.Time
}

func validName(s string) bool {
	return len(s) <= 512 && utf8.ValidString(s) && strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0)
}

func validProvider(provider, instance string) bool {
	return provider == "local" && instance == "local" ||
		(provider == "ldap" || provider == "oidc") && validName(instance)
}

func (i Identity) Valid() bool {
	if !validProvider(i.Provider, i.Instance) || !validName(i.Subject) || len(i.Groups) > 512 {
		return false
	}
	if i.Provider == "local" {
		return len(i.Groups) == 0 && i.ExpiresAt.IsZero()
	}
	if i.ObservedAt.IsZero() || !i.ExpiresAt.After(i.ObservedAt) || i.ExpiresAt.Sub(i.ObservedAt) > 15*time.Minute {
		return false
	}
	for _, g := range i.Groups {
		if !validName(g) {
			return false
		}
	}
	return true
}

type Principal struct {
	ID, Provider, Instance, Subject, DisplayName string
	KubernetesUsername                           string
	Suspended                                    bool
	PlatformAdmin, Deleted                       bool
	ObservedAt                                   time.Time
	ExpiresAt                                    *time.Time
}
type Group struct{ ID, Provider, Instance, Name string }
type Membership struct{ PrincipalID, GroupID string }

type Target struct {
	ID, Generation, Marker string
	Revision               int64
	Current                bool
}

// Entry is a pinned catalog slot. Cluster scope uses an empty namespace and UID.
type Entry struct {
	ID, TargetID, Generation, Namespace, NamespaceUID   string
	Role, RoleUID, RulesDigest, BindingName, BindingUID string
	Approved                                            bool
}

type Grant struct {
	ID, PrincipalID, GroupID, EntryID string
	StartsAt                          time.Time
	ExpiresAt, RevokedAt              *time.Time
	Version                           int64
}

type Snapshot struct {
	InstallationID string
	Revision       int64
	Managed        bool
	Principals     []Principal
	Groups         []Group
	Memberships    []Membership
	Targets        []Target
	Catalog        []Entry
	Grants         []Grant
}

// Source retains the originating grant even when several sources confer the same role.
type Source struct {
	GrantID, GroupID, TargetID, Generation, EntryID, Namespace, Role string
}

func (e Entry) Valid() bool {
	return e.Approved && validName(e.TargetID) && validName(e.Generation) &&
		validName(e.Role) && validName(e.RoleUID) && validName(e.RulesDigest) &&
		validName(e.BindingName) && validName(e.BindingUID) &&
		(e.Namespace == "" && e.NamespaceUID == "" || validName(e.Namespace) &&
			!strings.HasPrefix(e.Namespace, "kube-") && validName(e.NamespaceUID))
}

// ResolveShadow reports the proposed union at a point in time. It makes no readiness claim.
func ResolveShadow(s Snapshot, principalID string, at time.Time) []Source {
	return resolveSources(s, principalID, at)[principalID]
}

// ResolveAllShadow indexes membership and catalog entries once for a bulk
// inventory export or proposal. Absent keys denote no proposed access.
func ResolveAllShadow(s Snapshot, at time.Time) map[string][]Source {
	return resolveSources(s, "", at)
}

func resolveSources(s Snapshot, only string, at time.Time) map[string][]Source {
	active := make(map[string]Principal)
	for _, p := range s.Principals {
		if p.ID == "" || only != "" && p.ID != only || p.Suspended ||
			!validProvider(p.Provider, p.Instance) || p.ObservedAt.After(at) ||
			p.Provider != "local" && p.ExpiresAt == nil ||
			p.ExpiresAt != nil && !at.Before(*p.ExpiresAt) {
			continue
		}
		active[p.ID] = p
	}
	groups := make(map[string]Group)
	for _, g := range s.Groups {
		if validProvider(g.Provider, g.Instance) {
			groups[g.ID] = g
		}
	}
	members := make(map[string][]string)
	for _, m := range s.Memberships {
		p, known := active[m.PrincipalID]
		g, ok := groups[m.GroupID]
		if known && ok && (g.Provider == "local" || g.Provider == p.Provider && g.Instance == p.Instance) {
			members[m.GroupID] = append(members[m.GroupID], m.PrincipalID)
		}
	}
	current := make(map[string]string)
	for _, t := range s.Targets {
		if t.Current && t.Marker != "" {
			current[t.ID] = t.Generation
		}
	}
	entries := make(map[string]Entry)
	for _, e := range s.Catalog {
		if e.Valid() && current[e.TargetID] == e.Generation {
			entries[e.ID] = e
		}
	}
	sources := make(map[string][]Source)
	for _, g := range s.Grants {
		if (g.PrincipalID == "") == (g.GroupID == "") ||
			g.RevokedAt != nil || g.StartsAt.After(at) || g.ExpiresAt != nil && !at.Before(*g.ExpiresAt) {
			continue
		}
		e, ok := entries[g.EntryID]
		if !ok {
			continue
		}
		src := Source{g.ID, g.GroupID, e.TargetID, e.Generation, e.ID, e.Namespace, e.Role}
		if g.GroupID != "" {
			for _, id := range members[g.GroupID] {
				sources[id] = append(sources[id], src)
			}
		} else if _, ok := active[g.PrincipalID]; ok {
			sources[g.PrincipalID] = append(sources[g.PrincipalID], src)
		}
	}
	for _, grants := range sources {
		slices.SortFunc(grants, func(a, b Source) int { return cmp.Compare(a.GrantID, b.GrantID) })
	}
	return sources
}

func findPrincipal(s Snapshot, id string) (Principal, bool) {
	for _, p := range s.Principals {
		if p.ID == id && id != "" {
			return p, true
		}
	}
	return Principal{}, false
}

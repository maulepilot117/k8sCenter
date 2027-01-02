package access

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
)

var ErrUnready = errors.New("managed target has no complete approved snapshot")
var ErrCapacity = errors.New("managed identity or target exceeds capacity")

// Separate names for users and grants. No value received from a directory,
// legacy mapping or browser participates in the Kubernetes subject name.
func ManagedName(installation string, t Target, id string, group bool) string {
	prefix := "k8sc:u:"
	if group {
		prefix = "k8sc:g:"
	}
	h := sha256.Sum256([]byte(prefix + installation + "\x00" + t.ID + "\x00" + t.Generation + "\x00" + id))
	return prefix + hex.EncodeToString(h[:])
}

type WorkloadIdentity struct {
	Username string
	Groups   []string
	Sources  []Source
}

func ManagedIdentity(s Snapshot, t Target, principal string, at time.Time) (WorkloadIdentity, error) {
	return workloadIdentity(s.InstallationID, t, principal, ResolveShadow(s, principal, at))
}

func workloadIdentity(installation string, t Target, principal string, sources []Source) (WorkloadIdentity, error) {
	var out WorkloadIdentity
	if installation == "" || principal == "" || !t.Current || t.Generation == "" || t.ID == "" || t.Marker == "" {
		return out, ErrUnready
	}
	for _, src := range sources {
		if src.TargetID != t.ID || src.Generation != t.Generation {
			continue
		}
		out.Groups = append(out.Groups, ManagedName(installation, t, src.GrantID, true))
		out.Sources = append(out.Sources, src)
	}
	if len(out.Groups) == 0 {
		return WorkloadIdentity{}, ErrUnready
	}
	// Bound impersonation headers before constructing a Kubernetes request.
	if len(out.Groups) > 64 {
		return WorkloadIdentity{}, ErrCapacity
	}
	slices.Sort(out.Groups)
	out.Username = ManagedName(installation, t, principal, false)
	return out, nil
}

// Desired includes empty binding subject lists so retirement of the last
// grant removes its group. A missing catalog is never a deletion request.
func Desired(s Snapshot, t Target, at time.Time) (*accesswire.Snapshot, error) {
	if !slices.Contains(s.Targets, t) || !t.Current || t.Marker == "" || at.IsZero() || s.InstallationID == "" {
		return nil, ErrUnready
	}
	d := &accesswire.Snapshot{InstallationID: s.InstallationID, TargetID: t.ID, Generation: t.Generation, Marker: t.Marker, Revision: t.Revision, Users: []string{}}
	slots := map[string]int{}
	for _, e := range s.Catalog {
		if e.TargetID != t.ID || e.Generation != t.Generation {
			continue
		}
		if !e.Valid() || e.Namespace == "" || e.ID == "" {
			return nil, ErrUnready
		}
		if _, ok := slots[e.ID]; ok {
			return nil, ErrUnready
		}
		slots[e.ID] = len(d.Bindings)
		d.Bindings = append(d.Bindings, accesswire.Binding{Entry: accesswire.Entry{Namespace: e.Namespace, NamespaceUID: e.NamespaceUID, Role: e.Role, RoleUID: e.RoleUID, RulesDigest: e.RulesDigest, BindingName: e.BindingName, BindingUID: e.BindingUID}, Groups: []string{}})
	}
	if len(slots) == 0 {
		return nil, ErrUnready
	}
	groups := map[string]bool{}
	for principal, sources := range ResolveAllShadow(s, at) {
		u, err := workloadIdentity(s.InstallationID, t, principal, sources)
		if errors.Is(err, ErrUnready) {
			continue
		}
		if err != nil {
			return nil, err
		}
		d.Users = append(d.Users, u.Username)
		for _, src := range u.Sources {
			key := ManagedName(s.InstallationID, t, src.GrantID, true)
			if groups[key] {
				continue
			}
			groups[key] = true
			idx, ok := slots[src.EntryID]
			if !ok {
				return nil, ErrUnready
			}
			b := &d.Bindings[idx]
			b.Groups = append(b.Groups, key)
		}
		if len(d.Users) > 256 || len(groups) > 256 {
			return nil, ErrCapacity
		}
	}
	slices.Sort(d.Users)
	slices.SortFunc(d.Bindings, func(a, b accesswire.Binding) int {
		return cmp.Or(cmp.Compare(a.Entry.Namespace, b.Entry.Namespace), cmp.Compare(a.Entry.Role, b.Entry.Role))
	})
	for i := range d.Bindings {
		slices.Sort(d.Bindings[i].Groups)
	}
	d.Complete = true
	d.Digest = d.ComputeDigest()
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return d, nil
}

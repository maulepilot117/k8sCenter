package access

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestManagedCapacityPerTarget(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name          string
		users, grants int
		overflow      bool
	}{
		{"maximum users sharing a grant", 256, 1, false},
		{"too many users", 257, 1, true},
		{"maximum groups", 4, 256, false},
		{"too many groups", 5, 257, true},
		{"too many sources for one user", 1, 65, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sampleShadow(now)
			s.Principals = nil
			s.Grants = nil
			s.Memberships = nil
			for i := range tc.users {
				id := fmt.Sprintf("user-%d", i)
				s.Principals = append(s.Principals, Principal{ID: id, Provider: "local", Instance: "local", ObservedAt: now})
			}
			for i := range tc.grants {
				id := fmt.Sprintf("team-%d", i)
				s.Groups = append(s.Groups, Group{ID: id, Provider: "local", Instance: "local", Name: id})
				s.Grants = append(s.Grants, Grant{ID: id, GroupID: id, EntryID: "entry", StartsAt: now})
				s.Memberships = append(s.Memberships, Membership{s.Principals[i%tc.users].ID, id})
			}
			if tc.grants == 1 {
				for _, p := range s.Principals[1:] {
					s.Memberships = append(s.Memberships, Membership{p.ID, "team-0"})
				}
			}
			if err := CheckManagedCapacity(s, s.Targets, now); errors.Is(err, ErrCapacity) != tc.overflow {
				t.Fatal(err)
			}
			if err := CheckManagedCapacity(s, []Target{{ID: "prod", Generation: "different"}}, now); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedPreviewScheduledOverflow(t *testing.T) {
	now := time.Now()
	s := sampleShadow(now)
	for i := range 63 {
		id := fmt.Sprintf("grant-%d", i)
		e := s.Catalog[0]
		e.ID = id
		s.Catalog = append(s.Catalog, e)
		if i < 62 {
			s.Grants = append(s.Grants, Grant{ID: id, PrincipalID: "alice", EntryID: id, StartsAt: now})
		}
	}
	start := now.Add(time.Minute)
	change := Change{Reason: "planned activation", Add: []Grant{{PrincipalID: "alice", EntryID: "grant-62", StartsAt: start}}}
	if _, err := PreviewShadow(s, "admin", change, now, s.Targets...); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	if _, err := PreviewShadow(s, "admin", change, now); err != nil {
		t.Fatal("shadow preview rejected", err)
	}
	s.Grants[0].ExpiresAt = &start
	if _, err := PreviewShadow(s, "admin", change, now, s.Targets...); err != nil {
		t.Fatal("non-overlap rejected", err)
	}
}

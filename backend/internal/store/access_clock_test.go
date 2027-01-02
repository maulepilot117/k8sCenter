package store

import (
	"errors"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
)

func TestAccessObservationClock(t *testing.T) {
	ctx := t.Context()
	s := shadowFixture(t)
	now := func() time.Time {
		t.Helper()
		var at time.Time
		if err := s.pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	local := access.Identity{Provider: "local", Instance: "local", Subject: "admin2"}
	for _, offset := range []time.Duration{time.Hour, -time.Hour, time.Hour} {
		start := now()
		local.ObservedAt = start.Add(offset)
		p, err := s.ObserveIdentity(ctx, local)
		if err != nil {
			t.Fatal(err)
		}
		if p.ObservedAt.Before(start) || p.ObservedAt.After(now()) || p.ExpiresAt != nil {
			t.Fatalf("local observation followed application clock: %v", p.ObservedAt)
		}
	}

	for _, provider := range []string{"ldap", "oidc"} {
		t.Run(provider, func(t *testing.T) {
			// A result already waiting five minutes gets at most ten more.
			at, err := s.DirectoryTime(ctx, time.Now().Add(-5*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			id := access.Identity{Provider: provider, Instance: "corp", Subject: "alice", Groups: []string{"current"}, ObservedAt: at, ExpiresAt: at.Add(15 * time.Minute)}
			p, err := s.ObserveIdentity(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if p.ExpiresAt == nil || p.ExpiresAt.After(now().Add(10*time.Minute)) || !p.ExpiresAt.Equal(id.ExpiresAt.Truncate(time.Microsecond)) {
				t.Fatalf("directory expiry changed: %v", p.ExpiresAt)
			}
			stale, err := s.DirectoryTime(ctx, time.Now().Add(-16*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			for _, observed := range []time.Time{at, at.Add(-time.Second), stale, now().Add(time.Hour)} {
				old := id
				old.Groups = nil
				old.ObservedAt = observed
				old.ExpiresAt = observed.Add(15 * time.Minute)
				if observed.Equal(stale) {
					// Expiry must stand on its own without an ordering fence.
					old.Subject = "different"
				}
				if _, err := s.ObserveIdentity(ctx, old); !errors.Is(err, ErrAccessStale) {
					t.Fatalf("stale or out-of-order evidence at %v: %v", observed, err)
				}
			}
			var unchanged bool
			err = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM access_principals p JOIN access_memberships m ON p.id=m.principal_id
				JOIN access_groups g ON g.id=m.group_id WHERE p.id=$1 AND p.observed_at=$2 AND p.expires_at=$3 AND g.name='current')`,
				p.ID, p.ObservedAt, p.ExpiresAt).Scan(&unchanged)
			if err != nil || !unchanged {
				t.Fatalf("stale evidence replaced current membership: %v", err)
			}
		})
	}
}

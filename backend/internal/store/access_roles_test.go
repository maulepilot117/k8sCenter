package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestManagedAdministratorHandoff(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Migrate(68))
	_, err := pool.Exec(ctx, `INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles) VALUES
 ('admin1','admin1','hash','admin1','{}','{admin}'),
 ('member','member','hash','member','{}','{viewer}')`)
	must(err)
	must(m.Migrate(72))
	s := NewAccessStore(pool)
	a, err := s.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "admin1"})
	must(err)
	b, err := s.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "member"})
	must(err)
	admin, member := a.ID, b.ID
	c := access.Change{Reason: "transfer responsibility", Administrators: []access.AdministratorEdit{
		{PrincipalID: admin, Action: "demote"}, {PrincipalID: member, Action: "promote"},
	}}
	invalid := func(change access.Change) {
		t.Helper()
		if _, err := s.PreviewShadow(ctx, "admin1", change); !errors.Is(err, access.ErrInvalidChange) {
			t.Fatalf("expected invalid change, got %v", err)
		}
	}
	invalid(c) // Shadow mode cannot change local roles.
	must(s.ConfigurePilot(ctx, true))
	at := time.Now().Add(-time.Minute)
	external, err := s.ObserveIdentity(ctx, access.Identity{Provider: "ldap", Instance: "corp", Subject: "user", ObservedAt: at, ExpiresAt: at.Add(10 * time.Minute)})
	must(err)
	for _, edit := range []access.AdministratorEdit{{PrincipalID: member}, {PrincipalID: external.ID, Action: "promote"}, {PrincipalID: member, Action: "admin"}} {
		invalid(access.Change{Reason: "bad edit", Administrators: []access.AdministratorEdit{edit}})
	}
	invalid(access.Change{Reason: "duplicate", Administrators: []access.AdministratorEdit{c.Administrators[1], c.Administrators[1]}})
	invalid(access.Change{Reason: "ambiguous edit", Administrators: c.Administrators, Suspend: []access.Suspension{{PrincipalID: member, Suspend: true}}})
	r, err := s.PreviewShadow(ctx, "admin1", c)
	must(err)
	// A change to passkey policy doesn't advance the access revision.
	// Confirm the database guard is repeated at commit, including signability.
	_, err = pool.Exec(ctx, `UPDATE app_settings SET require_passkeys=true,passkeys_rp_id='pilot.example.org',
		passkeys_origins=ARRAY['https://pilot.example.org'] WHERE id=1`)
	must(err)
	if _, err := s.CommitShadow(ctx, "admin1", r.ID, uuid.NewString()); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("handoff with no signable administrator: %v", err)
	}
	// A stale requirement with no RP in force leaves password sign-in usable.
	_, err = pool.Exec(ctx, "UPDATE app_settings SET passkeys_rp_id='',passkeys_origins='{}' WHERE id=1")
	must(err)
	shadowApply(t, s, c)
	if _, err := s.PreviewShadow(ctx, "admin1", c); !errors.Is(err, ErrAccessActor) {
		t.Fatalf("former administrator was accepted: %v", err)
	}
	for _, p := range shadowView(t, s).Principals {
		if p.PlatformAdmin != (p.ID == member) {
			t.Fatalf("wrong administrator %q", p.ID)
		}
	}
}

func TestManagedAdministratorRP(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Migrate(72))
	_, err := pool.Exec(ctx, `
		INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles) VALUES
		  ('admin1','admin1','hash','admin1','{}','{admin}'),
		  ('admin2','admin2',NULL,'admin2','{}','{admin}');
		INSERT INTO webauthn_credentials(user_id,credential_id,public_key,rp_id,aaguid,
			backup_eligible,backup_state,user_verified,name)
		VALUES ('admin2','abcdefghijklmnop','key','old.example.org','abcdefghijklmnop',false,false,true,'Old key');
		UPDATE app_settings SET passkeys_rp_id='pilot.example.org',
			passkeys_origins=ARRAY['https://pilot.example.org'] WHERE id=1`)
	must(err)
	s := NewAccessStore(pool)
	must(s.ConfigurePilot(ctx, true))
	a, err := s.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "admin1"})
	must(err)
	demote := access.Change{Reason: "transfer", Administrators: []access.AdministratorEdit{{PrincipalID: a.ID, Action: "demote"}}}
	suspend := access.Change{Reason: "pause", Suspend: []access.Suspension{{PrincipalID: a.ID, Suspend: true}}}
	for _, change := range []access.Change{demote, suspend} {
		if _, err := s.PreviewShadow(ctx, "admin1", change); !errors.Is(err, auth.ErrLastAdmin) {
			t.Fatalf("only a foreign passkey remains: %v", err)
		}
	}
	_, err = pool.Exec(ctx, `UPDATE app_settings SET passkeys_rp_id='old.example.org',
			passkeys_origins=ARRAY['https://old.example.org'] WHERE id=1`)
	must(err)
	review, err := s.PreviewShadow(ctx, "admin1", demote)
	must(err)
	// An out-of-band change to an invalid origin leaves no RP in force,
	// even though the saved hostname still matches the credential.
	_, err = pool.Exec(ctx, "UPDATE app_settings SET passkeys_origins='{}' WHERE id=1")
	must(err)
	if _, err := s.CommitShadow(ctx, "admin1", review.ID, uuid.NewString()); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("accepted a passkey with no active RP: %v", err)
	}
	// Rolling back migrations 35 and 34 removes passkeys and substitutes a
	// non-null locked value. Reapplying the migrations doesn't reset it.
	_, err = pool.Exec(ctx, "DELETE FROM webauthn_credentials WHERE user_id='admin2'")
	must(err)
	for _, locked := range []string{"!locked:passkey-only-account-rolled-back", ""} {
		_, err = pool.Exec(ctx, "UPDATE local_users SET password_phc=$1 WHERE id='admin2'", locked)
		must(err)
		if _, err := s.PreviewShadow(ctx, "admin1", demote); !errors.Is(err, auth.ErrLastAdmin) {
			t.Fatalf("accepted a locked account as sole admin: %v", err)
		}
	}
}

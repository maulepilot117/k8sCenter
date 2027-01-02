package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
)

func TestAccessWorkEnrollmentAndLeases(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []uint{70, 71, 70, 71} {
		must(m.Migrate(version))
	}
	registry := NewClusterStore(pool, "test-key")
	policy := NewAccessStore(pool)
	must(policy.ConfigurePilot(ctx, false))
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	reservation, err := registry.ReserveTarget(ctx, PendingTarget{ID: "managed", Name: "pilot", APIServerURL: "https://example.invalid", CAData: []byte("test CA")}, "admin", "pilot", []byte("digest"))
	must(err)
	req := accesswire.SyncRequest{
		InstallationID: snap.InstallationID, TargetID: reservation.ID, Generation: reservation.Generation.UTC().Format(time.RFC3339Nano),
		Marker: "marker", Origin: reservation.APIServerURL, RequestSA: accesswire.RequestSA, Token: "request", TokenExpiresAt: time.Now().Add(time.Hour),
		GuardDigest: strings.Repeat("b", 64), Status: accesswire.StatusPending,
		Catalog: []accesswire.Entry{{Namespace: "dev", NamespaceUID: "uid", Role: "kc-reader", RoleUID: "reader", RulesDigest: strings.Repeat("a", 64), BindingName: "kc-reader", BindingUID: "binding"}},
	}
	pin := CredentialPin{Marker: req.Marker, Username: req.RequestSA, UID: "uid"}
	if _, err := registry.AccessEndpoint(ctx, req); err == nil {
		t.Fatal("disabled pilot accepted enrollment")
	}
	must(policy.ConfigurePilot(ctx, true))
	if policy.ConfigurePilot(ctx, false) == nil {
		t.Fatal("pilot silently disabled")
	}
	wrong := req
	wrong.Generation = "local"
	if _, err = registry.AccessEndpoint(ctx, wrong); err == nil {
		t.Fatal("wrong generation accepted")
	}
	ep, err := registry.AccessEndpoint(ctx, req)
	must(err)
	if !ep.pending || string(ep.CA) != "test CA" {
		t.Fatal("reservation lost")
	}
	wrong = req
	wrong.TokenExpiresAt = time.Now().Add(-time.Minute)
	if registry.EnrollAccess(ctx, ep, wrong, pin) == nil {
		t.Fatal("expired credential accepted")
	}
	if _, err = registry.Get(ctx, req.TargetID); err == nil {
		t.Fatal("partial promotion")
	}
	must(registry.EnrollAccess(ctx, ep, req, pin))
	if registry.EnrollAccess(ctx, ep, req, pin) == nil {
		t.Fatal("reservation consumed twice")
	}
	cluster, err := registry.Get(ctx, req.TargetID)
	must(err)
	if cluster.AuthType != "managed" || len(cluster.AuthData) != 0 || !cluster.CreatedAt.Equal(reservation.Generation) {
		t.Fatal("legacy credential or changed generation")
	}
	snap, err = policy.ShadowSnapshot(ctx)
	must(err)
	target := snap.Targets[0]
	if !target.Current || target.Revision == 0 || len(snap.Catalog) != 1 {
		t.Fatal("catalog not installed")
	}
	poll := func() accesswire.SyncResponse {
		t.Helper()
		out, err := policy.SyncAccess(ctx, req, "agent")
		must(err)
		if out.Desired == nil || out.LeaseID == "" {
			t.Fatal("no work returned")
		}
		must(out.Desired.Validate())
		return out
	}
	ack := func(out accesswire.SyncResponse) accesswire.SyncRequest {
		a := req
		a.Status = accesswire.StatusReady
		a.LeaseID = out.LeaseID
		a.AppliedRevision = out.Desired.Revision
		a.AppliedDigest = out.Desired.Digest
		return a
	}
	first := poll()
	if _, err := registry.AccessCredential(ctx, target, first.Desired.Digest); err == nil {
		t.Fatal("unacknowledged credential ready")
	}
	if _, err := policy.SyncAccess(ctx, req, "other"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("lease stolen: %v", err)
	}
	if _, err := policy.SyncAccess(ctx, ack(first), "other"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("wrong certificate acknowledged: %v", err)
	}
	exec := func(query string) { t.Helper(); _, err := pool.Exec(ctx, query); must(err) }
	exec("UPDATE access_work SET lease_until=now()")
	if _, err := policy.SyncAccess(ctx, ack(first), "agent"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("expired lease: %v", err)
	}
	second := poll()
	if first.Desired.Digest != second.Desired.Digest || first.LeaseID == second.LeaseID {
		t.Fatal("reissue changed content or reused lease")
	}
	_, err = policy.SyncAccess(ctx, ack(second), "agent")
	must(err)
	if _, err := policy.SyncAccess(ctx, ack(second), "agent"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("ack replay: %v", err)
	}
	status, err := policy.AccessStatus(ctx, target)
	must(err)
	if !status.Ready || status.ObservedAt == nil {
		t.Fatal("observation lost")
	}
	cred, err := registry.AccessCredential(ctx, target, status.Digest)
	must(err)
	if cred.Token != req.Token || cred.Peer != "agent" || string(cred.CA) != "test CA" {
		t.Fatal("wrong credential")
	}
	if _, err := registry.AccessCredential(ctx, target, "other"); err == nil {
		t.Fatal("wrong content authorized")
	}
	wrong = req
	wrong.GuardDigest = strings.Repeat("c", 64)
	if _, err := policy.SyncAccess(ctx, wrong, "agent"); !errors.Is(err, ErrAccessStale) {
		t.Fatalf("guard replacement: %v", err)
	}
	exec("UPDATE access_work SET observed_at=now()-interval '61 seconds'")
	if _, err := registry.AccessCredential(ctx, target, status.Digest); err == nil {
		t.Fatal("stale observation accepted")
	}
	exec("UPDATE access_enrollments SET expires_at=now(),renew_at=now()-interval '1 minute'")
	expired, err := policy.SyncAccess(ctx, req, "agent")
	must(err)
	if !expired.RenewToken || expired.Desired != nil {
		t.Fatal("expired token did not stop work")
	}
	ep, err = registry.AccessEndpoint(ctx, req)
	must(err)
	req.Token = "replacement"
	must(registry.EnrollAccess(ctx, ep, req, pin))
	if registry.EnrollAccess(ctx, ep, req, pin) == nil {
		t.Fatal("stale renewal accepted")
	}
	// A wall-clock transition changes the snapshot without a policy revision.
	exec(`WITH p AS (INSERT INTO access_principals(provider,instance,subject,display_name,kubernetes_username,observed_at,expires_at)
    VALUES ('oidc','test','sub','user','legacy',now()-interval '1 minute',now()+interval '5 minutes') RETURNING id)
    INSERT INTO access_grants(id,principal_id,entry_id,starts_at,version,actor,reason)
    SELECT gen_random_uuid(),p.id,c.id,now()-interval '1 minute',1,'admin','test' FROM p CROSS JOIN access_catalog c`)
	granted := poll()
	if granted.Desired.Revision <= target.Revision || len(granted.Desired.Users) != 1 {
		t.Fatal("missing grant revision")
	}
	exec("UPDATE access_principals SET expires_at=now()")
	if _, err := policy.SyncAccess(ctx, ack(granted), "agent"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("expired principal ack: %v", err)
	}
	retired := poll()
	if retired.Desired.Revision <= granted.Desired.Revision || len(retired.Desired.Users) != 0 {
		t.Fatal("stale applied users")
	}
	_, err = policy.SyncAccess(ctx, ack(retired), "agent")
	must(err)
	target.Revision = retired.Desired.Revision
	cred, err = registry.AccessCredential(ctx, target, retired.Desired.Digest)
	must(err)
	if cred.Token != "replacement" {
		t.Fatal("old credential retained")
	}
	must(policy.BlockAccess(ctx, req, "agent"))
	if _, err := registry.AccessCredential(ctx, target, retired.Desired.Digest); err == nil {
		t.Fatal("failed agent remained ready")
	}
	if _, err := policy.SyncAccess(ctx, req, "agent"); !errors.Is(err, ErrAccessLease) {
		t.Fatalf("retry delay ignored: %v", err)
	}
}

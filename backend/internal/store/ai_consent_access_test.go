package store

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestModelAccessConsentGuard(t *testing.T) {
	q := contract.Scope{ActorID: "owner", SessionID: "session", ClusterID: "local", InvestigationID: "run",
		MaxBytes: 1024, ExpiresAt: time.Now().Add(time.Hour)}
	const stopKey = "c38b621e0412e3cd5a1bbfbb2042971b4283f49803c1b623fe07ab92017f6099"
	if hex.EncodeToString(consentKey(q)) != stopKey {
		t.Fatal("legacy consent stop key changed")
	}
	c := contract.Consent{ID: uuid.NewString(), JobID: uuid.NewString(), Purpose: "investigation",
		Scope: q, Digest: [32]byte{1}, ExpiresAt: time.Now().Add(time.Minute)}
	grant, access := uuid.NewString(), uuid.NewString()
	for _, tc := range []struct {
		grant, access string
		rev           int64
	}{
		{"", "", 0}, {"", access, 1}, {grant, access, 1}, {grant, access, 0}, {grant, "", 1}, {grant, "", -1},
	} {
		c.GrantID, c.Scope.AccessID, c.Scope.AccessRev = tc.grant, tc.access, tc.rev
		// Unsupported authorities must fail before any database work.
		if err := new(AIStore).SaveConsent(t.Context(), c); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatalf("unexpected admission for %+v: %v", tc, err)
		}
	}
}

func TestModelAccessConsent(t *testing.T) {
	ctx := t.Context()
	s, l, a := consentFixture(t)
	c := a.Consent
	if err := s.SaveConsent(ctx, c); err != nil {
		t.Fatal(err)
	}
	saved, err := s.LoadConsent(ctx, c.Scope.ActorID, c.ID)
	if err != nil || !matchConsent(saved, c) {
		t.Fatalf("legacy consent failed round trip: %v", err)
	}
	// A nullable grant must scan without a driver error, but an access row
	// cannot authorize this grant-backed job, even with matching hashes.
	id := uuid.NewString()
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_consents
	    (id,job_id,access_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at)
	    SELECT $1,job_id,gen_random_uuid(),policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at
	    FROM ai_consents WHERE id=$2`, id, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadConsent(ctx, c.Scope.ActorID, id); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("access row with grant-backed job: %v", err)
	}
	a.Consent.ID, a.Consent.GrantID = id, ""
	if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("access row admitted to dispatch: %v", err)
	}
}

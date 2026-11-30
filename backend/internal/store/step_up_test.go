package store

import (
	"context"
	"errors"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// Rows are scoped by testOwnerID-derived session ids and subjects, so the
// suite is safe to run beside others against a shared database.
func TestStepUpStore(t *testing.T) {
	pool := testDB(t)
	ctx := context.Background()
	s := NewStepUpStore(pool)
	alice, bob := testOwnerID(t), testOwnerID(t)
	sidA, sidB, sidC := alice+"-a", alice+"-b", bob+"-c"

	g, err := s.Grant(ctx, sidA, alice, auth.StepUpMethodPassword, auth.StepUpWindow)
	if err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if d := g.ExpiresAt.Sub(g.GrantedAt); d != auth.StepUpWindow {
		t.Errorf("window = %v, want %v", d, auth.StepUpWindow)
	}
	if _, ok, err := s.Active(ctx, sidA, alice); err != nil || !ok {
		t.Fatalf("Active(own) = %v, %v; want active", ok, err)
	}
	if _, ok, _ := s.Active(ctx, sidB, alice); ok {
		t.Error("grant for session A satisfied session B")
	}
	if _, ok, _ := s.Active(ctx, sidA, bob); ok {
		t.Error("grant satisfied a different subject")
	}
	if _, ok, _ := s.Active(ctx, "", alice); ok {
		t.Error("empty session id matched a grant")
	}

	// Re-granting overwrites method and window; another subject cannot take
	// the session over.
	if g2, err := s.Grant(ctx, sidA, alice, auth.StepUpMethodPasskey, auth.StepUpWindow); err != nil || g2.Method != auth.StepUpMethodPasskey {
		t.Errorf("re-grant = %+v, %v; want method passkey", g2, err)
	}
	if _, err := s.Grant(ctx, sidA, bob, auth.StepUpMethodPassword, auth.StepUpWindow); !errors.Is(err, auth.ErrStepUpInvalid) {
		t.Errorf("Grant over another subject's session: err = %v, want ErrStepUpInvalid", err)
	}

	// Expire the grant with the database clock, then purge it.
	if _, err := pool.Exec(ctx, `UPDATE step_up_grants SET expires_at = now() - interval '1 second' WHERE session_id = $1`, sidA); err != nil {
		t.Fatalf("expiring grant: %v", err)
	}
	if _, ok, _ := s.Active(ctx, sidA, alice); ok {
		t.Error("expired grant still active")
	}
	if n, err := s.PurgeExpired(ctx); err != nil || n < 1 {
		t.Errorf("PurgeExpired = %d, %v; want at least 1", n, err)
	}
	var left int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM step_up_grants WHERE session_id = $1`, sidA).Scan(&left)
	if left != 0 {
		t.Error("expired grant survived the purge")
	}

	_, _ = s.Grant(ctx, sidA, alice, auth.StepUpMethodPassword, auth.StepUpWindow)
	_, _ = s.Grant(ctx, sidB, alice, auth.StepUpMethodPassword, auth.StepUpWindow)
	_, _ = s.Grant(ctx, sidC, bob, auth.StepUpMethodOIDC, auth.StepUpWindow)
	if err := s.Revoke(ctx, sidA); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok, _ := s.Active(ctx, sidA, alice); ok {
		t.Error("revoked grant still active")
	}
	if err := s.RevokeSubject(ctx, alice); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}
	if _, ok, _ := s.Active(ctx, sidB, alice); ok {
		t.Error("RevokeSubject left alice's grant")
	}
	if _, ok, _ := s.Active(ctx, sidC, bob); !ok {
		t.Error("RevokeSubject removed another subject's grant")
	}
	t.Cleanup(func() { _ = s.RevokeSubject(context.Background(), bob) })

}

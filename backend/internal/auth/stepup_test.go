package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryStepUpStore(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	s := NewMemoryStepUpStore()
	s.now = func() time.Time { return clock }

	g, err := s.Grant(ctx, "sid-a", "alice", StepUpMethodPassword, StepUpWindow)
	if err != nil {
		t.Fatalf("Grant: %v", err)
	}
	if !g.ExpiresAt.Equal(clock.Add(StepUpWindow)) {
		t.Errorf("ExpiresAt = %v, want %v", g.ExpiresAt, clock.Add(StepUpWindow))
	}

	if _, ok, _ := s.Active(ctx, "sid-a", "alice"); !ok {
		t.Error("grant not active for its own session and subject")
	}
	if _, ok, _ := s.Active(ctx, "sid-b", "alice"); ok {
		t.Error("grant for session A satisfied session B")
	}
	if _, ok, _ := s.Active(ctx, "sid-a", "mallory"); ok {
		t.Error("grant satisfied a different subject")
	}
	if _, ok, _ := s.Active(ctx, "", "alice"); ok {
		t.Error("empty session id matched a grant")
	}

	if _, err := s.Grant(ctx, "sid-a", "mallory", StepUpMethodPassword, StepUpWindow); !errors.Is(err, ErrStepUpInvalid) {
		t.Errorf("Grant over another subject's session: err = %v, want ErrStepUpInvalid", err)
	}

	clock = clock.Add(StepUpWindow)
	if _, ok, _ := s.Active(ctx, "sid-a", "alice"); ok {
		t.Error("grant active at its expiry instant")
	}
	if n, _ := s.PurgeExpired(ctx); n != 1 {
		t.Errorf("PurgeExpired removed %d, want 1", n)
	}

	_, _ = s.Grant(ctx, "sid-a", "alice", StepUpMethodPasskey, StepUpWindow)
	_, _ = s.Grant(ctx, "sid-c", "alice", StepUpMethodPasskey, StepUpWindow)
	_, _ = s.Grant(ctx, "sid-d", "bob", StepUpMethodOIDC, StepUpWindow)
	_ = s.Revoke(ctx, "sid-a")
	if _, ok, _ := s.Active(ctx, "sid-a", "alice"); ok {
		t.Error("revoked grant still active")
	}
	_ = s.RevokeSubject(ctx, "alice")
	if _, ok, _ := s.Active(ctx, "sid-c", "alice"); ok {
		t.Error("RevokeSubject left alice's grant")
	}
	if _, ok, _ := s.Active(ctx, "sid-d", "bob"); !ok {
		t.Error("RevokeSubject removed another subject's grant")
	}
}

func TestValidateStepUpGrant(t *testing.T) {
	cases := []struct {
		name                 string
		sid, subject, method string
		window               time.Duration
	}{
		{"empty sid", "", "u", StepUpMethodPassword, time.Minute},
		{"empty subject", "s", "", StepUpMethodPassword, time.Minute},
		{"unknown method", "s", "u", "sms", time.Minute},
		{"zero window", "s", "u", StepUpMethodPassword, 0},
	}
	for _, tc := range cases {
		if err := ValidateStepUpGrant(tc.sid, tc.subject, tc.method, tc.window); !errors.Is(err, ErrStepUpInvalid) {
			t.Errorf("%s: err = %v, want ErrStepUpInvalid", tc.name, err)
		}
	}
	if err := ValidateStepUpGrant("s", "u", StepUpMethodOIDC, time.Minute); err != nil {
		t.Errorf("valid grant rejected: %v", err)
	}
}

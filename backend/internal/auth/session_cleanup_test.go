package auth

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSessionCleanupWithRotationAndRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSessionStore()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.StartCleanup(ctx, time.Second)
		for _, key := range []string{"revoked", "rollback", "capped", "rotated"} {
			s.Store(RefreshSession{Token: key, ExpiresAt: time.Now().Add(time.Hour)})
		}
		s.Store(RefreshSession{Token: "expired", ExpiresAt: time.Now().Add(500 * time.Millisecond)})
		s.CapExpiry("capped", time.Now().Add(500*time.Millisecond))
		rollback, err := s.Rotate("rollback")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		go s.Revoke("revoked")
		go s.Restore(rollback)
		go func() {
			if _, err := s.Rotate("rotated"); err != nil {
				t.Error(err)
			}
		}()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		for _, key := range []string{"expired", "capped", "revoked", "rotated"} {
			if _, err := s.Rotate(key); !errors.Is(err, ErrSessionNotFound) {
				t.Errorf("%s: got %v, want missing", key, err)
			}
		}
		if got, err := s.Rotate("rollback"); err != nil || !got.ExpiresAt.Equal(rollback.ExpiresAt) {
			t.Fatalf("rollback failed: %v", err)
		}
	})
}

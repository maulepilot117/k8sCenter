package auth

import (
	"errors"
	"testing"
	"testing/synctest"
)

func TestTokenValidator_ConcurrentEpochChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newValidatorFixture()
		release := make(chan struct{})
		f.src.block, f.src.entered = release, make(chan struct{})
		validate := func(id string, epoch int64) <-chan error {
			token := f.token(t, "local", id, epoch)
			result := make(chan error, 1)
			go func() {
				_, _, err := f.v.Validate(t.Context(), token)
				result <- err
			}()
			return result
		}

		current := validate("u1", 3)
		<-f.src.entered
		stale := validate("u1", 2)
		deleted := validate("gone", 3)
		synctest.Wait()
		// One blocked read shared by the two u1 tokens, one independent
		// read for the deleted account. Only the epoch may be shared.
		if n := f.src.count(); n != 2 {
			t.Errorf("got %d account reads, want 2", n)
		}
		close(release)
		if err := <-current; err != nil {
			t.Errorf("current token: %v", err)
		}
		for name, result := range map[string]<-chan error{"stale": stale, "deleted": deleted} {
			if err := <-result; !errors.Is(err, ErrSessionRevoked) {
				t.Errorf("%s token: got %v, want ErrSessionRevoked", name, err)
			}
		}
	})
}

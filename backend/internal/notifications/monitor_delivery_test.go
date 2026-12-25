package notifications

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestMonitorPush(t *testing.T) {
	s := testNotifStore(t)
	ctx := t.Context()
	owner := &auth.User{ID: uuid.NewString(), KubernetesUsername: "test-" + uuid.NewString(), Provider: "local"}
	token := uuid.NewString()
	incident := uuid.New()
	var attempts int
	send := func(_ context.Context, got string, n Notification) error {
		attempts++
		want := Notification{Title: "Monitor incident opened", Message: "/observability/incidents/" + incident.String(), SuppressResourceFields: true}
		if got != token || n != want {
			t.Fatalf("unapproved push payload %#v", n)
		}
		return nil
	}
	register := func(ctx context.Context) string {
		d, err := s.RegisterDevice(ctx, owner.KubernetesUsername, token, "ios")
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	channel := register(ctx)
	defer s.UnregisterDevice(ctx, owner.KubernetesUsername, channel)
	allow := func(context.Context) error { return nil }
	push := func() error {
		return s.monitorPush(ctx, channel, owner.ID, owner.KubernetesUsername, incident, allow, send)
	}
	if push() == nil || attempts != 0 {
		t.Fatal("legacy device lacked owner verification")
	}
	register(auth.ContextWithUser(ctx, owner))
	if err := push(); err != nil || attempts != 1 {
		t.Fatalf("authorized push %v attempts=%d", err, attempts)
	}
	if err := s.monitorPush(ctx, channel, owner.ID, owner.KubernetesUsername, incident, nil, send); err == nil || attempts != 1 {
		t.Fatal("push without live authorization")
	}
	t.Run("revoked while waiting for device", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT id FROM mobile_push_devices WHERE id=$1 FOR UPDATE`, channel); err != nil {
			t.Fatal(err)
		}
		var revoked atomic.Bool
		denied := errors.New("revoked")
		authorize := func(ctx context.Context) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
				return errors.New("missing push deadline")
			}
			if revoked.Load() {
				return denied
			}
			return nil
		}
		sent := false
		capture := func(context.Context, string, Notification) error { sent = true; return nil }
		done := make(chan error, 1)
		go func() {
			done <- s.monitorPush(ctx, channel, owner.ID, owner.KubernetesUsername, incident, authorize, capture)
		}()
		// Observe the actual lock wait before revoking, without changing the registration.
		for {
			var blocked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid))
			)`).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("push finished before lock release: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
		}
		revoked.Store(true)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != denied || sent {
				t.Fatalf("revoked push: err=%v sent=%v", err, sent)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
	other := *owner
	other.ID = uuid.NewString()
	register(auth.ContextWithUser(ctx, &other))
	if push() == nil || attempts != 1 {
		t.Fatal("reused username disclosed incident")
	}
	register(auth.ContextWithUser(ctx, owner))
	register(ctx)
	if push() == nil || attempts != 1 {
		t.Fatal("unverified registration retained previous owner")
	}
}

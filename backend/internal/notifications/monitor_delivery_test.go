package notifications

import (
	"context"
	"testing"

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
	push := func() error { return s.monitorPush(ctx, channel, owner.ID, owner.KubernetesUsername, incident, send) }
	if push() == nil || attempts != 0 {
		t.Fatal("legacy device lacked owner verification")
	}
	register(auth.ContextWithUser(ctx, owner))
	if err := push(); err != nil || attempts != 1 {
		t.Fatalf("authorized push %v attempts=%d", err, attempts)
	}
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

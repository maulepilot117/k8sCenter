package notifications

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// recordingSender records digest bodies queued for one recipient.
type recordingSender struct {
	to     string
	mu     sync.Mutex
	bodies []string
}

func (r *recordingSender) SMTPConfigured() bool { return true }
func (r *recordingSender) QueueEmail(to []string, _, body string) error {
	for _, addr := range to {
		if addr == r.to {
			r.mu.Lock()
			r.bodies = append(r.bodies, body)
			r.mu.Unlock()
		}
	}
	return nil
}

// A digest covers only what arrived since the previous one: the service
// must not keep reading the channel's last_sent_at from before it sent.
func TestSendDigests_StartsFromTheLastDigest(t *testing.T) {
	// Channel configs are encrypted, so this store needs a key.
	st := NewStore(testNotifStore(t).pool, "digest-test-master-secret")
	ctx := t.Context()
	to := uniqueName(t) + "@example.com"
	id, err := st.CreateChannel(ctx, Channel{
		Name:      uniqueName(t),
		Type:      ChannelEmail,
		Config:    ChannelConfig{"recipients": []any{to}},
		CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	t.Cleanup(func() { _ = st.DeleteChannel(context.Background(), id) })

	sender := &recordingSender{to: to}
	svc := NewService(st, nil, sender, nil, quietLogger())
	svc.refreshCache(ctx)

	first, second := baseNotification(t), baseNotification(t)
	first.Title, second.Title = "first-"+first.ResourceName, "second-"+second.ResourceName

	mustInsert(t, st, first)
	svc.sendDigests(ctx)
	mustInsert(t, st, second)
	svc.sendDigests(ctx)

	if len(sender.bodies) != 2 {
		t.Fatalf("digests sent = %d; want 2", len(sender.bodies))
	}
	if !strings.Contains(sender.bodies[0], first.Title) {
		t.Errorf("first digest lacks %q", first.Title)
	}
	if strings.Contains(sender.bodies[1], first.Title) {
		t.Errorf("second digest resent %q from the first", first.Title)
	}
	if !strings.Contains(sender.bodies[1], second.Title) {
		t.Errorf("second digest lacks %q", second.Title)
	}
}

// A channel or rule nobody has edited has NULL updated_by, and a channel
// whose last send succeeded has NULL last_error. Listing must still work:
// refreshCache gave up on the first scan error, leaving dispatch with no
// channels or rules at all.
func TestListChannelsAndRules_NullableColumns(t *testing.T) {
	st := NewStore(testNotifStore(t).pool, "digest-test-master-secret")
	ctx := t.Context()
	chID, err := st.CreateChannel(ctx, Channel{
		Name: uniqueName(t), Type: ChannelWebhook,
		Config: ChannelConfig{"url": "https://hooks.example.com/x"}, CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	t.Cleanup(func() { _ = st.DeleteChannel(context.Background(), chID) })
	if _, err := st.CreateRule(ctx, Rule{Name: uniqueName(t), ChannelID: chID, Enabled: true, CreatedBy: "test"}); err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	if err := st.UpdateChannelLastSent(ctx, chID); err != nil {
		t.Fatalf("UpdateChannelLastSent: %v", err)
	}

	channels, err := st.ListChannels(ctx)
	if err != nil {
		t.Fatalf("ListChannels: %v", err)
	}
	found := false
	for _, ch := range channels {
		found = found || ch.ID == chID
	}
	if !found {
		t.Error("ListChannels lacks the new channel")
	}
	rules, err := st.ListRules(ctx)
	if err != nil {
		t.Fatalf("ListRules: %v", err)
	}
	found = false
	for _, r := range rules {
		found = found || r.ChannelID == chID
	}
	if !found {
		t.Error("ListRules lacks the new rule")
	}
}

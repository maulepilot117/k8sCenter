package passkey

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/store"
)

// fakeHostnameStore is the admin-saved hostname, shared like the database
// row is between replicas.
type fakeHostnameStore struct {
	h       store.PasskeyHostname
	reads   int
	readErr error
	// duringRead runs after the row is read and before it is returned, as a
	// save through another request would in between.
	duringRead func()
}

func (f *fakeHostnameStore) PasskeyHostname(context.Context) (store.PasskeyHostname, error) {
	f.reads++
	got := f.h
	if f.duringRead != nil {
		hook := f.duringRead
		f.duringRead = nil
		hook()
	}
	return got, f.readErr
}

func (f *fakeHostnameStore) SetPasskeyHostname(_ context.Context, h store.PasskeyHostname) error {
	f.h = h
	return nil
}

func newTestHostnames(preset Config, saved HostnameStore) (*Hostnames, *time.Time) {
	h := NewHostnames(preset, saved)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	return h, &now
}

// With nothing preset or saved, passkeys are not configured; saving a
// hostname puts it in force at once with the deployment's display name.
func TestHostnames_SaveThenCurrent(t *testing.T) {
	ctx := t.Context()
	h, _ := newTestHostnames(Config{DisplayName: "Homelab"}, &fakeHostnameStore{})
	if _, err := h.Current(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() before a save = %v; want ErrNotConfigured", err)
	}
	if _, err := h.Save(ctx, "k8s.example.com", []string{"https://k8s.example.com"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := h.Current(ctx)
	if err != nil {
		t.Fatalf("Current() after a save: %v", err)
	}
	if got.RPID != "k8s.example.com" || !slices.Equal(got.Origins, []string{"https://k8s.example.com"}) || got.DisplayName != "Homelab" {
		t.Errorf("Current() = %+v; want the saved hostname with the deployment's display name", got)
	}
}

// A deployment preset wins over a saved hostname and cannot be changed
// from the UI.
func TestHostnames_PresetWins(t *testing.T) {
	ctx := t.Context()
	saved := &fakeHostnameStore{h: store.PasskeyHostname{RPID: "old.example.com", Origins: []string{"https://old.example.com"}}}
	h, _ := newTestHostnames(Config{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com"}}, saved)
	if !h.Preset() {
		t.Fatal("Preset() = false with auth.passkeys.rpid set")
	}
	got, err := h.Current(ctx)
	if err != nil || got.RPID != "k8s.example.com" {
		t.Errorf("Current() = %+v, %v; want the preset", got, err)
	}
	if _, err := h.Save(ctx, "new.example.com", []string{"https://new.example.com"}); !errors.Is(err, ErrHostnamePreset) {
		t.Errorf("Save() with a preset = %v; want ErrHostnamePreset", err)
	}
	if saved.h.RPID != "old.example.com" {
		t.Errorf("Save() with a preset stored %q", saved.h.RPID)
	}
}

// A hostname a browser would refuse is not saved.
func TestHostnames_SaveRefusesWhatABrowserWould(t *testing.T) {
	ctx := t.Context()
	saved := &fakeHostnameStore{}
	h, _ := newTestHostnames(Config{}, saved)
	for _, tc := range []struct {
		rpID    string
		origins []string
	}{
		{"192.168.1.10", []string{"https://192.168.1.10"}},
		{"k8s.example.com", []string{"http://k8s.example.com"}},
		{"k8s.example.com", []string{"https://evil.example.org"}},
		{"k8s.example.com", nil},
		{"", []string{"https://k8s.example.com"}},
	} {
		if _, err := h.Save(ctx, tc.rpID, tc.origins); !errors.Is(err, ErrInvalidHostname) {
			t.Errorf("Save(%q, %v) = %v; want ErrInvalidHostname", tc.rpID, tc.origins, err)
		}
	}
	if saved.h.RPID != "" {
		t.Errorf("a refused hostname was stored: %+v", saved.h)
	}
}

// Another replica's save is picked up once the cache expires, and not
// before: reads stay off the database within HostnameCacheTTL.
func TestHostnames_PicksUpAnotherReplicasSave(t *testing.T) {
	ctx := t.Context()
	saved := &fakeHostnameStore{}
	h, now := newTestHostnames(Config{}, saved)
	if _, err := h.Current(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Current() = %v; want ErrNotConfigured", err)
	}
	saved.h = store.PasskeyHostname{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com"}}
	if _, err := h.Current(ctx); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("Current() inside the cache window = %v; want the cached answer", err)
	}
	if saved.reads != 1 {
		t.Errorf("store reads inside the cache window = %d; want 1", saved.reads)
	}
	*now = now.Add(HostnameCacheTTL)
	if got, err := h.Current(ctx); err != nil || got.RPID != "k8s.example.com" {
		t.Errorf("Current() after the cache window = %+v, %v; want the other replica's hostname", got, err)
	}
}

// A failed read is an error, never "not configured", and is not cached; a
// saved row edited into something invalid is refused.
func TestHostnames_ReadErrorsAndInvalidRows(t *testing.T) {
	ctx := t.Context()
	readErr := errors.New("connection refused")
	saved := &fakeHostnameStore{readErr: readErr}
	h, _ := newTestHostnames(Config{}, saved)
	if _, err := h.Current(ctx); !errors.Is(err, readErr) {
		t.Fatalf("Current() on a failed read = %v; want the read error", err)
	}
	saved.readErr = nil
	saved.h = store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}
	if _, err := h.Current(ctx); err == nil || errors.Is(err, ErrNotConfigured) {
		t.Errorf("Current() on an invalid saved row = %v; want a validation error", err)
	}
}

// Without a settings store only a preset can configure passkeys.
func TestHostnames_NoStore(t *testing.T) {
	h, _ := newTestHostnames(Config{}, nil)
	if _, err := h.Current(t.Context()); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("Current() = %v; want ErrNotConfigured", err)
	}
	if _, err := h.Save(t.Context(), "k8s.example.com", []string{"https://k8s.example.com"}); err == nil {
		t.Error("Save() without a store succeeded")
	}
}

// A preset is copied into the saved hostname at startup, so removing it
// later keeps the same hostname in force instead of stranding every
// passkey; an unchanged preset writes nothing.
func TestHostnames_RememberPreset(t *testing.T) {
	ctx := t.Context()
	saved := &fakeHostnameStore{}
	preset := Config{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com"}}
	h, _ := newTestHostnames(preset, saved)
	if wrote, err := h.RememberPreset(ctx); err != nil || !wrote {
		t.Fatalf("RememberPreset() = %v, %v; want the preset written", wrote, err)
	}
	if saved.h.RPID != "k8s.example.com" || !slices.Equal(saved.h.Origins, preset.Origins) {
		t.Errorf("saved hostname = %+v; want the preset", saved.h)
	}
	if wrote, err := h.RememberPreset(ctx); err != nil || wrote {
		t.Errorf("RememberPreset() again = %v, %v; want nothing written", wrote, err)
	}

	// The preset is removed: the remembered hostname stays in force.
	after, _ := newTestHostnames(Config{}, saved)
	if got, err := after.Current(ctx); err != nil || got.RPID != "k8s.example.com" {
		t.Errorf("Current() after removing the preset = %+v, %v; want k8s.example.com", got, err)
	}
	if wrote, err := after.RememberPreset(ctx); err != nil || wrote {
		t.Errorf("RememberPreset() without a preset = %v, %v; want nothing written", wrote, err)
	}

	saved.readErr = errors.New("database down")
	if _, err := h.RememberPreset(ctx); err == nil {
		t.Error("RememberPreset() with the setting unreadable = nil; want the error")
	}
}

// A saved row that fails validation is ErrSavedHostnameInvalid, never a
// relying party, and Saved still shows what is stored so Settings can
// offer to correct it.
func TestHostnames_InvalidSavedHostname(t *testing.T) {
	ctx := t.Context()
	bad := store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}
	h, _ := newTestHostnames(Config{}, &fakeHostnameStore{h: bad})
	if _, err := h.Current(ctx); !errors.Is(err, ErrSavedHostnameInvalid) {
		t.Fatalf("Current() = %v; want ErrSavedHostnameInvalid", err)
	}
	if got, err := h.Saved(ctx); err != nil || got.RPID != "10.0.0.5" {
		t.Errorf("Saved() = %+v, %v; want the stored row", got, err)
	}
	if _, err := h.Save(ctx, "k8s.example.com", []string{"https://k8s.example.com"}); err != nil {
		t.Fatalf("Save over an invalid row: %v", err)
	}
	if got, err := h.Current(ctx); err != nil || got.RPID != "k8s.example.com" {
		t.Errorf("Current() after the correction = %+v, %v; want k8s.example.com", got, err)
	}
}

// A read that started before a save does not cache the hostname the save
// replaced: the saved one stays in force at once.
func TestHostnames_ReadRacingASaveDoesNotCacheTheOldHostname(t *testing.T) {
	ctx := t.Context()
	saved := &fakeHostnameStore{h: store.PasskeyHostname{RPID: "old.example.com", Origins: []string{"https://old.example.com"}}}
	h, _ := newTestHostnames(Config{}, saved)
	saved.duringRead = func() {
		if _, err := h.Save(ctx, "new.example.com", []string{"https://new.example.com"}); err != nil {
			t.Errorf("Save: %v", err)
		}
	}
	if got, err := h.Current(ctx); err != nil || got.RPID != "old.example.com" {
		t.Fatalf("racing Current() = %+v, %v; want the row it read", got, err)
	}
	if got, err := h.Current(ctx); err != nil || got.RPID != "new.example.com" {
		t.Errorf("Current() after the save = %+v, %v; want new.example.com", got, err)
	}
}

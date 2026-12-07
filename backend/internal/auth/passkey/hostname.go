package passkey

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

var (
	// ErrNotConfigured is a ceremony on an install with no hostname in
	// force: the deployment presets none and no admin has saved one.
	ErrNotConfigured = errors.New("passkeys are not set up: no hostname has been saved")
	// ErrHostnamePreset is saving a hostname while the deployment presets
	// one (auth.passkeys.rpid), which always wins.
	ErrHostnamePreset = errors.New("the passkey hostname is set by the deployment (auth.passkeys.rpid)")
	// ErrInvalidHostname wraps the reason a hostname or origin was refused.
	ErrInvalidHostname = errors.New("invalid passkey hostname")
	// ErrSavedHostnameInvalid is a saved hostname that fails validation (the
	// row was edited outside k8sCenter). Ceremonies refuse it as unreadable;
	// Settings shows it and lets an admin save a corrected one.
	ErrSavedHostnameInvalid = errors.New("the saved passkey hostname is not valid")
)

// HostnameCacheTTL is how long a replica keeps the saved hostname before
// reading it again, so a hostname saved through another replica is in force
// everywhere within seconds without a read per ceremony.
const HostnameCacheTTL = 5 * time.Second

// HostnameStore keeps the admin-saved hostname; *store.SettingsService
// implements it.
type HostnameStore interface {
	PasskeyHostname(ctx context.Context) (store.PasskeyHostname, error)
	SetPasskeyHostname(ctx context.Context, h store.PasskeyHostname) error
}

// Hostnames resolves the relying party passkeys use. A deployment preset
// (auth.passkeys.rpid) always wins; without one, the hostname an admin saved
// is used; without either, passkeys are not configured. Passkeys themselves
// are always on: only the hostname browsers bind them to has to be known.
type Hostnames struct {
	preset Config // DisplayName applies to a saved hostname too
	saved  HostnameStore
	now    func() time.Time

	mu       sync.Mutex
	cached   Config
	cachedAt time.Time
	// saves counts Save calls, so a read that started before a save never
	// caches the hostname the save replaced.
	saves uint64
}

// NewHostnames resolves against preset, whose RPID is empty when the
// deployment sets none, and saved, which may be nil (preset only).
func NewHostnames(preset Config, saved HostnameStore) *Hostnames {
	return &Hostnames{preset: preset, saved: saved, now: time.Now}
}

// Preset reports whether the deployment sets the hostname, so an admin
// cannot change it.
func (h *Hostnames) Preset() bool { return h.preset.RPID != "" }

// Current returns the relying party in force, or ErrNotConfigured. A saved
// hostname that fails validation (edited outside k8sCenter) is an error,
// never a relying party.
func (h *Hostnames) Current(ctx context.Context) (Config, error) {
	if h.Preset() {
		return h.preset, nil
	}
	if h.saved == nil {
		return Config{}, ErrNotConfigured
	}
	h.mu.Lock()
	if !h.cachedAt.IsZero() && h.now().Sub(h.cachedAt) < HostnameCacheTTL {
		cfg := h.cached
		h.mu.Unlock()
		return configured(cfg)
	}
	saves := h.saves
	h.mu.Unlock()

	got, err := h.saved.PasskeyHostname(ctx)
	if err != nil {
		return Config{}, err
	}
	if got.RPID != "" {
		if err := config.ValidatePasskeyHostname(got.RPID, got.Origins); err != nil {
			return Config{}, fmt.Errorf("%w: %w", ErrSavedHostnameInvalid, err)
		}
	}
	cfg := h.config(got)
	h.mu.Lock()
	if h.saves == saves {
		h.cached, h.cachedAt = cfg, h.now()
	}
	h.mu.Unlock()
	return configured(cfg)
}

// Saved returns the hostname as stored, valid or not, for Settings to show
// when Current reports ErrSavedHostnameInvalid. It is empty with a preset or
// without a settings store.
func (h *Hostnames) Saved(ctx context.Context) (store.PasskeyHostname, error) {
	if h.Preset() || h.saved == nil {
		return store.PasskeyHostname{}, nil
	}
	return h.saved.PasskeyHostname(ctx)
}

// Save checks rpID and origins the way a browser will and stores them as
// the admin-saved hostname, in force on this replica at once and on others
// within HostnameCacheTTL. It is ErrHostnamePreset while the deployment
// sets one, and wraps ErrInvalidHostname when the browser would refuse it.
func (h *Hostnames) Save(ctx context.Context, rpID string, origins []string) (Config, error) {
	if h.Preset() {
		return Config{}, ErrHostnamePreset
	}
	if h.saved == nil {
		return Config{}, errors.New("no settings store to save the passkey hostname in")
	}
	if err := config.ValidatePasskeyHostname(rpID, origins); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalidHostname, err)
	}
	saved := store.PasskeyHostname{RPID: rpID, Origins: origins}
	if err := h.saved.SetPasskeyHostname(ctx, saved); err != nil {
		return Config{}, err
	}
	cfg := h.config(saved)
	h.mu.Lock()
	h.saves++
	h.cached, h.cachedAt = cfg, h.now()
	h.mu.Unlock()
	return cfg, nil
}

// RememberPreset copies a deployment preset into the saved hostname when the
// two differ, so removing the preset later keeps the same hostname in force
// rather than stranding every passkey and leaving passwordless accounts with
// no way in. It reports whether it wrote anything; without a preset or a
// settings store it does nothing.
func (h *Hostnames) RememberPreset(ctx context.Context) (bool, error) {
	if !h.Preset() || h.saved == nil {
		return false, nil
	}
	got, err := h.saved.PasskeyHostname(ctx)
	if err != nil {
		return false, err
	}
	if got.RPID == h.preset.RPID && slices.Equal(got.Origins, h.preset.Origins) {
		return false, nil
	}
	if err := h.saved.SetPasskeyHostname(ctx, store.PasskeyHostname{RPID: h.preset.RPID, Origins: h.preset.Origins}); err != nil {
		return false, err
	}
	return true, nil
}

// config is got as a relying party, with the deployment's display name.
func (h *Hostnames) config(got store.PasskeyHostname) Config {
	return Config{RPID: got.RPID, Origins: got.Origins, DisplayName: h.preset.DisplayName}
}

func configured(cfg Config) (Config, error) {
	if cfg.RPID == "" {
		return Config{}, ErrNotConfigured
	}
	return cfg, nil
}

package store

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AppSettings represents the mutable application settings stored in PostgreSQL.
// Fields are pointers so nil means "not set in DB, use config default".
// RequirePasskeys (the require-passkeys policy, passkey plan KTD14) is the
// exception: its column has a default, so it is always set when read, and
// nil in a patch only means "leave it unchanged".
type AppSettings struct {
	MonitoringPrometheusURL *string   `json:"monitoringPrometheusUrl,omitempty"`
	MonitoringGrafanaURL    *string   `json:"monitoringGrafanaUrl,omitempty"`
	MonitoringGrafanaToken  *string   `json:"monitoringGrafanaToken,omitempty"`
	MonitoringNamespace     *string   `json:"monitoringNamespace,omitempty"`
	AlertingEnabled         *bool     `json:"alertingEnabled,omitempty"`
	AlertingSMTPHost        *string   `json:"alertingSmtpHost,omitempty"`
	AlertingSMTPPort        *int      `json:"alertingSmtpPort,omitempty"`
	AlertingSMTPUsername    *string   `json:"alertingSmtpUsername,omitempty"`
	AlertingSMTPPassword    *string   `json:"alertingSmtpPassword,omitempty"`
	AlertingSMTPFrom        *string   `json:"alertingSmtpFrom,omitempty"`
	AlertingRateLimit       *int      `json:"alertingRateLimit,omitempty"`
	AlertingRecipients      []string  `json:"alertingRecipients,omitempty"`
	GitHubToken             *string   `json:"gitHubToken,omitempty"`
	RequirePasskeys         *bool     `json:"requirePasskeys,omitempty"`
	UpdatedAt               time.Time `json:"updatedAt"`
}

// SettingsService manages persistent application settings with an in-memory cache.
type SettingsService struct {
	pool   *pgxpool.Pool
	encKey string // encryption key for sensitive fields (empty = no encryption)
	mu     sync.RWMutex
	cache  *AppSettings
}

// NewSettingsService creates a settings service backed by PostgreSQL.
// encKey is used for field-level encryption of sensitive values (e.g., GitHub token).
func NewSettingsService(pool *pgxpool.Pool, encKey string) *SettingsService {
	return &SettingsService{pool: pool, encKey: encKey}
}

// Get returns the current settings from cache (refreshes if stale).
func (s *SettingsService) Get(ctx context.Context) (*AppSettings, error) {
	s.mu.RLock()
	if s.cache != nil {
		cached := *s.cache
		s.mu.RUnlock()
		return &cached, nil
	}
	s.mu.RUnlock()

	return s.refresh(ctx)
}

// Update patches settings in the database and refreshes the cache.
func (s *SettingsService) Update(ctx context.Context, patch AppSettings) error {
	// Encrypt GitHub token before storing
	var tokenParam any
	if patch.GitHubToken != nil && *patch.GitHubToken != "" && s.encKey != "" {
		encrypted, err := Encrypt([]byte(*patch.GitHubToken), s.encKey)
		if err != nil {
			return fmt.Errorf("encrypting github token: %w", err)
		}
		tokenParam = encrypted
	} else if patch.GitHubToken != nil {
		// Token explicitly set (possibly empty to clear it)
		tokenParam = []byte(*patch.GitHubToken)
	}

	_, err := s.pool.Exec(ctx, `
		UPDATE app_settings SET
			monitoring_prometheus_url = COALESCE($1, monitoring_prometheus_url),
			monitoring_grafana_url = COALESCE($2, monitoring_grafana_url),
			monitoring_grafana_token = COALESCE($3, monitoring_grafana_token),
			monitoring_namespace = COALESCE($4, monitoring_namespace),
			alerting_enabled = COALESCE($5, alerting_enabled),
			alerting_smtp_host = COALESCE($6, alerting_smtp_host),
			alerting_smtp_port = COALESCE($7, alerting_smtp_port),
			alerting_smtp_username = COALESCE($8, alerting_smtp_username),
			alerting_smtp_password = COALESCE($9, alerting_smtp_password),
			alerting_smtp_from = COALESCE($10, alerting_smtp_from),
			alerting_rate_limit = COALESCE($11, alerting_rate_limit),
			alerting_recipients = COALESCE($12, alerting_recipients),
			github_token_enc = COALESCE($13, github_token_enc),
			require_passkeys = COALESCE($14, require_passkeys),
			updated_at = NOW()
		WHERE id = 1`,
		patch.MonitoringPrometheusURL, patch.MonitoringGrafanaURL,
		patch.MonitoringGrafanaToken, patch.MonitoringNamespace,
		patch.AlertingEnabled, patch.AlertingSMTPHost,
		patch.AlertingSMTPPort, patch.AlertingSMTPUsername,
		patch.AlertingSMTPPassword, patch.AlertingSMTPFrom,
		patch.AlertingRateLimit, patch.AlertingRecipients,
		tokenParam, patch.RequirePasskeys,
	)
	if err != nil {
		return fmt.Errorf("updating settings: %w", err)
	}

	// Refresh cache
	_, err = s.refresh(ctx)
	return err
}

func (s *SettingsService) refresh(ctx context.Context) (*AppSettings, error) {
	var settings AppSettings
	var tokenEnc []byte
	err := s.pool.QueryRow(ctx, `
		SELECT monitoring_prometheus_url, monitoring_grafana_url, monitoring_grafana_token,
		       monitoring_namespace, alerting_enabled, alerting_smtp_host, alerting_smtp_port,
		       alerting_smtp_username, alerting_smtp_password, alerting_smtp_from,
		       alerting_rate_limit, alerting_recipients, github_token_enc,
		       require_passkeys, updated_at
		FROM app_settings WHERE id = 1`).Scan(
		&settings.MonitoringPrometheusURL, &settings.MonitoringGrafanaURL,
		&settings.MonitoringGrafanaToken, &settings.MonitoringNamespace,
		&settings.AlertingEnabled, &settings.AlertingSMTPHost,
		&settings.AlertingSMTPPort, &settings.AlertingSMTPUsername,
		&settings.AlertingSMTPPassword, &settings.AlertingSMTPFrom,
		&settings.AlertingRateLimit, &settings.AlertingRecipients,
		&tokenEnc,
		&settings.RequirePasskeys,
		&settings.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	}

	// Decrypt GitHub token if present. A failure leaves it unset, which
	// reads as "no token": say why, or the token just seems to vanish.
	if len(tokenEnc) > 0 && s.encKey != "" {
		decrypted, err := Decrypt(tokenEnc, s.encKey)
		if err != nil {
			slog.Warn("stored GitHub token cannot be decrypted; treating it as unset (was the encryption key or JWT secret changed?)", "error", err)
		} else {
			str := string(decrypted)
			settings.GitHubToken = &str
		}
	}

	s.mu.Lock()
	s.cache = &settings
	s.mu.Unlock()

	return &settings, nil
}

// RequirePasskeys reports whether the require-passkeys policy is on. It
// reads the row, not the cache: the cache is per replica and is only
// refreshed by an update on that replica, and sign-in and refresh must see a
// policy change made through any of them.
func (s *SettingsService) RequirePasskeys(ctx context.Context) (bool, error) {
	var on bool
	if err := s.pool.QueryRow(ctx,
		`SELECT require_passkeys FROM app_settings WHERE id = 1`).Scan(&on); err != nil {
		return false, fmt.Errorf("reading the require-passkeys policy: %w", err)
	}
	return on, nil
}

// PasskeyHostname is the hostname passkeys are bound to and the browser
// origins their ceremonies may come from, as an admin saved them (migration
// 000039). An empty RPID means no admin has saved one. A deployment preset
// (auth.passkeys.rpid) takes precedence over it; this store does not know
// about the preset.
type PasskeyHostname struct {
	RPID    string
	Origins []string
}

// PasskeyHostname reads the saved hostname. Like RequirePasskeys it reads
// the row, not the per-replica cache, so a hostname saved through any
// replica is seen.
func (s *SettingsService) PasskeyHostname(ctx context.Context) (PasskeyHostname, error) {
	var h PasskeyHostname
	if err := s.pool.QueryRow(ctx,
		`SELECT passkeys_rp_id, passkeys_origins FROM app_settings WHERE id = 1`).Scan(&h.RPID, &h.Origins); err != nil {
		return PasskeyHostname{}, fmt.Errorf("reading the passkey hostname: %w", err)
	}
	return h, nil
}

// SetPasskeyHostname saves h. The caller validates it first; the store
// only keeps it.
func (s *SettingsService) SetPasskeyHostname(ctx context.Context, h PasskeyHostname) error {
	origins := h.Origins
	if origins == nil {
		origins = []string{}
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_settings SET passkeys_rp_id = $1, passkeys_origins = $2, updated_at = NOW() WHERE id = 1`,
		h.RPID, origins); err != nil {
		return fmt.Errorf("saving the passkey hostname: %w", err)
	}
	return nil
}

// ClientIPProxies reads the CIDR blocks an admin saved for the proxies the
// frontend accepts a forwarded client IP from (migration 000041). Empty
// means none saved. A deployment preset (server.clientIPProxyCIDRs) takes
// precedence; this store does not know about it. Like PasskeyHostname it
// reads the row, so a list saved through any replica is seen.
func (s *SettingsService) ClientIPProxies(ctx context.Context) ([]string, error) {
	var cidrs []string
	if err := s.pool.QueryRow(ctx,
		`SELECT client_ip_proxy_cidrs FROM app_settings WHERE id = 1`).Scan(&cidrs); err != nil {
		return nil, fmt.Errorf("reading the client IP proxies: %w", err)
	}
	return cidrs, nil
}

// SetClientIPProxies saves cidrs. The caller validates them first.
func (s *SettingsService) SetClientIPProxies(ctx context.Context, cidrs []string) error {
	if cidrs == nil {
		cidrs = []string{}
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE app_settings SET client_ip_proxy_cidrs = $1, updated_at = NOW() WHERE id = 1`,
		cidrs); err != nil {
		return fmt.Errorf("saving the client IP proxies: %w", err)
	}
	return nil
}

// MaskedSettings returns settings with sensitive fields masked.
func MaskedSettings(s *AppSettings) *AppSettings {
	masked := *s
	if masked.MonitoringGrafanaToken != nil && *masked.MonitoringGrafanaToken != "" {
		m := "****"
		masked.MonitoringGrafanaToken = &m
	}
	if masked.AlertingSMTPPassword != nil && *masked.AlertingSMTPPassword != "" {
		m := "****"
		masked.AlertingSMTPPassword = &m
	}
	if masked.AlertingSMTPUsername != nil && *masked.AlertingSMTPUsername != "" {
		m := "****"
		masked.AlertingSMTPUsername = &m
	}
	if masked.GitHubToken != nil && *masked.GitHubToken != "" {
		m := "****"
		masked.GitHubToken = &m
	}
	return &masked
}

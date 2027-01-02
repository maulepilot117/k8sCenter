package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/server"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

func buildAuthRegistry(ctx context.Context, cfg config.AuthConfig, local *auth.LocalProvider, states *auth.OIDCStateStore, logger *slog.Logger, strict bool) (*auth.ProviderRegistry, error) {
	providers := auth.NewProviderRegistry()
	providers.RegisterCredential("local", "Local Accounts", local)
	for _, p := range cfg.OIDC {
		provider, err := auth.NewOIDCProvider(ctx, p, states, logger)
		if err != nil {
			if strict {
				return nil, fmt.Errorf("failed to initialize OIDC provider %q", p.ID)
			}
			logger.Error("failed to initialize OIDC provider", "id", p.ID, "error", err)
			continue
		}
		providers.RegisterOIDC(p.ID, provider)
		logger.Info("registered OIDC provider", "id", p.ID)
	}
	for _, p := range cfg.LDAP {
		providers.RegisterCredential(p.ID, p.DisplayName, auth.NewLDAPProvider(p, logger))
		logger.Info("registered LDAP provider", "id", p.ID)
	}
	return providers, nil
}

func checkPilotSettings(cfg *config.Config) error {
	if cfg.Audit.RetentionDays < 1 {
		return errors.New("managed audit retention must be at least one day")
	}
	if cfg.Dev || cfg.AI.Enabled {
		return errors.New("managed access requires production mode with AI disabled")
	}
	if cfg.ClusterID == "" || len(cfg.Auth.JWTSecret) < 32 || len(cfg.DataEncryptionKey()) < 32 {
		return errors.New("managed access requires cluster ID and persistent signing and data keys of at least 32 bytes")
	}
	if cfg.Server.Port == 9444 || cfg.Server.ShutdownTimeout <= 0 || cfg.Server.RequestTimeout <= 0 {
		return errors.New("invalid managed listener settings")
	}
	ids := map[string]bool{"local": true}
	validID := func(id string) bool {
		if id == "" || ids[id] || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/:?#") {
			return false
		}
		ids[id] = true
		return true
	}
	for _, p := range cfg.Auth.OIDC {
		if !validID(p.ID) || p.TLSInsecure {
			return errors.New("managed OIDC requires a unique provider ID and verified TLS")
		}
		for _, raw := range []string{p.IssuerURL, p.RedirectURL} {
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
				return errors.New("managed OIDC requires HTTPS issuer and callback")
			}
		}
	}
	for _, p := range cfg.Auth.LDAP {
		u, err := url.Parse(p.URL)
		if !validID(p.ID) || err != nil || u.Hostname() == "" || u.User != nil ||
			p.TLSInsecure || p.InsecurePlaintext || !(u.Scheme == "ldaps" || u.Scheme == "ldap" && p.StartTLS) || strings.TrimSpace(p.ImmutableIDAttr) == "" {
			return errors.New("managed LDAP requires a unique provider ID, verified TLS and immutable ID attribute")
		}
	}
	return nil
}

func (p *pilotRuntime) buildAPI(ctx context.Context, cfg *config.Config, db *store.DB, logger *slog.Logger, log audit.Logger) error {
	users := store.NewUserStore(db.Pool)
	local := auth.NewLocalProvider(users, logger)
	token := auth.NewTokenManager([]byte(cfg.Auth.JWTSecret))
	p.states = store.NewAccessOIDCStateStore(db.Pool, cfg.DataEncryptionKey())
	registry, err := buildAuthRegistry(ctx, cfg.Auth, local, p.states, logger, true)
	if err != nil {
		return err
	}
	settings := store.NewSettingsService(db.Pool, cfg.DataEncryptionKey())
	p.passkeys = store.NewPasskeyStore(db.Pool)
	p.grants = store.NewStepUpStore(db.Pool)
	pk := cfg.Auth.Passkeys
	p.hosts = passkey.NewHostnames(passkey.Config{RPID: pk.RPID, Origins: pk.Origins, DisplayName: pk.RPDisplayName()}, settings)
	if _, err := p.hosts.Current(ctx); err != nil && !errors.Is(err, passkey.ErrNotConfigured) {
		return err
	}
	p.rates = store.NewAccessRateStore(db.Pool)
	limiter := func(scope string, rate int) *middleware.RateLimiter {
		value := middleware.NewSharedRateLimiter(scope, rate, time.Minute, p.rates)
		value.SetAuditLogger(log)
		return value
	}
	// Explicit allowlist. There is no local Kubernetes factory, session map,
	// informer manager, task dispatcher, stream hub or legacy business handler.
	api := server.New(server.Deps{
		Config: cfg, Logger: logger, AuditLogger: log, Pilot: p.access,
		TokenManager: token, TokenValidator: auth.NewTokenValidator(token, users),
		AuthRegistry: registry, LocalAuth: local, OIDCStateStore: p.states,
		StepUpGrants: p.grants, Passkeys: passkey.NewWithHostnames(p.hosts, p.passkeys, users),
		PasskeyAccounts: p.passkeys, SettingsService: settings,
		RateLimiter: limiter("login", 5), RefreshRateLimiter: limiter("refresh", server.RefreshTokenRate),
		PasskeyRateLimiter: limiter("passkey", server.PasskeyCeremonyRate),
		ClusterRouter:      p.router, ClusterStore: p.clusters,
		FrontendPeers: p.peers.trusted, ReadyFn: p.ready.Load,
	})
	p.api = api.HTTPServer()
	p.api.Handler = p.guard(p.api.Handler, true)
	p.listener.Handler = p.guard(p.listener.Handler, false)
	return nil
}

func (p *pilotRuntime) maintenance(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep, cancel := context.WithTimeout(ctx, 15*time.Second)
			if p.check(sweep) == nil {
				_, grantsErr := p.grants.PurgeExpired(sweep)
				_, passkeyErr := p.passkeys.PurgeExpired(sweep)
				if err := errors.Join(grantsErr, passkeyErr, p.rates.CleanAccessRates(sweep), p.access.Policy.CleanAccessSessions(sweep)); err != nil {
					logger.Warn("could not clean expired managed authentication state")
				}
			}
			cancel()
		}
	}
}

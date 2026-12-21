package config

import (
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

func TestIncidentsConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want := IncidentsConfig{
			RetentionDays: 30, MaxItemBytes: 1 << 20, MaxIncidentBytes: 10 << 20,
			MaxItems: 500, MaxScopes: 20,
			CaptureTimeout: 14 * time.Second, SourceTimeout: 5 * time.Second, MaxConcurrency: 4,
		}
		if cfg.Incidents != want {
			t.Errorf("default Incidents = %+v, want %+v", cfg.Incidents, want)
		}
	})

	t.Run("every KUBECENTER_INCIDENTS_ env var maps to its field", func(t *testing.T) {
		t.Setenv("KUBECENTER_INCIDENTS_RETENTIONDAYS", "7")
		t.Setenv("KUBECENTER_INCIDENTS_RETENTIONLOWERINGCONFIRMED", "true")
		t.Setenv("KUBECENTER_INCIDENTS_MAXITEMBYTES", "2048")
		t.Setenv("KUBECENTER_INCIDENTS_MAXINCIDENTBYTES", "4096")
		t.Setenv("KUBECENTER_INCIDENTS_MAXITEMS", "11")
		t.Setenv("KUBECENTER_INCIDENTS_MAXSCOPES", "3")
		t.Setenv("KUBECENTER_INCIDENTS_CAPTURETIMEOUT", "45s")
		t.Setenv("KUBECENTER_INCIDENTS_SOURCETIMEOUT", "9s")
		t.Setenv("KUBECENTER_INCIDENTS_MAXCONCURRENCY", "2")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want := IncidentsConfig{
			RetentionDays: 7, RetentionLoweringConfirmed: true, MaxItemBytes: 2048, MaxIncidentBytes: 4096, MaxItems: 11, MaxScopes: 3,
			CaptureTimeout: 45 * time.Second, SourceTimeout: 9 * time.Second, MaxConcurrency: 2,
		}
		if cfg.Incidents != want {
			t.Errorf("Incidents = %+v, want %+v", cfg.Incidents, want)
		}
	})
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with defaults failed: %v", err)
	}

	if cfg.Server.Port != DefaultPort {
		t.Errorf("expected port %d, got %d", DefaultPort, cfg.Server.Port)
	}
	if cfg.Log.Level != DefaultLogLevel {
		t.Errorf("expected log level %q, got %q", DefaultLogLevel, cfg.Log.Level)
	}
	if cfg.Log.Format != DefaultLogFormat {
		t.Errorf("expected log format %q, got %q", DefaultLogFormat, cfg.Log.Format)
	}
	if cfg.Dev != DefaultDevMode {
		t.Errorf("expected dev %v, got %v", DefaultDevMode, cfg.Dev)
	}
	if cfg.ClusterID != DefaultClusterID {
		t.Errorf("expected clusterID %q, got %q", DefaultClusterID, cfg.ClusterID)
	}
}

func TestLoadEnvOverrides(t *testing.T) {
	os.Setenv("KUBECENTER_SERVER_PORT", "9090")
	os.Setenv("KUBECENTER_LOG_LEVEL", "debug")
	os.Setenv("KUBECENTER_DEV", "true")
	defer func() {
		os.Unsetenv("KUBECENTER_SERVER_PORT")
		os.Unsetenv("KUBECENTER_LOG_LEVEL")
		os.Unsetenv("KUBECENTER_DEV")
	}()

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with env overrides failed: %v", err)
	}

	if cfg.Server.Port != 9090 {
		t.Errorf("expected port 9090, got %d", cfg.Server.Port)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("expected log level debug, got %q", cfg.Log.Level)
	}
}

func TestValidationRejectsInvalidPort(t *testing.T) {
	os.Setenv("KUBECENTER_SERVER_PORT", "99999")
	defer os.Unsetenv("KUBECENTER_SERVER_PORT")

	_, err := Load("")
	if err == nil {
		t.Fatal("expected error for invalid port, got nil")
	}
}

func TestValidationRejectsInvalidLogLevel(t *testing.T) {
	os.Setenv("KUBECENTER_LOG_LEVEL", "verbose")
	defer os.Unsetenv("KUBECENTER_LOG_LEVEL")

	_, err := Load("")
	if err == nil {
		t.Fatal("expected error for invalid log level, got nil")
	}
}

// TestValidateLDAPPlaintextGate locks the P3-1 fail-closed contract:
// `ldap://` URLs must declare StartTLS or explicitly opt in to a
// plaintext bind. ldaps:// always passes regardless of the flag set.
// Audit finding P3-1 (2026-05-22).
func TestValidateLDAPPlaintextGate(t *testing.T) {
	baseConfig := func() Config {
		return Config{
			Server: ServerConfig{Port: DefaultPort},
			Log:    LogConfig{Level: DefaultLogLevel, Format: DefaultLogFormat},
		}
	}

	cases := []struct {
		name    string
		ldap    LDAPConfig
		wantErr bool
	}{
		{
			name:    "ldaps:// passes by default",
			ldap:    LDAPConfig{ID: "corp", URL: "ldaps://ldap.example.com:636"},
			wantErr: false,
		},
		{
			name:    "ldap:// without StartTLS or opt-in is rejected",
			ldap:    LDAPConfig{ID: "corp", URL: "ldap://ldap.example.com:389"},
			wantErr: true,
		},
		{
			name:    "ldap:// with StartTLS passes",
			ldap:    LDAPConfig{ID: "corp", URL: "ldap://ldap.example.com:389", StartTLS: true},
			wantErr: false,
		},
		{
			name:    "ldap:// with explicit InsecurePlaintext opt-in passes",
			ldap:    LDAPConfig{ID: "corp", URL: "ldap://ldap.example.com:389", InsecurePlaintext: true},
			wantErr: false,
		},
		{
			name:    "empty URL passes (LDAP provider effectively disabled)",
			ldap:    LDAPConfig{ID: "corp", URL: ""},
			wantErr: false,
		},
		{
			name:    "ldap:// with both flags passes (StartTLS wins, opt-in irrelevant)",
			ldap:    LDAPConfig{ID: "corp", URL: "ldap://ldap.example.com:389", StartTLS: true, InsecurePlaintext: true},
			wantErr: false,
		},
		{
			// Phase 7 ce-code-review C-1: go-ldap lowercases scheme
			// before dispatching, so uppercase variants dial plaintext.
			// The gate must catch them.
			name:    "uppercase LDAP:// is rejected like lowercase ldap://",
			ldap:    LDAPConfig{ID: "corp", URL: "LDAP://ldap.example.com:389"},
			wantErr: true,
		},
		{
			name:    "mixed-case Ldap:// is rejected like lowercase ldap://",
			ldap:    LDAPConfig{ID: "corp", URL: "Ldap://ldap.example.com:389"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Auth.LDAP = []LDAPConfig{tc.ldap}
			err := cfg.validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %+v, got nil", tc.ldap)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %+v: %v", tc.ldap, err)
			}
		})
	}
}

// TestValidateLDAPPlaintextGateMultiProvider confirms a single bad
// provider in a list of otherwise valid ones still fails closed, and
// the error message names the offending provider so operators can
// fix it without guessing.
func TestValidateLDAPPlaintextGateMultiProvider(t *testing.T) {
	cfg := Config{
		Server: ServerConfig{Port: DefaultPort},
		Log:    LogConfig{Level: DefaultLogLevel, Format: DefaultLogFormat},
		Auth: AuthConfig{
			LDAP: []LDAPConfig{
				{ID: "ldaps-corp", URL: "ldaps://corp.example.com:636"},
				{ID: "ldap-legacy", URL: "ldap://legacy.example.com:389"},
			},
		},
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected error for plaintext provider in mixed list, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "ldap-legacy") {
		t.Fatalf("expected error to name ldap-legacy provider, got %q", got)
	}
}

// TestValidateLDAPPlaintextGateUnnamedProvider exercises the fallback
// label when an operator omits the provider ID — the error should use
// the index so the operator can still locate the misconfigured entry.
func TestValidateLDAPPlaintextGateUnnamedProvider(t *testing.T) {
	cfg := Config{
		Server: ServerConfig{Port: DefaultPort},
		Log:    LogConfig{Level: DefaultLogLevel, Format: DefaultLogFormat},
		Auth: AuthConfig{
			LDAP: []LDAPConfig{{URL: "ldap://anon.example.com:389"}},
		},
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected error for plaintext provider with empty ID, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "auth.ldap[0]") {
		t.Fatalf("expected error to fall back to indexed label, got %q", got)
	}
}

// TestValidateLDAPPlaintextGateUnnamedProviderAtIndex confirms the
// indexed-label fallback names the offending provider's actual
// position, not a hardcoded 0. Phase 7 ce-code-review T-3.
func TestValidateLDAPPlaintextGateUnnamedProviderAtIndex(t *testing.T) {
	cfg := Config{
		Server: ServerConfig{Port: DefaultPort},
		Log:    LogConfig{Level: DefaultLogLevel, Format: DefaultLogFormat},
		Auth: AuthConfig{
			LDAP: []LDAPConfig{
				{ID: "named", URL: "ldaps://named.example.com:636"},
				{URL: "ldap://unnamed-second.example.com:389"},
			},
		},
	}
	err := cfg.validate()
	if err == nil {
		t.Fatal("expected error for unnamed plaintext provider at index 1, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "auth.ldap[1]") {
		t.Fatalf("expected error to name auth.ldap[1], got %q", got)
	}
}

func TestSlogLevel(t *testing.T) {
	tests := []struct {
		level    string
		expected slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"error", slog.LevelError},
	}

	for _, tt := range tests {
		cfg := &Config{Log: LogConfig{Level: tt.level}}
		if got := cfg.SlogLevel(); got != tt.expected {
			t.Errorf("SlogLevel(%q) = %v, want %v", tt.level, got, tt.expected)
		}
	}
}

func TestChangesReceiptRetentionDays(t *testing.T) {
	t.Run("defaults to 30", func(t *testing.T) {
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Changes.ReceiptRetentionDays != 30 {
			t.Errorf("default ReceiptRetentionDays = %d, want 30", cfg.Changes.ReceiptRetentionDays)
		}
	})

	t.Run("env KUBECENTER_CHANGES_RECEIPTRETENTIONDAYS maps to Changes.ReceiptRetentionDays", func(t *testing.T) {
		t.Setenv("KUBECENTER_CHANGES_RECEIPTRETENTIONDAYS", "7")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Changes.ReceiptRetentionDays != 7 {
			t.Errorf("ReceiptRetentionDays = %d, want 7", cfg.Changes.ReceiptRetentionDays)
		}
	})
}

// TestPasskeysConfigValidate pins the startup gate for the passkey block: an
// origin a browser would refuse, or one outside the RP ID, fails startup.
func TestPasskeysConfigValidate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     PasskeysConfig
		wantErr string // substring; empty means valid
	}{
		{name: "unset is valid and unavailable", cfg: PasskeysConfig{}},
		{name: "https origin on rp id", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com"}}},
		{name: "https origin with port", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com:8443"}}},
		{name: "subdomain origin", cfg: PasskeysConfig{RPID: "example.com", Origins: []string{"https://k8s.example.com"}}},
		{name: "localhost over http", cfg: PasskeysConfig{RPID: "localhost", Origins: []string{"http://localhost:5173"}}},
		{name: "http origin refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"http://k8s.example.com"}}, wantErr: "browsers allow passkeys only over https://"},
		{name: "ipv4 rp id refused", cfg: PasskeysConfig{RPID: "192.168.1.10", Origins: []string{"https://192.168.1.10"}}, wantErr: "is an IP address"},
		{name: "ipv6 rp id refused", cfg: PasskeysConfig{RPID: "::1", Origins: []string{"https://[::1]"}}, wantErr: "bare hostname"},
		{name: "rp id with scheme refused", cfg: PasskeysConfig{RPID: "https://k8s.example.com", Origins: []string{"https://k8s.example.com"}}, wantErr: "bare hostname"},
		{name: "rp id with port refused", cfg: PasskeysConfig{RPID: "k8s.example.com:443", Origins: []string{"https://k8s.example.com"}}, wantErr: "bare hostname"},
		{name: "uppercase rp id refused", cfg: PasskeysConfig{RPID: "K8s.example.com", Origins: []string{"https://k8s.example.com"}}, wantErr: "lowercase"},
		{name: "origin on another domain refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://evil.com"}}, wantErr: "is not on hostname"},
		{name: "suffix that is not a subdomain refused", cfg: PasskeysConfig{RPID: "example.com", Origins: []string{"https://notexample.com"}}, wantErr: "is not on hostname"},
		{name: "parent of rp id refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://example.com"}}, wantErr: "is not on hostname"},
		{name: "origin with path refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com/app"}}, wantErr: "no path"},
		{name: "origin with trailing slash refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com/"}}, wantErr: "trailing slash"},
		{name: "uppercase origin refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://K8S.example.com"}}, wantErr: "lowercase"},
		{name: "non-http scheme refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"ftp://k8s.example.com"}}, wantErr: "must use https://"},
		{name: "bare host origin refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"k8s.example.com"}}, wantErr: "is not an origin"},
		{name: "rp id without origins refused", cfg: PasskeysConfig{RPID: "k8s.example.com"}, wantErr: "origins is empty"},
		{name: "origins without rp id refused", cfg: PasskeysConfig{Origins: []string{"https://k8s.example.com"}}, wantErr: "rpid is empty"},
		{name: "one bad origin among good ones refused", cfg: PasskeysConfig{RPID: "k8s.example.com", Origins: []string{"https://k8s.example.com", "http://k8s.example.com"}}, wantErr: "only over https://"},
		{name: "metadata url empty turns fetching off", cfg: PasskeysConfig{ProviderMetadataURL: ""}},
		{name: "metadata mirror with a path", cfg: PasskeysConfig{ProviderMetadataURL: "https://mirror.internal/fido/c-mds.json"}},
		{name: "metadata url over http refused", cfg: PasskeysConfig{ProviderMetadataURL: "http://c-mds.fidoalliance.org/"}, wantErr: "must be an https:// URL"},
		{name: "metadata url without host refused", cfg: PasskeysConfig{ProviderMetadataURL: "https:///x"}, wantErr: "must be an https:// URL"},
		{name: "metadata url with credentials refused", cfg: PasskeysConfig{ProviderMetadataURL: "https://u:p@mirror.internal/"}, wantErr: "must be an https:// URL"},
		{name: "metadata url not a url refused", cfg: PasskeysConfig{ProviderMetadataURL: "c-mds.fidoalliance.org"}, wantErr: "must be an https:// URL"},
		{name: "bad metadata url refused with passkeys off", cfg: PasskeysConfig{ProviderMetadataURL: "ftp://x"}, wantErr: "must be an https:// URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validate() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestValidatePasskeyHostname pins the check an admin-saved hostname goes
// through: the same rules as auth.passkeys, worded without config keys, and
// an empty hostname refused (the config block treats empty as "no preset").
func TestValidatePasskeyHostname(t *testing.T) {
	if err := ValidatePasskeyHostname("k8s.example.com", []string{"https://k8s.example.com"}); err != nil {
		t.Errorf("a valid hostname: %v", err)
	}
	err := ValidatePasskeyHostname("", []string{"https://k8s.example.com"})
	if err == nil || !strings.Contains(err.Error(), "hostname is empty") {
		t.Errorf("an empty hostname = %v; want it refused", err)
	}
	err = ValidatePasskeyHostname("10.0.0.5", []string{"https://10.0.0.5"})
	if err == nil || strings.Contains(err.Error(), "auth.passkeys") {
		t.Errorf("an IP hostname = %v; want an error that names no config key", err)
	}
	// From the config block, the same error names where it came from.
	err = PasskeysConfig{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}.validate()
	if err == nil || !strings.HasPrefix(err.Error(), "auth.passkeys: ") {
		t.Errorf("validate() = %v; want an error prefixed with auth.passkeys", err)
	}
}

func TestPasskeysConfigFromEnv(t *testing.T) {
	t.Run("unset presets no hostname", func(t *testing.T) {
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Auth.Passkeys.RPID != "" {
			t.Errorf("RPID = %q with no rpid configured", cfg.Auth.Passkeys.RPID)
		}
		if got := cfg.Auth.Passkeys.RPDisplayName(); got != DefaultPasskeysDisplayName {
			t.Errorf("RPDisplayName() = %q, want %q", got, DefaultPasskeysDisplayName)
		}
		if got := cfg.Auth.Passkeys.ProviderMetadataURL; got != DefaultPasskeysProviderMetadataURL {
			t.Errorf("ProviderMetadataURL = %q, want the C-MDS default %q", got, DefaultPasskeysProviderMetadataURL)
		}
	})

	t.Run("an empty metadata url turns fetching off", func(t *testing.T) {
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_PROVIDERMETADATAURL", "")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Auth.Passkeys.ProviderMetadataURL; got != "" {
			t.Errorf("ProviderMetadataURL = %q, want empty", got)
		}
	})

	t.Run("an http metadata url fails startup", func(t *testing.T) {
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_PROVIDERMETADATAURL", "http://mirror.internal/")
		if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "must be an https:// URL") {
			t.Fatalf("Load = %v, want an https error", err)
		}
	})

	t.Run("env vars map to the passkeys block", func(t *testing.T) {
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_RPID", "k8s.example.com")
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_ORIGINS", "https://k8s.example.com,https://alt.k8s.example.com:8443")
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_DISPLAYNAME", "Homelab")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		p := cfg.Auth.Passkeys
		if p.RPID != "k8s.example.com" {
			t.Errorf("RPID = %q", p.RPID)
		}
		want := []string{"https://k8s.example.com", "https://alt.k8s.example.com:8443"}
		if strings.Join(p.Origins, " ") != strings.Join(want, " ") {
			t.Errorf("Origins = %q, want %q", p.Origins, want)
		}
		if p.RPDisplayName() != "Homelab" {
			t.Errorf("RPDisplayName() = %q, want Homelab", p.RPDisplayName())
		}
	})

	t.Run("an http origin fails startup", func(t *testing.T) {
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_RPID", "k8s.example.com")
		t.Setenv("KUBECENTER_AUTH_PASSKEYS_ORIGINS", "http://k8s.example.com")
		_, err := Load("")
		if err == nil || !strings.Contains(err.Error(), "only over https://") {
			t.Fatalf("Load() = %v, want an https error", err)
		}
	})
}

// TestEnvListSplitting pins how comma-separated env vars reach list fields:
// a list target is split, a scalar keeps its commas.
func TestEnvListSplitting(t *testing.T) {
	t.Setenv("KUBECENTER_CORS_ALLOWEDORIGINS", "https://a.example.com, https://b.example.com,")
	t.Setenv("KUBECENTER_SERVER_TRUSTEDPROXYCIDRS", "10.0.0.1/32,10.0.0.2/32")
	t.Setenv("KUBECENTER_RUBRIK_TENANTURL", "https://x.example.com/a,b")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.CORS.AllowedOrigins, " "); got != "https://a.example.com https://b.example.com" {
		t.Errorf("CORS.AllowedOrigins = %q", cfg.CORS.AllowedOrigins)
	}
	if len(cfg.Server.TrustedProxyCIDRs) != 2 {
		t.Errorf("Server.TrustedProxyCIDRs = %q, want two entries", cfg.Server.TrustedProxyCIDRs)
	}
	if cfg.Rubrik.TenantURL != "https://x.example.com/a,b" {
		t.Errorf("scalar Rubrik.TenantURL = %q, want commas kept", cfg.Rubrik.TenantURL)
	}
}

// The Helm preset arrives as one comma-separated env var, is split into a
// list, and is checked at startup: a preset wins over Settings, so a bad one
// could not be undone there.
func TestLoadClientIPProxyCIDRs(t *testing.T) {
	t.Setenv("KUBECENTER_SERVER_CLIENTIPPROXYCIDRS", "10.42.5.0/24, fd00::/64")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Server.ClientIPProxyCIDRs, " "); got != "10.42.5.0/24 fd00::/64" {
		t.Errorf("Server.ClientIPProxyCIDRs = %q", cfg.Server.ClientIPProxyCIDRs)
	}

	for _, bad := range []string{"0.0.0.0/0", "::/0", "not-a-cidr", "10.0.0.0/8,0.0.0.0/0"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv("KUBECENTER_SERVER_CLIENTIPPROXYCIDRS", bad)
			_, err := Load("")
			if err == nil || !strings.Contains(err.Error(), "server.clientIPProxyCIDRs") {
				t.Errorf("Load with %q: err = %v, want one naming server.clientIPProxyCIDRs", bad, err)
			}
		})
	}
}

func TestIsListKey(t *testing.T) {
	for path, want := range map[string]bool{
		"cors.allowedorigins":        true,
		"server.trustedproxycidrs":   true,
		"auth.passkeys.origins":      true,
		"alerting.recipients":        true,
		"auth.ldap.0.userattributes": true,
		"auth.oidc.12.scopes":        true,
		"auth.ldap.0.userbasedn":     false,
		"auth.passkeys.rpid":         false,
		"database.url":               false,
	} {
		if got := isListKey(path); got != want {
			t.Errorf("isListKey(%q) = %v, want %v", path, got, want)
		}
	}
}

// database.encryptionkey wins; without it the JWT secret is the key, as it
// always was.
func TestDataEncryptionKey(t *testing.T) {
	c := &Config{}
	c.Auth.JWTSecret = "jwt-secret"
	if got := c.DataEncryptionKey(); got != "jwt-secret" {
		t.Errorf("without an encryption key = %q; want the JWT secret", got)
	}
	c.Database.EncryptionKey = "enc-key"
	if got := c.DataEncryptionKey(); got != "enc-key" {
		t.Errorf("with an encryption key = %q; want it", got)
	}
}

// The Helm chart renders rbac.secretsReaderNamespaces as one comma-joined
// env var.
func TestLoadHelmSecretsReaderNamespaces(t *testing.T) {
	t.Setenv("KUBECENTER_HELM_SECRETSREADERNAMESPACES", "apps, infra")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.Helm.SecretsReaderNamespaces, " "); got != "apps infra" {
		t.Errorf("Helm.SecretsReaderNamespaces = %q", cfg.Helm.SecretsReaderNamespaces)
	}
}

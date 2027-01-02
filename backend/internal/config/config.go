package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

type Config struct {
	// PrivateEndpoints is operator-owned JSON, parsed once before starting remote clients.
	PrivateEndpoints string            `koanf:"privateendpoints" json:"-"`
	Server           ServerConfig      `koanf:"server"`
	Log              LogConfig         `koanf:"log"`
	Auth             AuthConfig        `koanf:"auth"`
	Monitoring       MonitoringConfig  `koanf:"monitoring"`
	Loki             LokiConfig        `koanf:"loki"`
	Alerting         AlertingConfig    `koanf:"alerting"`
	Audit            AuditConfig       `koanf:"audit"`
	Changes          ChangesConfig     `koanf:"changes"`
	Incidents        IncidentsConfig   `koanf:"incidents"`
	Database         DatabaseConfig    `koanf:"database"`
	Dev              bool              `koanf:"dev"`
	ClusterID        string            `koanf:"clusterid"`
	CORS             CORSConfig        `koanf:"cors"`
	CiliumAgent      CiliumAgentConfig `koanf:"ciliumagent"`
	Rubrik           RubrikConfig      `koanf:"rubrik"`
	Helm             HelmConfig        `koanf:"helm"`
	AI               AIConfig          `koanf:"ai"`
}

// AI requires PostgreSQL and either a mounted KUBECENTER_AI_KEYFILE
// or a dedicated KUBECENTER_AI_ENCRYPTIONKEY (at least 32 bytes).
// KUBECENTER_AI_ENABLED defaults to false. Missing
// dependencies disable only AI, so recovery and cluster management still work.
type AIConfig struct {
	DisableScaleApproval bool `koanf:"disablescaleapproval"`

	ModelConnectTimeout       time.Duration `koanf:"modelconnecttimeout"`
	ModelFirstResponseTimeout time.Duration `koanf:"modelfirstresponsetimeout"`
	ModelIdleTimeout          time.Duration `koanf:"modelidletimeout"`

	RemediationCanary bool   `koanf:"remediationcanary"` // Requires a separate reviewed canary binding.
	Simulation        bool   `koanf:"simulation"`        // Enables manual replays only.
	ContentQuotaMiB   int    `koanf:"contentquotamib"`
	Profile           string `koanf:"profile"`
	WorkerEnabled     bool   `koanf:"workerenabled"`
	WorkerShared      int    `koanf:"workershared"`
	WorkerInteractive int    `koanf:"workerinteractive"`
	WorkerBackground  int    `koanf:"workerbackground"`
	GatewayOnly       bool   `koanf:"gatewayonly"`
	PrivateOnly       bool   `koanf:"privateonly"`
	DestinationsFile  string `koanf:"destinationsfile" json:"-"`
	Enabled           bool   `koanf:"enabled"`
	EncryptionKey     string `koanf:"encryptionkey" json:"-"`
	KeyFile           string `koanf:"keyfile" json:"-"`
}

// HelmConfig configures Helm release tracking.
type HelmConfig struct {
	// SecretsReaderNamespaces are the namespaces where the service account
	// may read Secrets (rbac.secretsReaderNamespaces), so the version checker
	// reads their releases itself and sees command-line installs there
	// (KUBECENTER_HELM_SECRETSREADERNAMESPACES, comma-separated).
	SecretsReaderNamespaces []string `koanf:"secretsreadernamespaces"`
	// SelfReleaseName and SelfReleaseNamespace name the Helm release that
	// deployed k8sCenter, so it can refuse to upgrade or roll back itself
	// (KUBECENTER_HELM_SELFRELEASENAME, KUBECENTER_HELM_SELFRELEASENAMESPACE).
	SelfReleaseName      string `koanf:"selfreleasename"`
	SelfReleaseNamespace string `koanf:"selfreleasenamespace"`
}

// AuditConfig holds configuration for audit logging.
type AuditConfig struct {
	RetentionDays int `koanf:"retentiondays"` // Days to retain audit entries (default: 90)
}

// ChangesConfig holds tracked-change (Release E) settings.
type ChangesConfig struct {
	// ReceiptRetentionDays bounds how long change receipts are kept (default: 30).
	// Env: KUBECENTER_CHANGES_RECEIPTRETENTIONDAYS. Like Audit.RetentionDays it is
	// not validated here; the receipt store refuses a value below 1 (it never
	// deletes on one) and the sweep logs the refusal each pass.
	ReceiptRetentionDays int `koanf:"receiptretentiondays"`
}

// IncidentsConfig holds incident-investigation (Release D) settings. Env vars
// are KUBECENTER_INCIDENTS_<FIELD>, e.g. KUBECENTER_INCIDENTS_RETENTIONDAYS.
//
// Load does not validate these. The bounds that matter come from the store's
// SQL CHECK ceilings, which this package cannot import (store depends on
// config), so incidents.ResolveSettings corrects every out-of-range value at
// startup and logs each correction.
type IncidentsConfig struct {
	// RetentionDays is how long incidents are kept (default 30, range 1-3650).
	RetentionDays int `koanf:"retentiondays"`
	// RetentionLoweringConfirmed (default false) acknowledges that lowering
	// RetentionDays deletes existing incidents. When lowering would delete
	// incidents captured under a longer retention, the first sweep is deferred
	// one hour (a window to roll the change back) unless this is true. Env:
	// KUBECENTER_INCIDENTS_RETENTIONLOWERINGCONFIRMED.
	RetentionLoweringConfirmed bool `koanf:"retentionloweringconfirmed"`
	// Evidence limits, each clamped to [minimum, the SQL CHECK ceiling].
	MaxItemBytes     int `koanf:"maxitembytes"`
	MaxIncidentBytes int `koanf:"maxincidentbytes"`
	MaxItems         int `koanf:"maxitems"`
	MaxScopes        int `koanf:"maxscopes"`
	// CaptureTimeout bounds one whole capture (default 14s); SourceTimeout one
	// evidence source inside it (default 5s, capped at CaptureTimeout).
	// MaxConcurrency bounds sources run at once. A capture request must finish
	// inside 27s: the browser path goes through the frontend proxy (30s,
	// PROXY_TIMEOUT_MS), so CaptureTimeout is clamped to at most 14.75s, which
	// leaves the 250ms collector grace, 7s for the insert (above the store's 5s
	// lock timeout) and the 5s commit bound inside the budget
	// (incidents.captureRequestBudget). The collector's deadline is also capped
	// by what is left of the budget when it starts. The server WriteTimeout
	// (60s) is not the binding limit. Corrections are logged.
	CaptureTimeout time.Duration `koanf:"capturetimeout"`
	SourceTimeout  time.Duration `koanf:"sourcetimeout"`
	MaxConcurrency int           `koanf:"maxconcurrency"`
}

// DatabaseConfig holds PostgreSQL connection configuration.
type DatabaseConfig struct {
	URL           string `koanf:"url"`           // PostgreSQL connection URL (empty = audit via slog only)
	MaxConns      int    `koanf:"maxconns"`      // Connection pool max (default: 10)
	MinConns      int    `koanf:"minconns"`      // Connection pool min (default: 2)
	EncryptionKey string `koanf:"encryptionkey"` // AES-256 key for encrypting credentials at rest
}

type MonitoringConfig struct {
	Namespace                string `koanf:"namespace"`                // Namespace hint for discovery (empty = search all)
	PrometheusURL            string `koanf:"prometheusurl"`            // Override auto-discovery
	GrafanaURL               string `koanf:"grafanaurl"`               // Override auto-discovery
	GrafanaToken             string `koanf:"grafanatoken"`             // Deprecated: use GrafanaViewerToken. Backward-compat: maps to viewer-only.
	GrafanaViewerToken       string `koanf:"grafanaviewertoken"`       // Injected into proxy requests (Authorization: Bearer). KUBECENTER_MONITORING_GRAFANAVIEWERTOKEN
	GrafanaProvisioningToken string `koanf:"grafanaprovisioningtoken"` // Used only for dashboard/folder writes. KUBECENTER_MONITORING_GRAFANAPROVISIONINGTOKEN
}

type AuthConfig struct {
	ShadowInventoryEnabled bool           `koanf:"shadowinventoryenabled"`
	LocalUserGroupReviewed bool           `koanf:"localusergroupreviewed"`
	JWTSecret              string         `koanf:"jwtsecret"`
	SetupToken             string         `koanf:"setuptoken"`
	OIDC                   []OIDCConfig   `koanf:"oidc"`
	LDAP                   []LDAPConfig   `koanf:"ldap"`
	Passkeys               PasskeysConfig `koanf:"passkeys"`
}

// DefaultPasskeysDisplayName is the relying-party name authenticators show
// when auth.passkeys.displayname is unset.
const DefaultPasskeysDisplayName = "k8sCenter"

// DefaultPasskeysProviderMetadataURL is the FIDO Convenience Metadata
// Service, the source of passkey provider names (passkey plan KTD15).
const DefaultPasskeysProviderMetadataURL = "https://c-mds.fidoalliance.org/"

// PasskeysConfig is the deployment's passkey settings. Passkeys are always
// on; RPID, when set, presets the hostname they are bound to. Without it an
// admin saves the hostname in Settings (passkey.Hostnames). Neither is ever
// taken from request headers.
//
// Env vars: KUBECENTER_AUTH_PASSKEYS_RPID, KUBECENTER_AUTH_PASSKEYS_ORIGINS
// (comma-separated), KUBECENTER_AUTH_PASSKEYS_DISPLAYNAME and
// KUBECENTER_AUTH_PASSKEYS_PROVIDERMETADATAURL.
//
// Every passkey is bound to RPID. Changing or removing it stops every
// registered passkey from working.
type PasskeysConfig struct {
	// RPID is the hostname k8sCenter is served on, such as k8s.example.com.
	// It cannot be an IP address; "localhost" is accepted for development.
	RPID string `koanf:"rpid"`
	// Origins lists the exact browser origins sign-in may come from, such as
	// https://k8s.example.com. Each must be https:// (http:// only for
	// localhost) and its host must be RPID or a subdomain of it.
	Origins []string `koanf:"origins"`
	// DisplayName is the name authenticators show for this site.
	DisplayName string `koanf:"displayname"`
	// ProviderMetadataURL is where provider names for passkeys are fetched,
	// at most daily: DefaultPasskeysProviderMetadataURL, or an https://
	// mirror of it. Set it empty to never fetch, as on an air-gapped
	// install; names then come from the snapshot built into the binary.
	// The names are display only and never decide access.
	ProviderMetadataURL string `koanf:"providermetadataurl"`
}

// RPDisplayName returns DisplayName, or DefaultPasskeysDisplayName when unset.
func (p PasskeysConfig) RPDisplayName() string {
	if p.DisplayName == "" {
		return DefaultPasskeysDisplayName
	}
	return p.DisplayName
}

// validate checks the block the way a browser will: an origin the browser
// would refuse, or one outside RPID, fails startup here rather than failing
// every ceremony later.
func (p PasskeysConfig) validate() error {
	if err := validateProviderMetadataURL(p.ProviderMetadataURL); err != nil {
		return err
	}
	if p.RPID == "" {
		if len(p.Origins) > 0 {
			return fmt.Errorf("auth.passkeys.origins is set but auth.passkeys.rpid is empty: set rpid to the hostname k8sCenter is served on, or remove origins")
		}
		return nil
	}
	if err := ValidatePasskeyHostname(p.RPID, p.Origins); err != nil {
		return fmt.Errorf("auth.passkeys: %w", err)
	}
	return nil
}

// ValidatePasskeyHostname checks a passkey hostname and the browser origins
// that may use it the way a browser will, whether the hostname comes from
// auth.passkeys or was saved by an admin. rpID must be a lowercase DNS name
// (not an IP address; "localhost" is accepted for development), and every
// origin must be https:// (http:// only for localhost) on rpID or a
// subdomain of it.
func ValidatePasskeyHostname(rpID string, origins []string) error {
	if rpID == "" {
		return errors.New("the hostname is empty: give the hostname k8sCenter is served on, such as k8s.example.com")
	}
	if rpID != strings.ToLower(rpID) {
		return fmt.Errorf("hostname %q must be lowercase", rpID)
	}
	if strings.ContainsAny(rpID, ":/[]@ ") || strings.HasPrefix(rpID, ".") || strings.HasSuffix(rpID, ".") {
		return fmt.Errorf("hostname %q must be a bare hostname such as k8s.example.com, with no scheme, port or path", rpID)
	}
	if net.ParseIP(rpID) != nil {
		return fmt.Errorf("hostname %q is an IP address: browsers allow passkeys only on a DNS name, so serve k8sCenter on one", rpID)
	}
	if len(origins) == 0 {
		return fmt.Errorf("origins is empty: list the origin k8sCenter is served on, such as https://%s", rpID)
	}
	for _, origin := range origins {
		if err := validatePasskeyOrigin(rpID, origin); err != nil {
			return err
		}
	}
	return nil
}

// validateProviderMetadataURL accepts an empty value (fetching off) or an
// absolute https:// URL without credentials or a fragment.
func validateProviderMetadataURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("auth.passkeys.providermetadataurl %q must be an https:// URL such as %s, or empty to turn fetching off", raw, DefaultPasskeysProviderMetadataURL)
	}
	return nil
}

// validatePasskeyOrigin accepts the serialized form browsers send: a scheme,
// a lowercase host and an optional port, with nothing after it.
func validatePasskeyOrigin(rpID, origin string) error {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return fmt.Errorf("origin %q is not an origin such as https://%s", origin, rpID)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(origin, "/") {
		return fmt.Errorf("origin %q must be scheme://host[:port] with no path, trailing slash, query or credentials", origin)
	}
	host := u.Hostname()
	if origin != strings.ToLower(origin) {
		return fmt.Errorf("origin %q must be lowercase", origin)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if host != "localhost" {
			return fmt.Errorf("origin %q uses http://: browsers allow passkeys only over https:// (http:// is accepted for localhost only)", origin)
		}
	default:
		return fmt.Errorf("origin %q must use https://", origin)
	}
	if host != rpID && !strings.HasSuffix(host, "."+rpID) {
		return fmt.Errorf("origin %q is not on hostname %q: its host must be %s or a subdomain of it", origin, rpID, rpID)
	}
	return nil
}

// OIDCConfig holds configuration for a single OIDC provider.
type OIDCConfig struct {
	ID             string   `koanf:"id"`
	DisplayName    string   `koanf:"displayname"`
	IssuerURL      string   `koanf:"issuerurl"`
	ClientID       string   `koanf:"clientid"`
	ClientSecret   string   `koanf:"clientsecret"`
	RedirectURL    string   `koanf:"redirecturl"`
	Scopes         []string `koanf:"scopes"`
	UsernameClaim  string   `koanf:"usernameclaim"`
	GroupsClaim    string   `koanf:"groupsclaim"`
	GroupsPrefix   string   `koanf:"groupsprefix"`
	AllowedDomains []string `koanf:"alloweddomains"`
	TLSInsecure    bool     `koanf:"tlsinsecure"`
	CACertPath     string   `koanf:"cacertpath"`
}

// LDAPConfig holds configuration for a single LDAP provider.
type LDAPConfig struct {
	ImmutableIDAttr string   `koanf:"immutableidattr"`
	ID              string   `koanf:"id"`
	DisplayName     string   `koanf:"displayname"`
	URL             string   `koanf:"url"`
	BindDN          string   `koanf:"binddn"`
	BindPassword    string   `koanf:"bindpassword"`
	StartTLS        bool     `koanf:"starttls"`
	TLSInsecure     bool     `koanf:"tlsinsecure"`
	CACertPath      string   `koanf:"cacertpath"`
	UserBaseDN      string   `koanf:"userbasedn"`
	UserFilter      string   `koanf:"userfilter"`
	UserAttributes  []string `koanf:"userattributes"`
	GroupBaseDN     string   `koanf:"groupbasedn"`
	GroupFilter     string   `koanf:"groupfilter"`
	GroupNameAttr   string   `koanf:"groupnameattr"`
	UsernameMapAttr string   `koanf:"usernamemapattr"`
	GroupsPrefix    string   `koanf:"groupsprefix"`
	// InsecurePlaintext lets an operator opt in to a plaintext
	// ldap:// bind without StartTLS. Defaults to false — the config
	// validator refuses to start with `ldap://` URLs unless either
	// StartTLS is true or this flag is explicitly set. The flag exists
	// so test / homelab fixtures that talk to a directory inside a
	// trusted network can still boot, but it must be a conscious
	// operator decision per LDAP provider rather than a silent
	// behaviour. Audit finding P3-1 (2026-05-22).
	InsecurePlaintext bool `koanf:"insecureplaintext"`
}

type ServerConfig struct {
	Port            int           `koanf:"port"`
	TLSCert         string        `koanf:"tlscert"`
	TLSKey          string        `koanf:"tlskey"`
	ShutdownTimeout time.Duration `koanf:"shutdowntimeout"`
	RequestTimeout  time.Duration `koanf:"requesttimeout"`
	// TrustedProxyCIDRs lists IPv4 / IPv6 CIDR blocks whose socket peers
	// are trusted to set X-Forwarded-For / X-Real-IP headers. The
	// TrustedProxy middleware rewrites r.RemoteAddr from those headers
	// ONLY when the request's TCP peer falls inside one of these blocks;
	// otherwise the forwarded headers are ignored and r.RemoteAddr stays
	// at the socket-peer address. Default empty = fail-closed (no proxies
	// trusted) so rate-limit buckets cannot be poisoned by spoofed
	// headers from direct LAN/internet attackers (audit finding P2-1,
	// 2026-05-22).
	//
	// Configure via KUBECENTER_SERVER_TRUSTEDPROXYCIDRS as a
	// comma-separated list. Narrow the trust set to the ingress
	// controller's exact pod or service CIDR — e.g. a single
	// nginx-ingress pod /32 like "10.42.5.17/32", or the load-
	// balancer's source range. AVOID broad ranges that include the
	// full Kubernetes pod CIDR (typically 10.0.0.0/8 or 10.42.0.0/16);
	// in those configurations any pod in the cluster can spoof
	// X-Forwarded-For to poison rate-limit buckets and pollute audit
	// SourceIP fields. The middleware emits a startup warning on /0
	// catch-all CIDRs that reinstate the pre-Phase-3 blanket-trust
	// behaviour, but narrower mis-scoping (e.g. /8) is silent — operator
	// must scope this correctly per deployment.
	TrustedProxyCIDRs []string `koanf:"trustedproxycidrs"`
	// FrontendService is the frontend BFF's Service as "namespace/name".
	// The Helm chart sets it (KUBECENTER_SERVER_FRONTENDSERVICE). The
	// backend trusts X-Real-IP only from that Service's live pod IPs, read
	// from the local EndpointSlice informer, so the browser's IP the BFF
	// relays keys the rate limits without trusting a whole pod range.
	// Empty: no frontend pod is trusted.
	FrontendService string `koanf:"frontendservice"`
	// ClientIPProxyCIDRs presets the CIDR blocks of the proxies (ingress,
	// load balancer) the frontend accepts X-Forwarded-For from. Set, it
	// wins and Settings shows it read-only; empty, an admin saves the list
	// under Settings. KUBECENTER_SERVER_CLIENTIPPROXYCIDRS, comma-separated.
	ClientIPProxyCIDRs []string `koanf:"clientipproxycidrs"`
}

// ValidateClientIPProxyCIDRs checks a client IP proxy list: each entry is a
// CIDR block, and none is a catch-all /0, which would let any client choose
// its own address again.
func ValidateClientIPProxyCIDRs(cidrs []string) error {
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			return fmt.Errorf("%q is not a CIDR block such as 10.0.0.0/24", c)
		}
		if ones, _ := n.Mask.Size(); ones == 0 {
			return fmt.Errorf("%q trusts every address; name the proxies' own range", c)
		}
	}
	return nil
}

type LogConfig struct {
	Level  string `koanf:"level"`
	Format string `koanf:"format"`
}

type CORSConfig struct {
	AllowedOrigins []string `koanf:"allowedorigins"`
}

// CiliumAgentConfig controls opt-in exec-based Cilium agent diagnostics.
type CiliumAgentConfig struct {
	ExecEnabled   bool `koanf:"execenabled"`   // KUBECENTER_CILIUMAGENT_EXECENABLED
	MaxConcurrent int  `koanf:"maxconcurrent"` // KUBECENTER_CILIUMAGENT_MAXCONCURRENT (default: 10)
}

// RubrikConfig controls the Rubrik Security Cloud backup provider (preview).
// The provider is always on when PostgreSQL is configured: its routes exist,
// and an admin sets it up on Settings -> Rubrik. Until a connection is saved
// and a cluster mapped, no RSC call is made. WritesEnabled (default false)
// additionally allows on-demand snapshots, SLA assignment and restores;
// write routes re-check it on every request.
type RubrikConfig struct {
	WritesEnabled bool `koanf:"writesenabled"` // KUBECENTER_RUBRIK_WRITESENABLED
	// TenantURL pre-fills the RSC tenant URL on the settings page while no
	// connection is saved (KUBECENTER_RUBRIK_TENANTURL). It is never stored:
	// an admin saves the connection there, and once one exists the saved URL
	// wins and this value is ignored.
	TenantURL string `koanf:"tenanturl"`
}

// LokiConfig holds configuration for Loki log aggregation integration.
type LokiConfig struct {
	URL      string `koanf:"url"`      // Override auto-discovery: KUBECENTER_LOKI_URL
	TenantID string `koanf:"tenantid"` // Multi-tenant X-Scope-OrgID: KUBECENTER_LOKI_TENANTID
}

type AlertingConfig struct {
	Enabled       bool       `koanf:"enabled"`
	WebhookToken  string     `koanf:"webhooktoken"`
	RetentionDays int        `koanf:"retentiondays"`
	RateLimit     int        `koanf:"ratelimit"` // max emails per hour
	Recipients    []string   `koanf:"recipients"`
	SMTP          SMTPConfig `koanf:"smtp"`
}

type SMTPConfig struct {
	Host        string `koanf:"host"`
	Port        int    `koanf:"port"`
	Username    string `koanf:"username"`
	Password    string `koanf:"password"`
	From        string `koanf:"from"`
	TLSInsecure bool   `koanf:"tlsinsecure"`
}

func Load(configPath string) (*Config, error) {
	k := koanf.New(".")

	// Set defaults
	defaults := map[string]any{
		"server.port":                  DefaultPort,
		"server.shutdowntimeout":       DefaultShutdownTimeout,
		"server.requesttimeout":        DefaultRequestTimeout,
		"log.level":                    DefaultLogLevel,
		"log.format":                   DefaultLogFormat,
		"dev":                          DefaultDevMode,
		"ai.enabled":                   DefaultAIEnabled,
		"ai.modelconnecttimeout":       15 * time.Second,
		"ai.modelfirstresponsetimeout": 300 * time.Second,
		"ai.modelidletimeout":          120 * time.Second,
		"clusterid":                    DefaultClusterID,
		"audit.retentiondays":          DefaultAuditRetentionDays,
		"changes.receiptretentiondays": DefaultChangesReceiptRetentionDays,
		"incidents.retentiondays":      DefaultIncidentsRetentionDays,
		"incidents.maxitembytes":       DefaultIncidentsMaxItemBytes,
		"incidents.maxincidentbytes":   DefaultIncidentsMaxIncidentBytes,
		"incidents.maxitems":           DefaultIncidentsMaxItems,
		"incidents.maxscopes":          DefaultIncidentsMaxScopes,
		"incidents.capturetimeout":     DefaultIncidentsCaptureTimeout,
		"incidents.sourcetimeout":      DefaultIncidentsSourceTimeout,
		"incidents.maxconcurrency":     DefaultIncidentsMaxConcurrency,
		"alerting.enabled":             DefaultAlertingEnabled,
		"alerting.retentiondays":       DefaultAlertingRetentionDays,
		"alerting.ratelimit":           DefaultAlertingRateLimit,
		"alerting.smtp.port":           DefaultAlertingSMTPPort,

		"auth.passkeys.providermetadataurl": DefaultPasskeysProviderMetadataURL,
	}
	for key, val := range defaults {
		k.Set(key, val)
	}

	// Load optional YAML config file
	if configPath != "" {
		if err := k.Load(file.Provider(configPath), yaml.Parser()); err != nil {
			return nil, fmt.Errorf("loading config file %s: %w", configPath, err)
		}
	}

	// Load env vars (KUBECENTER_ prefix, e.g. KUBECENTER_SERVER_PORT). A
	// variable whose target is a list field is split on commas, so
	// KUBECENTER_CORS_ALLOWEDORIGINS="https://a,https://b" yields two entries;
	// scalar values keep their commas (LDAP DNs carry them).
	overrides := koanf.New(".")
	if err := overrides.Load(env.ProviderWithValue("KUBECENTER_", ".", func(key, value string) (string, any) {
		path := strings.ToLower(strings.ReplaceAll(
			strings.TrimPrefix(key, "KUBECENTER_"), "_", "."))
		if isListKey(path) {
			return path, splitList(value)
		}
		return path, value
	}), nil); err != nil {
		return nil, fmt.Errorf("loading env vars: %w", err)
	}
	for _, path := range []string{"auth.ldap", "auth.oidc"} {
		if err := mergeProviderEnv(k, overrides, path); err != nil {
			return nil, err
		}
	}
	if err := k.Merge(overrides); err != nil {
		return nil, fmt.Errorf("merging env vars: %w", err)
	}

	var cfg Config
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling config: %w", err)
	}
	if cfg.AI.ModelConnectTimeout <= 0 || cfg.AI.ModelFirstResponseTimeout <= 0 || cfg.AI.ModelIdleTimeout <= 0 {
		return nil, errors.New("AI model timeouts must be positive durations")
	}

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

// Helm emits auth.ldap.0.url and similar paths. Koanf reads those as a map
// keyed by decimal strings, which would replace the entire YAML sequence.
// Overlay each index before merging and keep untouched file fields/providers.
func mergeProviderEnv(base, overrides *koanf.Koanf, path string) error {
	raw := overrides.Get(path)
	if raw == nil {
		return nil
	}
	indexed, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s environment variables require provider fields", path)
	}
	// Legacy single-provider deployments omit the index. Only accept a flat
	// set of provider fields, so a malformed index cannot look like a field.
	providerType := reflect.TypeFor[LDAPConfig]()
	if path == "auth.oidc" {
		providerType = reflect.TypeFor[OIDCConfig]()
	}
	unindexed := 0
	for field := range providerType.Fields() {
		if value, found := indexed[field.Tag.Get("koanf")]; found {
			if _, nested := value.(map[string]any); nested {
				return fmt.Errorf("%s has a malformed provider index", path)
			}
			unindexed++
		}
	}
	if unindexed > 0 {
		if unindexed != len(indexed) {
			return fmt.Errorf("%s cannot mix indexed and unindexed provider fields", path)
		}
		indexed = map[string]any{"0": indexed}
	}
	existing := base.Get(path)
	providers, ok := existing.([]any)
	if existing != nil && !ok {
		return fmt.Errorf("%s must be a YAML sequence", path)
	}
	// Walk sequentially instead of sizing the slice from an untrusted index.
	for i := 0; len(indexed) != 0; i++ {
		index := strconv.Itoa(i)
		value, found := indexed[index]
		if !found && i < len(providers) {
			continue
		}
		fields, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s requires contiguous provider indexes and fields at index %d", path, i)
		}
		delete(indexed, index)
		if i == len(providers) {
			providers = append(providers, fields)
			continue
		}
		provider, ok := providers[i].(map[string]any)
		if !ok {
			return fmt.Errorf("%s[%d] must be a YAML mapping", path, i)
		}
		// The decoder matches keys case-insensitively. Remove the original
		// spelling so e.g. immutableIDAttr and immutableidattr cannot race.
		for key := range provider {
			if _, replaced := fields[strings.ToLower(key)]; replaced {
				delete(provider, key)
			}
		}
		for key, field := range fields {
			provider[key] = field
		}
	}
	return overrides.Set(path, providers)
}

// listKeys holds the koanf path of every []string field in Config, with list
// indexes left out (auth.ldap.userattributes covers auth.ldap.0.userattributes).
// It is derived from the struct so a new list field is split without a
// separate registration.
var listKeys = collectListKeys(reflect.TypeFor[Config](), "", map[string]bool{})

func collectListKeys(t reflect.Type, prefix string, keys map[string]bool) map[string]bool {
	for f := range t.Fields() {
		tag := f.Tag.Get("koanf")
		if tag == "" || tag == "-" {
			continue
		}
		path := tag
		if prefix != "" {
			path = prefix + "." + tag
		}
		ft := f.Type
		switch {
		case ft.Kind() == reflect.Struct:
			collectListKeys(ft, path, keys)
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.String:
			keys[path] = true
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			collectListKeys(ft.Elem(), path, keys)
		}
	}
	return keys
}

// isListKey reports whether an env-derived koanf path targets a list field.
// All-digit segments are list indexes and are skipped for the lookup.
func isListKey(path string) bool {
	var kept []string
	for p := range strings.SplitSeq(path, ".") {
		if p != "" && strings.Trim(p, "0123456789") == "" {
			continue
		}
		kept = append(kept, p)
	}
	return listKeys[strings.Join(kept, ".")]
}

// splitList turns "a, b,,c" into ["a" "b" "c"]; an empty value is an empty list.
func splitList(value string) []string {
	out := []string{}
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (c *Config) validate() error {
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}

	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log.level must be debug|info|warn|error, got %q", c.Log.Level)
	}

	switch c.Log.Format {
	case "json", "text":
	default:
		return fmt.Errorf("log.format must be json|text, got %q", c.Log.Format)
	}

	// P3-1 (2026-05-22 audit): reject plaintext LDAP binds unless the
	// operator explicitly opted in via `auth.ldap[].insecureplaintext`.
	// `ldap://` without StartTLS sends the service-account credentials
	// and every user bind in cleartext, so an on-path attacker captures
	// every login. Operators with a legitimate plaintext-on-trusted-LAN
	// use case must set the flag per provider; everyone else fails
	// closed with a directly actionable startup error.
	//
	// Phase 7 ce-code-review C-1: scheme comparison runs through
	// url.Parse + lowercase rather than strings.HasPrefix, because
	// go-ldap's ldap.DialURL lowercases the scheme before dispatching
	// (so `LDAP://`, `Ldap://`, and `ldap://` all dial plaintext TCP).
	// A case-sensitive HasPrefix gate would silently miss the
	// uppercase forms.
	for i, l := range c.Auth.LDAP {
		if l.URL == "" {
			continue
		}
		u, err := url.Parse(l.URL)
		if err != nil {
			// Malformed URL surfaces as an LDAP dial failure later;
			// the gate is not responsible for syntax checks.
			continue
		}
		if strings.ToLower(u.Scheme) != "ldap" {
			continue
		}
		if l.StartTLS || l.InsecurePlaintext {
			continue
		}
		id := l.ID
		if id == "" {
			id = fmt.Sprintf("auth.ldap[%d]", i)
		}
		return fmt.Errorf("auth.ldap %q uses ldap:// without StartTLS: switch the URL to ldaps://, set starttls=true, or explicitly set insecureplaintext=true to acknowledge the risk", id)
	}

	if err := ValidateClientIPProxyCIDRs(c.Server.ClientIPProxyCIDRs); err != nil {
		return fmt.Errorf("server.clientIPProxyCIDRs: %w", err)
	}
	return c.Auth.Passkeys.validate()
}

func (c *Config) SlogLevel() slog.Level {
	switch c.Log.Level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// DataEncryptionKey is the master secret for what PostgreSQL holds
// encrypted (cluster credentials, metrics and logs tokens, settings
// secrets): database.encryptionkey, or the JWT secret when that is unset.
// The server and recover-admin must agree on it, or one cannot read what
// the other wrote.
func (c *Config) DataEncryptionKey() string {
	if c.Database.EncryptionKey != "" {
		return c.Database.EncryptionKey
	}
	return c.Auth.JWTSecret
}

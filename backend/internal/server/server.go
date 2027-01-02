package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/alerting"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/certmanager"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/diagnostics"
	"github.com/kubecenter/kubecenter/internal/externalsecrets"
	"github.com/kubecenter/kubecenter/internal/gateway"
	"github.com/kubecenter/kubecenter/internal/gitops"
	"github.com/kubecenter/kubecenter/internal/helm"
	"github.com/kubecenter/kubecenter/internal/incidents"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/limits"
	"github.com/kubecenter/kubecenter/internal/loki"
	"github.com/kubecenter/kubecenter/internal/monitoring"
	"github.com/kubecenter/kubecenter/internal/networking"
	"github.com/kubecenter/kubecenter/internal/notification"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/internal/policy"
	"github.com/kubecenter/kubecenter/internal/preferences"
	"github.com/kubecenter/kubecenter/internal/rubrik"
	"github.com/kubecenter/kubecenter/internal/scanning"
	"github.com/kubecenter/kubecenter/internal/server/middleware" // used by Deps type
	"github.com/kubecenter/kubecenter/internal/servicemesh"
	"github.com/kubecenter/kubecenter/internal/storage"
	"github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/internal/topology"
	"github.com/kubecenter/kubecenter/internal/velero"
	"github.com/kubecenter/kubecenter/internal/websocket"
	"github.com/kubecenter/kubecenter/internal/wizard"
	yamlpkg "github.com/kubecenter/kubecenter/internal/yaml"
	"k8s.io/client-go/kubernetes"
)

// Server holds all dependencies needed by HTTP handlers.
type Server struct {
	Pilot           *ManagedAccess
	ShadowInventory ShadowInventory
	Router          *chi.Mux
	Config          *config.Config
	AI              *ai.Service
	Monitors        *monitor.MonitorService
	K8sClient       *k8s.ClientFactory
	Informers       *k8s.InformerManager
	Logger          *slog.Logger
	TokenManager    *auth.TokenManager
	// TokenValidator is the one access-token check (passkey plan KTD21),
	// including the local session epoch. Never nil after New: a Server
	// built without one (tests) checks signature and expiry only.
	TokenValidator *auth.TokenValidator
	LocalAuth      *auth.LocalProvider
	AuthRegistry   *auth.ProviderRegistry
	OIDCStateStore *auth.OIDCStateStore
	Sessions       *auth.SessionStore
	// StepUpGrants holds open step-up windows, keyed by sign-in session.
	// Never nil after New: a Server built without one (tests) gets an
	// in-memory store.
	StepUpGrants auth.StepUpStore
	// Passkeys verifies WebAuthn ceremonies against the passkey hostname in
	// force. Always set in main; nil only in handler tests, which then get
	// no passkey routes.
	Passkeys *passkey.Service
	// PasskeyPolicy reads the require-passkeys policy (passkey plan KTD14)
	// for every token minted. Nil when there is no database, and then the
	// policy is off.
	PasskeyPolicy PasskeyPolicySource
	// PasskeyAccounts reads every account's passkeys for the user list's
	// sign-in method and the passkey health banner (passkey plan U16, R3).
	// Set even while passkeys are unavailable, so passwordless accounts
	// they strand still show. Nil when there is no database.
	PasskeyAccounts PasskeyAccountSource
	// ProviderNames names each passkey's provider from its AAGUID: C-MDS
	// when fetched, else the built-in snapshot (KTD15). Never nil after New.
	ProviderNames *passkey.ProviderNames
	// PasskeyRateLimiter is the per-IP limiter on the public passkey
	// ceremonies (KTD10): 30 a minute, separate from the 5-a-minute sign-in
	// bucket, because the browser's conditional UI begins a ceremony on
	// every visit to the sign-in page. Never nil after New.
	PasskeyRateLimiter *middleware.RateLimiter
	// RefreshRateLimiter is the per-IP limiter on POST /auth/refresh:
	// RefreshTokenRate a minute, separate from the 5-a-minute sign-in
	// bucket, because the web client holds its access token in memory and
	// so refreshes on every full page load. Never nil after New.
	RefreshRateLimiter     *middleware.RateLimiter
	RBACChecker            *auth.RBACChecker
	AuditLogger            audit.Logger
	ClusterStore           *store.ClusterStore
	ClusterRouter          *k8s.ClusterRouter
	ClusterProber          *k8s.ClusterProber
	SettingsService        *store.SettingsService
	RateLimiter            *middleware.RateLimiter
	YAMLRateLimiter        *middleware.RateLimiter
	ChangesRateLimiter     *middleware.RateLimiter
	IncidentsRateLimiter   *middleware.RateLimiter
	ResourceHandler        *resources.Handler
	YAMLHandler            *yamlpkg.Handler
	WizardHandler          *wizard.Handler
	WizardFeatures         *wizard.FeatureHandler
	MonitoringHandler      *monitoring.Handler
	LokiHandler            *loki.Handler
	TopologyHandler        *topology.Handler
	StorageHandler         *storage.Handler
	NetworkingHandler      *networking.Handler
	AlertingHandler        *alerting.Handler
	DiagnosticsHandler     *diagnostics.Handler
	PolicyHandler          *policy.Handler
	GitOpsHandler          *gitops.Handler
	ChangesHandler         *changes.Handler
	ChangesService         *changes.Service
	IncidentsHandler       *incidents.Handler
	FluxNotifHandler       *notification.Handler
	ScanningHandler        *scanning.Handler
	LimitsHandler          *limits.Handler
	HelmHandler            *helm.Handler
	VeleroHandler          *velero.Handler
	RubrikHandler          *rubrik.Handler // nil while the provider is off
	CertManagerHandler     *certmanager.Handler
	ExternalSecretsHandler *externalsecrets.Handler
	GatewayHandler         *gateway.Handler
	ServiceMeshHandler     *servicemesh.Handler
	CRDHandler             *resources.GenericCRDHandler
	NotifCenterHandler     *notifications.Handler
	NotifCenterService     *notifications.NotificationService
	// SecurityAlerts tells a local user about changes to their account
	// (passkey plan R20). New sets it to NotifCenterService when that is
	// configured; nil sends none. Tests set a recorder.
	SecurityAlerts     SecurityAlerter
	PreferencesHandler *preferences.Handler
	Hub                *websocket.Hub
	LogQueryLimiter    *middleware.RateLimiter
	WebhookRateLimiter *middleware.RateLimiter
	ready              func() bool
	dbPing             func(context.Context) error // PostgreSQL health check (nil if no DB)
	// remoteInfoClient resolves the impersonating clientset for a remote
	// cluster on /cluster/info. Nil in production, which routes through
	// ClusterRouter; tests set it because a real resolution needs a cluster
	// registry and a reachable API server.
	remoteInfoClient func(ctx context.Context, clusterID string, user *auth.User) (kubernetes.Interface, error)
	// ClusterMetricsStore persists per-cluster metrics bindings
	// (/clusters/{id}/metrics). Nil without a database: those routes answer 503.
	ClusterMetricsStore clusterMetricsStore
	// MetricsResolver is the resolver shared by the monitoring handler and
	// the dashboard adapters; binding writes and cluster deletes evict from
	// it. Nil-safe.
	MetricsResolver metricsResolverEvicter
	// probePrometheus checks a binding's Prometheus before it is stored. Nil
	// in production, which uses monitoring.ProbePrometheus; tests stub it
	// because the strict transport refuses loopback httptest servers.
	probePrometheus func(ctx context.Context, url, token string) error
	// probeAlertmanager checks a binding's Alertmanager before it is stored.
	// Nil in production, which uses monitoring.ProbeAlertmanager; tests stub
	// it for the same reason as probePrometheus.
	probeAlertmanager func(ctx context.Context, url, token string) error
	// ClusterLogsStore persists per-cluster Loki bindings
	// (/clusters/{id}/logs). Nil without a database: those routes answer 503.
	ClusterLogsStore clusterLogsStore
	// LokiResolver is the log search resolver; Loki binding writes evict
	// from it. Nil-safe.
	LokiResolver lokiResolverEvicter
	// metricsClusters confirms the cluster exists for the binding routes.
	// Nil in production, which reads ClusterStore; tests set a fake.
	metricsClusters clusterRecordGetter
	// ClientIPProxyStore keeps the admin-saved client IP proxy list. Nil
	// without a database. Set from SettingsService; tests set a fake.
	ClientIPProxyStore clientIPProxyStore
	// frontendPeer reports whether an address is one of the frontend's own
	// pods. Nil when the frontend Service is not configured.
	frontendPeer func(net.IP) bool
	// deleteClusterRecord removes a cluster registration. Nil in production,
	// which uses ClusterStore.Delete; tests set a fake.
	deleteClusterRecord func(ctx context.Context, id string) error
	// forgetHelmCluster removes a deleted cluster's Helm tracking rows. Nil in
	// production, which uses HelmHandler.ForgetCluster; tests set a fake.
	forgetHelmCluster func(ctx context.Context, id string)

	// ComplianceIdentityStore persists per-cluster compliance identities
	// (/clusters/{id}/compliance-identity). Nil without a database: those
	// routes answer 503.
	ComplianceIdentityStore complianceIdentityStore
	// impersonationChecker proves the registration credential may impersonate
	// an identity before it is stored. Set from a non-nil ClusterRouter only.
	impersonationChecker policy.ImpersonationChecker
	// complianceSnapshotter takes the first remote snapshot when an identity
	// is saved. Nil when no recorder runs (no database).
	complianceSnapshotter complianceSnapshotter

	// flowStreams tracks live remote flow streams, so a cluster's removal
	// ends them (flow_streams.go, stream_lifecycle.go).
	flowStreams *streamRegistry
	// openRemoteFlows opens a live remote flow source. Nil in production,
	// which opens one through NetworkingHandler; tests stub the relay.
	openRemoteFlows flowStreamOpener
	// flowAccess is the check live-stream revalidation runs. Nil in
	// production, which uses ResourceHandler.AccessChecker.
	flowAccess networking.NamespaceAccess

	// logStreams tracks live remote log streams, so a cluster's removal
	// ends them (handle_ws_logs.go, stream_lifecycle.go).
	logStreams *streamRegistry
	// logClient resolves the impersonating clientset a remote log stream
	// reads through. Nil in production, which routes through ClusterRouter;
	// tests stub the remote API server.
	logClient func(ctx context.Context, clusterID string, user *auth.User) (kubernetes.Interface, error)
	// logAccess is the check log-stream revalidation runs. Nil in
	// production, which uses ResourceHandler.AccessChecker.
	logAccess networking.NamespaceAccess
}

// SecurityAlerter sends a local user an in-app security alert (passkey
// plan U11, R20). *notifications.NotificationService implements it.
type SecurityAlerter interface {
	EmitSecurityAlert(ctx context.Context, userID string, event notifications.SecurityEvent, passkeyName string) error
}

// securityAlertTimeout bounds one security alert's write.
const securityAlertTimeout = 5 * time.Second

// alertSecurity tells userID that event happened to their account. Call it
// after the change has committed (KTD20): it runs on a context the client
// cannot cancel, and a failure is logged, never returned, so the change
// stands either way.
func (s *Server) alertSecurity(ctx context.Context, userID string, event notifications.SecurityEvent, passkeyName string) {
	if s.SecurityAlerts == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), securityAlertTimeout)
	defer cancel()
	if err := s.SecurityAlerts.EmitSecurityAlert(ctx, userID, event, passkeyName); err != nil {
		s.Logger.Error("sending security alert", "event", event, "user", userID, "error", err)
	}
}

// Deps holds all dependencies needed to create a Server.
type Deps struct {
	Pilot           *ManagedAccess
	ShadowInventory ShadowInventory
	// Managed hubs watch only frontend EndpointSlices for client IP trust.
	FrontendPeers func(net.IP) bool
	// ComplianceIdentityStore and RemoteComplianceRecorder are nil without a
	// database; New wires them into the server seams only when non-nil.
	ComplianceIdentityStore  *store.ComplianceIdentityStore
	RemoteComplianceRecorder *policy.RemoteComplianceRecorder
	Config                   *config.Config
	AI                       *ai.Service
	Monitors                 *monitor.MonitorService
	K8sClient                *k8s.ClientFactory
	Informers                *k8s.InformerManager
	Logger                   *slog.Logger
	TokenManager             *auth.TokenManager
	// TokenValidator is built over the PostgreSQL user store in production.
	// Nil selects one without an epoch check (tests).
	TokenValidator *auth.TokenValidator
	LocalAuth      *auth.LocalProvider
	AuthRegistry   *auth.ProviderRegistry
	OIDCStateStore *auth.OIDCStateStore
	Sessions       *auth.SessionStore
	// StepUpGrants is the PostgreSQL grant store in production. Nil
	// selects an in-memory store (tests).
	StepUpGrants auth.StepUpStore
	// Passkeys is always built in main (passkeys are always on).
	Passkeys *passkey.Service
	// PasskeyPolicy nil selects SettingsService (tests inject a fake).
	PasskeyPolicy PasskeyPolicySource
	// PasskeyAccounts is the PostgreSQL passkey store in production.
	PasskeyAccounts PasskeyAccountSource
	// ProviderNames is the resolver the C-MDS refresher updates. Nil
	// selects the built-in snapshot alone (tests).
	ProviderNames *passkey.ProviderNames
	// PasskeyRateLimiter nil selects a fresh 30-a-minute limiter (tests).
	PasskeyRateLimiter *middleware.RateLimiter
	// RefreshRateLimiter nil selects a fresh RefreshTokenRate limiter (tests).
	RefreshRateLimiter     *middleware.RateLimiter
	RBACChecker            *auth.RBACChecker
	AuditLogger            audit.Logger
	ClusterStore           *store.ClusterStore
	ClusterRouter          *k8s.ClusterRouter
	ClusterProber          *k8s.ClusterProber
	SettingsService        *store.SettingsService
	RateLimiter            *middleware.RateLimiter
	YAMLRateLimiter        *middleware.RateLimiter
	ChangesRateLimiter     *middleware.RateLimiter
	IncidentsRateLimiter   *middleware.RateLimiter
	Hub                    *websocket.Hub
	MonitoringHandler      *monitoring.Handler
	LokiHandler            *loki.Handler
	TopologyHandler        *topology.Handler
	StorageHandler         *storage.Handler
	NetworkingHandler      *networking.Handler
	AlertingHandler        *alerting.Handler
	DiagnosticsHandler     *diagnostics.Handler
	PolicyHandler          *policy.Handler
	GitOpsHandler          *gitops.Handler
	ChangesHandler         *changes.Handler
	ChangesService         *changes.Service
	IncidentsHandler       *incidents.Handler
	FluxNotifHandler       *notification.Handler
	ScanningHandler        *scanning.Handler
	LimitsHandler          *limits.Handler
	HelmHandler            *helm.Handler
	VeleroHandler          *velero.Handler
	RubrikHandler          *rubrik.Handler
	CertManagerHandler     *certmanager.Handler
	ExternalSecretsHandler *externalsecrets.Handler
	GatewayHandler         *gateway.Handler
	ServiceMeshHandler     *servicemesh.Handler
	CRDHandler             *resources.GenericCRDHandler
	NotifCenterHandler     *notifications.Handler
	NotifCenterService     *notifications.NotificationService
	PreferencesHandler     *preferences.Handler
	LogQueryLimiter        *middleware.RateLimiter
	WebhookRateLimiter     *middleware.RateLimiter
	AccessChecker          *resources.AccessChecker
	ReadyFn                func() bool
	DBPing                 func(context.Context) error // nil if no database
}

// monitoringResolver returns the metrics client resolver shared by the
// monitoring handler and the dashboard adapters, or nil when monitoring is
// not wired. When the caller did not set MonitoringHandler.Resolver (no
// metrics-binding store), one is built over the Discoverer with no bindings
// reader — every remote cluster then reads as "metrics not configured" — and
// stored on the handler so both sides use the same instance.
func monitoringResolver(deps Deps) *monitoring.ClientResolver {
	mh := deps.MonitoringHandler
	if mh == nil {
		return nil
	}
	if mh.Resolver == nil {
		if mh.Discoverer == nil {
			return nil
		}
		mh.Resolver = monitoring.NewClientResolver(mh.Discoverer, nil, deps.Logger)
	}
	return mh.Resolver
}

// New creates a configured HTTP server with middleware and routes.
func New(deps Deps) *Server {
	s := &Server{
		Router:               chi.NewRouter(),
		Config:               deps.Config,
		AI:                   deps.AI,
		Monitors:             deps.Monitors,
		K8sClient:            deps.K8sClient,
		Informers:            deps.Informers,
		Logger:               deps.Logger,
		TokenManager:         deps.TokenManager,
		TokenValidator:       deps.TokenValidator,
		LocalAuth:            deps.LocalAuth,
		AuthRegistry:         deps.AuthRegistry,
		Pilot:                deps.Pilot,
		ShadowInventory:      deps.ShadowInventory,
		OIDCStateStore:       deps.OIDCStateStore,
		Sessions:             deps.Sessions,
		StepUpGrants:         deps.StepUpGrants,
		Passkeys:             deps.Passkeys,
		PasskeyPolicy:        deps.PasskeyPolicy,
		PasskeyAccounts:      deps.PasskeyAccounts,
		ProviderNames:        deps.ProviderNames,
		PasskeyRateLimiter:   deps.PasskeyRateLimiter,
		RefreshRateLimiter:   deps.RefreshRateLimiter,
		RBACChecker:          deps.RBACChecker,
		AuditLogger:          deps.AuditLogger,
		ClusterStore:         deps.ClusterStore,
		ClusterRouter:        deps.ClusterRouter,
		ClusterProber:        deps.ClusterProber,
		SettingsService:      deps.SettingsService,
		RateLimiter:          deps.RateLimiter,
		YAMLRateLimiter:      deps.YAMLRateLimiter,
		ChangesRateLimiter:   deps.ChangesRateLimiter,
		IncidentsRateLimiter: deps.IncidentsRateLimiter,
		Hub:                  deps.Hub,
		ready:                deps.ReadyFn,
		dbPing:               deps.DBPing,
		flowStreams:          newStreamRegistry(flowStreamEnds),
		logStreams:           newStreamRegistry(logStreamEnds),
	}
	if s.StepUpGrants == nil {
		s.StepUpGrants = auth.NewMemoryStepUpStore()
	}
	if s.TokenValidator == nil {
		s.TokenValidator = auth.NewTokenValidator(s.TokenManager, nil)
	}
	// A nil *store.SettingsService must not become a non-nil interface.
	if s.PasskeyPolicy == nil && deps.SettingsService != nil {
		s.PasskeyPolicy = deps.SettingsService
	}
	if s.ClientIPProxyStore == nil && deps.SettingsService != nil {
		s.ClientIPProxyStore = deps.SettingsService
	}
	if s.ProviderNames == nil {
		s.ProviderNames = passkey.NewProviderNames()
	}
	if s.PasskeyRateLimiter == nil {
		s.PasskeyRateLimiter = middleware.NewRateLimiterWithRate(PasskeyCeremonyRate, time.Minute)
	}
	if s.RefreshRateLimiter == nil {
		s.RefreshRateLimiter = middleware.NewRateLimiterWithRate(RefreshTokenRate, time.Minute)
	}

	// One metrics resolver serves the monitoring handler, the dashboard
	// adapters and the binding routes' Evict, so a binding edit reaches
	// every cache. A nil resolver stays a nil interface (no typed nil).
	metricsResolver := monitoringResolver(deps)
	if metricsResolver != nil {
		s.MetricsResolver = metricsResolver
	}

	// Build resource handler if k8s dependencies are available (not in auth-only tests)
	if deps.K8sClient != nil && deps.Informers != nil {
		ac := deps.AccessChecker
		if ac == nil {
			// Fallback for tests that don't provide an AccessChecker
			ac = resources.NewAccessChecker(deps.K8sClient, deps.Logger)
		}
		// Build optional UtilizationProvider + TrendProvider if monitoring is
		// available. The same adapter implements both — instant utilization
		// queries and range trend queries — over the Prometheus the metrics
		// resolver picks per cluster. The adapters and the monitoring handler
		// share ONE resolver, so a binding edit's Evict reaches every cache.
		var utilProvider resources.UtilizationProvider
		var trendProvider resources.TrendProvider
		var controlPlaneChecker resources.ControlPlaneChecker
		var remoteAlertCounter resources.RemoteAlertCounter
		if metricsResolver != nil {
			adapter := &monitoring.UtilizationAdapter{Resolver: metricsResolver}
			utilProvider = adapter
			trendProvider = adapter
			// Control-plane health reads the same resolver (local only in
			// practice: the health score runs on the local path).
			controlPlaneChecker = &monitoring.ControlPlaneAdapter{Resolver: metricsResolver}
			// A remote cluster's alert counts come from its bound Alertmanager.
			remoteAlertCounter = &monitoring.AlertCountsAdapter{Resolver: metricsResolver}
		}

		// Build optional AlertCounter if alerting is available
		var alertCounter resources.AlertCounter
		if deps.AlertingHandler != nil && deps.AlertingHandler.Store != nil {
			alertCounter = &alerting.AlertCountAdapter{
				Store:              deps.AlertingHandler.Store,
				ReadableNamespaces: deps.AlertingHandler.ReadableNamespaces,
			}
		}

		// Build optional CertExpiryCounter if cert-manager handler is available
		var certExpiryCounter resources.CertExpiryCounter
		if deps.CertManagerHandler != nil {
			certExpiryCounter = &certmanager.CertExpiryAdapter{Handler: deps.CertManagerHandler}
		}

		// Deregistering a cluster or replacing its credentials evicts it from
		// ClusterRouter; the hook stops drains still running against it.
		taskManager := resources.NewTaskManager()
		if deps.ClusterRouter != nil {
			deps.ClusterRouter.RegisterEvictHook(taskManager.CancelCluster)
		}

		s.ResourceHandler = &resources.Handler{
			K8sClient:     deps.K8sClient,
			ClusterRouter: deps.ClusterRouter,
			Informers:     deps.Informers,
			AccessChecker: ac,
			AuditLogger:   deps.AuditLogger,
			Logger:        deps.Logger,
			TaskManager:   taskManager,
			ClusterID:     deps.Config.ClusterID,
			Utilization:   utilProvider,
			Trends:        trendProvider,
			Alerts:        alertCounter,
			RemoteAlerts:  remoteAlertCounter,
			CertExpiry:    certExpiryCounter,
			ControlPlane:  controlPlaneChecker,
		}
		s.ResourceHandler.ConfigureNativePaging(deps.Config.Auth.JWTSecret)
		s.YAMLHandler = &yamlpkg.Handler{
			ClusterRouter: deps.ClusterRouter,
			AuditLogger:   deps.AuditLogger,
			Logger:        deps.Logger,
			Changes:       deps.ChangesService,
		}
		s.WizardHandler = &wizard.Handler{
			Logger: deps.Logger,
		}
		if deps.ClusterRouter != nil {
			s.WizardFeatures = &wizard.FeatureHandler{Clients: deps.ClusterRouter, Logger: deps.Logger}
			deps.ClusterRouter.RegisterEvictHook(s.WizardFeatures.Evict)
		}
	}

	// Monitoring handler — wired separately since it doesn't depend on k8s
	// informers (it uses its own discovery goroutine)
	if deps.MonitoringHandler != nil {
		s.MonitoringHandler = deps.MonitoringHandler
	}

	// Loki handler
	if deps.LokiHandler != nil {
		s.LokiHandler = deps.LokiHandler
		s.LogQueryLimiter = deps.LogQueryLimiter
	}

	// Topology handler
	if deps.TopologyHandler != nil {
		s.TopologyHandler = deps.TopologyHandler
	}

	// Storage handler
	if deps.StorageHandler != nil {
		s.StorageHandler = deps.StorageHandler
	}

	// Networking handler
	if deps.NetworkingHandler != nil {
		s.NetworkingHandler = deps.NetworkingHandler
	}
	// Removing a cluster ends its live remote streams on this replica at
	// once; other replicas end theirs at the next revalidation.
	if deps.ClusterRouter != nil {
		for _, reg := range s.streamRegistries() {
			deps.ClusterRouter.RegisterEvictHook(reg.CancelCluster)
		}
	}

	// Alerting handler
	if deps.AlertingHandler != nil {
		s.AlertingHandler = deps.AlertingHandler
		s.WebhookRateLimiter = deps.WebhookRateLimiter
	}

	// Diagnostics handler
	if deps.DiagnosticsHandler != nil {
		s.DiagnosticsHandler = deps.DiagnosticsHandler
	}

	// Policy handler
	if deps.PolicyHandler != nil {
		s.PolicyHandler = deps.PolicyHandler
	}

	// GitOps handler
	if deps.GitOpsHandler != nil {
		s.GitOpsHandler = deps.GitOpsHandler
	}

	// Tracked changes handler + service (Release E). The service is copied
	// unconditionally: a nil value is the "tracked apply unavailable" signal
	// the YAML handler reads in U30a.
	if deps.ChangesHandler != nil {
		s.ChangesHandler = deps.ChangesHandler
	}
	s.ChangesService = deps.ChangesService

	// Incidents handler (Release D). main.go constructs it unconditionally,
	// with nil stores when there is no database, so the routes always
	// register and a no-DB deployment answers 503 rather than 404.
	if deps.IncidentsHandler != nil {
		s.IncidentsHandler = deps.IncidentsHandler
	}

	// Notification handler
	if deps.FluxNotifHandler != nil {
		s.FluxNotifHandler = deps.FluxNotifHandler
	}

	// Scanning handler
	if deps.ScanningHandler != nil {
		s.ScanningHandler = deps.ScanningHandler
	}

	// Limits handler (namespace quota/limit range management)
	if deps.HelmHandler != nil {
		s.HelmHandler = deps.HelmHandler
	}
	if deps.LimitsHandler != nil {
		s.LimitsHandler = deps.LimitsHandler
	}

	// Velero handler (backup/restore)
	if deps.VeleroHandler != nil {
		s.VeleroHandler = deps.VeleroHandler
	}

	// Rubrik handler (preview backup provider); nil while the provider is off
	s.RubrikHandler = deps.RubrikHandler

	// Cert-Manager handler
	if deps.CertManagerHandler != nil {
		s.CertManagerHandler = deps.CertManagerHandler
	}

	// External Secrets Operator handler (Phase A — observatory)
	if deps.ExternalSecretsHandler != nil {
		s.ExternalSecretsHandler = deps.ExternalSecretsHandler
	}

	// Gateway API handler
	if deps.GatewayHandler != nil {
		s.GatewayHandler = deps.GatewayHandler
	}

	// Service Mesh handler (Istio + Linkerd observability)
	if deps.ServiceMeshHandler != nil {
		s.ServiceMeshHandler = deps.ServiceMeshHandler
		// Remote golden signals and the mTLS cross-check read the cluster's
		// bound Prometheus through the shared resolver, so a binding edit's
		// Evict reaches them too. Assigned only when non-nil: the field
		// stays a true nil interface (no typed nil) without monitoring.
		if metricsResolver != nil {
			s.ServiceMeshHandler.Metrics = metricsResolver
		}
	}

	// Notification center
	if deps.NotifCenterHandler != nil {
		s.NotifCenterHandler = deps.NotifCenterHandler
		s.NotifCenterService = deps.NotifCenterService
	}
	// Assigned only when non-nil, so the field stays a true nil interface
	// (no typed nil) without a notification centre.
	if s.NotifCenterService != nil {
		s.SecurityAlerts = s.NotifCenterService
	}

	// Personal preferences (saved views + resource pins)
	if deps.PreferencesHandler != nil {
		s.PreferencesHandler = deps.PreferencesHandler
	}

	// CRD handler
	if deps.CRDHandler != nil {
		s.CRDHandler = deps.CRDHandler
	}

	// Global middleware chain — order matters.
	// Auth and CSRF are applied per-route-group in registerRoutes(),
	// not globally, so public endpoints don't need a skip list.
	//
	// CaptureSocketPeer runs before any header-driven rewrites so we
	// preserve the ground-truth TCP peer address. The loopback-setup
	// gate and the audit ConnectionIP field both read the captured
	// value. See Finding #1+#8 (ce-code-review 2026-05-22).
	//
	// TrustedProxy replaces chi-RealIP's blanket-trust behaviour:
	// X-Forwarded-For / X-Real-IP are honored ONLY when the request's
	// TCP peer falls inside Config.Server.TrustedProxyCIDRs. Default
	// empty = fail-closed (no proxies trusted), so direct LAN/internet
	// attackers cannot spoof their rate-limit bucket key. Audit
	// finding P2-1 (2026-05-22) — replaces the pre-Phase-3
	// `chimw.RealIP` blanket call.
	s.Router.Use(chimw.RequestID)
	s.Router.Use(middleware.CaptureSocketPeer)
	//
	// The frontend BFF's own pods are trusted too, by their live IPs: the
	// BFF relays the browser's address in X-Real-IP, so without this every
	// browser shared the BFF pod's rate-limit bucket.
	frontendPeers := deps.FrontendPeers
	if ns, name, ok := strings.Cut(deps.Config.Server.FrontendService, "/"); ok && deps.Informers != nil {
		frontendPeers = middleware.ServicePeers(deps.Informers.EndpointSlices().EndpointSlices(ns), name)
	}
	s.frontendPeer = frontendPeers
	s.Router.Use(middleware.TrustedProxy(deps.Config.Server.TrustedProxyCIDRs, frontendPeers, deps.Logger))
	s.Router.Use(slogMiddleware(deps.Logger))
	s.Router.Use(chimw.Recoverer)
	s.Router.Use(chimw.CleanPath)
	// Note: Timeout is applied per-route-group (not globally) so that
	// long-lived WebSocket connections are not terminated.
	s.Router.Use(middleware.CORS(deps.Config))

	// Interfaces are filled from non-nil pointers only, so a missing
	// dependency stays a nil interface (docs/solutions/go-typed-nil-interface.md).
	if deps.ComplianceIdentityStore != nil {
		s.ComplianceIdentityStore = deps.ComplianceIdentityStore
	}
	if deps.ClusterRouter != nil {
		s.impersonationChecker = deps.ClusterRouter
	}
	if deps.RemoteComplianceRecorder != nil {
		s.complianceSnapshotter = deps.RemoteComplianceRecorder
	}

	s.registerRoutes()

	return s
}

// HTTPServer returns a configured *http.Server ready to ListenAndServe.
func (s *Server) HTTPServer() *http.Server {
	return &http.Server{
		Addr:         fmt.Sprintf(":%d", s.Config.Server.Port),
		Handler:      s.Router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
}

// slogMiddleware returns a chi-compatible request logging middleware using slog.
func slogMiddleware(logger *slog.Logger) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)

			next.ServeHTTP(ww, r)

			logger.Info("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"status", ww.Status(),
				"bytes", ww.BytesWritten(),
				"duration", time.Since(start),
				"requestID", chimw.GetReqID(r.Context()),
				"remoteAddr", r.RemoteAddr,
			)
		})
	}
}

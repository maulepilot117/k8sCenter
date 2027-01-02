package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	_ "go.uber.org/automaxprocs" // Automatically set GOMAXPROCS from cgroup CPU quota

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/ai/native"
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
	"github.com/kubecenter/kubecenter/internal/gitprovider"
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
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/recovery"
	"github.com/kubecenter/kubecenter/internal/rubrik"
	"github.com/kubecenter/kubecenter/internal/scanning"
	"github.com/kubecenter/kubecenter/internal/server"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/servicemesh"
	"github.com/kubecenter/kubecenter/internal/storage"
	appstore "github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/internal/topology"
	"github.com/kubecenter/kubecenter/internal/velero"
	"github.com/kubecenter/kubecenter/internal/websocket"
	"github.com/kubecenter/kubecenter/pkg/version"
)

func main() {
	// recover-admin restores a locked-out admin and exits; it needs only the
	// configuration and PostgreSQL (passkey plan U12, KTD13).
	if len(os.Args) > 1 && os.Args[1] == recovery.Command {
		os.Exit(recovery.Run(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}

	configPath := flag.String("config", "", "path to config file")
	flag.Parse()

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// Set up structured logging
	var handler slog.Handler
	opts := &slog.HandlerOptions{Level: cfg.SlogLevel()}
	if cfg.Log.Format == "text" {
		handler = slog.NewTextHandler(os.Stdout, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	}
	logger := slog.New(handler)
	slog.SetDefault(logger)
	runtimeSnapshot(logger, "startup")
	// Lets YAML apply return the API server's deprecation warnings to the user.
	k8s.InstallWarningHandler()

	// P0-1: Refuse to start in production with known-leaked homelab secrets.
	// This guard runs before the JWT auto-generation fallback so a leaked
	// secret is rejected before the random-key path could mask the problem.
	if !cfg.Dev {
		if cfg.Auth.JWTSecret != "" && config.IsKnownLeakedSecret(cfg.Auth.JWTSecret) {
			logger.Error("refusing to start with leaked homelab JWT secret in production (finding P0-1); "+
				"replace KUBECENTER_AUTH_JWTSECRET with a securely generated value",
				"finding", "P0-1")
			os.Exit(1)
		}
		if cfg.Auth.SetupToken != "" && config.IsKnownLeakedSecret(cfg.Auth.SetupToken) {
			logger.Error("refusing to start with leaked homelab setup token in production (finding P0-1); "+
				"replace KUBECENTER_AUTH_SETUPTOKEN with a securely generated value",
				"finding", "P0-1")
			os.Exit(1)
		}
		// Finding #18: k8sC3nterDB2026 appears in the deny-list as a
		// standalone string but the Postgres password is embedded inside a
		// DSN (e.g. "postgres://user:k8sC3nterDB2026@host/db"). A plain
		// IsKnownLeakedSecret equality check misses it — use substring
		// search against the full DATABASE_URL instead.
		if cfg.Database.URL != "" {
			for _, leaked := range config.KnownLeakedSecrets {
				if strings.Contains(cfg.Database.URL, leaked) {
					logger.Error("refusing to start with leaked Postgres password embedded in DATABASE_URL (finding P0-1); "+
						"replace the password in KUBECENTER_DATABASE_URL with a securely generated value",
						"finding", "P0-1")
					os.Exit(1)
				}
			}
		}
	}

	// Finding #5 (P1-1 cascade): a single KUBECENTER_DEV=true env var collapses
	// the leaked-secret guard (above), the loopback-setup gate, and the
	// chart's setupToken auto-generation. Running with Dev=true inside a
	// Kubernetes cluster is almost certainly a misconfiguration that would
	// silently disable production safeguards. Require an explicit opt-in so
	// the failure is loud rather than silent.
	if cfg.Dev && os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		if os.Getenv("KUBECENTER_DEV_IN_CLUSTER_ALLOW") != "true" {
			logger.Error("refusing to start with KUBECENTER_DEV=true in-cluster without explicit opt-in "+
				"(P0-1 cascade defense — Dev=true disables the leaked-secret guard, loopback-setup gate, "+
				"and chart auto-generated token). "+
				"Set KUBECENTER_DEV_IN_CLUSTER_ALLOW=true to override.",
				"finding", "P1-1-cascade")
			os.Exit(1)
		}
		logger.Warn("KUBECENTER_DEV=true in-cluster — overridden by KUBECENTER_DEV_IN_CLUSTER_ALLOW=true; "+
			"production safeguards are degraded",
			"finding", "P1-1-cascade")
	}

	v := version.Get()
	logger.Info("starting kubecenter",
		"version", v.Version,
		"commit", v.Commit,
		"go", v.GoVersion,
	)

	// Initialize Kubernetes client
	k8sClient, err := k8s.NewClientFactory(cfg.ClusterID, cfg.Dev, logger)
	if err != nil {
		logger.Error("failed to initialize kubernetes client", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Start cache sweeper for impersonating clients
	k8sClient.StartCacheSweeper(ctx)

	// Create informer manager and WebSocket hub
	baseCS := k8sClient.BaseClientset()
	informerMgr := k8s.NewInformerManager(baseCS, k8sClient.BaseDynamicClient(), logger)
	accessChecker := resources.NewAccessChecker(k8sClient, logger)
	accessChecker.StartCacheSweeper(ctx)
	hub := websocket.NewHub(logger, accessChecker)

	// Cilium CRD watch — probe once at startup via discovery, use WatchCRD for lifecycle
	if _, err := k8sClient.DiscoveryClient().ServerResourcesForGroupVersion("cilium.io/v2"); err == nil {
		websocket.RegisterAllowedKind("ciliumnetworkpolicies", "cilium.io")
		informerMgr.WatchCRD(ctx, k8s.CiliumPolicyGVR, "ciliumnetworkpolicies", func(obj *unstructured.Unstructured) (any, error) {
			return obj.Object, nil // Cilium policies don't need normalization for the existing ResourceTable consumer
		}, hub.HandleEvent)
	}

	// Register informer event handlers BEFORE starting informers
	informerMgr.RegisterEventHandlers(hub.HandleEvent)

	// Start WebSocket hub goroutine
	go hub.Run(ctx)

	// Start informers
	runtimeSnapshot(logger, "informer_start")
	informerMgr.Start(ctx)

	if err := informerMgr.WaitForSync(ctx); err != nil {
		logger.Error("informer sync failed", "error", err)
		os.Exit(1)
	}

	runtimeSnapshot(logger, "informer_synced")

	// Initialize JWT signing key
	jwtSecret := []byte(cfg.Auth.JWTSecret)
	if len(jwtSecret) == 0 {
		// Generate a random key if not configured (development mode)
		jwtSecret = make([]byte, 32)
		if _, err := rand.Read(jwtSecret); err != nil {
			logger.Error("failed to generate JWT secret", "error", err)
			os.Exit(1)
		}
		logger.Warn("no JWT secret configured, using random key (tokens will not survive restarts)")
	}

	// Initialize database, audit logger, settings, and cluster store
	var auditLogger audit.Logger
	var clusterStore *appstore.ClusterStore
	var settingsService *appstore.SettingsService
	var userStore *appstore.UserStore
	var complianceStore *appstore.ComplianceStore
	var complianceIdentityStore *appstore.ComplianceIdentityStore
	var remoteComplianceRecorder *policy.RemoteComplianceRecorder
	var dbPing func(context.Context) error
	var dbPool *pgxpool.Pool
	var aiService *ai.Service
	var monitors *monitor.MonitorService
	var monitorNotifier atomic.Pointer[notifications.NotificationService]
	var aiStore *appstore.AIStore
	var aiPool *pgxpool.Pool
	var clusterMetricsStore *appstore.ClusterMetricsStore
	var clusterLogsStore *appstore.ClusterLogsStore
	if cfg.Database.URL != "" {
		ordinaryMax, aiMax := aiPoolSizes(cfg)
		db, err := appstore.New(ctx, cfg.Database.URL, ordinaryMax, int32(cfg.Database.MinConns), logger)
		if err != nil {
			logger.Error("failed to connect to database, falling back to slog audit", "error", err)
			auditLogger = audit.NewSlogLogger(logger)
		} else {
			auditStore := audit.NewPostgresStore(db.Pool)
			pgLogger := audit.NewPostgresLogger(auditStore, logger)
			auditLogger = pgLogger
			logger.Info("audit logging to PostgreSQL", "retentionDays", cfg.Audit.RetentionDays)

			// Initialize settings, user, and cluster stores
			dbPing = db.Ping
			dbPool = db.Pool
			aiStore, aiPool = openAIStore(ctx, db, cfg, aiMax)
			if aiPool != nil {
				defer aiPool.Close()
			}
			rotateAI := aiStore != nil && cfg.AI.KeyFile != ""
			if aiStore != nil {
				if router := initAIRouter(aiStore, cfg.AI, k8sClient.BaseConfig().Host); router != nil {
					aiService = &ai.Service{Store: aiStore, Audit: aiStore, Usage: aiStore, Router: router}
					aiService.Agents = &ai.Registry{Store: aiStore, Tools: ai.NativeTools(), Validate: aiService.ValidateAgentPublication}
				}
			} else {
				// Expiry is independent of provider access and key availability.
				// This keyless store is never exposed to the HTTP service.
				aiStore = appstore.NewAIStore(db, cfg.ClusterID, "")
			}
			userStore = appstore.NewUserStore(db.Pool)
			encKey := cfg.DataEncryptionKey()
			settingsService = appstore.NewSettingsService(db.Pool, encKey)
			clusterStore = appstore.NewClusterStore(db.Pool, encKey)
			if aiService != nil {
				aiService.Router.Destinations.ControlPlanes = aiControlPlanes(clusterStore)
			}
			// Metrics binding tokens use the same master secret as cluster
			// credentials.
			clusterMetricsStore = appstore.NewClusterMetricsStore(db.Pool, encKey)
			clusterLogsStore = appstore.NewClusterLogsStore(db.Pool, encKey)
			complianceStore = appstore.NewComplianceStore(db.Pool)
			complianceIdentityStore = appstore.NewComplianceIdentityStore(db.Pool)

			// Register local cluster
			apiServerHost := "in-cluster"
			if cfg.Dev {
				apiServerHost = "kubeconfig"
			}
			if err := clusterStore.EnsureLocal(ctx, cfg.ClusterID, apiServerHost); err != nil {
				logger.Error("failed to register local cluster", "error", err)
			}

			// Audit retention: one sweep at start, then daily. Pods restart on
			// every deploy, so a sweep that only ran 24h after start never ran.
			go recoverutil.Safe(logger, "audit retention", func() {
				sweep := func(ctx context.Context) {
					deleted, err := pgLogger.Cleanup(ctx, cfg.Audit.RetentionDays)
					if err != nil {
						logger.Error("audit cleanup failed", "error", err)
					} else if deleted > 0 {
						logger.Info("audit cleanup completed", "deleted", deleted)
					}
				}
				recoverutil.Tick(ctx, logger, "audit retention sweep", sweep)
				ticker := time.NewTicker(24 * time.Hour)
				defer ticker.Stop()
				aiTimer := time.NewTimer(0)
				defer aiTimer.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-aiTimer.C:
						next := time.Minute
						recoverutil.Tick(ctx, logger, "AI record maintenance", func(ctx context.Context) {
							behind := maintainAI(ctx, logger, aiStore, rotateAI)
							if err := aiStore.PurgeThreads(ctx); err != nil {
								logger.Warn("AI history purge failed")
							}
							if err := aiStore.PurgeKnowledge(ctx); err != nil {
								logger.Warn("AI knowledge purge failed")
							}
							if err := aiStore.PurgeWorkflows(ctx); err != nil {
								logger.Warn("AI workflow cleanup failed")
							}
							if err := aiStore.PurgePlans(ctx); err != nil {
								logger.Warn("AI preview purge failed")
							}
							if err := aiStore.PurgeJobContent(ctx); err != nil {
								logger.Warn("AI job content purge failed")
							}
							if err := aiStore.PurgeMonitors(ctx); err != nil {
								logger.Warn("AI monitor purge failed")
							}
							moreTrials, err := aiStore.PurgeSimulations(ctx)
							if err != nil {
								logger.Warn("AI simulation cleanup failed")
							}
							if !cfg.AI.Enabled && !behind && !moreTrials && err == nil {
								next = time.Hour
							}
						})
						aiTimer.Reset(next)
					case <-ticker.C:
						recoverutil.Tick(ctx, logger, "audit retention sweep", sweep)
					}
				}
			})

			// Close database on shutdown
			defer db.Close()
		}
	} else {
		auditLogger = audit.NewSlogLogger(logger)
	}

	// Initialize auth components (after DB so userStore is available)
	tokenManager := auth.NewTokenManager(jwtSecret)
	if userStore == nil {
		logger.Error("database is required for local user accounts — cannot start without PostgreSQL")
		os.Exit(1)
	}
	localAuth := auth.NewLocalProvider(userStore, logger)
	var shadowInventory server.ShadowInventory
	if cfg.Auth.ShadowInventoryEnabled {
		shadowInventory = appstore.NewAccessStore(dbPool)
	}
	sessions := auth.NewSessionStore()
	sessions.StartCleanup(ctx, auth.RefreshTokenLifetime/2)

	// Step-up grants (passkey plan KTD5) and passkey ceremonies and
	// enrollment links (KTD3, KTD11) live in PostgreSQL, which is required
	// by this point. Expired rows are purged every minute (KTD22); each purge
	// runs in its own Tick so a panic in one cannot skip the other.
	stepUpGrants := appstore.NewStepUpStore(dbPool)
	passkeyStore := appstore.NewPasskeyStore(dbPool)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recoverutil.Tick(ctx, logger, "step-up grant purge", func(ctx context.Context) {
					if _, err := stepUpGrants.PurgeExpired(ctx); err != nil {
						logger.Warn("purging expired step-up grants", "error", err)
					}
				})
				recoverutil.Tick(ctx, logger, "passkey state purge", func(ctx context.Context) {
					if _, err := passkeyStore.PurgeExpired(ctx); err != nil {
						logger.Warn("purging expired passkey ceremonies and links", "error", err)
					}
				})
			}
		}
	}()

	// Passkey provider names (KTD15) come from FIDO C-MDS, cached in
	// PostgreSQL and refreshed at most daily by one replica, with the
	// snapshot built into the binary as the fallback. Nothing is fetched
	// until a passkey hostname is in force; GET /auth/me/passkeys reads
	// providerNames.
	providerNames := passkey.NewProviderNames()

	// Passkeys are always on. The hostname browsers bind them to is the
	// deployment preset (auth.passkeys.rpid) when set, else the one an admin
	// saves under Settings > Authentication; until one is in force, passkey
	// ceremonies answer 409 passkeys_not_configured.
	pk := cfg.Auth.Passkeys
	passkeyHosts := passkey.NewHostnames(passkey.Config{RPID: pk.RPID, Origins: pk.Origins, DisplayName: pk.RPDisplayName()},
		settingsService)
	// A preset is remembered as the saved hostname, so removing it later
	// keeps passkeys working instead of locking passwordless accounts out.
	if wrote, err := passkeyHosts.RememberPreset(ctx); err != nil {
		logger.Warn("remembering the preset passkey hostname", "error", err)
	} else if wrote {
		logger.Info("remembered the preset passkey hostname in settings", "rpId", pk.RPID)
	}
	passkeyService := passkey.NewWithHostnames(passkeyHosts, passkeyStore, userStore)
	go passkey.NewProviderRefresher(providerNames, passkeyStore, pk.ProviderMetadataURL, logger).
		FetchWhileConfigured(passkeyHosts).Run(ctx)

	// Warn when stored passkeys or passwordless accounts are stranded by the
	// hostname in force (passkey plan R3): passkeys bound to another
	// hostname, or accounts with no password while no hostname is set. A
	// failed read is logged and startup continues.
	if inv, err := passkeyStore.PasskeyInventory(ctx); err != nil {
		logger.Warn("checking stored passkeys against the passkey hostname", "error", err)
	} else if rp, err := passkeyHosts.Current(ctx); err != nil && !errors.Is(err, passkey.ErrNotConfigured) {
		logger.Warn("reading the passkey hostname", "error", err)
	} else {
		for _, w := range auth.CheckPasskeyHealth(inv, rp.RPID, err == nil).Warnings(rp.RPID) {
			logger.Warn(w)
		}
	}
	rbacChecker := auth.NewRBACChecker(k8sClient, logger)
	oidcStateStore := auth.NewOIDCStateStore()
	if os.Getenv("KUBECENTER_ACCESS_PILOT_DIR") != "" {
		oidcStateStore = appstore.NewAccessOIDCStateStore(dbPool, cfg.DataEncryptionKey())
	}
	oidcStateStore.StartCleanup(ctx, time.Minute)

	// Create auth provider registry
	authRegistry := auth.NewProviderRegistry()
	authRegistry.RegisterCredential("local", "Local Accounts", localAuth)

	// Register configured OIDC providers
	for _, oidcCfg := range cfg.Auth.OIDC {
		oidcProvider, err := auth.NewOIDCProvider(ctx, oidcCfg, oidcStateStore, logger)
		if err != nil {
			logger.Error("failed to initialize OIDC provider", "id", oidcCfg.ID, "error", err)
			continue
		}
		authRegistry.RegisterOIDC(oidcCfg.ID, oidcProvider)
		logger.Info("registered OIDC provider", "id", oidcCfg.ID, "issuer", oidcCfg.IssuerURL)
	}

	// Register configured LDAP providers
	for _, ldapCfg := range cfg.Auth.LDAP {
		ldapProvider := auth.NewLDAPProvider(ldapCfg, logger)
		authRegistry.RegisterCredential(ldapCfg.ID, ldapCfg.DisplayName, ldapProvider)
		logger.Info("registered LDAP provider", "id", ldapCfg.ID, "url", ldapCfg.URL)
	}

	var rateLimiter *middleware.RateLimiter
	if cfg.Dev {
		rateLimiter = middleware.NewRateLimiterWithRate(60, time.Minute) // relaxed for dev
	} else {
		rateLimiter = middleware.NewRateLimiter() // 5 req/min for production
	}
	rateLimiter.StartCleanup(ctx)
	rateLimiter.SetAuditLogger(auditLogger) // issue #276: surface 429s in audit
	// Public passkey ceremonies get their own per-IP bucket (passkey plan
	// KTD10), so the browser's conditional UI does not spend sign-in's.
	passkeyRateLimiter := middleware.NewRateLimiterWithRate(server.PasskeyCeremonyRate, time.Minute)
	passkeyRateLimiter.StartCleanup(ctx)
	passkeyRateLimiter.SetAuditLogger(auditLogger)
	// Token refresh gets its own per-IP bucket: the web client refreshes on
	// every full page load, which the sign-in bucket cannot absorb.
	refreshRateLimiter := middleware.NewRateLimiterWithRate(server.RefreshTokenRate, time.Minute)
	refreshRateLimiter.StartCleanup(ctx)
	refreshRateLimiter.SetAuditLogger(auditLogger)
	yamlRateLimiter := middleware.NewRateLimiterWithRate(yamlRateLimit(cfg.Dev))
	yamlRateLimiter.StartCleanup(ctx)
	yamlRateLimiter.SetAuditLogger(auditLogger)
	// Dedicated bucket for /changes/* (receipt reads and 5s verification polling)
	// so polling cannot starve /yaml/apply. See changesRateLimit.
	changesRateLimiter := middleware.NewRateLimiterWithRate(changesRateLimit(cfg.Dev))
	changesRateLimiter.StartCleanup(ctx)
	changesRateLimiter.SetAuditLogger(auditLogger)
	// Dedicated per-user bucket for /incidents/* (Release D), sized like the
	// /changes one: a cold incident read costs up to 20 access checks. Dev
	// gets the same 10x multiplier changesRateLimit applies.
	incidentsRate := server.DefaultIncidentsRateLimit
	if cfg.Dev {
		incidentsRate *= 10
	}
	incidentsRateLimiter := middleware.NewRateLimiterWithRate(incidentsRate, time.Minute)
	incidentsRateLimiter.StartCleanup(ctx)
	incidentsRateLimiter.SetAuditLogger(auditLogger)

	// Initialize monitoring discoverer and start background discovery
	monDiscoverer := monitoring.NewDiscoverer(k8sClient, cfg.Monitoring, logger)
	go monDiscoverer.RunDiscoveryLoop(ctx)

	monHandler := &monitoring.Handler{
		Discoverer:    monDiscoverer,
		AccessChecker: accessChecker,
		Logger:        logger,
	}
	// With a database, remote clusters resolve Prometheus through their
	// metrics bindings. Set before server.New so the server's dashboard
	// adapters reuse this resolver instead of building a binding-less one.
	if clusterMetricsStore != nil {
		monHandler.Resolver = monitoring.NewClientResolver(monDiscoverer, server.NewMetricsBindingReader(clusterMetricsStore), logger)
	}

	// Initialize Loki discoverer and start background discovery
	lokiDiscoverer := loki.NewDiscoverer(k8sClient, cfg.Loki, logger)
	go lokiDiscoverer.RunDiscoveryLoop(ctx)

	lokiHandler := &loki.Handler{
		Discoverer:    lokiDiscoverer,
		AccessChecker: accessChecker,
		Logger:        logger,
	}

	logQueryLimiter := middleware.NewRateLimiterWithRate(30, time.Minute)
	logQueryLimiter.StartCleanup(ctx)
	logQueryLimiter.SetAuditLogger(auditLogger)

	// Multi-cluster routing — always construct (nil store = local-only fallback).
	// Built before the feature handlers below so each can route per-request
	// calls to the selected cluster (R-8).
	dbEncKey := cfg.DataEncryptionKey()
	if cfg.Database.URL != "" && cfg.Database.EncryptionKey == "" {
		logger.Warn("database.encryptionkey is unset, so stored credentials are encrypted with the JWT secret: rotating that secret makes remote clusters and stored tokens unreadable. Set KUBECENTER_DATABASE_ENCRYPTIONKEY to the current JWT secret to keep them, then rotate freely")
	}
	privateEndpoints, err := k8s.ParsePrivateEndpoints(cfg.PrivateEndpoints)
	if err != nil {
		logger.Error("invalid private cluster endpoint policy", "error", err)
		os.Exit(1)
	}
	clusterRouter := k8s.NewClusterRouter(k8sClient, clusterStore, dbEncKey, logger)
	clusterRouter.SetPrivateEndpoints(privateEndpoints)
	pilot, err := preparePilot(os.Getenv("KUBECENTER_ACCESS_PILOT_DIR"), appstore.NewAccessStore(dbPool), clusterStore, clusterRouter, k8sClient.BaseConfig(), cfg.AI.Enabled)
	if err != nil {
		logger.Error("invalid managed access configuration", "error", err)
		os.Exit(1)
	}
	if aiService != nil {
		aiService.Clients = clusterRouter
		aiService.Session = server.NewAISessionResolver(sessions, authRegistry, userStore, passkeyService, settingsService, logger)
		collector := native.Collector{Clients: clusterRouter, Authorize: aiService.AuthorizeCollection}
		aiService.Agents.Tools = collector.Tools()
		scheduler := ai.NewScheduler(aiStore, ai.DefaultPressurePolicy())
		aiService.Pause = ai.NewPauseController(ctx, aiStore, scheduler)
		aiService.Operations = aiOperations(aiStore, aiPool, scheduler, cfg.AI.WorkerEnabled)
		if cfg.AI.WorkerEnabled {
			engine := ai.NewInvestigations(aiService, aiStore)
			engine.Session = aiService.Session
			if err := configureInvestigationProviders(engine, aiService.Router, os.Getenv("KUBECENTER_AI_INVESTIGATION_BINDINGS_FILE")); err != nil {
				logger.Error("AI investigation bindings invalid, investigations unavailable")
			} else {
				aiService.Investigations = engine
				aiService.Transfers = engine
				observer := ai.NewPressureObserver(scheduler, aiPool.Ping, baseCS.CoreV1().Nodes())
				go recoverutil.Safe(logger, "AI pressure observer", func() { observer.Run(ctx) })
				var worker server.WorkerDispatch = engine
				if path := os.Getenv("KUBECENTER_AI_MONITOR_IDENTITIES_FILE"); path != "" {
					owner := server.NewMonitorOwner(userStore, passkeyService, settingsService, logger)
					paused := func() bool { return aiService.Pause.Paused() || scheduler.Pressure().Paused }
					monitors = &monitor.MonitorService{
						Pause: aiService.Pause,
						Store: aiStore, Authority: monitor.NewAuthority(aiService, path, owner),
						Send: monitor.NewDispatch(aiService, aiStore, engine.Prepare),
						// Worker claims already consume the scheduler's gradual recovery permits.
						Paused:  func() bool { p := scheduler.Pressure(); return aiService.Pause.Paused() || p.Paused && !p.Recovering },
						Deliver: monitor.NewDelivery(aiStore, monitorNotifier.Load, cfg.Incidents.RetentionDays),
					}
					collection := &monitor.Scheduler{Service: monitors, Store: aiStore, Read: monitor.NewCollection(monitors, clusterRouter), Paused: paused}
					go recoverutil.Safe(logger, "AI monitor collection", func() {
						collection.RunCollection(ctx, func() { logger.Warn("AI monitor window unavailable") })
					})
					worker = monitor.WorkerBridge{Monitors: monitors, Interactive: engine}
				}
				stopWorkers := startWorkerAPI(ctx, logger, cfg, aiStore, worker, scheduler)
				defer stopWorkers()
				go recoverutil.Safe(logger, "AI investigation expiry", func() {
					ticker := time.NewTicker(time.Second)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case now := <-ticker.C:
							engine.Sweep(ctx, now)
						}
					}
				})
			}
		}
	} else if cfg.AI.Enabled {
		logger.Warn("AI unavailable: verify PostgreSQL, dedicated AI key source and destination policy")
	}
	clusterRouter.StartCacheSweeper(ctx)
	// F#9 — wire the multi-cluster router into AccessChecker so SARs against
	// non-local clusterIDs route through the right remote API server. Without
	// this, AccessChecker would always SAR against the local cluster's RBAC
	// even when X-Cluster-ID names a remote cluster.
	accessChecker.SetClusterRouter(clusterRouter)
	// Shared "is this API installed on the selected cluster?" answers for the
	// feature handlers that read remote clusters (R-8).
	remotePresence := k8s.NewPresence(clusterRouter)
	clusterRouter.RegisterEvictHook(remotePresence.EvictCluster)

	// Per-cluster Loki: the local discoverer, remote bindings, and remote
	// in-cluster Loki reached as the user. Removing a cluster drops what it
	// found there.
	lokiHandler.Resolver = loki.NewResolver(lokiDiscoverer, clusterLogsStore, clusterRouter, logger)
	clusterRouter.RegisterEvictHook(lokiHandler.Resolver.Evict)

	// Service Mesh integration (Istio + Linkerd) — hoisted above topology so
	// the topology builder's mesh-overlay path has a route provider wired in.
	meshDisc := servicemesh.NewDiscoverer(k8sClient, logger)
	meshHandler := &servicemesh.Handler{
		K8sClient:      k8sClient,
		Discoverer:     meshDisc,
		AccessChecker:  accessChecker,
		Clients:        clusterRouter,
		Presence:       remotePresence,
		Logger:         logger,
		MonitoringDisc: monDiscoverer,
	}
	clusterRouter.RegisterEvictHook(meshHandler.EvictRemoteCache)
	// On a mesh-detection transition (install / uninstall), drop the
	// 30s route cache so the next overlay/list request returns the new
	// shape without waiting out the TTL. Mirrors the gitops/policy
	// invalidation pattern.
	meshDisc.SetOnChange(func(prev, current servicemesh.MeshType) {
		logger.Info("service mesh detection changed; invalidating cache", "prev", prev, "current", current)
		meshHandler.InvalidateCache()
	})
	go meshDisc.RunDiscoveryLoop(ctx)

	// Initialize topology graph builder. The mesh handler doubles as the
	// MeshRouteProvider for the ?overlay=mesh path; passing a nil here
	// would degrade the overlay to "unavailable" without affecting the
	// base graph.
	topoLister := topology.NewInformerLister(informerMgr)
	topoBuilder := topology.NewBuilder(topoLister, meshHandler, logger)
	topoHandler := &topology.Handler{
		Builder:       topoBuilder,
		AccessChecker: accessChecker,
		Clients:       clusterRouter,
		Logger:        logger,
	}

	// Initialize diagnostics handler
	diagHandler := &diagnostics.Handler{
		Lister:        topoLister,
		TopoBuilder:   topoBuilder,
		AccessChecker: accessChecker,
		Clients:       clusterRouter,
		Logger:        logger,
	}

	// Initialize CNI detector and run initial detection
	cniDetector := networking.NewDetector(k8sClient, informerMgr, logger)
	cniDetector.Detect(ctx)

	storageHandler := &storage.Handler{
		K8sClient:   k8sClient,
		Informers:   informerMgr,
		AuditLogger: auditLogger,
		Logger:      logger,
		Clients:     clusterRouter,
		Presence:    remotePresence,
	}
	clusterRouter.RegisterEvictHook(storageHandler.EvictRemoteCache)

	// Connect to Hubble Relay if detected
	var hubbleClient *networking.HubbleClient
	if cniInfo := cniDetector.CachedInfo(); cniInfo != nil && cniInfo.Features.HubbleRelayAddr != "" {
		hc, err := networking.NewHubbleClient(cniInfo.Features.HubbleRelayAddr)
		if err != nil {
			logger.Warn("failed to connect to hubble relay", "addr", cniInfo.Features.HubbleRelayAddr, "error", err)
		} else {
			hubbleClient = hc
			logger.Info("hubble relay connected", "addr", cniInfo.Features.HubbleRelayAddr)
		}
	}

	var agentCollector *networking.CiliumAgentCollector
	if cfg.CiliumAgent.ExecEnabled {
		agentCollector = networking.NewCiliumAgentCollector(k8sClient, auditLogger, logger, cfg.ClusterID, cfg.CiliumAgent.MaxConcurrent)
		logger.Info("cilium agent exec collector enabled")
	}

	// Initialize alerting
	alertStore := alerting.NewMemoryStore()
	go alertStore.RunPruner(ctx, cfg.Alerting.RetentionDays, logger)

	var alertNotifier *alerting.Notifier
	if cfg.Alerting.SMTP.Host != "" {
		alertNotifier = alerting.NewNotifier(cfg.Alerting.SMTP, cfg.Alerting.SMTP.From, cfg.Alerting.Recipients, cfg.Alerting.RateLimit, logger)
		go alertNotifier.Run(ctx)
	}

	alertRules := alerting.NewRulesManager(clusterRouter, remotePresence, logger)

	alertHandler := &alerting.Handler{
		Store:        alertStore,
		Notifier:     alertNotifier,
		Rules:        alertRules,
		Hub:          hub,
		AuditLogger:  auditLogger,
		Logger:       logger,
		ClusterID:    cfg.ClusterID,
		WebhookToken: cfg.Alerting.WebhookToken,
		ReadableNamespaces: func(ctx context.Context, u *auth.User) ([]string, bool, error) {
			return auth.ReadableNamespaces(ctx, rbacChecker, informerMgr.Namespaces(), u)
		},
	}
	alertHandler.SetEnabled(cfg.Alerting.Enabled)
	alertHandler.SetConfig(cfg.Alerting)

	webhookRateLimiter := middleware.NewRateLimiterWithRate(300, time.Minute)
	webhookRateLimiter.StartCleanup(ctx)
	webhookRateLimiter.SetAuditLogger(auditLogger)

	networkingHandler := &networking.Handler{
		K8sClient:      k8sClient,
		ClusterRouter:  clusterRouter,
		Clients:        clusterRouter,
		Detector:       cniDetector,
		HubbleClient:   hubbleClient,
		AuditLogger:    auditLogger,
		Logger:         logger,
		ClusterID:      cfg.ClusterID,
		AgentCollector: agentCollector,
		Streams:        networking.StreamsFrom(clusterRouter),
		Tunnels:        networking.TunnelsFrom(clusterRouter),
		Access:         accessChecker,
	}
	clusterRouter.RegisterEvictHook(networkingHandler.EvictRemoteCache)

	// Cluster health probing — background goroutine
	var clusterProber *k8s.ClusterProber
	// Pilot readiness is based solely on current agent observations,
	// including for targets migrated from legacy token registrations.
	if clusterStore != nil && pilot.access == nil {
		clusterProber = k8s.NewClusterProber(clusterStore, dbEncKey, nil, logger)
		clusterProber.SetPrivateEndpoints(privateEndpoints)
		// Background status probe of the local record; not a user request, so
		// the service account's own credentials are used (no impersonation).
		if localProbe, err := k8s.NewLocalProbeClient(k8sClient.BaseConfig()); err != nil {
			logger.Warn("local cluster status probe disabled", "error", err)
		} else {
			clusterProber.SetLocalClient(localProbe)
		}
		go clusterProber.Run(ctx)
	}

	// CRD Discovery and Handler
	var crdHandler *resources.GenericCRDHandler
	crdDiscovery, err := k8s.NewCRDDiscovery(k8sClient.BaseConfig(), k8sClient.BaseDynamicClient(), logger)
	if err != nil {
		logger.Warn("CRD discovery unavailable", "error", err)
	} else {
		crdDiscovery.Start(ctx)
		crdHandler = &resources.GenericCRDHandler{
			Discovery:     crdDiscovery,
			ClusterRouter: clusterRouter,
			AccessChecker: accessChecker, // P3-2: per-user RBAC filter for inventory + counts
			AuditLogger:   auditLogger,
			Logger:        logger,
		}
	}

	// Policy engine discovery and handler
	var policyHandler *policy.Handler
	if crdDiscovery != nil {
		policyDiscoverer := policy.NewDiscoverer(k8sClient, crdDiscovery, logger)

		policyHandler = &policy.Handler{
			K8sClient:     k8sClient,
			Discoverer:    policyDiscoverer,
			AccessChecker: accessChecker,
			Logger:        logger,
			Clients:       clusterRouter,
			Presence:      remotePresence,
		}
		clusterRouter.RegisterEvictHook(policyHandler.EvictRemoteCache)

		// Wire Policy CRD watches — Kyverno policies and reports, Gatekeeper constraint templates
		policyDiscoverer.SetOnChange(func(kyvernoAvailable, gatekeeperAvailable bool) {
			if kyvernoAvailable {
				for _, gvr := range policy.KyvernoPolicyGVRs {
					websocket.RegisterAllowedKind(gvr.Resource, gvr.Group)
					informerMgr.WatchCRD(ctx, gvr, gvr.Resource, func(obj *unstructured.Unstructured) (any, error) {
						return policy.NormalizeKyverno(obj), nil
					}, func(eventType, kind, ns, name string, obj any) {
						hub.HandleEvent(eventType, kind, ns, name, obj)
						policyHandler.InvalidateCache()
					})
				}

				websocket.RegisterAllowedKind("policyreports", "wgpolicyk8s.io")
				// PolicyReports are watched but not normalized individually — the frontend
				// re-fetches the full violation list on any report change.
				// Send a minimal sentinel (name+namespace) instead of the full CRD object
				// to avoid broadcasting managedFields and cross-namespace refs over WebSocket.
				informerMgr.WatchCRD(ctx, policy.PolicyReportGVR, "policyreports", func(obj *unstructured.Unstructured) (any, error) {
					return map[string]string{"name": obj.GetName(), "namespace": obj.GetNamespace()}, nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					policyHandler.InvalidateCache()
				})

				websocket.RegisterAllowedKind("clusterpolicyreports", "wgpolicyk8s.io")
				informerMgr.WatchCRD(ctx, policy.ClusterPolicyReportGVR, "clusterpolicyreports", func(obj *unstructured.Unstructured) (any, error) {
					return map[string]string{"name": obj.GetName(), "namespace": obj.GetNamespace()}, nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					policyHandler.InvalidateCache()
				})
			} else {
				for _, gvr := range policy.KyvernoPolicyGVRs {
					informerMgr.StopCRD(gvr)
					websocket.UnregisterAllowedKind(gvr.Resource)
				}
				informerMgr.StopCRD(policy.PolicyReportGVR)
				websocket.UnregisterAllowedKind("policyreports")
				informerMgr.StopCRD(policy.ClusterPolicyReportGVR)
				websocket.UnregisterAllowedKind("clusterpolicyreports")
			}
			if gatekeeperAvailable {
				websocket.RegisterAllowedKind("constrainttemplates", "templates.gatekeeper.sh")
				gkTemplateGVR := schema.GroupVersionResource{
					Group: "templates.gatekeeper.sh", Version: "v1", Resource: "constrainttemplates",
				}
				informerMgr.WatchCRD(ctx, gkTemplateGVR, "constrainttemplates", func(obj *unstructured.Unstructured) (any, error) {
					return map[string]string{"name": obj.GetName(), "namespace": obj.GetNamespace()}, nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					policyHandler.InvalidateCache()
				})
			} else {
				gkTemplateGVR := schema.GroupVersionResource{Group: "templates.gatekeeper.sh", Version: "v1", Resource: "constrainttemplates"}
				informerMgr.StopCRD(gkTemplateGVR)
				websocket.UnregisterAllowedKind("constrainttemplates")
			}
		})
		go policyDiscoverer.RunDiscoveryLoop(ctx)

		// Compliance trend snapshotter — records daily scores to PostgreSQL
		if complianceStore != nil {
			complianceRecorder := &policy.ComplianceRecorder{
				Store:     complianceStore,
				Fetcher:   policyHandler,
				ClusterID: cfg.ClusterID,
				Logger:    logger,
			}
			go complianceRecorder.Run(ctx)

			policyHandler.ComplianceStore = complianceStore
		}
		// Remote clusters snapshot as the background identity an admin
		// names per cluster (#608). Nil when any dependency is missing.
		if complianceIdentityStore != nil {
			policyHandler.ComplianceIdentities = complianceIdentityStore
		}
		remoteComplianceRecorder = policy.NewRemoteComplianceRecorder(complianceIdentityStore, complianceStore, clusterRouter, policyHandler, logger)
		if remoteComplianceRecorder != nil {
			go remoteComplianceRecorder.Run(ctx)
		}
	}

	// GitOps discovery and handler
	gitopsDiscoverer := gitops.NewDiscoverer(k8sClient, logger)

	gitopsHandler := &gitops.Handler{
		K8sClient:     k8sClient,
		Discoverer:    gitopsDiscoverer,
		AccessChecker: accessChecker,
		Logger:        logger,
		AuditLogger:   auditLogger,
		Clients:       clusterRouter,
		Presence:      remotePresence,
	}
	clusterRouter.RegisterEvictHook(gitopsHandler.EvictRemoteCache)

	// Wire git commit enrichment — always create cache, optionally set GitHub client
	if dbPool != nil {
		commitCache := gitprovider.NewCommitCache(dbPool, nil, logger)
		gitopsHandler.CommitCache = commitCache

		if settingsService != nil {
			if settings, err := settingsService.Get(ctx); err == nil && settings.GitHubToken != nil && *settings.GitHubToken != "" {
				ghClient, err := gitprovider.NewGitHubClient(*settings.GitHubToken, "", logger)
				if err != nil {
					logger.Warn("failed to create github client for commit enrichment", "error", err)
				} else {
					commitCache.SetGitHubClient(ghClient)
					logger.Info("git commit enrichment enabled")
				}
			}
		}
	}

	fluxNotifHandler := &notification.Handler{
		K8sClient:     k8sClient,
		AccessChecker: accessChecker,
		Logger:        logger,
		AuditLogger:   auditLogger,
		Clients:       clusterRouter,
		Presence:      remotePresence,
	}
	clusterRouter.RegisterEvictHook(fluxNotifHandler.EvictRemoteCache)

	// Wire GitOps CRD watches — when tools are discovered, start dynamic informers
	// and register kinds for WebSocket subscriptions. Events invalidate the REST cache.
	gitopsDiscoverer.SetOnChange(func(argoAvailable, fluxAvailable bool) {
		if argoAvailable {
			websocket.RegisterAllowedKind("applications", "argoproj.io")
			informerMgr.WatchCRD(ctx, gitops.ArgoApplicationGVR, "applications", func(obj *unstructured.Unstructured) (any, error) {
				return gitops.NormalizeArgoApp(obj), nil
			}, func(eventType, kind, ns, name string, obj any) {
				hub.HandleEvent(eventType, kind, ns, name, obj)
				gitopsHandler.InvalidateCache()
			})

			websocket.RegisterAllowedKind("applicationsets", "argoproj.io")
			informerMgr.WatchCRD(ctx, gitops.ArgoApplicationSetGVR, "applicationsets", func(obj *unstructured.Unstructured) (any, error) {
				return gitops.NormalizeArgoAppSet(obj), nil
			}, func(eventType, kind, ns, name string, obj any) {
				hub.HandleEvent(eventType, kind, ns, name, obj)
				gitopsHandler.InvalidateAppSetCache()
			})
		} else {
			informerMgr.StopCRD(gitops.ArgoApplicationGVR)
			websocket.UnregisterAllowedKind("applications")
			informerMgr.StopCRD(gitops.ArgoApplicationSetGVR)
			websocket.UnregisterAllowedKind("applicationsets")
		}
		if fluxAvailable {
			websocket.RegisterAllowedKind("kustomizations", "kustomize.toolkit.fluxcd.io")
			informerMgr.WatchCRD(ctx, gitops.FluxKustomizationGVR, "kustomizations", func(obj *unstructured.Unstructured) (any, error) {
				return gitops.NormalizeFluxKustomization(obj), nil
			}, func(eventType, kind, ns, name string, obj any) {
				hub.HandleEvent(eventType, kind, ns, name, obj)
				gitopsHandler.InvalidateCache()
			})

			websocket.RegisterAllowedKind("helmreleases", "helm.toolkit.fluxcd.io")
			informerMgr.WatchCRD(ctx, gitops.FluxHelmReleaseGVR, "helmreleases", func(obj *unstructured.Unstructured) (any, error) {
				return gitops.NormalizeFluxHelmRelease(obj), nil
			}, func(eventType, kind, ns, name string, obj any) {
				hub.HandleEvent(eventType, kind, ns, name, obj)
				gitopsHandler.InvalidateCache()
			})

			// Notification CRD watches — check status directly since callback doesn't carry notification flag
			status := gitopsDiscoverer.Status()
			if status.FluxCD != nil && status.FluxCD.NotificationAvailable {
				websocket.RegisterAllowedKind("flux-providers", "notification.toolkit.fluxcd.io")
				informerMgr.WatchCRD(ctx, notification.FluxProviderGVR, "flux-providers", func(obj *unstructured.Unstructured) (any, error) {
					return notification.NormalizeProvider(obj), nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					fluxNotifHandler.InvalidateProviders()
				})

				websocket.RegisterAllowedKind("flux-alerts", "notification.toolkit.fluxcd.io")
				informerMgr.WatchCRD(ctx, notification.FluxAlertGVR, "flux-alerts", func(obj *unstructured.Unstructured) (any, error) {
					return notification.NormalizeAlert(obj), nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					fluxNotifHandler.InvalidateAlerts()
				})

				websocket.RegisterAllowedKind("flux-receivers", "notification.toolkit.fluxcd.io")
				informerMgr.WatchCRD(ctx, notification.FluxReceiverGVR, "flux-receivers", func(obj *unstructured.Unstructured) (any, error) {
					return notification.NormalizeReceiver(obj), nil
				}, func(eventType, kind, ns, name string, obj any) {
					hub.HandleEvent(eventType, kind, ns, name, obj)
					fluxNotifHandler.InvalidateReceivers()
				})
			} else {
				informerMgr.StopCRD(notification.FluxProviderGVR)
				websocket.UnregisterAllowedKind("flux-providers")
				informerMgr.StopCRD(notification.FluxAlertGVR)
				websocket.UnregisterAllowedKind("flux-alerts")
				informerMgr.StopCRD(notification.FluxReceiverGVR)
				websocket.UnregisterAllowedKind("flux-receivers")
			}
		} else {
			informerMgr.StopCRD(gitops.FluxKustomizationGVR)
			websocket.UnregisterAllowedKind("kustomizations")
			informerMgr.StopCRD(gitops.FluxHelmReleaseGVR)
			websocket.UnregisterAllowedKind("helmreleases")
		}
	})
	go gitopsDiscoverer.RunDiscoveryLoop(ctx)

	// Security scanning discovery and handler
	scanDiscoverer := scanning.NewDiscoverer(k8sClient, logger)
	go scanDiscoverer.RunDiscoveryLoop(ctx)

	scanHandler := &scanning.Handler{
		Discoverer:    scanDiscoverer,
		AccessChecker: accessChecker,
		Logger:        logger,
		Clients:       clusterRouter,
		Presence:      remotePresence,
	}
	scanHandler.InitCache()
	clusterRouter.RegisterEvictHook(scanHandler.EvictRemoteCache)

	// Namespace limits handler (ResourceQuota + LimitRange management)
	// Note: Limits checker is created after notification center to enable threshold alerts
	limitsHandler := limits.NewHandler(informerMgr, accessChecker, logger)
	limitsHandler.Clients = clusterRouter
	clusterRouter.RegisterEvictHook(limitsHandler.EvictRemoteCache)
	var helmStore *helm.Store
	if dbPool != nil {
		helmStore = helm.NewStore(dbPool)
	}
	var helmRepoStore *helm.RepoStore
	if dbPool != nil {
		helmRepoStore = helm.NewRepoStore(dbPool, dbEncKey)
	}
	helmArtifactHub := helm.NewArtifactHub(helm.ArtifactHubAPI)
	helmHandler := helm.NewHandler(clusterRouter, logger, helmStore, helmArtifactHub, auditLogger)
	helmHandler.SetRepoStore(helmRepoStore) // nil without a database: no repositories
	helmHandler.SetRESTConfigs(clusterRouter)
	helmHandler.SetAccessChecker(accessChecker)
	// A shutdown cancels a running upgrade, so Helm records it failed rather than pending.
	helmHandler.SetBaseContext(ctx)
	helmHandler.SetSelfRelease(cfg.Helm.SelfReleaseName, cfg.Helm.SelfReleaseNamespace)
	clusterRouter.RegisterEvictHook(helmHandler.EvictRemoteCache)

	// Velero backup/restore handler
	veleroDiscoverer := velero.NewDiscoverer(k8sClient, logger)
	veleroHandler := velero.NewHandler(k8sClient, veleroDiscoverer, accessChecker, auditLogger, nil, clusterRouter, remotePresence, logger)
	clusterRouter.RegisterEvictHook(veleroHandler.EvictRemoteCache)

	// Rubrik Security Cloud backup provider (preview). Always built when
	// PostgreSQL is configured, which holds the connection and mappings, so
	// an admin can set it up on Settings -> Rubrik with no Helm change. No RSC
	// call is made until a connection is saved and a cluster mapped. Without
	// a database there is nowhere to keep the connection, so it stays off.
	var (
		rubrikHandler *rubrik.Handler
		rubrikStore   *appstore.RubrikStore
		rubrikService *rubrik.Service
		rubrikAccess  *rubrik.Access
	)
	if dbPool == nil || clusterStore == nil {
		logger.Warn("PostgreSQL is not configured; the Rubrik provider is off")
	} else {
		// The client secret uses the same master secret as cluster
		// credentials.
		rubrikStore = appstore.NewRubrikStore(dbPool, dbEncKey)
		rubrikClient := rubrik.NewClient(rubrik.StoreConnection{Store: rubrikStore, ID: appstore.RubrikDefaultConnectionID}, logger)
		rubrikOps := rubrik.NewOperations(rubrikClient)
		rubrikService = rubrik.NewService(rubrikOps, rubrikStore, clusterStore, appstore.RubrikDefaultConnectionID, logger, rubrikClient.Flush)
		rubrikAccess = rubrik.NewAccess(accessChecker, informerMgr.Namespaces(), cfg.Rubrik.WritesEnabled)
		h, err := rubrik.NewHandler(rubrik.HandlerDeps{
			Store:        rubrikStore,
			Clusters:     clusterStore,
			Service:      rubrikService,
			Access:       rubrikAccess,
			RSC:          rubrikOps,
			Client:       rubrikClient,
			Audit:        auditLogger,
			Logger:       logger,
			ConnectionID: appstore.RubrikDefaultConnectionID,
			// Helm's rubrik.tenantUrl: a pre-fill for the settings
			// page while no connection is saved, never stored.
			SuggestedTenantURL: cfg.Rubrik.TenantURL,
		})
		if err != nil {
			logger.Error("building the Rubrik handler failed; the Rubrik provider stays off", "error", err)
		} else {
			rubrikHandler = h
			clusterRouter.RegisterEvictHook(rubrikHandler.EvictCluster)
			logger.Info("rubrik provider on (preview)", "writesEnabled", cfg.Rubrik.WritesEnabled)
		}
	}

	// Notification center — aggregates events from all subsystems
	var notifService *notifications.NotificationService
	var notifStore *notifications.Store
	var notifCenterHandler *notifications.Handler
	var limitsChecker *limits.Checker
	if dbPool != nil {
		notifStore = notifications.NewStore(dbPool, dbEncKey)

		// Optional FCM client for mobile push. Absent credentials => nil
		// client => mobile-push channel dispatch logs a warning. This keeps
		// non-mobile deployments booting cleanly.
		fcmClient, err := notifications.LoadFCMClient(os.Getenv("KUBECENTER_FCM_CREDENTIALS_PATH"))
		if err != nil {
			logger.Warn("failed to load FCM credentials; mobile push disabled", "error", err)
			fcmClient = nil
		}

		// Assign only a non-nil notifier: a nil *alerting.Notifier stored in the
		// EmailSender interface is a non-nil interface and would defeat the
		// service's `emailSender == nil` guards.
		// Known limitation: when SMTP is unset at boot the notification center
		// has no email sender until restart (the alerting handler skips
		// UpdateConfig when Notifier is nil).
		var emailSender notifications.EmailSender
		if alertNotifier != nil {
			emailSender = alertNotifier
		}
		notifService = notifications.NewService(notifStore, hub, emailSender, fcmClient, logger)
		monitorNotifier.Store(notifService)
		notifService.Start(ctx)

		notifCenterHandler = &notifications.Handler{
			Service:     notifService,
			RBACChecker: rbacChecker,
			Namespaces:  informerMgr.Namespaces(),
			AuditLogger: auditLogger,
			Logger:      logger,
		}

		// Wire NotifService into event producers
		if clusterProber != nil {
			clusterProber.SetStatusChangeFunc(func(ctx context.Context, clusterID, oldStatus, newStatus string) {
				notifService.Emit(ctx, notifications.ClusterStatusNotification(clusterID, oldStatus, newStatus))
			})
		}
		alertHandler.NotifService = notifService
		if policyHandler != nil {
			policyHandler.NotifService = notifService
		}
		gitopsHandler.NotifService = notifService
		diagHandler.NotifService = notifService
		veleroHandler.NotifService = notifService

		// Limits checker — monitors quotas and dispatches threshold notifications
		limitsChecker = limits.NewChecker(limitsHandler, notifService, limits.DefaultCheckInterval, logger)
		limitsChecker.Start(ctx)

		// Helm version checker: on whenever PostgreSQL is. The service
		// account reads releases only in rbac.secretsReaderNamespaces; every
		// other release is checked from what users' reads recorded. Helm
		// alerts go to the release list's audience (Secret list access).
		helmChecker := helm.NewChecker(helmStore, helmArtifactHub, notifService, baseCS, cfg.Helm.SecretsReaderNamespaces, logger)
		helmChecker.SetRepoStore(helmRepoStore)
		helmChecker.Start(ctx)
		helmHandler.SetChecker(helmChecker)
		notifCenterHandler.Helm = helm.NewVisibility(accessChecker)
	}

	// Cert-Manager integration
	cmDisc := certmanager.NewDiscoverer(k8sClient, logger)
	cmHandler := certmanager.NewHandler(k8sClient, clusterRouter, remotePresence, cmDisc, accessChecker, auditLogger, notifService, logger)
	cmPoller := certmanager.NewPoller(k8sClient, cmDisc, cmHandler, notifService, logger)
	go cmPoller.Start(ctx)
	// F#8 (round-3) — wire cert-manager's per-identity remote cache into
	// ClusterRouter.EvictCluster so a cluster deletion or credential
	// update drops every identity's cached cert data in the same
	// operation. Without this hook a re-registered cluster ID could
	// briefly serve the previous tenant's certificates until the TTL
	// expired.
	clusterRouter.RegisterEvictHook(cmHandler.EvictRemoteCache)

	// Release F — backup assurance collector. Local cluster only, platform
	// ServiceAccount identity (no user token). Disabled (Start logs the reason
	// and returns) without PostgreSQL or a notification service; NewBackupAssuranceStore
	// returns nil for a nil pool. Empty holder = hostname-pid.
	veleroAssurance := veleroHandler.AttachAssurance(
		veleroDiscoverer, appstore.NewBackupAssuranceStore(dbPool),
		notifService, cfg.ClusterID, "", logger,
	)
	// Start runs outside chi's recovery middleware: recover a panic so it cannot
	// take the process down, and close assuranceDone outside the recovered
	// closure so shutdown coordination always completes.
	assuranceDone := make(chan struct{})
	go func() {
		defer close(assuranceDone)
		recoverutil.Safe(logger, "velero assurance collector", func() { veleroAssurance.Start(ctx) })
	}()

	// Rubrik poller (U10): one leased collector per mapped cluster, raising
	// Notification Center events and sweeping write operations. It runs only
	// with the provider on (the handler built, which needs PostgreSQL); it
	// makes no RSC call until a cluster is mapped. The feed's Rubrik filter (KTD11) gets the provider's
	// access rules here; it is assigned only from the non-nil *rubrik.Access
	// the handler was built with, so the interface never holds a typed nil
	// (docs/solutions/go-typed-nil-interface.md), and without it Rubrik rows
	// stay admin-only.
	rubrikPollerDone := make(chan struct{})
	if rubrikHandler != nil {
		if notifCenterHandler != nil {
			notifCenterHandler.Rubrik = rubrikAccess
		}
		rubrikPoller := rubrik.NewPoller(rubrikService, rubrikStore, "").WithSweep(rubrikStore, rubrikHandler)
		if notifService != nil {
			rubrikPoller.WithDelivery(rubrikStore, notifService, informerMgr.Namespaces())
		}
		// Start runs outside chi's recovery middleware; close the done
		// channel outside the recovered closure so shutdown always completes.
		go func() {
			defer close(rubrikPollerDone)
			recoverutil.Safe(logger, "rubrik poller", func() { rubrikPoller.Start(ctx) })
		}()
	} else {
		close(rubrikPollerDone)
	}

	// External Secrets Operator integration (Phase A — observatory; Phase D
	// — alerting + threshold annotations; Phase C — DB persistence + drift
	// history). esoHistoryStore is nil when no DB is configured, in which
	// case the poller runs Phase D's dispatch-only path with no timeline.
	var esoHistoryStore *appstore.ESOHistoryStore
	if dbPool != nil {
		esoHistoryStore = appstore.NewESOHistoryStore(dbPool)
	}
	esoDisc := externalsecrets.NewDiscoverer(k8sClient, logger)
	esoHandler := externalsecrets.NewHandler(k8sClient, clusterRouter, remotePresence, esoDisc, accessChecker, auditLogger, notifService, logger)
	clusterRouter.RegisterEvictHook(esoHandler.EvictRemoteCache)
	topoBuilder.SetESOChainProvider(esoHandler)
	// Phase F Unit 16 — per-store rate + cost panels query Prometheus
	// through the shared monitoring discoverer. Optional: handler degrades
	// to `{error: "rate metrics offline"}` when nil.
	esoHandler.MonitoringDisc = monDiscoverer
	// Release B / U14 — history read path. nil-safe: the endpoint answers
	// 503 history_unavailable when no DB is configured. The nil check is
	// load-bearing: assigning a nil *ESOHistoryStore would make a non-nil
	// interface and the endpoint would panic instead of answering 503.
	if esoHistoryStore != nil {
		esoHandler.HistoryStore = esoHistoryStore
	}
	esoHandler.ClusterID = cfg.ClusterID
	esoPoller := externalsecrets.NewPoller(
		k8sClient, esoDisc, esoHandler,
		notifService, notifStore, esoHistoryStore, cfg.ClusterID,
		logger,
	)
	go esoPoller.Start(ctx)
	if esoHistoryStore != nil {
		go func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			esoPoller.RunRetention(ctx)
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					esoPoller.RunRetention(ctx)
				}
			}
		}()
	}

	// Phase E Unit 15 — bulk refresh job model. Bulk endpoints are 503 when
	// dbPool is nil (no jobs table to persist to). On startup, reap any
	// IN-PROGRESS jobs left behind by an earlier crash so the UI doesn't
	// show them as forever-running.
	//
	// CompleteOrphans is single-replica safe only — it reaps every IN-
	// PROGRESS row regardless of whether another replica is actively
	// processing. The Helm chart pins this deployment to one replica.
	if dbPool != nil {
		esoBulkStore := appstore.NewESOBulkJobStore(dbPool)
		if reaped, err := esoBulkStore.CompleteOrphans(ctx); err != nil {
			logger.Warn("eso bulk: orphan-reap failed", "error", err)
		} else if reaped > 0 {
			logger.Info("eso bulk: completed orphan jobs from prior run", "count", reaped)
		}
		esoBulkWorker := externalsecrets.NewBulkWorker(esoBulkStore, k8sClient, esoHandler, logger)
		esoHandler.BulkJobStore = esoBulkStore
		esoHandler.BulkWorker = esoBulkWorker
		esoBulkWorker.Start(ctx)

		// Hourly retention sweep for completed bulk-refresh job rows.
		// 30-day window — bulk jobs are far less interesting historically
		// than per-ES sync history (which retains 90d). See todo #341.
		go func() {
			runCleanup := func() {
				defer func() {
					if r := recover(); r != nil {
						logger.Error("eso bulk retention panic recovered", "panic", r)
					}
				}()
				deleted, err := esoBulkStore.Cleanup(ctx, 30)
				if err != nil {
					logger.Warn("eso bulk retention sweep failed", "error", err)
					return
				}
				if deleted > 0 {
					logger.Info("eso bulk retention swept", "deleted", deleted)
				}
			}
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			runCleanup()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runCleanup()
				}
			}
		}()
	}

	// Tracked changes (Release E). Receipts require PostgreSQL; with no dbPool the
	// /changes routes are not registered and ChangesService stays nil, so tracked
	// apply is unavailable while the untracked /yaml/apply path is unaffected.
	//
	// gitopsHandler and clusterRouter are always non-nil here, so they cross the
	// interface parameters as real values. Anything that may be absent must be
	// passed as an untyped nil: a nil *gitops.Handler inside OwnershipResolver is
	// a non-nil interface and would panic instead of answering 503.
	var changesService *changes.Service
	var changesHandler *changes.Handler
	var changesDone chan struct{}
	if dbPool != nil {
		receiptStore := appstore.NewChangeReceiptStore(dbPool)
		changesService = changes.NewService(receiptStore, logger)
		changesHandler = changes.NewHandler(changesService, receiptStore, gitopsHandler,
			clusterRouter, accessChecker, logger)
		changesHandler.SetVerificationAudit(server.ChangesVerificationAudit(auditLogger, logger))

		// Startup runs one bounded reconcile (receiptSweeper.reconcileOnBoot) so
		// the listener is never delayed by retention work; the first retention
		// pass and every later sweep run in the background loop. See
		// receipt_sweep.go for the bounds and the rolling-update reasoning.
		sweeper := newReceiptSweeper(receiptStore, cfg.Changes.ReceiptRetentionDays, logger)
		sweeper.reconcileOnBoot(ctx)
		changesDone = make(chan struct{})
		go sweeper.run(ctx, changesDone)
	}

	// Persistent incident investigations (Release D). The handler is
	// constructed unconditionally; its store fields stay nil when no database
	// is configured, and every /incidents endpoint then answers 503
	// incident_persistence_unavailable rather than disappearing behind a 404
	// (R3, correction C4).
	//
	// The evidence collector (U22b) runs the three local-cluster sources
	// under the configured limits (plan A-6; KUBECENTER_INCIDENTS_*, clamped
	// and logged by incidents.ResolveSettings). Every source SAR-gates its reads with the capturing
	// user's identity through accessChecker and reads through that user's
	// impersonated client (k8sClient); the diagnostics source reads related
	// objects through the same informer lister the diagnostics endpoint
	// uses; the object and events sources resolve API versions through the
	// local RESTMapper (capture is local-only, plan A-12). Redaction runs
	// inside the sources at the per-item bound before anything is measured.
	//
	// incidentLimits is the ONE value the redactor, the collector and the
	// handler are built from: the handler passes it to InsertBatch and
	// derives the capture budget from it, so it must be exactly what the
	// collector validated and bounds itself with. It comes from the resolved
	// configuration, so the redactor, collector, InsertBatch limits and the
	// capture timeout all use the configured values from one source. Every
	// out-of-range configured value is corrected and logged by ResolveSettings.
	incidentSettings := incidents.ResolveSettings(cfg.Incidents, logger)
	incidentLimits := incidentSettings.Limits
	incidentRedactor, err := incidents.NewRedactor(incidentLimits.MaxItemBytes)
	if err != nil {
		logger.Error("incident redactor configuration invalid", "error", err)
		os.Exit(1)
	}
	incidentCollector, err := incidents.NewCollector([]incidents.Source{
		incidents.NewDiagnosticsSource(topoLister, accessChecker, incidentRedactor, logger),
		incidents.NewObjectSource(k8sClient, k8sClient.RESTMapper(), accessChecker, incidentRedactor, logger),
		incidents.NewEventsSource(k8sClient, k8sClient.RESTMapper(), accessChecker, incidentRedactor, logger),
	}, incidentLimits, logger)
	if err != nil {
		logger.Error("incident collector configuration invalid", "error", err)
		os.Exit(1)
	}
	var incidentStore *appstore.IncidentStore
	var incidentEvidenceStore *appstore.IncidentEvidenceStore
	var incidentGrantStore *appstore.IncidentGrantStore
	if dbPool != nil {
		incidentStore = appstore.NewIncidentStore(dbPool)
		incidentEvidenceStore = appstore.NewIncidentEvidenceStore(dbPool)
		incidentGrantStore = appstore.NewIncidentGrantStore(dbPool)
	}
	incidentsHandler := incidents.NewHandler(
		incidentStore, incidentEvidenceStore, incidentGrantStore, incidentCollector, incidentLimits,
		accessChecker, auditLogger, logger,
	)
	incidentsHandler.SetRetentionDays(incidentSettings.RetentionDays)
	logger.Info("incident retention configured", "retentionDays", incidentSettings.RetentionDays)
	if incidentStore != nil {
		// Plain go statement by design: Retainer.RunLoop owns no WaitGroup or
		// counted channel and returns on ctx cancel (see its doc comment).
		go incidents.NewRetainer(incidentStore, incidentSettings.RetentionDays, logger).
			WithLoweringConfirmed(incidentSettings.RetentionLoweringConfirmed).RunLoop(ctx)
	}

	// Gateway API integration
	gwDisc := gateway.NewDiscoverer(k8sClient, logger)
	gwHandler := gateway.NewHandler(k8sClient, gwDisc, accessChecker, clusterRouter, remotePresence, logger)
	clusterRouter.RegisterEvictHook(gwHandler.EvictRemoteCache)

	// Personal preferences (saved views + resource pins).
	//
	// dbPool is non-nil by construction here: this binary exits above when no
	// database is configured, because local accounts require one. The nil
	// check mirrors the esoHistoryStore pattern and keeps the wiring honest
	// if that ever changes — it is a backstop, not a supported runtime mode.
	//
	// The handler is built unconditionally so the routes register either way.
	// With a nil store it answers 503 "database_unavailable" on every endpoint
	// rather than chi's bare 404, which a client cannot tell apart from "no
	// such record"; that contract is exercised by the handler's own tests.
	var prefStore *appstore.PreferenceStore
	if dbPool != nil {
		prefStore = appstore.NewPreferenceStore(dbPool)
	}
	preferencesHandler := &preferences.Handler{
		Store:       prefStore,
		AuditLogger: auditLogger,
		Logger:      logger,
		// A dashboard layout can name a namespace as a widget parameter, and
		// that parameter is re-authorized on every read: a layout saved while
		// the user had access to a namespace must stop showing it once that
		// access is gone. Without a checker the read path withholds every
		// namespaced placement rather than serving one it cannot check.
		AccessChecker: accessChecker,
		// Names the clusters in the cross-cluster layout listing. Read-only
		// and best effort: without it the copy rows fall back to raw cluster
		// ids, which for a remote cluster is 16 random bytes in hex.
		Clusters: clusterStore,
	}

	// Ready state: true after informer sync, false during shutdown
	var ready atomic.Bool
	ready.Store(true)

	// Create HTTP server
	srv := server.New(server.Deps{
		Pilot:                  pilot.access,
		AI:                     aiService,
		Monitors:               monitors,
		Config:                 cfg,
		K8sClient:              k8sClient,
		Informers:              informerMgr,
		Logger:                 logger,
		TokenManager:           tokenManager,
		TokenValidator:         auth.NewTokenValidator(tokenManager, userStore),
		LocalAuth:              localAuth,
		AuthRegistry:           authRegistry,
		ShadowInventory:        shadowInventory,
		OIDCStateStore:         oidcStateStore,
		Sessions:               sessions,
		StepUpGrants:           stepUpGrants,
		Passkeys:               passkeyService,
		PasskeyAccounts:        passkeyStore,
		ProviderNames:          providerNames,
		PasskeyRateLimiter:     passkeyRateLimiter,
		RefreshRateLimiter:     refreshRateLimiter,
		RBACChecker:            rbacChecker,
		AuditLogger:            auditLogger,
		ClusterStore:           clusterStore,
		ClusterRouter:          clusterRouter,
		ClusterProber:          clusterProber,
		SettingsService:        settingsService,
		RateLimiter:            rateLimiter,
		YAMLRateLimiter:        yamlRateLimiter,
		ChangesRateLimiter:     changesRateLimiter,
		IncidentsRateLimiter:   incidentsRateLimiter,
		Hub:                    hub,
		MonitoringHandler:      monHandler,
		LokiHandler:            lokiHandler,
		TopologyHandler:        topoHandler,
		StorageHandler:         storageHandler,
		NetworkingHandler:      networkingHandler,
		AlertingHandler:        alertHandler,
		DiagnosticsHandler:     diagHandler,
		PolicyHandler:          policyHandler,
		GitOpsHandler:          gitopsHandler,
		ChangesHandler:         changesHandler,
		ChangesService:         changesService,
		IncidentsHandler:       incidentsHandler,
		FluxNotifHandler:       fluxNotifHandler,
		NotifCenterHandler:     notifCenterHandler,
		NotifCenterService:     notifService,
		PreferencesHandler:     preferencesHandler,
		ScanningHandler:        scanHandler,
		LimitsHandler:          limitsHandler,
		HelmHandler:            helmHandler,
		VeleroHandler:          veleroHandler,
		RubrikHandler:          rubrikHandler,
		CertManagerHandler:     cmHandler,
		ExternalSecretsHandler: esoHandler,
		GatewayHandler:         gwHandler,
		ServiceMeshHandler:     meshHandler,
		CRDHandler:             crdHandler,
		LogQueryLimiter:        logQueryLimiter,
		WebhookRateLimiter:     webhookRateLimiter,
		AccessChecker:          accessChecker,
		ReadyFn:                ready.Load,
		DBPing:                 dbPing,

		ComplianceIdentityStore:  complianceIdentityStore,
		RemoteComplianceRecorder: remoteComplianceRecorder,
	})
	// The binding admin API writes through the store and evicts from the
	// resolver every metrics consumer shares. Without a database both stay
	// nil and the binding routes answer 503.
	if clusterMetricsStore != nil {
		srv.ClusterMetricsStore = clusterMetricsStore
		srv.MetricsResolver = monHandler.Resolver
	}
	// The Loki binding admin API likewise writes through its store and
	// evicts from the log search resolver.
	if clusterLogsStore != nil {
		srv.ClusterLogsStore = clusterLogsStore
		srv.LokiResolver = lokiHandler.Resolver
	}
	httpServer := srv.HTTPServer()
	runtimeSnapshot(logger, "http_start")
	go observeRuntime(ctx, logger)

	// Start HTTP server — use errCh instead of os.Exit in goroutine
	// to avoid bypassing defers
	errCh := make(chan error, 2)
	if err := pilot.start(ctx, errCh); err != nil {
		logger.Error("cannot activate access policy", "error", err)
		os.Exit(1)
	}
	go func() {
		logger.Info("http server listening", "port", cfg.Server.Port)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// Wait for shutdown signal or server error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("http server error", "error", err)
		stop()
	}

	ready.Store(false)

	// Graceful shutdown
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if pilot.listener != nil {
		if err := pilot.listener.Shutdown(shutdownCtx); err != nil {
			logger.Error("managed sync shutdown", "error", err)
		}
	}

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("http server shutdown error", "error", err)
	}

	// Stop background checkers
	if limitsChecker != nil {
		limitsChecker.Stop()
	}

	// Let the assurance collector hand its lease back before the process (and
	// the deferred DB close) goes away; Start's release is itself bounded at 2s.
	select {
	case <-assuranceDone:
	case <-time.After(3 * time.Second):
		logger.Warn("backup assurance collector did not stop in time; its lease will expire")
	}
	// Likewise the Rubrik poller's cluster leases.
	select {
	case <-rubrikPollerDone:
	case <-time.After(3 * time.Second):
		logger.Warn("rubrik poller did not stop in time; its leases will expire")
	}

	// The receipt sweep loop exits on ctx; wait briefly so no database call is
	// in flight when the pool closes. Each sweep call is bounded at 30s, but the
	// wait is shorter: a call still in flight at the deadline is cancelled with
	// ctx, and the warning below only records that it had not returned yet.
	if changesDone != nil {
		select {
		case <-changesDone:
		case <-time.After(3 * time.Second):
			logger.Warn("changes receipt sweep did not stop in time")
		}
	}

	// Flush pending audit log entries
	if pgLogger, ok := auditLogger.(*audit.PostgresLogger); ok {
		pgLogger.Close()
	}

	logger.Info("kubecenter stopped")
}

package server

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/rubrik"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/wizard"
)

func (s *Server) registerRoutes() {
	// Public routes — no auth, no CSRF
	s.Router.Get("/healthz", s.handleHealthz)
	s.Router.Get("/readyz", s.handleReadyz)

	// WebSocket routes — no timeout middleware (long-lived connections).
	// Auth is handled in-band via the first message, not via middleware.
	//
	// F#6 (security audit 2026-05-22 round-2): All WS routes now run under
	// the WSClusterContext middleware so middleware.ClusterIDFromContext
	// reads the X-Cluster-ID upgrade header instead of always returning
	// "local". The per-handler remote-cluster gates (F#1 + F#9 plumbing in
	// handle_ws_logs, handle_ws_logs_search, etc.) were inert before this
	// fix — they always saw "local" and silently routed remote-targeted WS
	// requests to the local cluster.
	s.Router.Group(func(r chi.Router) {
		if s.Pilot != nil {
			return
		}
		r.Use(middleware.WSClusterContext)

		if s.Hub != nil {
			r.Get("/api/v1/ws/resources", s.handleWSResources)
		}

		// Hubble flow WebSocket — auth in-band (same as resource WS), no
		// timeout. Always mounted: the stream names its cluster in-band, so
		// whether the local cluster has Hubble is answered in-band too
		// (hubble_unavailable), and a remote cluster never needs it (#608 R12).
		r.Get("/api/v1/ws/flows", s.handleWSFlows)

		// Loki log search WebSocket — auth in-band, no timeout
		if s.LokiHandler != nil {
			r.Get("/api/v1/ws/logs-search", s.handleWSLogsSearch)
		}

		// Pod log streaming WebSocket — auth in-band (same as resource WS), no timeout
		if s.ResourceHandler != nil {
			r.Get("/api/v1/ws/logs/{namespace}/{pod}/{container}", s.handleWSLogs)
		}
	})

	// Pod exec WebSocket — no timeout. Auth is in-band (wsExecHandler).
	if s.Pilot == nil && s.ResourceHandler != nil {
		s.Router.Get("/api/v1/ws/exec/{namespace}/{name}/{container}", s.wsExecHandler().ServeHTTP)
	}

	s.Router.Route("/api/v1", func(r chi.Router) {
		// Apply timeout to REST routes (not globally, to avoid killing WebSocket connections)
		r.Use(chimw.Timeout(s.Config.Server.RequestTimeout))

		// The frontend's own pods read the client IP proxy list here; it
		// answers no one else (handleInternalClientIPProxies).
		r.Get("/internal/client-ip-proxies", s.handleInternalClientIPProxies)

		// Public auth routes — rate limited where needed, no auth required
		r.Route("/auth", func(ar chi.Router) {
			ar.With(middleware.RateLimit(s.RateLimiter)).Post("/login", s.handleLogin)
			ar.With(middleware.RateLimit(s.RefreshRateLimiter)).Post("/refresh", s.handleRefresh)
			ar.Post("/logout", s.handleLogout)
			ar.Get("/providers", s.handleAuthProviders)

			// OIDC routes — redirect-based flow, rate limited
			ar.With(middleware.RateLimit(s.RateLimiter)).Get("/oidc/{providerID}/login", s.handleOIDCLogin)
			// The callback serves sign-in and step-up flows. Only sign-in
			// (and any unknown state) is behind the login limiter; a
			// step-up flow was already counted per user when it started.
			ar.Get("/oidc/{providerID}/callback", s.routeOIDCCallback(
				middleware.RateLimit(s.RateLimiter)(http.HandlerFunc(s.handleOIDCCallback))))
			// Mobile body-mode exchange — mobile clients generate PKCE +
			// nonce + state client-side and POST the authorization code
			// here. Response is JSON-only (no Set-Cookie). Shares the
			// login rate-limit bucket.
			ar.With(middleware.RateLimit(s.RateLimiter)).Post("/oidc/{providerID}/mobile-exchange", s.handleOIDCMobileExchange)
			// Mobile auth-config — returns the OIDC authorization endpoint,
			// client id, and scopes the mobile client needs to build the
			// authorization URL with its own PKCE + state + nonce. No
			// client secret is returned. Shares the login rate-limit bucket.
			ar.With(middleware.RateLimit(s.RateLimiter)).Get("/oidc/{providerID}/mobile-config", s.handleOIDCMobileConfig)

			// Passkey sign-in (passkey plan U10). Its own per-IP limiter,
			// counted before the header checks so refused requests still
			// spend it (KTD10). Every ceremony answers 409
			// passkeys_not_configured until a passkey hostname is in force.
			// The passkey service is always wired in main; only handler tests
			// build a server without one.
			if s.Passkeys != nil {
				ar.Route("/passkey", func(pr chi.Router) {
					pr.Use(middleware.RateLimit(s.PasskeyRateLimiter), requirePasskeyRequest, s.requirePasskeyHostname)
					pr.Post("/login/begin", s.handlePasskeyLoginBegin)
					pr.Post("/login/finish", s.handlePasskeyLoginFinish)
					// Redeeming an enrollment link (U19, KTD11).
					pr.Post("/enroll/begin", s.handleEnrollBegin)
					pr.Post("/enroll/finish", s.handleEnrollFinish)
					// The first admin registers a passkey during setup
					// (U19, R13, KTD19); the setup gate still applies.
					pr.Post("/setup/begin", s.handleSetupPasskeyBegin)
					pr.Post("/setup/finish", s.handleSetupPasskeyFinish)
				})
			}
		})

		// Setup — rate limited, no auth
		r.With(middleware.RateLimit(s.RateLimiter)).Post("/setup/init", s.handleSetupInit)
		r.Get("/setup/status", s.handleSetupStatus)

		// Managed installations expose only explicitly classified routes.
		// Never register a second path through legacy clients or informers.
		if s.Pilot != nil {
			s.registerManagedRoutes(r)
			return
		}

		// Alertmanager webhook — bearer token auth (not JWT), dedicated rate limiter
		if s.AlertingHandler != nil {
			webhookRL := s.WebhookRateLimiter
			if webhookRL == nil {
				webhookRL = s.RateLimiter
			}
			r.With(middleware.RateLimit(webhookRL)).Post("/alerts/webhook", s.AlertingHandler.HandleWebhook)
		}

		// Grafana reverse-proxy — admin only, mounted OUTSIDE the Bearer-only
		// authenticated group below. Authenticated via cookie OR bearer so
		// browser navigations / iframes (which can't send the Authorization
		// header) can load embedded dashboards and their sub-resources.
		if s.MonitoringHandler != nil {
			s.registerGrafanaProxyRoute(r)
		}

		// Authenticated routes — auth + CSRF enforced at the group level
		r.Group(func(ar chi.Router) {
			ar.Use(middleware.Auth(s.TokenValidator))
			ar.Use(middleware.CSRF)
			ar.Use(middleware.ClusterContext)
			if s.Config.AI.Enabled {
				s.registerAIRoutes(ar)
			}

			ar.Get("/auth/me", s.handleAuthMe)
			// The caller's own passkeys; empty for an account that is not
			// local.
			ar.Get("/auth/me/passkeys", s.handleListMyPasskeys)
			if s.Passkeys != nil {
				// Adding and removing a passkey change how the account signs
				// in (R23); renaming does not. Adding one, and what the
				// browser needs to drop passkeys the server no longer has
				// (R9), need a hostname in force.
				ar.With(s.requirePasskeyHostname, s.requireStepUp).Post("/auth/me/passkeys/begin", s.handleAddPasskeyBegin)
				ar.With(s.requirePasskeyHostname, s.requireStepUp).Post("/auth/me/passkeys/finish", s.handleAddPasskeyFinish)
				ar.Patch("/auth/me/passkeys/{id}", s.handleRenamePasskey)
				ar.With(s.requirePasskeyHostname).Get("/auth/me/passkeys/accepted", s.handleAcceptedPasskeys)
				ar.With(s.requireStepUp).Delete("/auth/me/passkeys/{id}", s.handleRemovePasskey)
			}
			// Step-up window: status, early end, and opening one by
			// re-entering a password (local, LDAP) or signing in at the
			// IdP again (OIDC; finished by the OIDC callback above), or with
			// a passkey once a passkey hostname is in force.
			ar.Get("/auth/stepup", s.handleStepUpStatus)
			ar.Delete("/auth/stepup", s.handleStepUpEnd)
			ar.Post("/auth/stepup/password", s.handleStepUpPassword)
			ar.Post("/auth/stepup/oidc/start", s.handleStepUpOIDCStart)
			if s.Passkeys != nil {
				ar.With(s.requirePasskeyHostname).Post("/auth/stepup/passkey/begin", s.handleStepUpPasskeyBegin)
				ar.With(s.requirePasskeyHostname).Post("/auth/stepup/passkey/finish", s.handleStepUpPasskeyFinish)
			}
			ar.Get("/cluster/info", s.handleClusterInfo)

			// Per-cluster, per-identity capability disclosure (U8). Deliberately
			// NOT under the admin-only /clusters group below: middleware.ClusterContext
			// (registered on this whole group, above) already admin-gates any
			// non-local X-Cluster-ID, and the handler's own path==header mismatch
			// check means a request for a remote cluster necessarily carries that
			// header — so local stays available to any authenticated user while
			// remote is still admin-only, with zero new middleware. Registered
			// unconditionally (like /cluster/info above): the handler tolerates a
			// nil ResourceHandler/ClusterStore/ClusterRouter without panicking
			// (brief A4) rather than needing a guard here.
			ar.Get("/capabilities/{clusterID}", s.handleClusterCapabilities)

			// Dashboard summary — aggregated cluster health data
			if s.ResourceHandler != nil {
				ar.Get("/cluster/dashboard-summary", s.ResourceHandler.HandleDashboardSummary)
				ar.Get("/cluster/dashboard-trends", s.ResourceHandler.HandleDashboardTrends)
			}

			// Resource routes — only registered if k8s dependencies are available
			if s.ResourceHandler != nil {
				s.registerResourceRoutes(ar)
			}

			// YAML routes — only registered if k8s dependencies are available
			if s.YAMLHandler != nil {
				s.registerYAMLRoutes(ar)
			}

			// Wizard routes — only registered if wizard handler is available
			if s.WizardHandler != nil {
				s.registerWizardRoutes(ar)
			}

			// Storage routes — only registered if storage handler is available
			if s.StorageHandler != nil {
				s.registerStorageRoutes(ar)
			}

			// Networking routes — only registered if networking handler is available
			if s.NetworkingHandler != nil {
				s.registerNetworkingRoutes(ar)
			}

			// Extension (CRD) routes
			if s.CRDHandler != nil {
				s.registerExtensionRoutes(ar)
			}

			// Monitoring routes — only registered if monitoring handler is available
			if s.MonitoringHandler != nil {
				s.registerMonitoringRoutes(ar)
			}

			// Log routes (Loki) — only registered if loki handler is available
			if s.LokiHandler != nil {
				s.registerLogRoutes(ar)
			}

			// Topology routes — only registered if topology handler is available
			if s.TopologyHandler != nil {
				s.registerTopologyRoutes(ar)
			}

			// Diagnostics routes — only registered if diagnostics handler is available
			if s.DiagnosticsHandler != nil {
				s.registerDiagnosticsRoutes(ar)
			}

			// Alerting routes (authenticated) — only registered if alerting handler is available
			if s.AlertingHandler != nil {
				s.registerAlertingRoutes(ar)
			}

			// Policy routes — only registered if policy handler is available
			if s.PolicyHandler != nil {
				s.registerPolicyRoutes(ar)
			}

			// GitOps routes — only registered if gitops handler is available
			if s.GitOpsHandler != nil {
				s.registerGitOpsRoutes(ar)
			}

			// Tracked-change routes — only registered if the changes handler is available
			if s.ChangesHandler != nil {
				s.registerChangesRoutes(ar)
			}

			// Incident routes (Release D) — registered whenever the handler
			// exists, which main.go guarantees even without a database, so a
			// no-DB deployment reports 503 "incident_persistence_unavailable"
			// rather than a bare 404 (R3, correction C4).
			if s.IncidentsHandler != nil {
				s.registerIncidentRoutes(ar)
			}

			// Security scanning routes — only registered if scanning handler is available
			if s.ScanningHandler != nil {
				s.registerScanningRoutes(ar)
			}

			// Helm release routes
			if s.HelmHandler != nil {
				s.registerHelmRoutes(ar)
			}

			// Namespace limits routes — only registered if limits handler is available
			if s.LimitsHandler != nil {
				s.registerLimitsRoutes(ar)
			}

			// Velero backup/restore routes — only registered if velero handler is available
			if s.VeleroHandler != nil {
				s.registerVeleroRoutes(ar)
			}

			// Rubrik routes — mounted only while the provider is enabled
			// (KTD12); rubrik.Mount does nothing for a nil handler.
			s.registerRubrikRoutes(ar)

			// Cert-Manager routes — only registered if cert-manager handler is available
			if s.CertManagerHandler != nil {
				s.registerCertManagerRoutes(ar)
			}

			// External Secrets Operator routes — only registered if ESO handler is available
			if s.ExternalSecretsHandler != nil {
				s.registerExternalSecretsRoutes(ar)
			}

			// Gateway API routes — only registered if gateway handler is available
			if s.GatewayHandler != nil {
				s.registerGatewayRoutes(ar)
			}

			// Service Mesh routes — only registered if service mesh handler is available
			if s.ServiceMeshHandler != nil {
				s.registerServiceMeshRoutes(ar)
			}

			// Notification center routes
			if s.NotifCenterHandler != nil {
				s.registerNotifCenterRoutes(ar)
			}

			// Personal preferences — per-user saved views and resource pins.
			// No RequireAdmin: every read and write is scoped to the calling
			// user inside the handler. Registered even when no database is
			// configured, because the handler answers 503 there and an
			// unregistered path would answer chi's bare 404 instead — which a
			// client cannot tell apart from "no such record".
			if s.PreferencesHandler != nil {
				s.registerPreferencesRoutes(ar)
			}

			// User management — admin only
			ar.Route("/users", func(ur chi.Router) {
				ur.Use(middleware.RequireAdmin)
				ur.Get("/", s.handleListUsers)
				// Passkey health for the user list's banner (R3): passkeys
				// stranded by the hostname in force, or by there being none.
				ur.Get("/passkey-health", s.handlePasskeyHealth)
				// Account changes need a step-up window (R23).
				ur.With(s.requireStepUp, middleware.RateLimit(s.RateLimiter)).Post("/", s.handleCreateUser)
				ur.With(s.requireStepUp).Delete("/{id}", s.handleDeleteUser)
				ur.With(s.requireStepUp).Put("/{id}/password", s.handleUpdateUserPassword)
				if s.Passkeys != nil {
					ur.With(s.requireStepUp).Post("/{id}/enrollment-link", s.handleIssueEnrollmentLink)
					// Seeing and revoking a user's passkeys (R19, KTD17).
					ur.Get("/{id}/passkeys", s.handleListUserPasskeys)
					ur.With(s.requireStepUp).Delete("/{id}/passkeys", s.handleRevokeUserPasskeys)
					ur.With(s.requireStepUp).Delete("/{id}/passkeys/{passkeyID}", s.handleRevokeUserPasskeys)
				}
			})

			// Audit log route — admin only
			ar.With(middleware.RequireAdmin).Get("/audit/logs", s.handleAuditLogs)

			// Application settings — admin only
			ar.Route("/settings", func(sr chi.Router) {
				sr.Use(middleware.RequireAdmin)
				sr.Get("/", s.handleGetAppSettings)
				sr.With(s.requireStepUp).Put("/", s.handleUpdateAppSettings)
				// The hostname passkeys are bound to (Settings >
				// Authentication). Changing it can strand passkeys.
				sr.Get("/passkeys", s.handleGetPasskeyHostname)
				sr.With(s.requireStepUp).Put("/passkeys", s.handleSavePasskeyHostname)
				// The proxies the frontend takes a browser's address from.
				sr.Get("/client-ip-proxies", s.handleGetClientIPProxies)
				sr.With(s.requireStepUp).Put("/client-ip-proxies", s.handleSaveClientIPProxies)
				// Admin Helm chart repositories; the password is write-only.
				if h := s.HelmHandler; h != nil {
					sr.Get("/helm-repositories", h.HandleAdminListRepositories)
					sr.With(s.requireStepUp).Post("/helm-repositories", h.HandleCreateRepository)
					sr.With(s.requireStepUp).Put("/helm-repositories/{id}", h.HandleUpdateRepository)
					sr.With(s.requireStepUp).Delete("/helm-repositories/{id}", h.HandleDeleteRepository)
				}
			})

			// Auth settings routes — admin only (prevents SSRF via test endpoints)
			ar.Route("/settings/auth", func(sr chi.Router) {
				sr.Use(middleware.RequireAdmin)
				sr.Get("/", s.handleGetAuthSettings)
				sr.Post("/test-oidc", s.handleTestOIDC)
				sr.Post("/test-ldap", s.handleTestLDAP)
			})

			// Cluster management — admin only
			s.registerClusterRoutes(ar)
		})
	})
}

// registerClusterRoutes mounts the admin-only cluster registry, including
// each remote cluster's metrics binding.
func (s *Server) registerClusterRoutes(ar chi.Router) {
	ar.Route("/admin/access/targets", func(tr chi.Router) {
		tr.Use(middleware.RequireAdmin, s.requireStepUp)
		tr.Post("/", s.handleCreatePendingTarget)
		tr.Delete("/{clusterID}", s.handleCancelPendingTarget)
	})
	ar.Route("/clusters", func(cr chi.Router) {
		cr.Use(middleware.RequireAdmin)
		cr.Get("/", s.handleListClusters)
		// Registering or removing a cluster needs a step-up window (R23).
		cr.With(s.requireStepUp).Post("/", s.handleCreateCluster)
		cr.Get("/{clusterID}", s.handleGetCluster)
		cr.With(s.requireStepUp).Delete("/{clusterID}", s.handleDeleteCluster)
		cr.Post("/{clusterID}/test", s.handleTestCluster)
		cr.With(s.requireStepUp).Put("/{clusterID}/credential", s.handleRotateClusterCredential)
		cr.Get("/{clusterID}/readiness", s.handleClusterReadiness)
		cr.Get("/{clusterID}/metrics", s.handleGetClusterMetrics)
		cr.Put("/{clusterID}/metrics", s.handlePutClusterMetrics)
		cr.Delete("/{clusterID}/metrics", s.handleDeleteClusterMetrics)
		cr.Get("/{clusterID}/logs", s.handleGetClusterLogs)
		cr.Put("/{clusterID}/logs", s.handlePutClusterLogs)
		cr.Delete("/{clusterID}/logs", s.handleDeleteClusterLogs)
		cr.Get("/{clusterID}/compliance-identity", s.handleGetComplianceIdentity)
		cr.Put("/{clusterID}/compliance-identity", s.handlePutComplianceIdentity)
		cr.Delete("/{clusterID}/compliance-identity", s.handleDeleteComplianceIdentity)
	})
}

func (s *Server) registerResourceRoutes(ar chi.Router) {
	h := s.ResourceHandler

	// Task polling endpoint (no name/namespace params to validate)
	ar.Get("/tasks/{taskID}", h.HandleGetTask)

	// Batch resource counts (no name/namespace params to validate)
	ar.Get("/resources/counts", h.HandleResourceCounts)

	// All resource routes validate {name}/{namespace} URL params
	ar.Group(func(rr chi.Router) {
		rr.Use(resources.ValidateURLParams)
		s.registerResourceEndpoints(rr, h)
	})
}

func (s *Server) registerYAMLRoutes(ar chi.Router) {
	h := s.YAMLHandler
	ar.Route("/yaml", func(yr chi.Router) {
		// Rate limit YAML operations with a dedicated, higher-limit bucket
		// (30 req/min) so that validate → diff → apply workflows don't
		// exhaust the stricter auth rate limit (5 req/min).
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		yr.Use(middleware.RateLimit(yamlRL))

		yr.Post("/validate", h.HandleValidate)
		yr.Post("/apply", h.HandleApply)
		yr.Post("/diff", h.HandleDiff)
		yr.Get("/export/{kind}/{namespace}/{name}", h.HandleExport)
	})
}

func (s *Server) registerWizardRoutes(ar chi.Router) {
	h := s.WizardHandler
	ar.Route("/wizards", func(wr chi.Router) {
		// Share YAML rate limiter (30 req/min) for wizard preview endpoints
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		wr.Use(middleware.RateLimit(yamlRL))

		// Which optional wizard fields the selected cluster accepts (dry-run probe).
		if s.WizardFeatures != nil {
			wr.Get("/features", s.WizardFeatures.HandleFeatures)
		}

		wr.Post("/deployment/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.DeploymentInput{} }))
		wr.Post("/service/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.ServiceInput{} }))
		wr.Post("/storageclass/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.StorageClassInput{} }))
		wr.Post("/rolebinding/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.RoleBindingInput{} }))
		wr.Post("/pvc/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.PVCInput{} }))
		wr.Post("/snapshot/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.SnapshotInput{} }))
		wr.Post("/scheduled-snapshot/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.ScheduledSnapshotInput{} }))
		wr.Post("/configmap/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.ConfigMapInput{} }))
		wr.Post("/secret/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.SecretInput{} }))
		wr.Post("/ingress/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.IngressInput{} }))
		wr.Post("/job/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.JobInput{} }))
		wr.Post("/cronjob/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.CronJobInput{} }))
		wr.Post("/daemonset/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.DaemonSetInput{} }))
		wr.Post("/statefulset/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.StatefulSetInput{} }))
		wr.Post("/networkpolicy/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.NetworkPolicyInput{} }))
		wr.Post("/hpa/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.HPAInput{} }))
		wr.Post("/pdb/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.PDBInput{} }))
		wr.Post("/policy/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.PolicyWizardInput{} }))
		wr.Post("/namespace-limits/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.NamespaceLimitsInput{} }))
		wr.Post("/velero-backup/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.VeleroBackupInput{} }))
		wr.Post("/velero-restore/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.VeleroRestoreInput{} }))
		wr.Post("/velero-schedule/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.VeleroScheduleInput{} }))
		wr.Post("/certificate/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.CertificateInput{} }))
		wr.Post("/issuer/preview", h.HandlePreview(func() wizard.WizardInput {
			return &wizard.IssuerInput{Scope: wizard.IssuerScopeNamespaced}
		}))
		wr.Post("/cluster-issuer/preview", h.HandlePreview(func() wizard.WizardInput {
			return &wizard.IssuerInput{Scope: wizard.IssuerScopeCluster}
		}))
		wr.Post("/external-secret/preview", h.HandlePreview(func() wizard.WizardInput { return &wizard.ExternalSecretInput{} }))
		wr.Post("/secret-store/preview", h.HandlePreview(func() wizard.WizardInput {
			return &wizard.SecretStoreInput{Scope: wizard.StoreScopeNamespaced}
		}))
		wr.Post("/cluster-secret-store/preview", h.HandlePreview(func() wizard.WizardInput {
			return &wizard.SecretStoreInput{Scope: wizard.StoreScopeCluster}
		}))
	})
}

// registerGrafanaProxyRoute mounts the Grafana reverse-proxy with cookie-or-bearer
// auth + admin gate, separate from the Bearer-only authenticated group. The
// proxy is reached by browser navigations / iframes (the dashboards page opens
// /monitoring/grafana/proxy/<d.url> in a new tab), which cannot carry the
// Authorization header; the path-scoped grafana_proxy_token cookie authenticates
// them and every sub-resource Grafana subsequently loads through the proxy.
//
// Method narrowing (Phase 2, F#25): only GET and HEAD are registered. Write
// methods return 405 — write operations against Grafana must go through a typed,
// audited handler, not the opaque proxy. Do not add PATCH/POST without a
// security review.
func (s *Server) registerGrafanaProxyRoute(r chi.Router) {
	r.Group(func(gr chi.Router) {
		gr.Use(middleware.AuthCookieOrBearer(s.TokenValidator, grafanaProxyCookieName))
		gr.Use(middleware.ClusterContext)
		gr.Use(middleware.RequireAdmin)
		// CSRF is inert for the GET/HEAD-only registration below, but kept for
		// middleware-stack parity with the authenticated group: if a write verb
		// is ever added here it is CSRF-protected by default rather than silently
		// exposed (the method narrowing already 405s writes — defense in depth).
		gr.Use(middleware.CSRF)
		gr.Get(grafanaProxyPathPrefix+"/*", s.MonitoringHandler.GrafanaProxy)
		gr.Head(grafanaProxyPathPrefix+"/*", s.MonitoringHandler.GrafanaProxy)
	})
}

func (s *Server) registerMonitoringRoutes(ar chi.Router) {
	h := s.MonitoringHandler
	ar.Route("/monitoring", func(mr chi.Router) {
		// No rate limit on monitoring — read-only, behind auth, Prometheus handles load
		mr.Get("/status", h.HandleStatus)
		mr.Post("/rediscover", h.HandleRediscover)
		// Raw PromQL — admin only (P2-4: unrestricted PromQL is admin-gated).
		mr.With(middleware.RequireAdmin).Get("/query", h.HandleQuery)
		mr.With(middleware.RequireAdmin).Get("/query_range", h.HandleQueryRange)
		mr.Get("/dashboards", h.HandleDashboards)
		mr.With(middleware.RequireAdmin).Get("/dashboards/bundled", h.HandleBundledDashboards)
		mr.Get("/templates", h.HandleTemplates)
		mr.Get("/templates/query", h.HandleTemplateQuery)
		mr.Get("/resource-dashboard", h.HandleResourceDashboard)
		// Slug-based queries — authenticated non-admin users, RBAC-enforced per slug (P2-4).
		mr.Get("/queries/*", h.HandleSlugQuery)

		// NOTE: the Grafana reverse-proxy (/monitoring/grafana/proxy/*) is
		// deliberately NOT registered here. It is mounted in its own group
		// (registerGrafanaProxyRoute) with cookie-or-bearer auth, because it is
		// loaded by browser navigations / iframes that cannot send the
		// Authorization header this group's Bearer-only Auth middleware requires.
	})
}

func (s *Server) registerStorageRoutes(ar chi.Router) {
	h := s.StorageHandler
	ar.Route("/storage", func(sr chi.Router) {
		// Share YAML rate limiter (30 req/min) for storage endpoints
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		sr.Use(middleware.RateLimit(yamlRL))

		sr.Get("/drivers", h.HandleListDrivers)
		sr.Get("/classes", h.HandleListClasses)
		sr.Get("/snapshots", h.HandleListSnapshots)
		sr.Get("/snapshots/{namespace}", h.HandleListSnapshots)
		sr.Get("/snapshots/{namespace}/{name}", h.HandleGetSnapshot)
		sr.Post("/snapshots/{namespace}", h.HandleCreateSnapshot)
		sr.Delete("/snapshots/{namespace}/{name}", h.HandleDeleteSnapshot)
		sr.Get("/snapshot-classes", h.HandleListSnapshotClasses)
		sr.Get("/presets", h.HandleListPresets)
	})
}

func (s *Server) registerNetworkingRoutes(ar chi.Router) {
	h := s.NetworkingHandler
	ar.Route("/networking", func(nr chi.Router) {
		// Share YAML rate limiter (30 req/min) for networking endpoints
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		nr.Use(middleware.RateLimit(yamlRL))

		nr.Get("/cni", h.HandleCNIStatus)
		nr.Get("/cni/config", h.HandleCNIConfig)
		nr.Put("/cni/config", h.HandleUpdateCNIConfig)

		// Hubble flow endpoint (no rate limit — read-only, behind auth)
		nr.Get("/hubble/flows", h.HandleHubbleFlows)

		// Cilium subsystem endpoints — read-only, polled by frontend islands
		nr.Get("/cilium/bgp", h.HandleCiliumBGP)
		nr.Get("/cilium/ipam", h.HandleCiliumIPAM)
		nr.Get("/cilium/subsystems", h.HandleCiliumSubsystems)
		nr.With(middleware.RequireAdmin).Get("/cilium/connectivity", h.HandleCiliumConnectivity)
	})
}

func (s *Server) registerAlertingRoutes(ar chi.Router) {
	h := s.AlertingHandler
	ar.Route("/alerts", func(alr chi.Router) {
		// Share YAML rate limiter (30 req/min) for alerting endpoints
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		alr.Use(middleware.RateLimit(yamlRL))

		alr.Get("/", h.HandleListActive)
		alr.Get("/history", h.HandleListHistory)
		alr.Get("/rules", h.HandleListRules)
		alr.Get("/rules/{namespace}/{name}", h.HandleGetRule)
		alr.Post("/rules", h.HandleCreateRule)
		alr.Put("/rules/{namespace}/{name}", h.HandleUpdateRule)
		alr.Delete("/rules/{namespace}/{name}", h.HandleDeleteRule)
		alr.Get("/settings", h.HandleGetSettings)
		alr.With(middleware.RequireAdmin).Put("/settings", h.HandleUpdateSettings)
		alr.With(middleware.RequireAdmin).Post("/test", h.HandleTestEmail)
	})
}

func (s *Server) registerExtensionRoutes(ar chi.Router) {
	h := s.CRDHandler
	yamlRL := s.YAMLRateLimiter
	if yamlRL == nil {
		yamlRL = s.RateLimiter
	}

	ar.Route("/extensions", func(er chi.Router) {
		er.Use(h.RequireLocalCluster)
		// CRD discovery endpoints (read-only)
		er.Get("/crds", h.HandleListCRDs)
		er.Get("/crds/counts", h.HandleCRDCounts)
		er.Get("/crds/{group}/{resource}", h.HandleGetCRD)

		// CRD instance CRUD
		er.Route("/resources/{group}/{resource}", func(cr chi.Router) {
			cr.Get("/", h.HandleListCRDInstances)
			cr.With(middleware.RateLimit(yamlRL)).Post("/-/validate", h.HandleValidateCRDInstance)
			cr.Get("/{ns}", h.HandleListCRDInstances)
			cr.Get("/{ns}/{name}", h.HandleGetCRDInstance)
			cr.With(middleware.RateLimit(yamlRL)).Post("/{ns}", h.HandleCreateCRDInstance)
			cr.With(middleware.RateLimit(yamlRL)).Put("/{ns}/{name}", h.HandleUpdateCRDInstance)
			cr.With(middleware.RateLimit(yamlRL)).Delete("/{ns}/{name}", h.HandleDeleteCRDInstance)
		})
	})
}

func (s *Server) registerTopologyRoutes(ar chi.Router) {
	h := s.TopologyHandler
	ar.Route("/topology", func(tr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		tr.Use(middleware.RateLimit(yamlRL))
		tr.Use(resources.ValidateURLParams)
		tr.Get("/{namespace}", h.HandleNamespaceGraph)
	})
}

func (s *Server) registerLogRoutes(ar chi.Router) {
	h := s.LokiHandler
	ar.Route("/logs", func(lr chi.Router) {
		// Dedicated rate limiter for log queries (30 req/min, separate from write limiter)
		logRL := s.LogQueryLimiter
		if logRL == nil {
			logRL = s.RateLimiter
		}
		lr.Use(middleware.RateLimit(logRL))

		lr.Get("/status", h.HandleStatus)
		lr.Get("/query", h.HandleQuery)
		// P3-5 (security audit 2026-05-22): /logs/labels enumerates global label
		// names across every namespace in Loki. Loki's /labels endpoint accepts a
		// `query` parameter only in 2.4+ and even then doesn't reliably scope
		// label names (the index may surface labels seen anywhere). Rather than
		// rely on Loki version + query rewriting, admin-gate the endpoint. The
		// scoped /labels/{name}/values path stays available to non-admins because
		// it already enforces a namespace-scoped LogQL selector.
		lr.With(middleware.RequireAdmin).Get("/labels", h.HandleLabels)
		lr.Get("/labels/{name}/values", h.HandleLabelValues)
		lr.Get("/volume", h.HandleVolume)
	})
}

func (s *Server) registerDiagnosticsRoutes(ar chi.Router) {
	h := s.DiagnosticsHandler
	ar.Route("/diagnostics", func(dr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		dr.Use(middleware.RateLimit(yamlRL))
		dr.Use(resources.ValidateURLParams)
		dr.Get("/{namespace}/summary", h.HandleNamespaceSummary)
		dr.Get("/{namespace}/{kind}/{name}", h.HandleDiagnostics)
	})
}

func (s *Server) registerPolicyRoutes(ar chi.Router) {
	h := s.PolicyHandler
	ar.Route("/policies", func(pr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		pr.Use(middleware.RateLimit(yamlRL))
		pr.Use(resources.ValidateURLParams)
		pr.Get("/status", h.HandleStatus)
		pr.Get("/", h.HandleListPolicies)
		pr.Get("/violations", h.HandleListViolations)
		pr.Get("/compliance", h.HandleCompliance)
		pr.With(middleware.RequireAdmin).Get("/compliance/history", h.HandleComplianceHistory)
	})
}

// DefaultChangesRateLimit is the per-user, per-minute budget of the /changes
// limiter. main.go uses it for production so the fallback built when no limiter
// is wired matches. The UI polls GET /changes/{id}/verification every 5s (12/min
// per open receipt) and each poll does a live, impersonated read of the
// receipt's objects, so this is deliberately not larger: 60/min allows about
// five receipts open at once for one person.
const DefaultChangesRateLimit = 60

// registerChangesRoutes mounts the tracked-change receipt endpoints. Auth,
// CSRF and ClusterContext are inherited from the enclosing authenticated group.
//
// {id} is a UUID, not a Kubernetes name, so resources.ValidateURLParams is
// deliberately not applied; the handlers validate it with uuid.Parse.
func (s *Server) registerChangesRoutes(ar chi.Router) {
	h := s.ChangesHandler
	// A dedicated bucket, not the shared YAML one: the UI polls
	// /changes/{id}/verification every 5s per open receipt, and that polling
	// must neither starve /yaml/apply nor be starved by a wizard burst.
	//
	// When main.go does not pass one the group still gets its own limiter at
	// the production budget, never the YAML or auth bucket: silently sharing
	// those would let receipt polling starve /yaml/apply with no test failing.
	// This fallback is for tests and misconfiguration only: it has no cleanup
	// goroutine (its buckets are never swept) and no audit logger (its 429s are
	// not recorded), unlike the limiter main.go builds.
	rl := s.ChangesRateLimiter
	if rl == nil {
		if s.Logger != nil {
			s.Logger.Warn("changes: no dedicated rate limiter wired; using a default per-user limiter")
		}
		rl = middleware.NewRateLimiterWithRate(DefaultChangesRateLimit, time.Minute)
	}
	ar.Route("/changes", func(cr chi.Router) {
		// Keyed per authenticated user, not per IP: behind the frontend BFF every
		// user shares the pod's IP, so a per-IP bucket is installation-wide. The
		// enclosing group runs Auth before this, so the user is in the context.
		cr.Use(middleware.RateLimitByUser(rl, "changes"))

		cr.Get("/", h.HandleList)
		cr.Post("/ownership", h.HandleResolveOwnership)
		cr.Get("/{id}", h.HandleGet)
		cr.Get("/{id}/verification", h.HandleVerification)
	})
}

// DefaultIncidentsRateLimit is the per-user, per-minute budget of the
// /incidents limiter. main.go uses it for production so the fallback built
// when no limiter is wired matches. An incident detail read costs one access
// check per distinct evidence scope (at most 20) on a cold cache, so this
// matches the /changes budget rather than the wider YAML one.
const DefaultIncidentsRateLimit = 60

// registerIncidentRoutes mounts the incident record, note, evidence,
// capture, grant and export endpoints. Auth, CSRF and ClusterContext are inherited
// from the enclosing authenticated group; the handlers never use the
// request's cluster for authorization (the evidence row's stored cluster
// drives every access check, Q1 P6).
//
// {incidentID} and {noteID} are UUIDs, not Kubernetes names, so
// resources.ValidateURLParams is deliberately not applied; the handlers
// validate them with uuid.Parse (correction C6).
func (s *Server) registerIncidentRoutes(ar chi.Router) {
	h := s.IncidentsHandler
	// A dedicated per-user bucket like /changes: behind the frontend BFF every
	// user shares the pod's IP, so a per-IP bucket would be installation-wide.
	// The fallback is for tests and misconfiguration only (no cleanup
	// goroutine, no audit logger), never the YAML or auth bucket.
	rl := s.IncidentsRateLimiter
	if rl == nil {
		if s.Logger != nil {
			s.Logger.Warn("incidents: no dedicated rate limiter wired; using a default per-user limiter")
		}
		rl = middleware.NewRateLimiterWithRate(DefaultIncidentsRateLimit, time.Minute)
	}
	ar.Route("/incidents", func(ir chi.Router) {
		ir.Use(middleware.RateLimitByUser(rl, "incidents"))

		ir.Get("/", h.HandleList)
		ir.Post("/", h.HandleCreate)
		ir.Get("/{incidentID}", h.HandleGet)
		ir.Put("/{incidentID}", h.HandleUpdate)
		ir.Delete("/{incidentID}", h.HandleDelete)
		ir.Get("/{incidentID}/notes", h.HandleListNotes)
		ir.Post("/{incidentID}/notes", h.HandleCreateNote)
		ir.Put("/{incidentID}/notes/{noteID}", h.HandleUpdateNote)
		ir.Delete("/{incidentID}/notes/{noteID}", h.HandleDeleteNote)
		// U23b. Capture and export share the per-user bucket above rather
		// than a tighter one: a capture is bounded by the collector's
		// CaptureTimeout (14s default, clamped to maxCaptureTimeout, 14.75s),
		// the whole request by captureRequestBudget (27s, under the frontend
		// proxy's 30s), and by the 20-scope cap; an export by exportMaxBytes,
		// and the handler-level owner gate stops a collaborator before any
		// source runs, so neither can outspend a detail read by more than a
		// constant factor. {granteeID} is an auth.User.ID (percent-decoded
		// by the handler), not a Kubernetes name.
		ir.Get("/{incidentID}/evidence", h.HandleListEvidence)
		ir.Post("/{incidentID}/capture", h.HandleCapture)
		ir.Get("/{incidentID}/grants", h.HandleListGrants)
		ir.Post("/{incidentID}/grants", h.HandleAddGrant)
		ir.Delete("/{incidentID}/grants/{granteeID}", h.HandleRemoveGrant)
		ir.Get("/{incidentID}/export", h.HandleExport)
	})
}

func (s *Server) registerGitOpsRoutes(ar chi.Router) {
	h := s.GitOpsHandler
	ar.Route("/gitops", func(gr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		gr.Use(middleware.RateLimit(yamlRL))
		gr.Get("/status", h.HandleStatus)
		gr.Get("/applications", h.HandleListApplications)
		gr.Get("/applications/{id}", h.HandleGetApplication)
		gr.Get("/commits", h.HandleGetCommits)

		// Action endpoints
		gr.Post("/applications/{id}/sync", h.HandleSync)
		gr.Post("/applications/{id}/suspend", h.HandleSuspend)
		gr.Post("/applications/{id}/rollback", h.HandleRollback)

		// ApplicationSet endpoints
		gr.Get("/applicationsets", h.HandleListAppSets)
		gr.Get("/applicationsets/{id}", h.HandleGetAppSet)
		gr.Post("/applicationsets/{id}/refresh", h.HandleRefreshAppSet)
		gr.Delete("/applicationsets/{id}", h.HandleDeleteAppSet)

		// Notification routes — only if handler is available
		if s.FluxNotifHandler != nil {
			nh := s.FluxNotifHandler
			gr.Route("/notifications", func(nr chi.Router) {
				nr.Get("/status", nh.HandleStatus)
				nr.Get("/providers", nh.HandleListProviders)
				nr.Get("/alerts", nh.HandleListAlerts)
				nr.Get("/receivers", nh.HandleListReceivers)
				nr.Post("/providers", nh.HandleCreateProvider)
				nr.Post("/alerts", nh.HandleCreateAlert)
				nr.Post("/receivers", nh.HandleCreateReceiver)
				// Parameterized routes — validate namespace/name URL params
				nr.Group(func(vr chi.Router) {
					vr.Use(resources.ValidateURLParams)
					vr.Put("/providers/{namespace}/{name}", nh.HandleUpdateProvider)
					vr.Delete("/providers/{namespace}/{name}", nh.HandleDeleteProvider)
					vr.Post("/providers/{namespace}/{name}/suspend", nh.HandleSuspendProvider)
					vr.Put("/alerts/{namespace}/{name}", nh.HandleUpdateAlert)
					vr.Delete("/alerts/{namespace}/{name}", nh.HandleDeleteAlert)
					vr.Post("/alerts/{namespace}/{name}/suspend", nh.HandleSuspendAlert)
					vr.Put("/receivers/{namespace}/{name}", nh.HandleUpdateReceiver)
					vr.Delete("/receivers/{namespace}/{name}", nh.HandleDeleteReceiver)
					vr.Post("/receivers/{namespace}/{name}/suspend", nh.HandleSuspendReceiver)
				})
			})
		}
	})
}

func (s *Server) registerScanningRoutes(ar chi.Router) {
	h := s.ScanningHandler
	ar.Route("/scanning", func(sr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		sr.Use(middleware.RateLimit(yamlRL))
		sr.Get("/status", h.HandleStatus)
		sr.Get("/vulnerabilities", h.HandleVulnerabilities)
		sr.With(resources.ValidateURLParams).Get("/vulnerabilities/{namespace}/{kind}/{name}", h.HandleVulnerabilityDetail)
	})
}

func (s *Server) registerLimitsRoutes(ar chi.Router) {
	h := s.LimitsHandler
	ar.Route("/limits", func(lr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		lr.Use(middleware.RateLimit(yamlRL))
		lr.Get("/status", h.HandleStatus)
		lr.Get("/namespaces", h.HandleListNamespaces)
		lr.With(resources.ValidateURLParams).Get("/namespaces/{namespace}", h.HandleGetNamespace)
	})
}

func (s *Server) registerVeleroRoutes(ar chi.Router) {
	h := s.VeleroHandler
	ar.Route("/velero", func(vr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		// Status (read-only, no rate limit needed)
		vr.Get("/status", h.HandleStatus)

		// Backups
		vr.Get("/backups", h.HandleListBackups)
		vr.With(resources.ValidateURLParams).Get("/backups/{namespace}/{name}", h.HandleGetBackup)
		vr.With(middleware.RateLimit(yamlRL)).Post("/backups", h.HandleCreateBackup)
		vr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).Delete("/backups/{namespace}/{name}", h.HandleDeleteBackup)
		vr.With(resources.ValidateURLParams).Get("/backups/{namespace}/{name}/logs", h.HandleGetBackupLogs)

		// Restores
		vr.Get("/restores", h.HandleListRestores)
		vr.With(resources.ValidateURLParams).Get("/restores/{namespace}/{name}", h.HandleGetRestore)
		vr.With(middleware.RateLimit(yamlRL)).Post("/restores", h.HandleCreateRestore)

		// Schedules
		vr.Get("/schedules", h.HandleListSchedules)
		vr.With(resources.ValidateURLParams).Get("/schedules/{namespace}/{name}", h.HandleGetSchedule)
		vr.With(middleware.RateLimit(yamlRL)).Post("/schedules", h.HandleCreateSchedule)
		vr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).Put("/schedules/{namespace}/{name}", h.HandleUpdateSchedule)
		vr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).Delete("/schedules/{namespace}/{name}", h.HandleDeleteSchedule)
		vr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).Post("/schedules/{namespace}/{name}/trigger", h.HandleTriggerSchedule)

		// Locations (read-only)
		vr.Get("/locations", h.HandleListLocations)

		// Backup assurance (Release F U35). Registered unconditionally inside
		// the velero group so a DB-less deployment answers 503 with an
		// explicit reason rather than a 404 that looks like a client bug.
		// Reads are open to any user (RBAC-filtered in the handler); policy
		// management is admin-only and the writes are rate-limited. None of
		// these endpoints writes to Kubernetes.
		vr.Route("/assurance", func(asr chi.Router) {
			h.RegisterAssuranceRoutes(asr, middleware.RateLimit(yamlRL))
		})
	})
}

// registerRubrikRoutes mounts /rubrik when the Rubrik handler exists. The
// admin writes share the YAML write budget, keyed per user because browser
// traffic reaches the backend through the frontend BFF from one address.
func (s *Server) registerRubrikRoutes(ar chi.Router) {
	if s.RubrikHandler == nil {
		return
	}
	writeRL := s.YAMLRateLimiter
	if writeRL == nil {
		writeRL = s.RateLimiter
	}
	var writeLimit func(http.Handler) http.Handler
	if writeRL != nil {
		writeLimit = middleware.RateLimitByUser(writeRL, "rubrik")
	}
	rubrik.Mount(ar, s.RubrikHandler, writeLimit)
}

func (s *Server) registerCertManagerRoutes(ar chi.Router) {
	h := s.CertManagerHandler
	ar.Route("/certificates", func(cr chi.Router) {
		// Read endpoints
		cr.Get("/status", h.HandleStatus)
		cr.Get("/certificates", h.HandleListCertificates)
		cr.With(resources.ValidateURLParams).Get("/certificates/{namespace}/{name}", h.HandleGetCertificate)
		cr.Get("/issuers", h.HandleListIssuers)
		cr.Get("/clusterissuers", h.HandleListClusterIssuers)
		cr.Get("/expiring", h.HandleListExpiring)

		// Write endpoints (rate-limited)
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		cr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).
			Post("/certificates/{namespace}/{name}/renew", h.HandleRenew)
		cr.With(middleware.RateLimit(yamlRL), resources.ValidateURLParams).
			Post("/certificates/{namespace}/{name}/reissue", h.HandleReissue)
	})
}

// registerExternalSecretsRoutes wires Phase A observatory endpoints under
// /externalsecrets. Write actions (force-sync, bulk refresh) ship in Phase E.
func (s *Server) registerExternalSecretsRoutes(ar chi.Router) {
	h := s.ExternalSecretsHandler
	ar.Route("/externalsecrets", func(er chi.Router) {
		// Discovery + status
		er.Get("/status", h.HandleStatus)

		// ExternalSecret list + detail
		er.Get("/externalsecrets", h.HandleListExternalSecrets)
		er.With(resources.ValidateURLParams).
			Get("/externalsecrets/{namespace}/{name}", h.HandleGetExternalSecret)

		// Force-sync action (Phase E Unit 14) — single ExternalSecret
		// patch via impersonating client. CSRF inherited from ar.Group.
		er.With(resources.ValidateURLParams).
			Post("/externalsecrets/{namespace}/{name}/force-sync", h.HandleForceSyncExternalSecret)

		// Release B / U14 — paginated, redacted sync history for one
		// ExternalSecret. Key names and controller messages require
		// `get secrets` in the ES namespace; see history_handler.go.
		er.With(resources.ValidateURLParams).
			Get("/externalsecrets/{namespace}/{name}/history", h.HandleGetExternalSecretHistory)

		// Release B / U15 — UID-scoped Kubernetes events for any ESO kind.
		// `_` in {namespace} selects the cluster-scoped form, mirroring
		// /yaml/export; ValidateURLParams is intentionally NOT attached
		// because it rejects "_" as a namespace. The handler validates inline.
		er.Get("/evidence/{kind}/{namespace}/{name}/events", h.HandleGetEvidenceEvents)

		// Bulk refresh actions (Phase E Unit 15). Async job model:
		// scope GET resolves targets the user can refresh; POST creates a
		// job + returns 202+jobId; client polls bulk-refresh-jobs/{jobId}
		// for progress.
		er.With(resources.ValidateURLParams).
			Get("/stores/{namespace}/{name}/refresh-scope", h.HandleResolveStoreScope)
		er.With(resources.ValidateURLParams).
			Get("/clusterstores/{name}/refresh-scope", h.HandleResolveClusterStoreScope)
		er.With(resources.ValidateURLParams).
			Get("/refresh-namespace/{namespace}/refresh-scope", h.HandleResolveNamespaceScope)
		er.With(resources.ValidateURLParams).
			Post("/stores/{namespace}/{name}/refresh-all", h.HandleBulkRefreshStore)
		er.With(resources.ValidateURLParams).
			Post("/clusterstores/{name}/refresh-all", h.HandleBulkRefreshClusterStore)
		er.With(resources.ValidateURLParams).
			Post("/refresh-namespace/{namespace}", h.HandleBulkRefreshNamespace)
		er.Get("/bulk-refresh-jobs/{jobId}", h.HandleGetBulkRefreshJob)

		// ClusterExternalSecret list + detail (cluster-scoped — name only)
		er.Get("/clusterexternalsecrets", h.HandleListClusterExternalSecrets)
		er.With(resources.ValidateURLParams).
			Get("/clusterexternalsecrets/{name}", h.HandleGetClusterExternalSecret)

		// SecretStore list + detail
		er.Get("/stores", h.HandleListStores)
		er.With(resources.ValidateURLParams).
			Get("/stores/{namespace}/{name}", h.HandleGetStore)

		// Path-discovery for ExternalSecret wizard (Phase G Unit 17).
		// Kubernetes-provider stores list Secrets in their source namespace
		// via the impersonating client; other providers respond with
		// `{supported: false}` so the wizard renders a free-text path field.
		er.With(resources.ValidateURLParams).
			Get("/stores/{namespace}/{name}/paths", h.HandleListPaths)

		// Per-store rate + cost-tier metrics (Phase F Unit 16). Returns
		// `{rate, last24h, cost, error}`; degrades to `{error: "rate
		// metrics offline"}` when monitoring isn't wired or Prometheus
		// is unreachable. RBAC mirrors the detail endpoint.
		er.With(resources.ValidateURLParams).
			Get("/stores/{namespace}/{name}/metrics", h.HandleGetStoreMetrics)

		// ClusterSecretStore list + detail
		er.Get("/clusterstores", h.HandleListClusterStores)
		er.With(resources.ValidateURLParams).
			Get("/clusterstores/{name}", h.HandleGetClusterStore)
		er.With(resources.ValidateURLParams).
			Get("/clusterstores/{name}/metrics", h.HandleGetClusterStoreMetrics)

		// PushSecret list + detail (read-only in v1)
		er.Get("/pushsecrets", h.HandleListPushSecrets)
		er.With(resources.ValidateURLParams).
			Get("/pushsecrets/{namespace}/{name}", h.HandleGetPushSecret)
	})
}

func (s *Server) registerGatewayRoutes(ar chi.Router) {
	h := s.GatewayHandler
	rl := s.YAMLRateLimiter
	if rl == nil {
		rl = s.RateLimiter
	}
	ar.Route("/gateway", func(gr chi.Router) {
		// Cached list endpoints (no direct API calls)
		gr.Get("/status", h.HandleStatus)
		gr.Get("/summary", h.HandleSummary)
		gr.Get("/gatewayclasses", h.HandleListGatewayClasses)
		gr.Get("/gateways", h.HandleListGateways)
		gr.Get("/httproutes", h.HandleListHTTPRoutes)
		gr.Get("/routes", h.HandleListRoutes)

		// Detail endpoints hit the API server directly — rate-limited
		gr.With(middleware.RateLimit(rl), resources.ValidateURLParams).Get("/gatewayclasses/{name}", h.HandleGetGatewayClass)
		gr.With(middleware.RateLimit(rl), resources.ValidateURLParams).Get("/gateways/{namespace}/{name}", h.HandleGetGateway)
		gr.With(middleware.RateLimit(rl), resources.ValidateURLParams).Get("/httproutes/{namespace}/{name}", h.HandleGetHTTPRoute)
		gr.With(middleware.RateLimit(rl), resources.ValidateURLParams).Get("/routes/{kind}/{namespace}/{name}", h.HandleGetRoute)
	})
}

func (s *Server) registerServiceMeshRoutes(ar chi.Router) {
	h := s.ServiceMeshHandler
	ar.Route("/mesh", func(mr chi.Router) {
		rl := s.YAMLRateLimiter
		if rl == nil {
			rl = s.RateLimiter
		}
		mr.Use(middleware.RateLimit(rl))
		mr.Get("/status", h.HandleStatus)
		mr.Get("/routing", h.HandleListRoutes)
		mr.Get("/routing/{id}", h.HandleGetRoute)
		mr.Get("/policies", h.HandleListPolicies)
		mr.Get("/mtls", h.HandleMTLSPosture)
		mr.Get("/golden-signals", h.HandleGoldenSignals)
	})
}

func (s *Server) registerResourceEndpoints(ar chi.Router, h *resources.Handler) {
	// Generic adapter-based routes — any resource registered via Register() in adapter init()
	// is served by these. Per-resource routes below take priority for resources with custom behavior.
	ar.Get("/resources/{kind}", h.HandleListResource)
	ar.Get("/resources/{kind}/{namespace}", h.HandleListResource)
	ar.Get("/resources/{kind}/{namespace}/{name}", h.HandleGetResource)
	ar.Post("/resources/{kind}", h.HandleCreateResource)
	ar.Post("/resources/{kind}/{namespace}", h.HandleCreateResource)
	ar.Put("/resources/{kind}/{namespace}/{name}", h.HandleUpdateResource)
	ar.Delete("/resources/{kind}/{namespace}", h.HandleDeleteResource)
	ar.Delete("/resources/{kind}/{namespace}/{name}", h.HandleDeleteResource)

	// Generic action routes
	ar.Post("/resources/{kind}/{namespace}/{name}/scale", h.HandleScaleResource)
	ar.Post("/resources/{kind}/{namespace}/{name}/restart", h.HandleRestartResource)
	ar.Post("/resources/{kind}/{namespace}/{name}/suspend", h.HandleSuspendResource)
	ar.Post("/resources/{kind}/{namespace}/{name}/trigger", h.HandleTriggerResource)
	ar.Post("/resources/{kind}/{namespace}/{name}/rollback", h.HandleRollbackResource)

	// Pods — custom handlers (logs only; CRUD served by pod adapter)
	ar.Get("/resources/pods/{namespace}/{name}/logs", h.HandlePodLogs)

	// Nodes — custom actions (CRUD served by node adapter)
	ar.Post("/resources/nodes/{name}/cordon", h.HandleCordonNode)
	ar.Post("/resources/nodes/{name}/uncordon", h.HandleUncordonNode)
	ar.Post("/resources/nodes/{name}/drain", h.HandleDrainNode)

	// Secrets — custom handlers (list/get/reveal use impersonating client; CUD served by secret adapter)
	ar.Get("/resources/secrets", h.HandleListSecrets)
	ar.Get("/resources/secrets/{namespace}", h.HandleListSecrets)
	ar.Get("/resources/secrets/{namespace}/{name}", h.HandleGetSecret)
	// Revealing a Secret value needs a step-up window (R23).
	ar.With(s.requireStepUp).Get("/resources/secrets/{namespace}/{name}/reveal/{key}", h.HandleRevealSecret)

	// CiliumNetworkPolicies (via dynamic client)
	ar.Get("/resources/ciliumnetworkpolicies", h.HandleListCiliumPolicies)
	ar.Get("/resources/ciliumnetworkpolicies/{namespace}", h.HandleListCiliumPolicies)
	ar.Get("/resources/ciliumnetworkpolicies/{namespace}/{name}", h.HandleGetCiliumPolicy)
	ar.Post("/resources/ciliumnetworkpolicies/{namespace}", h.HandleCreateCiliumPolicy)
	ar.Put("/resources/ciliumnetworkpolicies/{namespace}/{name}", h.HandleUpdateCiliumPolicy)
	ar.Delete("/resources/ciliumnetworkpolicies/{namespace}/{name}", h.HandleDeleteCiliumPolicy)

}

// registerNotifCenterRoutes registers notification center endpoints.
// Feed endpoints are accessible to all authenticated users.
// Channel and rule management require admin role.
func (s *Server) registerNotifCenterRoutes(ar chi.Router) {
	h := s.NotifCenterHandler
	ar.Route("/notifications", func(r chi.Router) {
		// Feed — all authenticated users
		r.Get("/", h.HandleList)
		r.Post("/{id}/read", h.HandleMarkRead)
		r.Post("/read-all", h.HandleMarkAllRead)
		r.Get("/unread-count", h.HandleUnreadCount)

		// Mobile push device registry — per-user, no admin required.
		// All reads and writes are scoped to the calling user inside the handler.
		r.Route("/devices", func(dr chi.Router) {
			dr.Get("/", h.HandleListDevices)
			dr.Post("/", h.HandleRegisterDevice)
			dr.Delete("/{id}", h.HandleUnregisterDevice)
		})

		// Channels — admin only
		r.Route("/channels", func(cr chi.Router) {
			cr.Use(middleware.RequireAdmin)
			cr.Get("/", h.HandleListChannels)
			cr.Post("/", h.HandleCreateChannel)
			cr.Put("/{id}", h.HandleUpdateChannel)
			cr.Delete("/{id}", h.HandleDeleteChannel)
			cr.Post("/{id}/test", h.HandleTestChannel)
		})

		// Rules — admin only
		r.Route("/rules", func(rr chi.Router) {
			rr.Use(middleware.RequireAdmin)
			rr.Get("/", h.HandleListRules)
			rr.Post("/", h.HandleCreateRule)
			rr.Put("/{id}", h.HandleUpdateRule)
			rr.Delete("/{id}", h.HandleDeleteRule)
		})
	})
}

// registerPreferencesRoutes wires the personal saved-view and pin endpoints.
// Modelled on registerNotifCenterRoutes' /devices sub-route: authenticated and
// CSRF-protected by the parent group, owner-scoped inside the handler.
//
// Deliberately not applied here: resources.ValidateURLParams (these routes
// carry no {namespace}/{name} parameters) and middleware.RateLimit, which is
// the 5 req/min authentication bucket — pinning a few resources in a row would
// exhaust it and lock the user out of logging in.
func (s *Server) registerPreferencesRoutes(ar chi.Router) {
	h := s.PreferencesHandler
	ar.Route("/preferences", func(pr chi.Router) {
		pr.Route("/views", func(vr chi.Router) {
			vr.Get("/", h.HandleListViews)
			vr.Post("/", h.HandleCreateView)
			vr.Put("/{id}", h.HandleUpdateView)
			vr.Delete("/{id}", h.HandleDeleteView)
		})
		// Pins have no PUT: a pin addresses one object, so it is created or
		// removed, never edited.
		pr.Route("/pins", func(pnr chi.Router) {
			pnr.Get("/", h.HandleListPins)
			pnr.Post("/", h.HandleCreatePin)
			pnr.Delete("/{id}", h.HandleDeletePin)
		})
		// Layouts are a singleton per scope, so there is no POST and no {id}:
		// the scope is the address. PUT creates or replaces.
		//
		// The collection GET is not a second way to read one layout. It spans
		// clusters, which is what the editor's "copy from another cluster"
		// needs and what the scoped GET below structurally cannot do -- that
		// one reads the cluster the request is addressed to, and addressing a
		// request to another cluster is admin-only. See HandleListLayouts for
		// what it withholds in exchange.
		pr.Route("/layouts", func(lr chi.Router) {
			lr.Get("/", h.HandleListLayouts)
			lr.Get("/{scope}", h.HandleGetLayout)
			lr.Put("/{scope}", h.HandleSaveLayout)
		})
	})
}

func (s *Server) registerHelmRoutes(ar chi.Router) {
	h := s.HelmHandler
	ar.Route("/helm", func(hr chi.Router) {
		yamlRL := s.YAMLRateLimiter
		if yamlRL == nil {
			yamlRL = s.RateLimiter
		}
		hr.Use(middleware.RateLimit(yamlRL))
		hr.Get("/releases", h.HandleListReleases)
		rel := hr.With(resources.ValidateURLParams)
		rel.Get("/releases/{namespace}/{name}", h.HandleGetRelease)
		rel.Get("/releases/{namespace}/{name}/source", h.HandleGetSource)
		rel.Put("/releases/{namespace}/{name}/source", h.HandleLinkSource)
		rel.Delete("/releases/{namespace}/{name}/source", h.HandleUnlinkSource)
		rel.Get("/releases/{namespace}/{name}/versions", h.HandleVersions)
		// Previews reveal values and manifests; applies change the release.
		rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/upgrade/preview", h.HandleUpgradePreview)
		rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/upgrade", h.HandleUpgrade)
		rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/rollback/preview", h.HandleRollbackPreview)
		rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/rollback", h.HandleRollback)
		// A POST, not a DELETE: it carries expectRevision and runs in the background.
		rel.With(s.requireStepUp).Post("/releases/{namespace}/{name}/uninstall", h.HandleUninstall)
		hr.Get("/artifacthub/search", h.HandleSearchArtifactHub)
		// Install: a source's versions and default values need only a
		// signed-in user; the preview renders on the cluster and the install
		// changes it, so both need a step-up.
		hr.Post("/charts/versions", h.HandleChartVersions)
		hr.Post("/charts/defaults", h.HandleChartDefaults)
		hr.With(s.requireStepUp).Post("/install/preview", h.HandleInstallPreview)
		hr.With(s.requireStepUp).Post("/install", h.HandleInstall)
		// Repository names and URLs for the install and link pickers.
		hr.Get("/repositories", h.HandleListRepositories)
		// Admin-only and limited to one run a minute inside the handler.
		hr.With(middleware.RequireAdmin).Post("/check", h.HandleCheckNow)
	})
}

package monitoring

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/discovery"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// recheckInterval is how often the discoverer re-probes the cluster.
const recheckInterval = 5 * time.Minute

// grafanaTokenDeprecationOnce gates the legacy-GrafanaToken deprecation WARN
// so it fires once per process startup instead of every 5min discovery cycle.
var grafanaTokenDeprecationOnce sync.Once

// ComponentStatus describes whether a monitoring component is available.
type ComponentStatus struct {
	Available       bool   `json:"available"`
	URL             string `json:"url,omitempty"`
	DetectionMethod string `json:"detectionMethod,omitempty"`
	LastChecked     string `json:"lastChecked"`
}

// DashboardStatus describes whether dashboards have been provisioned.
type DashboardStatus struct {
	Provisioned bool   `json:"provisioned"`
	Count       int    `json:"count"`
	Error       string `json:"error,omitempty"`
}

// MonitoringStatus is the cached discovery result.
type MonitoringStatus struct {
	Prometheus  ComponentStatus `json:"prometheus"`
	Grafana     ComponentStatus `json:"grafana"`
	Dashboards  DashboardStatus `json:"dashboards"`
	HasOperator bool            `json:"hasOperator"`
}

// Discoverer probes the cluster for Prometheus and Grafana and maintains
// cached clients for proxying.
type Discoverer struct {
	flight    discovery.Flight
	k8sClient *k8s.ClientFactory
	config    config.MonitoringConfig
	logger    *slog.Logger

	mu                    sync.RWMutex
	status                *MonitoringStatus
	promClient            *PrometheusClient
	grafProxy             http.Handler
	grafClient            *GrafanaClient // read client (viewer token) — backs dashboard listing
	dashboardsProvisioned bool
	dashboardsProvCount   int
}

// NewDiscoverer creates a new monitoring discoverer.
func NewDiscoverer(k8sClient *k8s.ClientFactory, cfg config.MonitoringConfig, logger *slog.Logger) *Discoverer {
	return &Discoverer{
		k8sClient: k8sClient,
		config:    cfg,
		logger:    logger,
		status: &MonitoringStatus{
			Prometheus: ComponentStatus{LastChecked: time.Now().UTC().Format(time.RFC3339)},
			Grafana:    ComponentStatus{LastChecked: time.Now().UTC().Format(time.RFC3339)},
		},
	}
}

// Status returns the cached monitoring status.
func (d *Discoverer) Status() *MonitoringStatus {
	d.mu.RLock()
	defer d.mu.RUnlock()
	// Return a copy to avoid data races
	s := *d.status
	return &s
}

// PrometheusClient returns the cached Prometheus client, or nil if unavailable.
func (d *Discoverer) PrometheusClient() *PrometheusClient {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.promClient
}

// GrafanaProxy returns the cached Grafana reverse proxy handler, or nil.
func (d *Discoverer) GrafanaProxy() http.Handler {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.grafProxy
}

// SetGrafanaProxy replaces the Grafana reverse proxy handler. Primarily used in
// tests to inject a stub proxy without running a full discovery cycle.
func (d *Discoverer) SetGrafanaProxy(h http.Handler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.grafProxy = h
}

// NewTestDiscoverer returns a zero-value Discoverer seeded with the given
// status and proxy, suitable for unit tests that do not need k8s connectivity.
func NewTestDiscoverer(status *MonitoringStatus, proxy http.Handler) *Discoverer {
	return &Discoverer{
		status:    status,
		grafProxy: proxy,
	}
}

// GrafanaAPIClient returns the cached read-capable Grafana API client (carrying
// the viewer token), or nil if Grafana is not discovered. Used for dashboard
// listing — a read operation independent of the provisioning token.
func (d *Discoverer) GrafanaAPIClient() *GrafanaClient {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.grafClient
}

// RunDiscoveryLoop runs the discovery sequence immediately and then every
// recheckInterval until ctx is cancelled.
func (d *Discoverer) RunDiscoveryLoop(ctx context.Context) {
	recoverutil.Tick(ctx, d.logger, "monitoring discovery", d.Discover)

	ticker := time.NewTicker(recheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recoverutil.Tick(ctx, d.logger, "monitoring discovery", d.Discover)
		}
	}
}

// Discover probes the cluster for Prometheus and Grafana, updating cached state.
func (d *Discoverer) Discover(ctx context.Context) {
	d.flight.Do(ctx, d.discover)
}

func (d *Discoverer) discover(ctx context.Context) {
	now := time.Now().UTC().Format(time.RFC3339)
	status := &MonitoringStatus{}

	// Check for Prometheus Operator CRDs
	status.HasOperator = d.checkOperatorCRDs(ctx)

	// Discover Prometheus
	promURL := d.config.PrometheusURL
	promMethod := "config-override"
	if promURL == "" {
		promURL, promMethod = d.discoverPrometheus(ctx)
	}
	status.Prometheus = ComponentStatus{
		Available:       promURL != "",
		URL:             promURL,
		DetectionMethod: promMethod,
		LastChecked:     now,
	}

	// Discover Grafana
	grafURL := d.config.GrafanaURL
	grafMethod := "config-override"
	if grafURL == "" {
		grafURL, grafMethod = d.discoverGrafana(ctx)
	}
	status.Grafana = ComponentStatus{
		Available:       grafURL != "",
		URL:             grafURL,
		DetectionMethod: grafMethod,
		LastChecked:     now,
	}

	// Build clients based on discovery
	var promClient *PrometheusClient
	if promURL != "" {
		pc, err := NewPrometheusClient(promURL)
		if err != nil {
			d.logger.Error("failed to create prometheus client", "url", promURL, "error", err)
		} else {
			promClient = pc
		}
	}

	// Resolve viewer and provisioning tokens with backward-compat logic.
	// Legacy: if only GrafanaToken is set, treat it as the viewer token and
	// disable provisioning. The deprecation WARN fires once per process
	// (sync.Once) instead of every 5min discovery cycle (F#27).
	viewerToken := d.config.GrafanaViewerToken
	provisioningToken := d.config.GrafanaProvisioningToken
	if d.config.GrafanaToken != "" && viewerToken == "" && provisioningToken == "" {
		grafanaTokenDeprecationOnce.Do(func() {
			d.logger.Warn("monitoring.grafanatoken is deprecated; set grafanaviewertoken and grafanaprovisioningtoken instead — provisioning disabled until you split the tokens")
		})
		viewerToken = d.config.GrafanaToken
	}

	var grafProxy http.Handler
	if grafURL != "" {
		// Proxy is always created when Grafana is discovered — viewerToken is optional
		// (it adds an Authorization header for Grafana instances that require auth)
		proxy, err := newGrafanaProxy(grafURL, viewerToken)
		if err != nil {
			d.logger.Error("failed to create grafana proxy", "url", grafURL, "error", err)
		} else {
			grafProxy = proxy
		}
	}

	// Read client backs dashboard listing (viewer token); provisioning client
	// backs dashboard writes (provisioning token). Listing is a read operation
	// and must not depend on the provisioning token — otherwise the dashboards
	// page is empty in the common sidecar-provisioned deployment where only a
	// viewer token is set.
	grafReadClient, grafProvClient := buildGrafanaClients(grafURL, viewerToken, provisioningToken)
	if grafURL != "" && grafProvClient == nil {
		d.logger.Warn("grafana provisioning token not set — dashboard provisioning disabled")
	}

	// Provision dashboards once when Grafana is first discovered (or rediscovered)
	d.mu.RLock()
	alreadyProvisioned := d.dashboardsProvisioned
	lastCount := d.dashboardsProvCount
	d.mu.RUnlock()

	if grafProvClient == nil {
		// Reset flag so we re-provision when Grafana comes back
		alreadyProvisioned = false
		lastCount = 0
	} else if !alreadyProvisioned {
		count, err := grafProvClient.ProvisionDashboards(ctx, d.logger)
		if err != nil {
			d.logger.Error("dashboard provisioning failed", "error", err)
			status.Dashboards = DashboardStatus{Error: err.Error()}
		} else {
			alreadyProvisioned = true
			lastCount = count
			status.Dashboards = DashboardStatus{Provisioned: true, Count: count}
			d.logger.Info("dashboards provisioned", "count", count)
		}
	} else {
		// Already provisioned — report cached status
		status.Dashboards = DashboardStatus{Provisioned: true, Count: lastCount}
	}

	d.mu.Lock()
	if ctx.Err() != nil {
		d.mu.Unlock()
		return
	}
	d.status = status
	d.promClient = promClient
	d.grafProxy = grafProxy
	d.grafClient = grafReadClient
	d.dashboardsProvisioned = alreadyProvisioned
	d.dashboardsProvCount = lastCount
	d.mu.Unlock()

	d.logger.Info("monitoring discovery complete",
		"prometheus", promURL != "",
		"grafana", grafURL != "",
		"operator", status.HasOperator,
	)
}

// buildGrafanaClients constructs the Grafana API clients for a discovered
// Grafana instance, separating read from write privileges:
//
//   - read: built whenever Grafana is discovered, carrying the viewer token
//     (which may be empty for anonymous Grafana). Backs dashboard listing
//     (GrafanaAPIClient → HandleDashboards), a read operation that must work
//     regardless of whether dashboard provisioning is configured.
//   - prov: built only when a provisioning token is set, carrying that token.
//     Backs dashboard/folder writes (ProvisionDashboards).
//
// Returns (nil, nil) when Grafana is not discovered.
func buildGrafanaClients(grafURL, viewerToken, provisioningToken string) (read, prov *GrafanaClient) {
	if grafURL == "" {
		return nil, nil
	}
	read = NewGrafanaClient(grafURL, viewerToken)
	if provisioningToken != "" {
		prov = NewGrafanaClient(grafURL, provisioningToken)
	}
	return read, prov
}

// checkOperatorCRDs checks whether Prometheus Operator CRDs are installed.
func (d *Discoverer) checkOperatorCRDs(ctx context.Context) bool {
	// nolint:cluster-routing local path: in-cluster discovery describes the local installation only; a remote cluster's Prometheus comes from its metrics binding (resolver.go).
	disc := d.k8sClient.DiscoveryClient()
	if disc == nil {
		return false
	}
	resources, err := disc.ServerResourcesForGroupVersion("monitoring.coreos.com/v1")
	if err != nil {
		return false
	}
	for _, r := range resources.APIResources {
		if r.Kind == "ServiceMonitor" {
			return true
		}
	}
	return false
}

// wellKnownPrometheusServices are common Prometheus service names.
var wellKnownPrometheusServices = []struct{ name, namespace string }{
	{"prometheus-kube-prometheus-prometheus", "monitoring"},
	{"prometheus-operated", "monitoring"},
	{"prometheus-server", "monitoring"},
	{"prometheus", "monitoring"},
}

// wellKnownGrafanaServices are common Grafana service names.
var wellKnownGrafanaServices = []struct{ name, namespace string }{
	{"prometheus-grafana", "monitoring"},
	{"kube-prometheus-stack-grafana", "monitoring"},
	{"grafana", "monitoring"},
}

// discoverPrometheus finds a Prometheus service in the cluster.
func (d *Discoverer) discoverPrometheus(ctx context.Context) (string, string) {
	// nolint:cluster-routing local path: in-cluster discovery finds the local Prometheus only; remote clusters use their metrics binding.
	cs := d.k8sClient.BaseClientset()

	// 1. Check configured namespace hint first
	if d.config.Namespace != "" {
		if url, method := d.findServiceByLabel(ctx, d.config.Namespace, "app.kubernetes.io/name", "prometheus", 9090); url != "" {
			return url, method
		}
	}

	// 2. Well-known service names
	for _, svc := range wellKnownPrometheusServices {
		ns := svc.namespace
		if d.config.Namespace != "" {
			ns = d.config.Namespace
		}
		_, err := cs.CoreV1().Services(ns).Get(ctx, svc.name, metav1.GetOptions{})
		if err == nil {
			return fmt.Sprintf("http://%s.%s:9090", svc.name, ns), "service-name"
		}
	}

	// 3. Label selector across all namespaces
	if url, method := d.findServiceByLabel(ctx, "", "app.kubernetes.io/name", "prometheus", 9090); url != "" {
		return url, method
	}

	return "", ""
}

// discoverGrafana finds a Grafana service in the cluster.
func (d *Discoverer) discoverGrafana(ctx context.Context) (string, string) {
	// nolint:cluster-routing local path: in-cluster discovery finds the local Grafana only.
	cs := d.k8sClient.BaseClientset()

	// 1. Check configured namespace hint first
	if d.config.Namespace != "" {
		if url, method := d.findServiceByLabel(ctx, d.config.Namespace, "app.kubernetes.io/name", "grafana", 80); url != "" {
			return url, method
		}
	}

	// 2. Well-known service names
	for _, svc := range wellKnownGrafanaServices {
		ns := svc.namespace
		if d.config.Namespace != "" {
			ns = d.config.Namespace
		}
		s, err := cs.CoreV1().Services(ns).Get(ctx, svc.name, metav1.GetOptions{})
		if err == nil {
			port := int32(80)
			if len(s.Spec.Ports) > 0 {
				port = s.Spec.Ports[0].Port
			}
			return fmt.Sprintf("http://%s.%s:%d", svc.name, ns, port), "service-name"
		}
	}

	// 3. Label selector across all namespaces
	if url, method := d.findServiceByLabel(ctx, "", "app.kubernetes.io/name", "grafana", 80); url != "" {
		return url, method
	}

	return "", ""
}

// findServiceByLabel searches for a service by label in a given namespace (or all namespaces if empty).
func (d *Discoverer) findServiceByLabel(ctx context.Context, namespace, labelKey, labelValue string, defaultPort int32) (string, string) {
	// nolint:cluster-routing local path: in-cluster discovery searches the local cluster's Services only.
	cs := d.k8sClient.BaseClientset()
	selector := fmt.Sprintf("%s=%s", labelKey, labelValue)

	svcs, err := cs.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
		Limit:         1,
	})
	if err != nil || len(svcs.Items) == 0 {
		return "", ""
	}

	svc := svcs.Items[0]
	port := defaultPort
	if len(svc.Spec.Ports) > 0 {
		port = svc.Spec.Ports[0].Port
	}
	return fmt.Sprintf("http://%s.%s:%d", svc.Name, svc.Namespace, port), "service-label"
}

// newGrafanaProxy creates a reverse proxy to Grafana with auth header injection.
func newGrafanaProxy(grafanaURL, token string) (http.Handler, error) {
	target, err := url.Parse(grafanaURL)
	if err != nil {
		return nil, fmt.Errorf("parsing grafana URL: %w", err)
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// Strip the proxy prefix from the path
			path := r.In.URL.Path
			path = strings.TrimPrefix(path, "/api/v1/monitoring/grafana/proxy")
			if path == "" {
				path = "/"
			}

			r.SetURL(target)
			r.Out.URL.Path = path
			r.Out.URL.RawQuery = r.In.URL.RawQuery

			// The browser's cookies carry k8sCenter's own access and refresh
			// tokens; neither they nor its Authorization header may reach
			// Grafana, its plugins or its access logs.
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Authorization")
			// Inject Grafana service account token (if configured)
			if token != "" {
				r.Out.Header.Set("Authorization", "Bearer "+token)
			}
			r.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			// Strip Grafana's own security headers — KubeCenter sets its own CSP
			resp.Header.Del("X-Frame-Options")
			resp.Header.Del("Content-Security-Policy")
			// Prevent session fixation via proxied cookies
			resp.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Error("grafana proxy error", "err", err, "path", r.URL.Path)
			http.Error(w, `{"error":{"code":502,"message":"monitoring service unavailable"}}`, http.StatusBadGateway)
		},
	}
	// F#17: bound the response-header wait so a slow/hung Grafana backend
	// can't tie up proxy goroutines indefinitely. Matches the 30s timeouts on
	// GrafanaClient.QueryRange / PrometheusClient.QueryRange.
	//
	// P2-6 part 2 (Phase 4 security audit 2026-05-22): the dial path uses
	// SafeDialContext so each new connection re-resolves the Grafana host
	// and rejects private/loopback/link-local/metadata IPs. Defends against
	// DNS rebinding (an attacker's resolver flipping between validation
	// and dial) and against Grafana issuing a 30x redirect to an internal
	// address — every dial in the redirect chain re-runs the IP check.
	safeTransport := k8s.SafeHTTPTransport()
	safeTransport.ResponseHeaderTimeout = 30 * time.Second
	proxy.Transport = safeTransport
	return proxy, nil
}

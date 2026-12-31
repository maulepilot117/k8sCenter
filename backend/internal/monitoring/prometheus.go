package monitoring

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/api"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

// PrometheusClient wraps the Prometheus v1 API for KubeCenter queries.
type PrometheusClient struct {
	api v1.API
}

// NewPrometheusClient creates a typed API client for the given Prometheus
// address. The underlying HTTP transport uses k8s.SafeHTTPTransport so
// every TCP dial re-resolves the Prometheus host and blocks private/
// loopback/link-local/metadata candidate IPs (P2-6 part 2, Phase 4
// security audit 2026-05-22).
func NewPrometheusClient(address string) (*PrometheusClient, error) {
	return NewPrometheusClientWithTransport(address, k8s.SafeHTTPTransport())
}

// NewPrometheusClientWithTransport builds the same client as
// NewPrometheusClient but with a caller-supplied http.RoundTripper. Use
// in tests that talk to httptest.Server URLs on loopback (which the
// safe-by-default transport rejects). Production code MUST use
// NewPrometheusClient so the SSRF defense stays wired by default.
func NewPrometheusClientWithTransport(address string, rt http.RoundTripper) (*PrometheusClient, error) {
	return newPrometheusClient(api.Config{
		Address:      address,
		RoundTripper: rt,
	})
}

func newPrometheusClient(cfg api.Config) (*PrometheusClient, error) {
	// Preserve the caller's transport, credentials and redirect policy.
	if cfg.Client != nil {
		copyClient := *cfg.Client
		copyClient.Transport = boundedMetricsTransport{copyClient.Transport}
		cfg.Client = &copyClient
	} else {
		cfg.RoundTripper = boundedMetricsTransport{cfg.RoundTripper}
	}
	client, err := api.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating prometheus client: %w", err)
	}
	return &PrometheusClient{api: v1.NewAPI(client)}, nil
}

// Query runs a PromQL instant query. Prometheus's info-level annotations
// (v1.Infos) are dropped: only warnings are surfaced to callers.
func (p *PrometheusClient) Query(ctx context.Context, query string, ts time.Time) (model.Value, v1.Warnings, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	val, warnings, _, err := p.api.Query(ctx, query, ts, v1.WithLimit(maxMetricSeries+1))
	return checkedMetrics(val, warnings, err)
}

// QueryRange runs a PromQL range query. Info-level annotations are dropped,
// as in Query.
func (p *PrometheusClient) QueryRange(ctx context.Context, query string, start, end time.Time, step time.Duration) (model.Value, v1.Warnings, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	val, warnings, _, err := p.api.QueryRange(ctx, query, v1.Range{
		Start: start,
		End:   end,
		Step:  step,
	}, v1.WithLimit(maxMetricSeries+1))
	return checkedMetrics(val, warnings, err)
}

const maxMetricSeries = 10000

type boundedMetricsTransport struct{ base http.RoundTripper }

func (t boundedMetricsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, fmt.Errorf("missing metrics transport")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	limit := int64(16 << 20)
	if resp.StatusCode >= 400 {
		limit = 64 << 10
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, limit)
	return resp, nil
}

// Ask for one extra entry on servers supporting limit. Check again for
// compatible backends that ignore it. Never render a truncated chart.
func checkedMetrics(v model.Value, w v1.Warnings, err error) (model.Value, v1.Warnings, error) {
	if err != nil {
		return nil, w, err
	}
	count := 0
	switch data := v.(type) {
	case model.Matrix:
		count = len(data)
	case model.Vector:
		count = len(data)
	}
	if count > maxMetricSeries {
		return nil, w, fmt.Errorf("metrics result exceeds %d series, narrow the query", maxMetricSeries)
	}
	return v, w, nil
}

// QueryTemplate is a named PromQL query with variable substitution.
type QueryTemplate struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Query       string   `json:"query"`
	Variables   []string `json:"variables"`
}

// Render substitutes validated variable values into the template.
func (t QueryTemplate) Render(vars map[string]string) (string, error) {
	q := t.Query
	for _, v := range t.Variables {
		val, ok := vars[v]
		if !ok {
			return "", fmt.Errorf("missing required variable: %s", v)
		}
		if !isValidK8sName(val) {
			return "", fmt.Errorf("invalid value for %s: %q", v, val)
		}
		q = strings.ReplaceAll(q, "$"+v, val)
	}
	return q, nil
}

// isValidK8sName validates a value is a safe Kubernetes name (prevents PromQL injection).
func isValidK8sName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// isValidInstanceLabel validates a Prometheus `instance` label value.
//
// Node-exporter instance labels do not follow the k8s DNS-1123 name rules:
//   - GKE/EKS node names contain uppercase letters and hyphens, e.g.
//     "gke-cluster-pool-1A2B3C4D".
//   - The label is often a host:port pair, e.g. "192.168.1.5:9100".
//   - kube-state-metrics may emit `_` separators.
//
// We still constrain to a safe character class — ASCII alphanumerics, `.`, `-`,
// `_`, `:` — so it cannot inject quotes, braces, regex metacharacters, or
// whitespace into the surrounding PromQL label expression. Length capped at 253
// to match the strict validator. Used for the `name` parameter on node-scoped
// slugs (nodes/cpu, nodes/memory, nodes/load, etc.) where .Name maps to the
// node-exporter `instance` label.
func isValidInstanceLabel(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '-' || c == '_' || c == ':':
		default:
			return false
		}
	}
	return true
}

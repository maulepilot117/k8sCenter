package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/store"
)

// ProbeImpersonateRights runs a SelfSubjectAccessReview against the
// impersonate verb on users. Used by ProbeOne and by the cluster-registration
// handler to fail-fast when the stored bearer cannot impersonate — every
// KubeCenter request impersonates a username, so a missing grant turns into
// a runtime 403 on every feature.
//
// F#22 — surface the gap at probe time, not at first user-facing request.
func ProbeImpersonateRights(ctx context.Context, client kubernetes.Interface) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	sar := &authzv1.SelfSubjectAccessReview{
		Spec: authzv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authzv1.ResourceAttributes{
				Verb:     "impersonate",
				Resource: "users",
				Group:    "",
			},
		},
	}
	resp, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("SelfSubjectAccessReview failed: %w", err)
	}
	if !resp.Status.Allowed {
		reason := resp.Status.Reason
		if reason == "" {
			reason = "API server denied impersonate on users"
		}
		return fmt.Errorf("%s", reason)
	}
	return nil
}

// ClusterStatus is the health-status vocabulary for a registered cluster, as
// written to store.ClusterRecord.Status by ClusterProber and compared by
// consumers elsewhere (e.g. server.handle_clusters.go,
// server.handle_capabilities.go) that report cluster reachability.
// store.ClusterRecord.Status is a plain string column — store cannot import
// this package (it would create an import cycle, since this package already
// imports store), so these constants are the sole typed source of truth for
// the four valid values. A rename here that isn't mirrored at every
// comparison site would silently mark clusters unreachable with no compiler
// error — hence TestClusterStatusValues pinning the literal contract below.
type ClusterStatus string

// String returns the plain string form, for passing to
// store.ClusterStore.UpdateStatus or comparing against
// store.ClusterRecord.Status.
func (s ClusterStatus) String() string {
	return string(s)
}

const (
	StatusConnected    ClusterStatus = "connected"
	StatusDisconnected ClusterStatus = "disconnected"
	StatusBlocked      ClusterStatus = "blocked"
	StatusError        ClusterStatus = "error"
)

// StatusChangeFunc is called when a cluster's probe status transitions.
// Parameters: ctx, clusterID, oldStatus, newStatus.
type StatusChangeFunc func(ctx context.Context, clusterID, oldStatus, newStatus string)

// ClusterStatusStore is the slice of *store.ClusterStore the prober needs.
// It exists so the probe logic can be tested without PostgreSQL.
type ClusterStatusStore interface {
	List(ctx context.Context) ([]store.ClusterRecord, error)
	Get(ctx context.Context, id string) (*store.ClusterRecord, error)
	UpdateProbeStatus(ctx context.Context, cluster *store.ClusterRecord, status, message, k8sVersion string, nodeCount int) error
}

// ClusterProber periodically checks the health of registered remote clusters.
// It also exposes ProbeOne for on-demand testing from the API.
type ClusterProber struct {
	mu             sync.Mutex
	active         map[string]chan struct{}
	nextProbe      int
	clusterStore   ClusterStatusStore
	localClient    kubernetes.Interface
	encKey         string
	onStatusChange StatusChangeFunc
	logger         *slog.Logger
}

// SetStatusChangeFunc sets the callback for cluster status transitions.
// This allows late-binding when the notification service isn't available at construction time.
func (p *ClusterProber) SetStatusChangeFunc(fn StatusChangeFunc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onStatusChange = fn
}

// probeTimeout bounds every probe request at the transport. client-go's
// ServerVersion takes no context, so only a transport timeout can stop a
// hung API server from tying up a worker.
const probeTimeout = 10 * time.Second

// SetLocalClient supplies the client used to probe the local cluster record.
// It is the service account's own clientset: a status probe is a background
// operation, not a user request, so it does not impersonate (same footing as
// the CRD discovery loops that use BaseClientset()). Build it with
// NewLocalProbeClient so its requests carry probeTimeout.
func (p *ClusterProber) SetLocalClient(cs kubernetes.Interface) {
	p.localClient = cs
}

// NewLocalProbeClient builds the local probe's clientset from the service
// account's base config, with the same timeout and rate limits as a remote
// probe. The shared base clientset sets no timeout.
func NewLocalProbeClient(base *rest.Config) (kubernetes.Interface, error) {
	cfg := rest.CopyConfig(base)
	cfg.Timeout = probeTimeout
	cfg.QPS = 10
	cfg.Burst = 20
	return kubernetes.NewForConfig(cfg)
}

// NewClusterProber creates a cluster health prober.
func NewClusterProber(cs ClusterStatusStore, encKey string, onStatusChange StatusChangeFunc, logger *slog.Logger) *ClusterProber {
	return &ClusterProber{
		clusterStore:   cs,
		encKey:         encKey,
		onStatusChange: onStatusChange,
		logger:         logger,
	}
}

// Run starts the probing loop. Probes immediately on startup, then about every minute.
// Blocks until ctx is cancelled.
func (p *ClusterProber) Run(ctx context.Context) {
	recoverutil.Tick(ctx, p.logger, "k8s cluster probe", p.probeAll)
	// Jitter each cycle to avoid synchronized bursts across replicas.
	interval := func() time.Duration { return time.Minute - 3*time.Second + rand.N(6*time.Second) }
	ticker := time.NewTimer(interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ticker.Reset(interval())
			recoverutil.Tick(ctx, p.logger, "k8s cluster probe", p.probeAll)
		}
	}
}

func (p *ClusterProber) probeAll(ctx context.Context) {
	clusters, err := p.clusterStore.List(ctx)
	if err != nil {
		p.logger.Error("failed to list clusters for probing", "error", err)
		return
	}

	if len(clusters) == 0 {
		return
	}
	p.mu.Lock()
	start := p.nextProbe % len(clusters)
	p.nextProbe = (start + 1) % len(clusters)
	p.mu.Unlock()
	var pool errgroup.Group
	pool.SetLimit(4)
	for i := range clusters {
		if ctx.Err() != nil {
			break
		}
		c := clusters[(start+i)%len(clusters)]
		recoverutil.Go(&pool, p.logger, "cluster probe", func() error {
			if _, err := p.ProbeOne(ctx, c.ID); err != nil {
				p.logger.Debug("probe failed", "clusterID", c.ID, "error", err)
			}
			return nil
		})
	}
	_ = pool.Wait() // panics logged by recoverutil; failures are per cluster
}

// acquireProbe serializes background and on-demand probes for each cluster.
// Waiters re-read the record after acquiring the slot, including credentials.
func (p *ClusterProber) acquireProbe(ctx context.Context, id string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.active == nil {
			p.active = make(map[string]chan struct{})
		}
		done := p.active[id]
		if done == nil {
			done = make(chan struct{})
			p.active[id] = done
			p.mu.Unlock()
			return func() {
				p.mu.Lock()
				delete(p.active, id)
				close(done)
				p.mu.Unlock()
			}, nil
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// A stale probe must never emit a transition for a replacement record.
func (p *ClusterProber) recordProbe(ctx context.Context, cluster *store.ClusterRecord, status ClusterStatus, message, version string, nodes int) error {
	if err := p.clusterStore.UpdateProbeStatus(ctx, cluster, status.String(), message, version, nodes); err != nil {
		p.logger.Debug("probe status not recorded", "clusterID", cluster.ID, "error", err)
		return err
	}
	p.emitStatusChange(ctx, cluster.ID, cluster.Status, status.String())
	return nil
}

// ProbeOne probes a single cluster and updates its status in the database.
// Returns the updated ClusterRecord. Exported for use by the test endpoint.
func (p *ClusterProber) ProbeOne(ctx context.Context, clusterID string) (*store.ClusterRecord, error) {
	release, err := p.acquireProbe(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	defer release()
	// Fetch full record with credentials (List() omits them)
	cluster, err := p.clusterStore.Get(ctx, clusterID)
	if err != nil {
		return nil, fmt.Errorf("cluster %s not found: %w", clusterID, err)
	}

	// The local record carries placeholder credentials ("in-cluster", "{}"),
	// so it can never go through the remote path below.
	if cluster.IsLocal {
		return p.probeLocal(ctx, cluster)
	}

	// SSRF check — re-resolve DNS at probe time (DNS rebinding defense)
	if err := ValidateRemoteURL(cluster.APIServerURL); err != nil {
		_ = p.recordProbe(ctx, cluster, StatusBlocked, "URL resolves to private address", "", 0)
		return nil, fmt.Errorf("SSRF blocked: %w", err)
	}

	// Decrypt credentials
	token, err := store.Decrypt(cluster.AuthData, p.encKey)
	if err != nil {
		_ = p.recordProbe(ctx, cluster, StatusError, "credential error", "", 0)
		return nil, fmt.Errorf("decryption failed: %w", err)
	}

	var caData []byte
	if len(cluster.CAData) > 0 {
		caData, err = store.Decrypt(cluster.CAData, p.encKey)
		if err != nil {
			// CA was stored but can't be decrypted — don't auto-downgrade to insecure
			_ = p.recordProbe(ctx, cluster, StatusError, "credential error", "", 0)
			return nil, fmt.Errorf("CA decryption failed: %w", err)
		}
	}

	// Build rest.Config with 10s timeout enforced at transport level.
	// F#1 — TLS policy MUST match cluster_router.buildRemoteConfig: when no
	// CAData is stored, only opt-in AllowInsecureTLS clusters may probe with
	// TLS verification disabled. Without this, the prober happily disabled
	// TLS verification on every CA-less remote — even those the router would
	// refuse to build a client for at request time — and reported them as
	// "connected", masking the misconfiguration. F#5 audit 2026-05-22.
	// NewRemoteRESTConfig attaches the strict dialer, so the probe re-checks
	// the resolved address on every dial instead of trusting the
	// ValidateRemoteURL result above (R-4).
	cfg := NewRemoteRESTConfig(cluster.APIServerURL, string(token), caData)
	cfg.Timeout = probeTimeout
	cfg.QPS = 10
	cfg.Burst = 20
	if err := applyClusterTLS(cfg, clusterID, caData, cluster.AllowInsecureTLS, p.logger); err != nil {
		_ = p.recordProbe(ctx, cluster, StatusError, "TLS verification required (no CA, AllowInsecureTLS=false)", "", 0)
		return nil, err
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		_ = p.recordProbe(ctx, cluster, StatusError, sanitizeProbeError(err), "", 0)
		return nil, err
	}

	version, err := cs.Discovery().ServerVersion()
	if err != nil {
		_ = p.recordProbe(ctx, cluster, StatusDisconnected, sanitizeProbeError(err), "", 0)
		return nil, err
	}

	// F#22 — Verify the stored bearer can still impersonate users. If the
	// remote RBAC was tightened post-registration (token rotated, role
	// trimmed), surface the gap as a "disconnected" probe rather than letting
	// the cluster stay "connected" while every actual request 403s.
	if err := ProbeImpersonateRights(ctx, cs); err != nil {
		_ = p.recordProbe(ctx, cluster, StatusDisconnected, "credentials cannot impersonate users", "", 0)
		return nil, fmt.Errorf("impersonate probe failed: %w", err)
	}

	// Node count (limit=500 — sufficient for any real cluster)
	nodeCount := 0
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 500})
	if err == nil {
		nodeCount = len(nodes.Items)
	}

	// Update status
	if err := p.recordProbe(ctx, cluster, StatusConnected, "", version.GitVersion, nodeCount); err != nil {
		return nil, err
	}
	p.logger.Debug("cluster probe succeeded", "clusterID", clusterID, "version", version.GitVersion, "nodes", nodeCount)

	updated, _ := p.clusterStore.Get(ctx, clusterID)
	return updated, nil
}

// probeLocal refreshes the local cluster record's status, version and node
// count using the service account's own client. When no local client is
// configured the record is left untouched.
func (p *ClusterProber) probeLocal(ctx context.Context, cluster *store.ClusterRecord) (*store.ClusterRecord, error) {
	if p.localClient == nil {
		return nil, fmt.Errorf("local cluster probing is not configured")
	}
	id := cluster.ID

	version, err := p.localClient.Discovery().ServerVersion()
	if err != nil {
		_ = p.recordProbe(ctx, cluster, StatusDisconnected, sanitizeProbeError(err), "", 0)
		return nil, err
	}

	nodeCount := 0
	nodes, err := p.localClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 500})
	if err == nil {
		nodeCount = len(nodes.Items)
	}

	if err := p.recordProbe(ctx, cluster, StatusConnected, "", version.GitVersion, nodeCount); err != nil {
		return nil, err
	}
	p.logger.Debug("local cluster probe succeeded", "clusterID", id, "version", version.GitVersion, "nodes", nodeCount)

	updated, _ := p.clusterStore.Get(ctx, id)
	return updated, nil
}

// emitStatusChange invokes the status change callback when a cluster transitions state.
func (p *ClusterProber) emitStatusChange(ctx context.Context, clusterID, oldStatus, newStatus string) {
	p.mu.Lock()
	callback := p.onStatusChange
	p.mu.Unlock()
	if callback == nil || oldStatus == newStatus {
		return
	}
	callback(ctx, clusterID, oldStatus, newStatus)
}

// sanitizeProbeError strips raw Go error details. Returns only safe categories.
func sanitizeProbeError(err error) string {
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "connection refused"):
		return "connection refused"
	case strings.Contains(s, "i/o timeout") || strings.Contains(s, "deadline exceeded"):
		return "connection timeout"
	case strings.Contains(s, "certificate") || strings.Contains(s, "tls") || strings.Contains(s, "x509"):
		return "TLS certificate error"
	case strings.Contains(s, "401") || strings.Contains(s, "403") || strings.Contains(s, "unauthorized"):
		return "authentication failed"
	case strings.Contains(s, "no such host"):
		return "DNS resolution failed"
	default:
		return "connection error"
	}
}

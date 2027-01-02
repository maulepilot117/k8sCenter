package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesshub"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/server"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

type pilotRuntime struct {
	access        *server.ManagedAccess
	api, listener *http.Server
	digest        [32]byte
	clusterID     string
	clusters      *store.ClusterStore
	router        *k8s.ClusterRouter
	peers         *pilotPeers
	grants        *store.StepUpStore
	passkeys      *store.PasskeyStore
	hosts         *passkey.Hostnames
	rates         *store.AccessRateStore
	states        *auth.OIDCStateStore
	auditStore    *audit.PostgresStore
	retentionDays int
	ready         atomic.Bool
}

func runPilot(ctx context.Context, cfg *config.Config, db *store.DB, dir string, logger *slog.Logger) error {
	if err := checkPilotSettings(cfg); err != nil {
		return err
	}
	// Only trust from the in-cluster configuration and an optional, scoped
	// EndpointSlice reader are needed. Never load a developer kubeconfig.
	local, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	p, err := preparePilot(cfg, db, dir, local, logger)
	if err != nil {
		return err
	}
	log := audit.NewPostgresLogger(p.auditStore, logger)
	defer log.Close()
	startup, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := p.buildAPI(startup, cfg, db, logger, log); err != nil {
		return err
	}
	if err := p.peers.refresh(startup); err != nil {
		return fmt.Errorf("frontend peer lookup failed: %w", err)
	}
	// Reserve both sockets before making the durable one-way cutover.
	apiLn, err := net.Listen("tcp", p.api.Addr)
	if err != nil {
		return err
	}
	defer apiLn.Close()
	syncLn, err := net.Listen("tcp", p.listener.Addr)
	if err != nil {
		return err
	}
	defer syncLn.Close()
	return p.serve(ctx, apiLn, syncLn, cfg.Server.ShutdownTimeout, logger)
}

func preparePilot(cfg *config.Config, db *store.DB, dir string, local *rest.Config, logger *slog.Logger) (*pilotRuntime, error) {
	endpoints, err := k8s.ParsePrivateEndpoints(cfg.PrivateEndpoints)
	if err != nil {
		return nil, err
	}
	clusters := store.NewClusterStore(db.Pool, cfg.DataEncryptionKey())
	router := k8s.NewClusterRouter(nil, clusters, cfg.DataEncryptionKey(), logger)
	router.SetPrivateEndpoints(endpoints)
	policy := store.NewAccessStore(db.Pool)
	f, err := os.Open(filepath.Join(dir, "pins.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var pins []accesshub.Pin
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if d.Decode(&pins) != nil || len(pins) == 0 || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid target pin list")
	}
	for _, pin := range pins {
		if (pin.Generation == "local") != (pin.TargetID == cfg.ClusterID) {
			return nil, errors.New("local target pin must match cluster ID")
		}
	}
	hub, err := accesshub.New(clusters, policy, router, local, pins)
	if err != nil {
		return nil, err
	}
	caFile := filepath.Join(dir, "ca.crt")
	srv, err := hub.Server(":9444", caFile)
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) || !roots.Equal(srv.TLSConfig.ClientCAs) {
		return nil, errors.New("managed client trust changed during startup")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	if err != nil || !validPilotCertificate(pair.Leaf, time.Now()) {
		return nil, errors.New("invalid managed listener certificate")
	}
	srv.TLSConfig.Certificates = []tls.Certificate{pair}
	digest, err := pilotDigest(cfg, pins, ca)
	if err != nil {
		return nil, err
	}
	peers, err := newPilotPeers(cfg.Server.FrontendService, local)
	if err != nil {
		return nil, err
	}
	return &pilotRuntime{
		auditStore: audit.NewPostgresStore(db.Pool), retentionDays: cfg.Audit.RetentionDays,
		clusterID: cfg.ClusterID, clusters: clusters, router: router, digest: digest, peers: peers,
		access: &server.ManagedAccess{Policy: policy, Hub: hub}, listener: srv,
	}, nil
}

func validPilotCertificate(cert *x509.Certificate, now time.Time) bool {
	return cert != nil && !now.Before(cert.NotBefore) && now.Before(cert.NotAfter) &&
		(len(cert.ExtKeyUsage) == 0 || slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageAny))
}

// Pin effective authentication, authorization and trust settings. A mounted
// server leaf can renew independently. Never log or persist the unhashed input.
func pilotDigest(cfg *config.Config, pins []accesshub.Pin, ca []byte) ([32]byte, error) {
	sorted := slices.Clone(pins)
	slices.SortFunc(sorted, func(a, b accesshub.Pin) int { return cmp.Compare(a.TargetID, b.TargetID) })
	providerCAs := map[string][]byte{}
	for _, p := range cfg.Auth.LDAP {
		providerCAs[p.CACertPath] = nil
	}
	for _, p := range cfg.Auth.OIDC {
		providerCAs[p.CACertPath] = nil
	}
	delete(providerCAs, "")
	for path := range providerCAs {
		data, err := os.ReadFile(path)
		if err != nil || !x509.NewCertPool().AppendCertsFromPEM(data) {
			return [32]byte{}, errors.New("invalid provider trust bundle")
		}
		providerCAs[path] = data
	}
	raw, err := json.Marshal([]any{"managed-config-v1", cfg.ClusterID, cfg.Auth, cfg.Server, cfg.CORS, cfg.DataEncryptionKey(), cfg.PrivateEndpoints, sorted, ca, providerCAs, cfg.Audit.RetentionDays})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func (p *pilotRuntime) check(ctx context.Context) error {
	if !p.peers.current() || !validPilotCertificate(p.listener.TLSConfig.Certificates[0].Leaf, time.Now()) {
		return errors.New("managed trust unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return p.clusters.CheckManagedLocal(ctx, p.clusterID, p.digest)
}

func (p *pilotRuntime) guard(next http.Handler, public bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !(public && r.URL.Path == "/healthz") && (!p.ready.Load() || p.check(r.Context()) != nil) {
			http.Error(w, "managed access unavailable", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *pilotRuntime) serve(ctx context.Context, apiLn, syncLn net.Listener, timeout time.Duration, logger *slog.Logger) error {
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := p.clusters.EnsureManagedLocal(startup, p.clusterID, p.digest); err != nil {
		return err
	}
	if _, err := p.hosts.RememberPreset(startup); err != nil {
		return err
	}
	if err := p.check(startup); err != nil {
		return err
	}

	workers, stop := context.WithCancel(ctx)
	defer stop()
	p.states.StartCleanup(workers, time.Minute)
	go p.maintenance(workers, logger)
	go recoverutil.Safe(logger, "managed audit retention", func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		runAuditRetention(workers, logger, ticker.C, func(ctx context.Context) (int64, error) {
			if err := p.check(ctx); err != nil {
				return 0, err
			}
			return p.auditStore.Cleanup(ctx, p.retentionDays)
		})
	})
	if p.peers != nil {
		go p.peers.run(workers, logger)
	}
	errs := make(chan error, 2)
	go func() { errs <- p.listener.ServeTLS(syncLn, "", "") }()
	go func() { errs <- p.api.Serve(apiLn) }()
	p.ready.Store(true)
	logger.Info("managed API and agent listeners started")
	var cause error
	select {
	case <-ctx.Done():
	case cause = <-errs:
	}
	p.ready.Store(false)
	stop()
	shutdown, done := context.WithTimeout(context.Background(), timeout)
	defer done()
	drained := make(chan error, 2)
	for _, srv := range []*http.Server{p.api, p.listener} {
		go func() {
			err := srv.Shutdown(shutdown)
			if err != nil {
				_ = srv.Close()
			}
			drained <- err
		}()
	}
	return errors.Join(cause, <-drained, <-drained)
}

// Sweep on startup, then daily. A failed sweep does not stop later attempts.
func runAuditRetention(ctx context.Context, logger *slog.Logger, ticks <-chan time.Time, cleanup func(context.Context) (int64, error)) {
	for ctx.Err() == nil {
		recoverutil.Tick(ctx, logger, "managed audit retention sweep", func(ctx context.Context) {
			deleted, err := cleanup(ctx)
			if err != nil && ctx.Err() == nil {
				logger.Warn("managed audit cleanup failed", "error", err)
			} else if deleted > 0 {
				logger.Info("managed audit cleanup complete", "deleted", deleted)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

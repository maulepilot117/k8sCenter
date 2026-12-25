package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/server"
	"github.com/kubecenter/kubecenter/internal/store"
)

const workerTLSDir = "/etc/kubecenter/ai-tls/"

func workerPools(c *config.Config) []string {
	a := c.AI
	if !a.Enabled || !a.WorkerEnabled || c.Server.Port == 9443 {
		return nil
	}
	switch {
	case a.WorkerShared == 1 && a.WorkerInteractive == 0 && a.WorkerBackground == 0:
		return []string{"shared"}
	case a.WorkerShared == 0 && a.WorkerInteractive > 0 && a.WorkerInteractive <= 256 && a.WorkerBackground > 0 && a.WorkerBackground <= 256:
		return []string{"interactive", "background"}
	default:
		return nil
	}
}

// Start separately from the public listener. A missing Secret, pool change
// that still needs draining, or unavailable private port affects only AI.
func startWorkerAPI(parent context.Context, log *slog.Logger, cfg *config.Config, s *store.AIStore, transfers server.WorkerDispatch, scheduler *ai.Scheduler) func() {
	pools := workerPools(cfg)
	if len(pools) == 0 {
		log.Warn("AI worker listener disabled by invalid pool or port configuration")
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		recoverutil.Safe(log, "AI worker listener", func() {
			for ctx.Err() == nil {
				err := serveWorkers(ctx, s, cfg.AI, pools, transfers, scheduler)
				if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
					return
				}
				log.Warn("AI worker listener unavailable, check TLS secrets, private port and pool capacity")
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		})
	}()
	return func() { cancel(); <-done }
}

func serveWorkers(ctx context.Context, s *store.AIStore, cfg config.AIConfig, pools []string, transfers server.WorkerDispatch, scheduler *ai.Scheduler) error {
	cert, err := tls.LoadX509KeyPair(workerTLSDir+"tls.crt", workerTLSDir+"tls.key")
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(workerTLSDir + "ca.crt")
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid AI worker CA")
	}
	srv, err := server.NewAIWorkerServer(s, cert, roots, pools, transfers, scheduler)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = s.ConfigurePools(initCtx, cfg.WorkerShared, cfg.WorkerInteractive, cfg.WorkerBackground)
	cancel()
	if err != nil {
		return err
	}
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	return srv.ServeTLS(listener, "", "")
}

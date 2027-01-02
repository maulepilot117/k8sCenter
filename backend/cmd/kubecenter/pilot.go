package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesshub"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/server"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

type pilotRuntime struct {
	policy   *store.AccessStore
	access   *server.ManagedAccess
	listener *http.Server
}

func preparePilot(dir string, policy *store.AccessStore, registry *store.ClusterStore, router *k8s.ClusterRouter, local *rest.Config, ai bool) (*pilotRuntime, error) {
	runtime := &pilotRuntime{policy: policy}
	if dir == "" {
		return runtime, nil
	}
	if ai {
		return nil, errors.New("managed pilot requires AI disabled")
	}
	f, err := os.Open(filepath.Join(dir, "pins.json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var pins []accesshub.Pin
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if d.Decode(&pins) != nil || pins == nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid target pin list")
	}
	hub, err := accesshub.New(registry, policy, router, local, pins)
	if err != nil {
		return nil, err
	}
	srv, err := hub.Server(":9444", filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	srv.TLSConfig.Certificates = []tls.Certificate{pair}
	runtime.listener = srv
	runtime.access = &server.ManagedAccess{Policy: policy, Hub: hub}
	return runtime, nil
}

func (p *pilotRuntime) start(ctx context.Context, errs chan<- error) error {
	if p.access == nil {
		return p.policy.ConfigurePilot(ctx, false)
	}
	ln, err := net.Listen("tcp", p.listener.Addr)
	if err != nil {
		return err
	}
	if err := p.policy.ConfigurePilot(ctx, true); err != nil {
		_ = ln.Close()
		return err
	}
	go func() {
		if err := p.listener.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = p.policy.CleanAccessSessions(ctx)
			}
		}
	}()
	return nil
}

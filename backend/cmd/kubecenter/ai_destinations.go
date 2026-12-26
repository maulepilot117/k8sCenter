package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"os"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

func aiControlPlanes(clusters *store.ClusterStore) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		rows, err := clusters.List(ctx)
		if err != nil {
			return nil, err
		}
		var hosts []string
		for _, row := range rows {
			if row.IsLocal {
				continue
			}
			u, err := url.Parse(row.APIServerURL)
			if err != nil || u.Hostname() == "" {
				return nil, errors.New("invalid Kubernetes API host")
			}
			hosts = append(hosts, u.Hostname())
		}
		return hosts, nil
	}
}

// The installation owns gateway identities, private address sets and roots.
// No HTTP-supplied path, CA, or DNS answer can expand these permissions.
func initAIRouter(s *store.AIStore, cfg config.AIConfig, apiServer string) *ai.Router {
	u, err := url.Parse(apiServer)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	p := &ai.DestinationPolicy{
		ModelTimeouts: ai.ModelTimeouts{
			Connect:       cfg.ModelConnectTimeout,
			FirstResponse: cfg.ModelFirstResponseTimeout,
			Idle:          cfg.ModelIdleTimeout,
		},
		PrivateOnly:  cfg.PrivateOnly,
		Internal:     make(map[string]ai.InternalService),
		BlockedHosts: []string{u.Hostname()},
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		p.BlockedIPs = []netip.Addr{ip}
	}
	r := &ai.Router{Store: s, Policies: s, Destinations: p, GatewayOnly: cfg.GatewayOnly, Gateways: make(map[string]bool)}
	if cfg.DestinationsFile == "" {
		if cfg.GatewayOnly || cfg.PrivateOnly {
			return nil
		}
		return r
	}
	f, err := os.Open(cfg.DestinationsFile)
	if err != nil {
		return nil
	}
	defer f.Close()
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize {
		return nil
	}
	var entries []struct {
		Endpoint  string       `json:"endpoint"`
		Gateway   bool         `json:"gateway"`
		Addresses []netip.Addr `json:"addresses"`
		CAPEM     string       `json:"caPem"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&entries) != nil || d.Decode(new(any)) != io.EOF || len(entries) == 0 || len(entries) > 128 {
		return nil
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		if seen[entry.Endpoint] || len(entry.Addresses) > 32 {
			return nil
		}
		seen[entry.Endpoint] = true
		if entry.Gateway {
			r.Gateways[entry.Endpoint] = true
		}
		if len(entry.Addresses) > 0 {
			service := ai.InternalService{Addresses: entry.Addresses}
			if entry.CAPEM != "" {
				service.Roots = x509.NewCertPool()
				if !service.Roots.AppendCertsFromPEM([]byte(entry.CAPEM)) {
					return nil
				}
			}
			p.Internal[entry.Endpoint] = service
		} else if entry.CAPEM != "" || !entry.Gateway {
			return nil
		}
		trust := ""
		if entry.CAPEM != "" {
			trust = "internal"
		}
		if p.Validate(entry.Endpoint, trust) != nil {
			return nil
		}
	}
	if cfg.GatewayOnly && len(r.Gateways) == 0 {
		return nil
	}
	return r
}

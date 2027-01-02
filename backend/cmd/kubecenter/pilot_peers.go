package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/server/middleware"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	client "k8s.io/client-go/kubernetes/typed/discovery/v1"
	listers "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

// The only hub Kubernetes read is peer discovery for the BFF. Short polling
// bounds stale IP trust even when a watch silently stalls. No workload caches.
type pilotPeers struct {
	namespace, name string
	slices          client.EndpointSliceInterface
	last            atomic.Pointer[peerSnapshot]
}

type peerSnapshot struct {
	until   time.Time
	matches func(net.IP) bool
}

func newPilotPeers(service string, cfg *rest.Config) (*pilotPeers, error) {
	if service == "" {
		return nil, nil
	}
	ns, name, ok := strings.Cut(service, "/")
	if !ok || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Label(name)) != 0 {
		return nil, errors.New("invalid frontend service")
	}
	c, err := client.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &pilotPeers{namespace: ns, name: name, slices: c.EndpointSlices(ns)}, nil
}

func (p *pilotPeers) current() bool {
	if p == nil {
		return true
	}
	v := p.last.Load()
	return v != nil && time.Now().Before(v.until)
}

func (p *pilotPeers) trusted(ip net.IP) bool {
	if p == nil {
		return false
	}
	v := p.last.Load()
	return v != nil && time.Now().Before(v.until) && v.matches(ip)
}

func (p *pilotPeers) refresh(ctx context.Context) error {
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	list, err := p.slices.List(ctx, metav1.ListOptions{LabelSelector: discovery.LabelServiceName + "=" + p.name + "," + discovery.LabelManagedBy + "=endpointslice-controller.k8s.io"})
	if err != nil {
		p.last.Store(nil)
		return err
	}
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for i := range list.Items {
		if err := index.Add(&list.Items[i]); err != nil {
			p.last.Store(nil)
			return err
		}
	}
	lister := listers.NewEndpointSliceLister(index).EndpointSlices(p.namespace)
	p.last.Store(&peerSnapshot{until: time.Now().Add(12 * time.Second), matches: middleware.ServicePeers(lister, p.name)})
	return nil
}

func (p *pilotPeers) run(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.refresh(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("managed frontend peer trust unavailable")
			}
		}
	}
}

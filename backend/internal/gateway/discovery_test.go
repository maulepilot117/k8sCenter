package gateway

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"k8s.io/client-go/discovery"
)

// A Discoverer from NewDiscoverer probes on its first Status call. It used to
// stamp LastChecked at construction, so an unprobed "not available" status
// passed as fresh and the Gateway API page showed nothing detected for the
// first staleDuration after every backend start.
func TestNewDiscoverer_FirstStatusProbes(t *testing.T) {
	cluster := newFakeCluster(t, v1Lists(""))
	d := NewDiscoverer(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.discoOverride = func() discovery.DiscoveryInterface { return cluster.disc }

	status := d.Status(context.Background())
	if !status.Available {
		t.Fatalf("first Status = %+v, want Available (probed)", status)
	}
	if status.LastChecked.IsZero() {
		t.Error("first Status left LastChecked zero, want the probe time")
	}
}

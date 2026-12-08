package certmanager

import (
	"context"
	"io"
	"log/slog"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// A Discoverer from NewDiscoverer probes on its first Status call. It used to
// stamp LastChecked at construction, so an unprobed "not detected" status
// passed as fresh and cert-manager looked absent for the first staleDuration
// after every backend start.
func TestNewDiscoverer_FirstStatusProbes(t *testing.T) {
	cs := fake.NewClientset()
	cs.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{{
		GroupVersion: "cert-manager.io/v1",
		APIResources: []metav1.APIResource{{Name: "certificates", Kind: "Certificate", Namespaced: true}},
	}}
	d := NewDiscoverer(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.clientsetOverride = cs

	status := d.Status(context.Background())
	if !status.Detected {
		t.Fatalf("first Status = %+v, want Detected (probed)", status)
	}
	if status.LastChecked.IsZero() {
		t.Error("first Status left LastChecked zero, want the probe time")
	}
}

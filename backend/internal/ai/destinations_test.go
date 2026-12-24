package ai

import (
	"context"
	"net/netip"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIControlPlaneAlias(t *testing.T) {
	endpoint := "https://model.example"
	active := "api.example"
	p := &DestinationPolicy{
		ControlPlanes: func(context.Context) ([]string, error) { return []string{active}, nil },
		lookup: func(_ context.Context, _, name string) ([]netip.Addr, error) {
			if name == "other.example." {
				return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
	}
	if _, err := p.transport(t.Context(), endpoint, ""); err == nil {
		t.Fatal("accepted DNS alias of API server")
	}
	active = "8.8.8.8"
	if _, err := p.transport(t.Context(), endpoint, ""); err == nil {
		t.Fatal("accepted API address")
	}
	active = "other.example"
	if _, err := p.transport(t.Context(), endpoint, ""); err != nil {
		t.Fatalf("unrelated host: %v", err)
	}
}

func TestAIPrivateRouteCannotBecomePublic(t *testing.T) {
	endpoint := "https://model.example"
	p := &DestinationPolicy{Internal: map[string]InternalService{endpoint: {Addresses: []netip.Addr{netip.MustParseAddr("10.20.30.4")}}}}
	r := Router{Destinations: p}
	c, err := r.Prepare(contract.Connection{Kind: "ollama", Endpoint: endpoint, Shared: true})
	if err != nil || c.TrustRef != "internal" {
		t.Fatalf("unbound private route: %v %v", c, err)
	}
	delete(p.Internal, endpoint)
	if _, err := r.Prepare(c); err == nil {
		t.Fatal("private credential became public")
	}
}

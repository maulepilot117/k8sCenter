package ai

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestCatalogBinding(t *testing.T) {
	c := contract.Connection{Shared: true, ID: uuid.NewString(), Revision: 3, Kind: "anthropic", Endpoint: "https://api.anthropic.com", HasCredential: true}
	f := &routeFixture{row: c}
	r := &Router{Store: f, Destinations: &DestinationPolicy{}}
	ctx := t.Context()
	check := func(context.Context) error { return nil }
	url := c.Endpoint + "/v1/models?limit=100"
	r.Destinations.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	var dials atomic.Int32
	r.Destinations.dial = func(context.Context, string, string) (net.Conn, error) { dials.Add(1); return nil, errDestination }
	for _, bad := range []string{"https://bad.example/v1/models", c.Endpoint + "/v1/messages", "https://api.openai.com/v1/models"} {
		if _, err := r.BindCatalog(ctx, "admin", c, bad, check); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	r.GatewayOnly = true
	if _, err := r.BindCatalog(ctx, "admin", c, url, check); err == nil {
		t.Fatal("bypassed gateway")
	}
	r.GatewayOnly = false
	f.row.Revision++
	if _, err := r.BindCatalog(ctx, "admin", c, url, check); err == nil || f.reads != 0 {
		t.Fatal("read stale credential")
	}
	f.row = c
	b, err := r.BindCatalog(ctx, "admin", c, url, check)
	if err != nil || f.reads != 1 || string(b.Credential) != "test" {
		t.Fatal("missing binding", err)
	}
	tr := b.Provider.(*boundTransport)
	if tr.endpoint.String() != url || tr.method != http.MethodGet || tr.transport.DialTLSContext == nil {
		t.Fatal("missing transport or final authorization gate")
	}
	req, _ := http.NewRequest(http.MethodPost, url, nil)
	if _, err = tr.RoundTrip(req); err == nil || dials.Load() != 0 {
		t.Fatal("permitted POST")
	}
	b, err = r.BindCatalog(ctx, "admin", c, url, check)
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("X-Api-Key", "test")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if _, err = b.Provider.RoundTrip(req); err == nil || dials.Load() != 1 {
		t.Fatal("approved GET did not reach pinned dial")
	}
}

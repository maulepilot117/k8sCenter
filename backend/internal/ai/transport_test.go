package ai

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIBoundRoute(t *testing.T) {
	t.Run("changed host", TestAITransportBinding)
	t.Run("changed DNS", TestAITransportDNS)
	t.Run("gateway only", func(t *testing.T) {
		// Even an approved gateway URL must not be usable as a direct
		// provider or through a custom fallback.
		const gateway = "https://gateway.example/v1"
		r := Router{GatewayOnly: true, Gateways: map[string]bool{gateway: true}, Destinations: &DestinationPolicy{}}
		for _, kind := range []string{"openai", "anthropic", "gemini", "azure-openai", "bedrock", "vertex-ai", "ollama", "lm-studio", "vllm", "custom"} {
			if _, err := r.Prepare(contract.Connection{Kind: kind, Endpoint: gateway, Shared: true}); err == nil {
				t.Errorf("permitted direct %s", kind)
			}
		}
	})
	t.Setenv("HTTPS_PROXY",
		"http://127.0.0.1:1")
	var calls, credentialForwards, redirectsFollowed, delivered atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1" || r.Host != "example.com" {
			redirectsFollowed.Add(1)
			if r.Header.Get("Authorization") != "" {
				credentialForwards.Add(1)
			}
			return
		}
		if r.Header.Get("Authorization") == "Bearer synthetic" {
			delivered.Add(1)
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, "https://example.com/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	const endpoint = "https://example.com/v1"
	ip := netip.MustParseAddr("10.33.3.2")
	svc := InternalService{Addresses: []netip.Addr{ip}, Roots: roots}
	p := &DestinationPolicy{PrivateOnly: true, Internal: map[string]InternalService{endpoint: svc},
		lookup: func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{ip}, nil },
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "10.33.3.2:443" {
				t.Errorf("unpinned dial %v", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}}
	send := func(target, trust string) {
		t.Helper()
		tr, err := p.transport(t.Context(), target, trust)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer synthetic")
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("accepted redirect or invalid TLS for %s", target)
		}
	}
	send(endpoint, "internal")
	if calls.Load() != 1 || delivered.Load() != 1 {
		t.Fatalf("expected successful authenticated TLS call, calls=%d delivered=%d", calls.Load(), delivered.Load())
	}
	// Use a name outside the test certificate wildcard.
	const wrongName = "https://wrong.example.test/v1"
	p.Internal[wrongName] = svc
	send(wrongName, "internal")
	if _, err := p.transport(t.Context(), endpoint, ""); err == nil {
		t.Fatal("allowed system trust instead of configured internal CA")
	}
	if calls.Load() != 1 || credentialForwards.Load() != 0 || redirectsFollowed.Load() != 0 {
		t.Fatalf("calls=%d credentialForwards=%d redirectsFollowed=%d", calls.Load(), credentialForwards.Load(), redirectsFollowed.Load())
	}
	tr, err := p.transport(t.Context(), endpoint, "internal")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("got HTTP %d", resp.StatusCode)
	}
	if resp, err := tr.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Fatal("reused single-use transport")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one additional call, got total %d", calls.Load())
	}
}

func TestAIEndpointPolicy(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.11.1.1")
	p := &DestinationPolicy{BlockedHosts: []string{"api.cluster.test"}, BlockedIPs: []netip.Addr{netip.MustParseAddr("10.1.1.2")}}
	if v, err := NormalizeEndpoint("HTTPS://Example.COM:443/v1/"); err != nil || v != "https://example.com/v1" {
		t.Fatalf("normalized=%q err=%v", v, err)
	}
	for _, raw := range []string{
		"http://example.com",
		"https://user@example.com",
		"https://example.com?",
		"https://example.com#",
		"https://example.com:",
		"https://example.com:65536",
		"https://example.com:0443",
		"https://example.com/../x",
		"https://example.com//x",
		"https://example.com/%2e",
		"https://example.com/x%2fy",
		"https://example.com/x\\y",
		"https://example.com./x",
		"https://127.1",
		"https://2130706433",
		"https://[::ffff:127.0.0.1]",
		"https://K.example",
	} {
		if _, err := NormalizeEndpoint(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, host := range []string{
		"localhost", "sub.localhost", "127.1.2.3", "[::1]", "[fe80::1]", "[fd00:ec2::254]",
		"169.254.169.254", "168.63.129.16", "100.100.100.200", "metadata.google.internal",
		"kubernetes", "kubernetes.default", "kubernetes.default.svc.other.zone",
		"api.cluster.test", "10.11.1.1", "10.1.1.2", "192.0.2.1", "[2001:db8::1]", "[64:ff9b::a9fe:a9fe]",
		"provider.test:6443", "provider.test:10250", "provider.test:2379",
	} {
		endpoint := "https://" + host
		ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil {
			ip = netip.MustParseAddr("10.2.1.1")
		}
		p.Internal = map[string]InternalService{endpoint: {Addresses: []netip.Addr{ip}}}
		if p.Validate(endpoint, "internal") == nil || p.Validate(endpoint, "") == nil {
			t.Errorf("unsafe destination %q", host)
		}
	}
	p.Internal = nil
	for _, host := range []string{"198.19.0.1", "[2001:db8::1]", "203.0.113.2", "[64:ff9b::a9fe:a9fe]", "168.63.129.16", "provider.test:6443"} {
		if p.Validate("https://"+host, "") == nil {
			t.Errorf("unsafe public endpoint %s", host)
		}
	}
	if p.Validate("https://example.com", "") != nil || p.Validate("https://example.com", "internal") == nil || p.Validate("https://10.2.1.1", "") == nil {
		t.Fatal("incorrect default policy")
	}
	p.PrivateOnly = true
	if p.Validate("https://example.com", "") == nil {
		t.Fatal("public destination under private-only policy")
	}
}

func TestAITransportDNS(t *testing.T) {
	const endpoint = "https://example.com/v1"
	public := netip.MustParseAddr("8.8.8.8")
	private := netip.MustParseAddr("10.33.2.2")
	var dials atomic.Int32
	var records []netip.Addr
	p := &DestinationPolicy{lookup: func(context.Context, string, string) ([]netip.Addr, error) { return records, nil },
		dial: func(context.Context, string, string) (net.Conn, error) { dials.Add(1); return nil, net.ErrClosed }}
	for _, records = range [][]netip.Addr{nil, {public, private}, {public, netip.MustParseAddr("::1")}, {private}} {
		if _, err := p.transport(t.Context(), endpoint, ""); err == nil {
			t.Errorf("accepted %v", records)
		}
	}
	for _, next := range []netip.Addr{private, netip.MustParseAddr("1.1.1.1")} {
		records = []netip.Addr{public}
		tr, err := p.transport(t.Context(), endpoint, "")
		if err != nil {
			t.Fatal(err)
		}
		records = []netip.Addr{next}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, nil)
		if resp, err := tr.RoundTrip(req); err == nil {
			resp.Body.Close()
			t.Fatal("accepted changed DNS")
		}
	}
	p.Internal = map[string]InternalService{endpoint: {Addresses: []netip.Addr{private}}}
	records = []netip.Addr{private, public}
	if _, err := p.transport(t.Context(), endpoint, "internal"); err == nil {
		t.Fatal("accepted unlisted address")
	}
	if dials.Load() != 0 {
		t.Fatal("dialed rejected address")
	}
}

func TestAITransportBinding(t *testing.T) {
	const endpoint = "https://example.com/v1"
	var dials atomic.Int32
	p := &DestinationPolicy{lookup: func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	},
		dial: func(context.Context, string, string) (net.Conn, error) { dials.Add(1); return nil, net.ErrClosed }}
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Host = "other.example" },
		func(r *http.Request) { r.URL.Host = "other.example" },
		func(r *http.Request) { r.URL.Path = "/other" },
		func(r *http.Request) { r.URL.Opaque = "//other.example" },
		func(r *http.Request) { r.Header["hOsT"] = []string{"other.example"} },
		func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "other.example") },
		func(r *http.Request) { r.Method = "CONNECT" },
	} {
		tr, err := p.transport(t.Context(), endpoint, "")
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, nil)
		mutate(req)
		if resp, err := tr.RoundTrip(req); err == nil {
			resp.Body.Close()
			t.Fatal("accepted mutated request")
		}
	}
	if dials.Load() != 0 {
		t.Fatal("dialed mutated request")
	}
}

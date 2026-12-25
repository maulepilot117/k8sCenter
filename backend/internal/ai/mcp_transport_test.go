package ai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAIMCPTransport(t *testing.T) {
	const endpoint = "https://example.com/mcp"
	ip := netip.MustParseAddr("10.8.0.1")
	var requests, redirects, checks atomic.Int32
	var verified atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			redirects.Add(1)
			return
		}
		requests.Add(1)
		if r.Header.Get("Mcp-Method") != "tools/call" || r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" || r.Header.Get("Mcp-Name") != "status" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing bound headers")
		}
		w.Header().Set("Location", "https://example.com/redirect")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, VerifyConnection: func(tls.ConnectionState) error { verified.Store(true); return nil }}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	policy := &DestinationPolicy{PrivateOnly: true, Internal: map[string]InternalService{endpoint: {Addresses: []netip.Addr{ip}, Roots: roots}},
		lookup: func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{ip}, nil },
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "10.8.0.1:443" {
				return nil, errors.New("wrong pin")
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}}
	if policy.ValidateMCP(endpoint) != nil || policy.ValidateMCP(endpoint+"/other") == nil || policy.ValidateMCP("https://unapproved.example/mcp") == nil {
		t.Fatal("failed to enforce private roots and exact path")
	}
	for _, phase := range []string{"unapproved header", "provider key", "revoked", "redirect", "rebind"} {
		t.Run(phase, func(t *testing.T) {
			verified.Store(false)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader("synthetic"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
			req.Header.Set("Mcp-Method", "tools/call")
			req.Header.Set("Mcp-Name", "status")
			req.Header.Set("Authorization", "Bearer synthetic")
			if phase == "unapproved header" {
				req.Header.Set("Mcp-Param-Secret", "bad")
			}
			if phase == "provider key" {
				req.Header.Set("X-Api-Key", "bad")
			}
			if phase == "rebind" {
				var count atomic.Int32
				policy.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
					if count.Add(1) > 1 {
						return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
					}
					return []netip.Addr{ip}, nil
				}
			}
			resp, err := policy.PostMCP(req, func(context.Context) error {
				checks.Add(1)
				if !verified.Load() {
					t.Error("authorization preceded TLS verification")
				}
				if phase == "revoked" {
					return errors.New("revoked")
				}
				return nil
			})
			if resp != nil || err == nil {
				t.Errorf("unexpected response in %s", phase)
			}
		})
	}
	if requests.Load() != 1 || redirects.Load() != 0 || checks.Load() != 2 {
		t.Fatalf("requests=%d redirects=%d checks=%d", requests.Load(), redirects.Load(), checks.Load())
	}
}

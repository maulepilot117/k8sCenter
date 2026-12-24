package ai

import (
	"context"
	"crypto/tls"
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

func TestBeforeTransferTLS(t *testing.T) {
	var requests atomic.Int32
	var revokeDuringTLS, denied atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	// In TLS 1.2 the server processes ClientKeyExchange after the client
	// has verified the certificate and before it receives Server Finished.
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, VerifyConnection: func(tls.ConnectionState) error {
		if revokeDuringTLS.Load() {
			denied.Store(true)
		}
		return nil
	}}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	const endpoint = "https://example.com/v1"
	ip := netip.MustParseAddr("10.33.3.2")
	for _, phase := range []string{"dns", "handshake", "allowed"} {
		denied.Store(false)
		revokeDuringTLS.Store(phase == "handshake")
		revoke := phase != "allowed"
		var lookups, checks atomic.Int32
		policy := &DestinationPolicy{PrivateOnly: true, Internal: map[string]InternalService{endpoint: {Addresses: []netip.Addr{ip}, Roots: roots}},
			lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				if lookups.Add(1) == 2 && phase == "dns" {
					denied.Store(true)
				}
				return []netip.Addr{ip}, nil
			},
			dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}
		ctx := context.WithValue(t.Context(), transferCheckKey{}, func(context.Context) error {
			checks.Add(1)
			if denied.Load() {
				return contract.ErrDispatchDenied
			}
			return nil
		})
		tr, err := policy.transport(ctx, endpoint, "internal")
		if err != nil {
			t.Fatal(err)
		}
		if err := BindTransferCheck(ctx, tr); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader("synthetic"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer synthetic")
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		if checks.Load() != 1 || revoke != (err != nil) || revoke && requests.Load() != 0 {
			t.Fatalf("revoke=%t checks=%d requests=%d err=%v", revoke, checks.Load(), requests.Load(), err)
		}
	}
	if requests.Load() != 1 {
		t.Fatal("expected only the authorized request")
	}
}

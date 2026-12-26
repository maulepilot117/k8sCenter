package ai

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

func TestModelTransportDeadlines(t *testing.T) {
	// Use httptest's example.com certificate, but run the actual TLS and
	// HTTP exchange over net.Pipe so all deadlines use the virtual clock.
	server := httptest.NewTLSServer(http.NotFoundHandler())
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	server.Close()
	const endpoint = "https://example.com/v1"
	ip := netip.MustParseAddr("10.33.3.2")
	limits := ModelTimeouts{Connect: 15 * time.Second, FirstResponse: 300 * time.Second, Idle: 120 * time.Second}
	for _, tc := range []struct {
		name string
		want time.Duration
	}{
		{"dns", limits.Connect},
		{"dial", limits.Connect},
		{"handshake", limits.Connect},
		{"headers", limits.FirstResponse},
		{"empty body", limits.FirstResponse},
		{"stalled", 250*time.Second + limits.Idle},
		{"progress", 550 * time.Second},
		{"cancel", 25 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "cancel" {
					time.AfterFunc(tc.want, cancel)
				}
				ctx = context.WithValue(ctx, transferCheckKey{}, func(context.Context) error { return nil })
				p := &DestinationPolicy{
					Internal: map[string]InternalService{endpoint: {Addresses: []netip.Addr{ip}, Roots: roots}},
					lookup: func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
						if tc.name == "dns" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return []netip.Addr{ip}, nil
					},
					dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
						if tc.name == "dial" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						client, peer := net.Pipe()
						go func() {
							defer peer.Close()
							if tc.name == "handshake" {
								io.Copy(io.Discard, peer)
								return
							}
							conn := tls.Server(peer, server.TLS)
							req, err := http.ReadRequest(bufio.NewReader(conn))
							if err != nil {
								t.Errorf("reading request: %v", err)
								return
							}
							req.Body.Close()
							defer io.Copy(io.Discard, conn)
							if tc.name == "headers" {
								return
							}
							io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\n")
							if tc.name == "empty body" || tc.name == "cancel" {
								return
							}
							time.Sleep(250 * time.Second)
							io.WriteString(conn, "a")
							if tc.name == "progress" {
								for _, chunk := range []string{"b", "c", "d"} {
									time.Sleep(100 * time.Second)
									io.WriteString(conn, chunk)
								}
							}
						}()
						return client, nil
					},
				}
				start := time.Now()
				tr, err := p.newTransport(ctx, endpoint, "internal", &limits)
				if err == nil {
					if err := BindTransferCheck(ctx, tr); err != nil {
						t.Fatal(err)
					}
					req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
					if errReq != nil {
						t.Fatal(errReq)
					}
					var resp *http.Response
					resp, err = tr.RoundTrip(req)
					if err == nil {
						var raw []byte
						raw, err = io.ReadAll(resp.Body)
						resp.Body.Close()
						if tc.name == "progress" && string(raw) != "abcd" {
							t.Errorf("received %q", raw)
						}
					}
				}
				if (err == nil) != (tc.name == "progress") || time.Since(start) != tc.want {
					t.Fatalf("elapsed %v, expected %v, err %v", time.Since(start), tc.want, err)
				}
			})
		})
	}
}

package worker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const service = "backend.kubecenter.svc"

func testIdentity(t *testing.T) *tls.Config {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{service}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func TestWorkerClient(t *testing.T) {
	identity := testIdentity(t)
	for _, host := range []string{"", "https://backend.ns.svc", "backend.ns.svc:9443", "127.0.0.1", "backend.ns.svc/path", "backend.example.com", "backend..svc", "user@backend.ns.svc"} {
		if _, err := NewClient(host, workerID, identity); err == nil {
			t.Errorf("accepted %s", host)
		}
	}
	if _, err := NewClient(service, "arbitrary", identity); err == nil {
		t.Error("accepted invalid worker ID")
	}
	for _, cfg := range []*tls.Config{nil, {RootCAs: identity.RootCAs}, {Certificates: identity.Certificates}, {Certificates: identity.Certificates, RootCAs: identity.RootCAs, InsecureSkipVerify: true}} {
		if _, err := NewClient(service, workerID, cfg); err == nil {
			t.Error("accepted incomplete or insecure TLS")
		}
	}
	grant := testGrant()
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.Method != "POST" || r.Host != service+":9443" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong transport")
		}
		var req contract.WorkerRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.WorkerID != workerID || req.Pool != "shared" {
			t.Error("invalid request")
		}
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			if r.URL.Path != "/worker/v1/claim" || req.Grant != nil {
				t.Error("invalid claim")
			}
			w.WriteHeader(http.StatusNoContent)
		case 2:
			json.NewEncoder(w).Encode(contract.WorkerResponse{Grant: &grant})
		case 3:
			if r.URL.Path != "/worker/v1/next" || req.Grant == nil || req.Grant.Token != grant.Token {
				t.Error("missing grant")
			}
			w.WriteHeader(http.StatusConflict)
		case 4:
			http.Redirect(w, r, "/forbidden", http.StatusTemporaryRedirect)
		case 5:
			http.Error(w, "sensitive error", http.StatusInternalServerError)
		case 6:
			wrong := grant
			wrong.Lease.WorkerID = "other"
			json.NewEncoder(w).Encode(contract.WorkerResponse{Grant: &wrong})
		case 7:
			if r.URL.Path != "/worker/v1/renew" || req.Grant == nil || req.Grant.Token != grant.Token {
				t.Error("invalid renewal")
			}
			renewed := grant
			renewed.Token = "renewed"
			json.NewEncoder(w).Encode(contract.WorkerResponse{Grant: &renewed})
		case 8:
			if r.URL.Path != "/worker/v1/event" || req.Grant == nil || req.Grant.Token != "renewed" || req.Event == nil || req.Event.Kind != "progress" {
				t.Error("invalid event")
			}
			json.NewEncoder(w).Encode(contract.WorkerResponse{Sequence: 3})
		case 9:
			if r.URL.Path != "/worker/v1/finish" || req.Grant == nil || req.Grant.Token != "renewed" || req.Status != "waiting" {
				t.Error("invalid completion")
			}
			json.NewEncoder(w).Encode(contract.WorkerResponse{})
		case 10:
			json.NewEncoder(w).Encode(nil)
		case 11:
			w.Header().Set("Content-Type", "text/plain")
			json.NewEncoder(w).Encode(contract.WorkerResponse{Action: "wait"})
		case 12:
			json.NewEncoder(w).Encode(map[string]string{"action": "wait", "unexpected": "extra field"})
		case 13:
			json.NewEncoder(w).Encode(contract.WorkerResponse{Action: strings.Repeat("x", 17<<10)})
		case 14:
			if r.URL.Path != "/worker/v1/dispatch" || req.Grant == nil || req.Grant.Token != "renewed" || req.Event != nil || req.Status != "" {
				t.Error("invalid dispatch")
			}
			json.NewEncoder(w).Encode(contract.WorkerResponse{})
		case 15:
			json.NewEncoder(w).Encode(contract.WorkerResponse{Action: "wait"})
		case 16, 19:
			w.WriteHeader(http.StatusPreconditionFailed)
		case 17:
			w.WriteHeader(http.StatusConflict)
		case 18:
			json.NewEncoder(w).Encode(contract.WorkerResponse{Action: "dispatch"})
		case 20:
			if r.URL.Path != "/worker/v1/finish" || req.Grant == nil || req.Grant.Token != "renewed" || req.Status != "waiting" {
				t.Error("consent pause did not release the current lease")
			}
			json.NewEncoder(w).Encode(contract.WorkerResponse{})
		default:
			t.Error("unexpected extra request")
		}
	}))
	srv.TLS = &tls.Config{Certificates: identity.Certificates, ClientCAs: identity.RootCAs, ClientAuth: tls.RequireAndVerifyClientCert}
	srv.StartTLS()
	defer srv.Close()
	c, err := NewClient(service, workerID, identity)
	if err != nil {
		t.Fatal(err)
	}
	tr := c.(*httpClient).client.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Fatal("proxy enabled")
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != service+":9443" {
			t.Errorf("unexpected peer %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	ctx := t.Context()
	if g, err := c.Claim(ctx, "shared"); err != nil || g != nil {
		t.Fatal("empty queue", err)
	}
	g, err := c.Claim(ctx, "shared")
	if err != nil || g == nil || g.Token != grant.Token {
		t.Fatal("claim", err)
	}
	if _, err := c.Next(ctx, *g); !errors.Is(err, ErrStaleLease) {
		t.Fatal("stale lease", err)
	}
	for range 3 {
		if _, err := c.Claim(ctx, "shared"); err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("unsafe response", err)
		}
	}
	g, err = c.Renew(ctx, *g)
	if err != nil || g == nil || g.Token != "renewed" {
		t.Fatal("renew", err)
	}
	if n, err := c.Event(ctx, *g, contract.Event{Kind: "progress", JobID: g.Lease.JobID}); err != nil || n != 3 {
		t.Fatal("event", err)
	}
	if err := c.Finish(ctx, *g, "waiting"); err != nil {
		t.Fatal("finish", err)
	}
	if err := c.Finish(ctx, *g, "waiting"); err == nil {
		t.Error("accepted null response")
	}
	for range 3 {
		if _, err := c.Next(ctx, *g); err == nil {
			t.Error("accepted malformed response")
		}
	}
	if err := c.Dispatch(ctx, *g); err != nil {
		t.Fatal("dispatch", err)
	}
	if err := c.Dispatch(ctx, *g); !errors.Is(err, errProtocol) {
		t.Error("accepted unexpected dispatch response")
	}
	if _, err := c.Next(ctx, *g); !errors.Is(err, errRequest) {
		t.Errorf("unexpected consent signal outside dispatch: %v", err)
	}
	if err := c.Dispatch(ctx, *g); !errors.Is(err, ErrStaleLease) {
		t.Errorf("dispatch lost stale lease error: %v", err)
	}
	if err := runJob(ctx, c, g); err != nil {
		t.Errorf("dispatch requiring fresh consent must pause without replay: %v", err)
	}
	if calls.Load() != 20 {
		t.Errorf("got %d requests", calls.Load())
	}
}

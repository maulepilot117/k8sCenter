package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/config"
)

// Use a real mutually authenticated handshake, including the negative cases.
func workerPKI(t *testing.T) (*x509.CertPool, func(string, x509.ExtKeyUsage) tls.Certificate) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	raw, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	var serial int64 = 1
	return roots, func(dns string, usage x509.ExtKeyUsage) tls.Certificate {
		t.Helper()
		serial++
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{dns}, ExtKeyUsage: []x509.ExtKeyUsage{usage}, KeyUsage: x509.KeyUsageDigitalSignature, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	}
}

type workerQueueProbe struct {
	mu                       sync.Mutex
	lease                    contract.Lease
	claims, events, finished int
	readyChecks, dispatched  int
}

func (q *workerQueueProbe) Ready(_ context.Context, l contract.Lease) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.readyChecks++
	return q.readyChecks == 2 && l == q.lease, nil
}

func (q *workerQueueProbe) Dispatch(ctx context.Context, l contract.Lease) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dispatched++
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) < contract.ConsentLifetime || time.Until(deadline) > contract.ConsentLifetime+10*time.Second || l != q.lease {
		return contract.ErrInvalidJob
	}
	if q.dispatched == 2 {
		return contract.ErrConsentRequired
	}
	return nil
}

func (q *workerQueueProbe) ClaimScheduled(_ context.Context, workerID, pool string, allow func() bool) (contract.Lease, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims++
	if q.lease.JobID != "" {
		return contract.Lease{}, contract.ErrNoJob
	}
	q.lease = contract.Lease{JobID: uuid.NewString(), WorkerID: workerID, Epoch: 1, ExpiresAt: time.Now().UTC().Add(30 * time.Second)}
	return q.lease, nil
}
func (q *workerQueueProbe) CheckLease(_ context.Context, l contract.Lease) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lease.JobID != l.JobID || q.lease.WorkerID != l.WorkerID || q.lease.Epoch != l.Epoch || !q.lease.ExpiresAt.After(time.Now()) {
		return contract.ErrLeaseLost
	}
	return nil
}
func (q *workerQueueProbe) Renew(ctx context.Context, l contract.Lease) (contract.Lease, error) {
	if err := q.CheckLease(ctx, l); err != nil {
		return contract.Lease{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.lease.ExpiresAt = time.Now().UTC().Add(30 * time.Second)
	return q.lease, nil
}
func (q *workerQueueProbe) Append(ctx context.Context, l contract.Lease, e contract.Event) (int64, error) {
	if err := q.CheckLease(ctx, l); err != nil {
		return 0, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events++
	return int64(q.events), nil
}
func (q *workerQueueProbe) Finish(ctx context.Context, l contract.Lease, status string) error {
	if err := q.CheckLease(ctx, l); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finished++
	q.lease.Epoch++
	return nil
}

func TestAIWorkerIsolation(t *testing.T) {
	roots, issue := workerPKI(t)
	q := &workerQueueProbe{}
	srv, err := NewAIWorkerServer(q, issue("backend.test", x509.ExtKeyUsageServerAuth), roots, []string{"shared"}, q, ai.NewScheduler(q, ai.DefaultPressurePolicy()))
	if err != nil {
		t.Fatal(err)
	}
	if srv.Addr != ":9443" {
		t.Fatalf("unexpected private address %s", srv.Addr)
	}
	server := httptest.NewUnstartedServer(srv.Handler)
	server.Config.WriteTimeout = srv.WriteTimeout
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = srv.TLSConfig.Clone()
	server.StartTLS()
	defer server.Close()
	client := func(cert ...tls.Certificate) *http.Client {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "backend.test", Certificates: cert}}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 3 * time.Second}
	}
	issueWorker := func(pool string) *http.Client { return client(issue("ai-worker-"+pool, x509.ExtKeyUsageClientAuth)) }
	good := issueWorker("shared")
	call := func(c *http.Client, action string, r contract.WorkerRequest, want int) contract.WorkerResponse {
		t.Helper()
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Post(server.URL+"/worker/v1/"+action, "application/json", bytes.NewReader(raw))
		if err != nil {
			if want == 0 {
				return contract.WorkerResponse{}
			}
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s got %d want %d", action, res.StatusCode, want)
		}
		var result contract.WorkerResponse
		if want == 200 {
			decoder := json.NewDecoder(res.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	r := contract.WorkerRequest{WorkerID: uuid.NewString(), Pool: "shared"}
	call(client(), "claim", r, 0)
	call(issueWorker("background"), "claim", r, 403)
	call(issueWorker("unrecognized"), "claim", r, 403)
	_, foreign := workerPKI(t)
	call(client(foreign("ai-worker-shared", x509.ExtKeyUsageClientAuth)), "claim", r, 0)
	r.Pool = "interactive"
	call(good, "claim", r, 403)
	r.Pool = "shared"
	call(good, "next", r, 403)
	call(good, "dispatch", r, 403)
	if q.claims != 0 {
		t.Fatal("unauthorized claim reached store")
	}
	r.Grant = call(good, "claim", r, 200).Grant
	if r.Grant == nil || r.Grant.Token == "" || r.Grant.Pool != r.Pool {
		t.Fatal("missing grant")
	}
	call(good, "claim", contract.WorkerRequest{Pool: r.Pool, WorkerID: r.WorkerID}, 204)
	call(issueWorker("shared"), "next", r, 403)
	call(issueWorker("shared"), "dispatch", r, 403)
	other := r
	other.WorkerID = uuid.NewString()
	call(good, "next", other, 403)
	forged := *r.Grant
	forged.Lease.Epoch++
	other = r
	other.Grant = &forged
	call(good, "next", other, 403)
	call(good, "dispatch", other, 403)
	// Even a correctly signed, expired grant must fail while the database
	// still holds a live lease for this epoch.
	expired := *r.Grant
	expired.Lease.ExpiresAt = time.Now().UTC().Add(-time.Second)
	leaf, err := x509.ParseCertificate(good.Transport.(*http.Transport).TLSClientConfig.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	expired.Token = srv.Handler.(*workerAPI).grantToken(leaf, expired.Pool, expired.Lease)
	other = r
	other.Grant = &expired
	call(good, "next", other, 409)
	call(good, "dispatch", other, 409)
	r.Grant = call(good, "renew", r, 200).Grant
	if got := call(good, "next", r, 200).Action; got != "wait" {
		t.Fatalf("unexpected action %q", got)
	}
	if got := call(good, "next", r, 200); got != (contract.WorkerResponse{Action: "dispatch"}) {
		t.Fatal("expected only a dispatch instruction")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, override := range []string{`"input":"not allowed"`, `"messages":[]`, `"event":null`, `"status":""`} {
		body := append(bytes.Clone(raw[:len(raw)-1]), ","+override+"}"...)
		res, err := good.Post(server.URL+"/worker/v1/dispatch", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("extra dispatch field accepted, status %d", res.StatusCode)
		}
	}
	// A full dispatch pool must not prevent renewal.
	api := srv.Handler.(*workerAPI)
	for range cap(api.dispatching) {
		api.dispatching <- struct{}{}
	}
	call(good, "dispatch", r, 429)
	r.Grant = call(good, "renew", r, 200).Grant
	for range cap(api.dispatching) {
		<-api.dispatching
	}
	if got := call(good, "dispatch", r, 200); got != (contract.WorkerResponse{}) {
		t.Fatal("dispatch exposed data to worker")
	}
	call(good, "dispatch", r, http.StatusPreconditionFailed)
	r.Event = &contract.Event{JobID: r.Grant.Lease.JobID, Kind: "progress", Payload: []byte("private")}
	call(good, "dispatch", r, 400)
	call(good, "event", r, 400)
	r.Event.Payload = nil
	if seq := call(good, "event", r, 200).Sequence; seq != 1 {
		t.Fatalf("sequence %d", seq)
	}
	r.Event = nil
	r.Status = "completed"
	call(good, "dispatch", r, 400)
	call(good, "finish", r, 400)
	r.Status = "waiting"
	call(good, "finish", r, 200)
	call(good, "finish", r, 409)
	r.Status = ""
	call(good, "renew", r, 409)
	call(good, "next", r, 409)
	call(good, "dispatch", r, 409)
	r.Event = &contract.Event{JobID: r.Grant.Lease.JobID, Kind: "progress"}
	call(good, "event", r, 409)
	if q.events != 1 || q.finished != 1 || q.readyChecks != 2 || q.dispatched != 2 {
		t.Fatal("stale mutation")
	}

	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.AI.Enabled, cfg.AI.WorkerEnabled = true, true
	svc, _ := aiFixture(t)
	public, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) { d.Config = cfg; d.AI = svc })
	for _, base := range []string{"/worker/v1/", "/api/v1/worker/v1/"} {
		for _, op := range []string{"claim", "renew", "next", "dispatch", "event", "finish"} {
			rec := aiRequest(t, public, nil, "POST", base+op, "{}")
			if rec.Code != 404 {
				t.Fatalf("public %s%s: %d", base, op, rec.Code)
			}
		}
	}
}

func TestAIWorkerExclusiveIdentity(t *testing.T) {
	a := workerAPI{pools: []string{"shared"}}
	cert := x509.Certificate{
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"ai-worker-shared"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	for _, mutate := range []func(*x509.Certificate){
		func(c *x509.Certificate) { c.EmailAddresses = []string{"other@example.org"} },
		func(c *x509.Certificate) { c.UnknownExtKeyUsage = append(c.UnknownExtKeyUsage, nil) },
		func(c *x509.Certificate) { c.ExtKeyUsage = append(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) },
		func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Second) },
	} {
		leaf := cert
		mutate(&leaf)
		req := &http.Request{TLS: &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{&leaf, &cert}}}}
		if _, got := a.identity(req); got != nil {
			t.Error("accepted ambiguous or expired pool identity")
		}
	}
}

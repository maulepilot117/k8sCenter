package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type workerQueue interface {
	ClaimScheduled(context.Context, string, string, func() bool) (contract.Lease, error)
	Renew(context.Context, contract.Lease) (contract.Lease, error)
	CheckLease(context.Context, contract.Lease) error
	Append(context.Context, contract.Lease, contract.Event) (int64, error)
	Finish(context.Context, contract.Lease, string) error
}

// WorkerDispatch resolves all payloads and authorization inside the backend.
// Ready is advisory. Dispatch must independently recheck every precondition.
type WorkerDispatch interface {
	Ready(context.Context, contract.Lease) (bool, error)
	Dispatch(context.Context, contract.Lease) error
}

type workerAPI struct {
	store       workerQueue
	transfers   WorkerDispatch
	dispatching chan struct{}
	scheduler   *ai.Scheduler
	pools       []string
	key         [32]byte
	inflight    chan struct{}
}

// NewAIWorkerServer owns its own listener and handler. Never register this
// handler on the public router, even behind an administrator middleware.
func NewAIWorkerServer(store workerQueue, cert tls.Certificate, roots *x509.CertPool, pools []string, transfers WorkerDispatch, scheduler *ai.Scheduler) (*http.Server, error) {
	if store == nil || scheduler == nil || roots == nil || len(cert.Certificate) == 0 || cert.PrivateKey == nil || len(pools) == 0 {
		return nil, errors.New("incomplete AI worker configuration")
	}
	api := &workerAPI{
		store: store, scheduler: scheduler, pools: slices.Clone(pools),
		transfers: transfers, inflight: make(chan struct{}, 16), dispatching: make(chan struct{}, 16),
	}
	// Ephemeral signing key. A restart invalidates every outstanding grant.
	rand.Read(api.key[:])
	return &http.Server{
		Addr: ":9443", Handler: api,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert,
			ClientCAs: roots, Certificates: []tls.Certificate{cert}, SessionTicketsDisabled: true},
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 6 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10,
	}, nil
}

// The CA is installation-specific. Authorize exactly one explicit pool DNS
// identity, never the subject CN, wildcard SANs or a forwarded client header.
func (a *workerAPI) identity(r *http.Request) (string, *x509.Certificate) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return "", nil
	}
	chain := r.TLS.VerifiedChains[0]
	if len(chain) < 2 {
		return "", nil
	}
	now := time.Now()
	for _, cert := range chain {
		if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return "", nil
		}
	}
	leaf := chain[0]
	if leaf.IsCA || len(leaf.DNSNames) != 1 || len(leaf.IPAddresses)+len(leaf.URIs)+len(leaf.EmailAddresses) != 0 ||
		len(leaf.UnknownExtKeyUsage) != 0 || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		return "", nil
	}
	for _, pool := range a.pools {
		if leaf.DNSNames[0] == "ai-worker-"+pool {
			return pool, leaf
		}
	}
	return "", nil
}

// Bind the grant to the presented certificate as well as the exact lease.
// A renewed lease has a new expiry. Previously issued tokens cannot survive
// their own expiry, a reassignment or a terminal transition.
func (a *workerAPI) grantToken(leaf *x509.Certificate, pool string, l contract.Lease) string {
	data, err := json.Marshal(struct {
		Certificate [32]byte
		Pool        string
		Lease       contract.Lease
	}{sha256.Sum256(leaf.Raw), pool, l})
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, a.key[:])
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *workerAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pool, leaf := a.identity(r)
	if leaf == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Long provider calls cannot exhaust the slots needed for lease renewal.
	slots := a.inflight
	dispatch := r.URL.Path == "/worker/v1/dispatch"
	_, investigations := a.transfers.(interface {
		Next(context.Context, contract.Lease) (string, error)
	})
	long := dispatch || investigations && r.URL.Path == "/worker/v1/next"
	if long {
		slots = a.dispatching
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req contract.WorkerRequest
	if dispatch {
		// Only the signed grant and its worker identity may cross this path.
		// Reject even null event/status fields and future request extensions.
		var in struct {
			WorkerID string                `json:"workerId"`
			Pool     string                `json:"pool"`
			Grant    *contract.WorkerGrant `json:"grant"`
		}
		err = json.Unmarshal(raw, &in, json.RejectUnknownMembers(true))
		req.WorkerID, req.Pool, req.Grant = in.WorkerID, in.Pool, in.Grant
	} else {
		err = json.Unmarshal(raw, &req, json.RejectUnknownMembers(true))
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id, err := uuid.Parse(req.WorkerID)
	if err != nil || id == uuid.Nil || id.String() != req.WorkerID || req.Pool != pool {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	timeout := 4 * time.Second
	if long {
		timeout = contract.ConsentLifetime + 10*time.Second // allow settlement after the longest authorized transfer
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout + time.Second)); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	resp, status := a.handle(ctx, r.URL.Path, req, leaf)
	if status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	data, err := json.Marshal(resp)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (a *workerAPI) handle(ctx context.Context, path string, r contract.WorkerRequest, leaf *x509.Certificate) (contract.WorkerResponse, int) {
	var out contract.WorkerResponse
	var l contract.Lease
	var err error
	if path != "/worker/v1/claim" {
		g := r.Grant
		if g == nil || g.Pool != r.Pool || g.Lease.WorkerID != r.WorkerID || g.Token == "" ||
			!hmac.Equal([]byte(g.Token), []byte(a.grantToken(leaf, r.Pool, g.Lease))) {
			return out, http.StatusForbidden
		}
		l = g.Lease
		if !l.ExpiresAt.After(time.Now()) {
			return out, http.StatusConflict
		}
	}
	if (r.Event != nil && path != "/worker/v1/event") || (r.Status != "" && path != "/worker/v1/finish") {
		return out, http.StatusBadRequest
	}
	switch path {
	case "/worker/v1/claim":
		if r.Grant != nil {
			return out, http.StatusBadRequest
		}
		l, err = a.scheduler.Claim(ctx, r.WorkerID, r.Pool)
	case "/worker/v1/renew":
		l, err = a.store.Renew(ctx, l)
	case "/worker/v1/next", "/worker/v1/dispatch":
		var stop context.CancelFunc
		ctx, stop, err = a.scheduler.Pause.Work(ctx)
		if err != nil {
			return out, http.StatusConflict
		}
		defer stop()
		checkCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		err = a.store.CheckLease(checkCtx, l)
		cancel()
		if err != nil {
			break
		}
		if !l.ExpiresAt.After(time.Now()) {
			return out, http.StatusConflict
		}
		if path == "/worker/v1/dispatch" {
			if a.transfers == nil {
				return out, http.StatusServiceUnavailable
			}
			err = a.transfers.Dispatch(ctx, l)
			// Only dispatch can signal a consent pause to the worker. A
			// stale lease remains a conflict and cannot advance the job.
			if errors.Is(err, contract.ErrConsentRequired) {
				return out, http.StatusPreconditionFailed
			}
			break
		}
		out.Action = "wait"
		if engine, ok := a.transfers.(interface {
			Next(context.Context, contract.Lease) (string, error)
		}); ok {
			out.Action, err = engine.Next(ctx, l)
			break
		}
		if a.transfers != nil {
			var ready bool
			ready, err = a.transfers.Ready(ctx, l)
			if ready {
				out.Action = "dispatch"
			}
		}
	case "/worker/v1/event":
		e := r.Event
		if e == nil || e.JobID != l.JobID || e.Sequence != 0 || e.Kind != "progress" || len(e.Payload) != 0 || len(e.EvidenceIDs) != 0 {
			return out, http.StatusBadRequest
		}
		out.Sequence, err = a.store.Append(ctx, l, *e)
	case "/worker/v1/finish":
		if r.Status != "waiting" {
			return out, http.StatusBadRequest
		}
		err = a.store.Finish(ctx, l, r.Status)
	default:
		return out, http.StatusNotFound
	}
	switch {
	case errors.Is(err, contract.ErrDispatchDenied):
		return out, http.StatusForbidden
	case errors.Is(err, contract.ErrConsentRequired):
		return out, http.StatusConflict
	case errors.Is(err, contract.ErrBudgetExceeded):
		return out, http.StatusTooManyRequests
	case errors.Is(err, contract.ErrNoJob):
		return out, http.StatusNoContent
	case errors.Is(err, contract.ErrLeaseLost), errors.Is(err, contract.ErrInvalidJob), errors.Is(err, contract.ErrConflict):
		return out, http.StatusConflict
	case errors.Is(err, contract.ErrQueueFull):
		return out, http.StatusTooManyRequests
	case err != nil:
		return out, http.StatusServiceUnavailable
	}
	if path == "/worker/v1/claim" || path == "/worker/v1/renew" {
		token := a.grantToken(leaf, r.Pool, l)
		if token == "" || l.WorkerID != r.WorkerID || !l.ExpiresAt.After(time.Now()) || l.ExpiresAt.After(time.Now().Add(contract.LeaseDuration+time.Second)) {
			return out, http.StatusConflict
		}
		out.Grant = &contract.WorkerGrant{Lease: l, Pool: r.Pool, Token: token}
	}
	return out, http.StatusOK
}

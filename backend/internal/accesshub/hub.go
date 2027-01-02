// Package accesshub owns the mutually authenticated target listener. The
// browser API and user JWT middleware must never dispatch agent requests.
package accesshub

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/accesswire"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type Pin struct {
	TargetID          string    `json:"targetId"`
	Generation        string    `json:"generation"`
	Marker            string    `json:"marker"`
	Origin            string    `json:"origin"`
	RequestSA         string    `json:"requestSA"`
	CatalogDigest     string    `json:"catalogDigest"`
	CertificateSHA256 string    `json:"certificateSHA256"`
	PreviousSHA256    string    `json:"previousSHA256,omitempty"`
	PreviousUntil     time.Time `json:"previousUntil,omitzero"`
}

type Hub struct {
	registry *store.ClusterStore
	policy   *store.AccessStore
	router   *k8s.ClusterRouter
	local    *rest.Config
	pins     map[string]Pin
}

func validDigest(d string) bool {
	_, err := hex.DecodeString(d)
	return err == nil && len(d) == 64 && d == strings.ToLower(d)
}

func New(registry *store.ClusterStore, policy *store.AccessStore, router *k8s.ClusterRouter, local *rest.Config, pins []Pin) (*Hub, error) {
	if registry == nil || policy == nil || router == nil || len(pins) == 0 {
		return nil, errors.New("managed access requires storage, routing and target pins")
	}
	h := &Hub{registry: registry, policy: policy, router: router, pins: map[string]Pin{}}
	seen := map[string]bool{}
	now := time.Now()
	for _, p := range pins {
		origin, err := url.Parse(p.Origin)
		if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || p.Origin != "https://"+origin.Host ||
			p.TargetID == "" || p.Marker == "" || p.RequestSA != accesswire.RequestSA || !validDigest(p.CatalogDigest) || h.pins[p.TargetID].TargetID != "" {
			return nil, errors.New("invalid or duplicate managed target pin")
		}
		if p.Generation == "local" {
			if h.local != nil || local == nil || local.Host != p.Origin || local.Insecure || (len(local.CAData) == 0 && local.CAFile == "") {
				return nil, errors.New("local pin must match in-cluster host and trust")
			}
			// Copy only transport trust. In particular, never inherit the informer
			// service account's BearerTokenFile, transport wrappers or exec plugin.
			h.local = rest.AnonymousClientConfig(local)
			h.local.TLSClientConfig = rest.TLSClientConfig{
				CAFile: local.CAFile, CAData: append([]byte(nil), local.CAData...),
			}
			h.local.Dial = nil
			h.local.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
		} else if t, err := time.Parse(time.RFC3339Nano, p.Generation); err != nil || t.UTC().Format(time.RFC3339Nano) != p.Generation {
			return nil, errors.New("invalid managed target generation")
		}
		if (p.PreviousSHA256 == "") != p.PreviousUntil.IsZero() || p.PreviousUntil.After(now.Add(24*time.Hour)) {
			return nil, errors.New("previous certificate requires a bounded overlap of at most 24 hours")
		}
		for _, d := range []string{p.CertificateSHA256, p.PreviousSHA256} {
			if d == "" && p.CertificateSHA256 != "" {
				continue
			}
			if !validDigest(d) || seen[d] {
				return nil, errors.New("invalid or reused managed target certificate")
			}
			seen[d] = true
		}
		h.pins[p.TargetID] = p
	}
	return h, nil
}

func (p Pin) accepts(peer string, now time.Time) bool {
	return peer != "" && (peer == p.CertificateSHA256 || peer == p.PreviousSHA256 && now.Before(p.PreviousUntil))
}

func (h *Hub) Server(addr, clientCAFile string) (*http.Server, error) {
	data, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, err
	}
	ca := x509.NewCertPool()
	if addr == "" || !ca.AppendCertsFromPEM(data) {
		return nil, errors.New("managed sync listener and client CA required")
	}
	return &http.Server{
		Addr: addr, Handler: http.HandlerFunc(h.sync), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384,
		TLSConfig: &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca, MinVersion: tls.VersionTLS13, SessionTicketsDisabled: true},
	}, nil
}

func (h *Hub) sync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost || r.URL.Path != "/v1/sync" || r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	now := time.Now()
	chain := r.TLS.VerifiedChains[0]
	for _, c := range chain {
		if now.Before(c.NotBefore) || !now.Before(c.NotAfter) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	fp := sha256.Sum256(chain[0].Raw)
	peer := hex.EncodeToString(fp[:])
	var req accesswire.SyncRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, accesswire.MaxMessage))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	p, ok := h.pins[req.TargetID]
	if !ok || !p.accepts(peer, now) || p.Generation != req.Generation || p.Marker != req.Marker ||
		p.Origin != req.Origin || p.RequestSA != req.RequestSA {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
	defer cancel()
	out, code := h.poll(ctx, p, req, peer)
	if code != http.StatusOK {
		w.WriteHeader(code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (h *Hub) poll(ctx context.Context, p Pin, req accesswire.SyncRequest, peer string) (accesswire.SyncResponse, int) {
	var empty accesswire.SyncResponse
	block := func(reason string) (accesswire.SyncResponse, int) {
		if err := h.policy.BlockAccess(ctx, req, reason); err != nil && !errors.Is(err, store.ErrAccessLease) {
			return empty, http.StatusServiceUnavailable
		}
		return empty, http.StatusConflict
	}
	if req.Status == accesswire.StatusBlocked {
		return block("agent")
	}
	if req.Status != accesswire.StatusPending && req.Status != accesswire.StatusReady ||
		(req.LeaseID == "") != (req.Status == accesswire.StatusPending) || (req.Token == "") != req.TokenExpiresAt.IsZero() {
		return empty, http.StatusBadRequest
	}
	if len(req.Catalog) == 0 || len(req.Catalog) > accesswire.MaxEntries || !validDigest(req.GuardDigest) ||
		p.CatalogDigest != accesswire.CatalogDigest(req.Catalog) {
		return block("catalog")
	}
	if req.Token != "" {
		ep, err := h.registry.AccessEndpoint(ctx, req)
		if err != nil {
			return empty, http.StatusForbidden
		}
		cfg, err := h.config(ctx, p, req.Token, ep.CA)
		if err != nil {
			return empty, http.StatusServiceUnavailable
		}
		cfg.Timeout = 6 * time.Second
		client, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return empty, http.StatusServiceUnavailable
		}
		pin, err := k8s.RegistrationPin(ctx, client)
		if err != nil || pin.Marker != p.Marker || pin.Username != p.RequestSA || pin.UID == "" {
			return block("credential")
		}
		err = h.registry.EnrollAccess(ctx, ep, req, pin)
		if errors.Is(err, store.ErrClusterConflict) {
			return block("credential")
		}
		if err != nil {
			return empty, http.StatusServiceUnavailable
		}
	}
	out, err := h.policy.SyncAccess(ctx, req, peer)
	switch {
	case errors.Is(err, store.ErrAccessLease):
		return empty, http.StatusConflict
	case errors.Is(err, access.ErrCapacity):
		return block("capacity")
	case errors.Is(err, store.ErrAccessStale), errors.Is(err, access.ErrUnready):
		return block("ownership")
	case err != nil:
		return empty, http.StatusServiceUnavailable
	}
	return out, http.StatusOK
}

func (h *Hub) config(ctx context.Context, p Pin, token string, ca []byte) (*rest.Config, error) {
	if p.Generation == "local" {
		cfg := rest.CopyConfig(h.local)
		cfg.BearerToken = token
		return cfg, nil
	}
	return h.router.RegistrationConfig(ctx, p.Origin, token, ca, false)
}

// Ready returns a fresh, unimpersonated request client config. The caller must
// apply the exact authorized identity before performing any workload operation.
func (h *Hub) Ready(ctx context.Context, t access.Target, digest string) (*rest.Config, error) {
	p, ok := h.pins[t.ID]
	if !ok || p.Generation != t.Generation || p.Marker != t.Marker {
		return nil, access.ErrUnready
	}
	c, err := h.registry.AccessCredential(ctx, t, digest)
	if err != nil || !p.accepts(c.Peer, time.Now()) || c.Origin != p.Origin || c.RequestSA != p.RequestSA || c.CatalogDigest != p.CatalogDigest {
		return nil, access.ErrUnready
	}
	return h.config(ctx, p, c.Token, c.CA)
}

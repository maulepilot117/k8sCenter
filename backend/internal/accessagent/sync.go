package accessagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	auth "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	errHub   = errors.New("hub sync unavailable or rejected")
	errToken = errors.New("request service account credential unavailable")
)

// Reload the Secret on each exchange to honor certificate rotation. Only
// the provided CA is trusted. Never forward a token through a redirect.
func (a *Agent) exchange(ctx context.Context, request accesswire.SyncRequest) (accesswire.SyncResponse, error) {
	var out accesswire.SyncResponse
	cert, err := tls.LoadX509KeyPair(a.cfg.ClientCert, a.cfg.ClientKey)
	if err != nil {
		return out, errHub
	}
	pem, err := os.ReadFile(a.cfg.HubCA)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return out, errHub
	}
	client := &http.Client{
		Timeout:       6 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true,
			TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: roots, MinVersion: tls.VersionTLS13}},
	}
	data, err := json.Marshal(request)
	if err != nil || len(data) > accesswire.MaxMessage {
		return out, errHub
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.HubURL+"/v1/sync", bytes.NewReader(data))
	if err != nil {
		return out, errHub
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return out, errHub
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, errHub
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, accesswire.MaxMessage+1))
	if err != nil || len(body) > accesswire.MaxMessage {
		return out, errHub
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&out) != nil || dec.Decode(new(any)) != io.EOF || (out.Desired == nil) != (out.LeaseID == "") {
		return out, errHub
	}
	return out, nil
}

func jitter(maximum time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maximum)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

func (a *Agent) issue(ctx context.Context, req *accesswire.SyncRequest) (time.Time, error) {
	lifetime := int64(3600)
	tr, err := a.kube.CoreV1().ServiceAccounts("kc-access").CreateToken(ctx, "kc-request",
		&auth.TokenRequest{Spec: auth.TokenRequestSpec{ExpirationSeconds: &lifetime}}, metav1.CreateOptions{})
	if err != nil || tr.Status.Token == "" {
		return time.Time{}, errToken
	}
	expiry := tr.Status.ExpirationTimestamp.Time.UTC()
	remaining := time.Until(expiry)
	if remaining < time.Minute || remaining > time.Hour+time.Minute {
		return time.Time{}, errToken
	}
	req.Token, req.TokenExpiresAt = tr.Status.Token, expiry
	return expiry.Add(-remaining/4 - jitter(remaining/20)), nil
}

func (a *Agent) blocked(ctx context.Context, req accesswire.SyncRequest, cause error) error {
	req.Status = accesswire.StatusBlocked
	req.Token, req.TokenExpiresAt = "", time.Time{}
	_, _ = a.exchange(ctx, req)
	return cause
}

func (a *Agent) syncOnce(ctx context.Context) error {
	req := accesswire.SyncRequest{
		InstallationID: a.cfg.InstallationID, TargetID: a.cfg.TargetID, Generation: a.cfg.Generation,
		Marker: a.cfg.Marker, Origin: a.cfg.Origin, RequestSA: accesswire.RequestSA, Status: accesswire.StatusPending,
	}
	observed, err := a.observe(ctx)
	if err != nil {
		return a.blocked(ctx, req, err)
	}
	if err := proveGuard(a.roleUpdate(ctx, observed, observed.role.Rules)); err != nil {
		return a.blocked(ctx, req, err)
	}
	req.Catalog, req.GuardDigest = observed.entries, observed.guardDigest
	if digest := accesswire.CatalogDigest(req.Catalog); digest != a.observedDigest {
		slog.Info("observed target catalog", "catalogDigest", digest, "entries", len(req.Catalog))
		a.observedDigest = digest
	}
	next := a.nextRenewal
	if !time.Now().Before(next) {
		next, err = a.issue(ctx, &req)
		if err != nil {
			return a.blocked(ctx, req, err)
		}
	}
	// The server lease is 30 seconds. Bound all work from before acquisition
	// and never carry an old lease into the next poll, including a lost ack.
	work, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	response, err := a.exchange(work, req)
	req.Token, req.TokenExpiresAt = "", time.Time{}
	if err != nil {
		return err
	}
	a.nextRenewal = next
	if response.RenewToken {
		a.nextRenewal = time.Time{}
	}
	if response.Desired == nil {
		return nil
	}
	req.LeaseID = response.LeaseID
	if err := a.apply(work, observed, response.Desired); err != nil {
		return a.blocked(ctx, req, err)
	}
	req.Status = accesswire.StatusReady
	req.AppliedRevision, req.AppliedDigest = response.Desired.Revision, response.Desired.Digest
	ack, err := a.exchange(work, req)
	if err != nil || ack.Desired != nil {
		return errHub
	}
	if ack.RenewToken {
		a.nextRenewal = time.Time{}
	}
	return nil
}

func (a *Agent) Run(ctx context.Context) {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 40*time.Second)
		err := a.syncOnce(attempt)
		cancel()
		if err != nil && ctx.Err() == nil {
			// All errors are fixed local categories. Never log a response body,
			// token, TLS material or an untrusted Kubernetes error.
			slog.Warn("target access sync failed", "reason", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(9*time.Second + jitter(2*time.Second)):
		}
	}
}

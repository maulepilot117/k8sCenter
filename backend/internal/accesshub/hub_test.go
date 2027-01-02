package accesshub

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

func TestHubMutualTLSAndDedicatedClient(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	must(err)
	cert := x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, pub, key)
	must(err)
	path := filepath.Join(t.TempDir(), "ca.pem")
	must(os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	hash := sha256.Sum256(der)
	peer := hex.EncodeToString(hash[:])
	pin := Pin{TargetID: "hub", Generation: "local", Marker: "uid", Origin: "https://local.invalid", RequestSA: accesswire.RequestSA, CatalogDigest: strings.Repeat("f", 64),
		CertificateSHA256: strings.Repeat("a", 64), PreviousSHA256: peer, PreviousUntil: now.Add(time.Hour)}
	local := &rest.Config{Host: pin.Origin, BearerToken: "informer", BearerTokenFile: "informer-token", TLSClientConfig: rest.TLSClientConfig{CAData: der, KeyFile: "local-key"}}
	makeHub := func(pins ...Pin) (*Hub, error) {
		return New(&store.ClusterStore{}, &store.AccessStore{}, &k8s.ClusterRouter{}, local, pins)
	}
	other := pin
	other.TargetID = "other"
	other.Generation = now.UTC().Format(time.RFC3339Nano)
	if _, err := makeHub(pin, other); err == nil {
		t.Fatal("certificate shared across targets")
	}
	other = pin
	other.PreviousUntil = now.Add(48 * time.Hour)
	if _, err := makeHub(other); err == nil {
		t.Fatal("unbounded overlap")
	}
	h, err := makeHub(pin)
	must(err)
	cfg, err := h.config(t.Context(), pin, "request", nil)
	must(err)
	if cfg.BearerToken != "request" || cfg.BearerTokenFile != "" || cfg.KeyFile != "" || cfg.Host != pin.Origin || local.BearerToken != "informer" {
		t.Fatal("inherited or modified informer credentials")
	}
	srv, err := h.Server(":443", path)
	must(err)
	listener := httptest.NewUnstartedServer(srv.Handler)
	listener.TLS = srv.TLSConfig
	listener.StartTLS()
	defer listener.Close()
	client := listener.Client()
	if res, err := client.Post(listener.URL+"/v1/sync", "application/json", nil); err == nil {
		res.Body.Close()
		t.Fatal("anonymous TLS accepted")
	}
	tr := client.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	client = &http.Client{Transport: tr, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	// An invalid status reaches validation only with the verified, pinned peer.
	req := accesswire.SyncRequest{TargetID: pin.TargetID, Generation: pin.Generation, Marker: pin.Marker, Origin: pin.Origin, RequestSA: pin.RequestSA, Status: "invalid"}
	post := func(code int) {
		t.Helper()
		body, err := json.Marshal(req)
		must(err)
		res, err := client.Post(listener.URL+"/v1/sync", "application/json", bytes.NewReader(body))
		must(err)
		defer res.Body.Close()
		if res.StatusCode != code {
			t.Fatalf("status %d want %d", res.StatusCode, code)
		}
	}
	post(http.StatusBadRequest)
	req.TargetID = "other"
	post(http.StatusForbidden)
	req.TargetID = pin.TargetID
	req.Marker = "changed"
	post(http.StatusForbidden)
	req.Marker = pin.Marker
	pin.PreviousUntil = now.Add(-time.Second)
	if pin.accepts(peer, now) || !pin.accepts(pin.CertificateSHA256, now) {
		t.Fatal("overlap retirement did not fence old certificate")
	}
}

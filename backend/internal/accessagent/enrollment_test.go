package accessagent

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	auth "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kt "k8s.io/client-go/testing"
)

func TestAgentMTLSRenewalAndAck(t *testing.T) {
	a, cs, _, d := fixture(t)
	var calls atomic.Int32
	cs.PrependReactor("create", "serviceaccounts", func(action kt.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "kc-access" || action.GetSubresource() != "token" || action.(kt.CreateActionImpl).Name != "kc-request" {
			t.Fatal("wrong token target")
		}
		return true, &auth.TokenRequest{Status: auth.TokenRequestStatus{Token: "test-request-only", ExpirationTimestamp: metav1.NewTime(time.Now().Add(10 * time.Minute))}}, nil
	})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) == 0 || r.URL.Path != "/v1/sync" || r.Method != http.MethodPost {
			t.Error("incorrect sync transport")
		}
		var req accesswire.SyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.RequestSA != accesswire.RequestSA || len(req.GuardDigest) != 64 || len(req.Catalog) != 2 {
			t.Error("missing enrollment evidence")
		}
		response := accesswire.SyncResponse{}
		switch calls.Add(1) {
		case 1:
			if req.Token == "" {
				t.Error("initial credential not offered")
			}
			w.WriteHeader(http.StatusConflict)
			return
		case 2, 5:
			if req.Status != accesswire.StatusPending || req.Token != "test-request-only" || req.TokenExpiresAt.IsZero() {
				t.Error("expected fresh token")
			}
			response.Desired = d
			response.LeaseID = "lease"
		case 3, 6:
			if req.Token != "" || req.LeaseID != "lease" || req.Status != accesswire.StatusReady || req.AppliedRevision != d.Revision || req.AppliedDigest != d.Digest {
				t.Error("invalid ack")
			}
		case 4:
			if req.Token != "" || req.LeaseID != "" {
				t.Error("unexpected credential or stale lease")
			}
			response.RenewToken = true
		default:
			t.Error("unexpected request")
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	pair := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, kind string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a.cfg.HubURL = server.URL
	a.cfg.ClientKey = write("key", "PRIVATE KEY", key)
	a.cfg.ClientCert = write("cert", "CERTIFICATE", pair.Certificate[0])
	a.cfg.HubCA = a.cfg.ClientCert
	if a.syncOnce(t.Context()) == nil || !a.nextRenewal.IsZero() {
		t.Fatal("rejected enrollment counted as success")
	}
	if err := a.syncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if remaining := time.Until(a.nextRenewal); remaining < 6*time.Minute || remaining > 8*time.Minute {
		t.Fatal("did not use actual returned lifetime")
	}
	for range 2 {
		if err := a.syncOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 6 || realWrites(cs) != 2 {
		t.Fatal("unexpected requests or writes")
	}
}

//go:build accessintegration

package accessagent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	guuid "github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/accesshub"
	"github.com/kubecenter/kubecenter/internal/accesswire"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	auth "k8s.io/api/authentication/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"log/slog"
	"math/big"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// TestFullLocalHub verifies enrollment, credential delivery, impersonation,
// authorization and cleanup against a disposable API server and real hub.
func TestFullLocalHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	inst := os.Getenv("KC_INSTANCE")
	if _, err := guuid.Parse(inst); err != nil {
		t.Fatal("run through scripts/test-access-enrollment.sh")
	}
	raw, err := clientcmd.LoadFromFile(os.Getenv("KUBECONFIG"))
	must(err)
	if len(raw.Contexts) != 1 || raw.CurrentContext != os.Getenv("KC_KIND_CONTEXT") || !strings.HasPrefix(raw.CurrentContext, "kind-") {
		t.Fatal("isolated kind context required")
	}
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	must(err)
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	must(err)
	certTemplate := x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &certTemplate, &certTemplate, pub, private)
	must(err)
	priv, err := x509.MarshalPKCS8PrivateKey(private)
	must(err)
	must(os.WriteFile(dir+"/client.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	must(os.WriteFile(dir+"/client.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}), 0600))
	op, err := kubernetes.NewForConfig(cfg)
	must(err)
	marker, err := op.CoreV1().Namespaces().Get(ctx, "kube-system", v1.GetOptions{})
	must(err)
	tmp, err := op.CoreV1().ServiceAccounts("kc-access").CreateToken(ctx, "kc-access-agent", &auth.TokenRequest{}, v1.CreateOptions{})
	must(err)
	ac := rest.AnonymousClientConfig(cfg)
	ac.BearerToken = tmp.Status.Token
	client, err := kubernetes.NewForConfig(ac)
	must(err)
	agent, err := New(Config{TargetID: "smoke", InstallationID: inst, Origin: cfg.Host, Generation: "local", Namespaces: []string{"kc-enrollment-test"}, Marker: string(marker.UID), HubURL: "https://hub.example", ClientCert: dir + "/client.crt", ClientKey: dir + "/client.key", HubCA: t.TempDir() + "/ca.crt"}, client)
	must(err)
	observed, err := agent.observe(ctx)
	must(err)
	cert, err := tls.LoadX509KeyPair(agent.cfg.ClientCert, agent.cfg.ClientKey)
	must(err)
	fp := sha256.Sum256(cert.Certificate[0])
	pin := accesshub.Pin{TargetID: "smoke", Generation: "local", Origin: cfg.Host, Marker: string(marker.UID), CertificateSHA256: hex.EncodeToString(fp[:]), RequestSA: accesswire.RequestSA, CatalogDigest: accesswire.CatalogDigest(observed.entries)}
	// All migrations and policy changes run in a separate throwaway database.
	base, err := url.Parse(os.Getenv("KUBECENTER_TEST_DATABASE_URL"))
	if err != nil || base.Query().Has("dbname") || base.Scheme != "postgres" && base.Scheme != "postgresql" {
		t.Fatal("test PostgreSQL URL required")
	}
	admin, err := pgx.Connect(ctx, base.String())
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer admin.Close(context.Background())
	name := "kc_agent_" + strings.ReplaceAll(guuid.NewString(), "-", "")
	quoted := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+quoted)
	must(err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, err := admin.Exec(cleanup, "DROP DATABASE "+quoted); err != nil {
			t.Error(err)
		}
	}()
	base.Path = "/" + name
	base.RawPath = ""
	db, err := store.New(ctx, base.String(), 0, 0, slog.Default())
	must(err)
	defer db.Close()
	_, err = db.Pool.Exec(ctx, "UPDATE access_state SET installation_id=$1", inst)
	must(err)
	_, err = db.Pool.Exec(ctx, "INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles) VALUES('alice','alice','fixture','alice','{}','{admin}')")
	must(err)
	policy := store.NewAccessStore(db.Pool)
	reg := store.NewClusterStore(db.Pool, inst)
	must(reg.EnsureLocal(ctx, "smoke", "in-cluster"))
	hub, err := accesshub.New(reg, policy, k8s.NewClusterRouter(nil, reg, inst, slog.Default()), cfg, []accesshub.Pin{pin})
	must(err)
	server, err := hub.Server(":9444", dir+"/client.crt")
	must(err)
	ts := httptest.NewUnstartedServer(server.Handler)
	ts.TLS = server.TLSConfig
	ts.StartTLS()
	defer ts.Close()
	must(os.WriteFile(agent.cfg.HubCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0600))
	agent.cfg.HubURL = ts.URL
	must(policy.ConfigurePilot(ctx, true))
	must(agent.syncOnce(ctx))
	t.Log("enrollment complete")
	p, err := policy.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "alice"})
	must(err)
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	var entry string
	for _, e := range snap.Catalog {
		if e.Role == "kc-reader" {
			entry = e.ID
		}
	}
	apply := func(c access.Change) access.Review {
		rev, err := policy.PreviewShadow(ctx, "alice", c)
		must(err)
		_, err = policy.CommitShadow(ctx, "alice", rev.ID, guuid.NewString())
		must(err)
		return rev
	}
	start := time.Now()
	rev := apply(access.Change{Reason: "grant pilot", Add: []access.Grant{{EntryID: entry, PrincipalID: p.ID}}})
	must(agent.syncOnce(ctx))
	snap, err = policy.ShadowSnapshot(ctx)
	must(err)
	target := snap.Targets[0]
	d, err := access.Desired(snap, target, time.Now())
	must(err)
	id, err := access.ManagedIdentity(snap, target, p.ID, time.Now())
	must(err)
	request, err := hub.Ready(ctx, target, d.Digest)
	must(err)
	request.Impersonate = rest.ImpersonationConfig{UserName: id.Username, Groups: id.Groups}
	actual, err := kubernetes.NewForConfig(request)
	must(err)
	_, err = actual.CoreV1().Pods("kc-enrollment-test").List(ctx, v1.ListOptions{})
	must(err)
	t.Log("grant to allowed", time.Since(start))
	if _, err = actual.CoreV1().Pods("default").List(ctx, v1.ListOptions{}); err == nil {
		t.Fatal("unexpected scope")
	}
	start = time.Now()
	apply(access.Change{Reason: "revoke", Revoke: []string{rev.Change.Add[0].ID}})
	if _, err = hub.Ready(ctx, target, d.Digest); err == nil {
		t.Fatal("old revision still active")
	}
	t.Log("old revision refused", time.Since(start))
	must(agent.syncOnce(ctx))
	if _, err = actual.CoreV1().Pods("kc-enrollment-test").List(ctx, v1.ListOptions{}); err == nil {
		t.Fatal("unexpected retained grant")
	}
	t.Log("native cleanup verified", time.Since(start))
}

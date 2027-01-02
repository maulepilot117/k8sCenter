//go:build accessintegration

package accessagent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	guuid "github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/accesshub"
	"github.com/kubecenter/kubecenter/internal/accesswire"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	auth "k8s.io/api/authentication/v1"
	autoscale "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// TestTwoRemotePilot verifies enrollment, credential delivery, impersonation,
// authorization and cleanup against two private API servers and a real hub.
// scripts/test-access-remotes.py provisions a throwaway database and both
// clusters, then bootstraps each chart with its actual pending generation.
func TestTwoRemotePilot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 175*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	inst := os.Getenv("KC_INSTANCE")
	instance, err := guuid.Parse(inst)
	if err != nil || instance.String() != inst || os.Getenv("POSTGRES_PASSWORD") == "" {
		t.Fatal("run through scripts/test-access-remotes.py")
	}
	suffix := inst[:12]
	base := url.URL{Scheme: "postgres", Host: "kc-pg-" + suffix + ":5432", User: url.UserPassword("pilot", os.Getenv("POSTGRES_PASSWORD")), Path: "/pilot", RawQuery: "sslmode=disable"}
	db, err := store.New(ctx, base.String(), 0, 0, slog.Default())
	must(err)
	defer db.Close()
	_, err = db.Pool.Exec(ctx, "UPDATE access_state SET installation_id=$1", inst)
	must(err)
	_, err = db.Pool.Exec(ctx, "INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles) VALUES('alice','alice','fixture','alice','{}','{admin}'),('member','member','fixture','member','{}','{}')")
	must(err)
	policy := store.NewAccessStore(db.Pool)
	reg := store.NewClusterStore(db.Pool, inst)
	router := k8s.NewClusterRouter(nil, reg, inst, slog.Default())
	stages := []string{"dev", "prod"}
	configs := map[string]*rest.Config{}
	origins := []map[string]any{}
	generation := map[string]string{}
	for _, s := range stages {
		raw, err := clientcmd.LoadFromFile("/" + s + ".internal")
		must(err)
		if len(raw.Contexts) != 1 || raw.CurrentContext != "kind-kc-"+s+"-"+suffix {
			t.Fatal("test context mismatch")
		}
		cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
		must(err)
		if cfg.Host != "https://kc-"+s+"-"+suffix+"-control-plane:6443" || len(cfg.CAData) == 0 || cfg.Insecure {
			t.Fatal("unexpected origin")
		}
		configs[s] = cfg
		endpoint, err := url.Parse(cfg.Host)
		must(err)
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", endpoint.Hostname())
		must(err)
		var cidrs []string
		for _, ip := range ips {
			ip = ip.Unmap()
			if !ip.IsPrivate() {
				t.Fatal("kind node outside private network")
			}
			cidrs = append(cidrs, ip.String()+"/"+fmt.Sprint(ip.BitLen()))
		}
		origins = append(origins, map[string]any{
			"url": cfg.Host, "caSHA256": fmt.Sprintf("%x", sha256.Sum256(cfg.CAData)), "cidrs": cidrs,
		})
	}
	b, err := json.Marshal(origins)
	must(err)
	allow, err := k8s.ParsePrivateEndpoints(string(b))
	must(err)
	router.SetPrivateEndpoints(allow)
	for _, s := range stages {
		cfg := configs[s]
		_, err = router.RegistrationConfig(ctx, cfg.Host, "", cfg.CAData, false)
		must(err)
		reservation, err := reg.ReserveTarget(ctx, store.PendingTarget{ID: s, Name: s, APIServerURL: cfg.Host, CAData: cfg.CAData}, "alice", guuid.NewString(), []byte("fixture-"+s))
		must(err)
		generation[s] = reservation.Generation.UTC().Format(time.RFC3339Nano)
	}
	t.Log("both private API origins preflighted, pending targets created")
	b, err = json.Marshal(generation)
	must(err)
	must(os.WriteFile("/exchange/reservations.tmp", b, 0600))
	must(os.Rename("/exchange/reservations.tmp", "/exchange/reservations.json"))
	for {
		if _, e := os.Stat("/exchange/ready"); e == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("bootstrap timed out")
		case <-time.After(250 * time.Millisecond):
		}
	}
	var pins []accesshub.Pin
	agents := map[string]*Agent{}
	var roots []byte
	for _, s := range stages {
		cfg := configs[s]
		dir := t.TempDir()
		pub, private, err := ed25519.GenerateKey(rand.Reader)
		must(err)
		certTemplate := x509.Certificate{
			SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute),
			NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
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

		agent, err := New(Config{
			TargetID: s, InstallationID: inst, Origin: cfg.Host, Generation: generation[s], Marker: string(marker.UID),
			Namespaces: []string{"blue", "green"}, HubURL: "https://hub.example",
			ClientCert: dir + "/client.crt", ClientKey: dir + "/client.key", HubCA: dir + "/ca.crt",
		}, client)
		must(err)
		obs, err := agent.observe(ctx)
		must(err)
		if len(obs.entries) != 4 {
			t.Fatal("catalog size")
		}
		fp := sha256.Sum256(der)
		pins = append(pins, accesshub.Pin{
			TargetID: s, Generation: generation[s], Origin: cfg.Host, Marker: string(marker.UID),
			CertificateSHA256: hex.EncodeToString(fp[:]), RequestSA: accesswire.RequestSA,
			CatalogDigest: accesswire.CatalogDigest(obs.entries),
		})
		roots = append(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		agents[s] = agent
	}
	if pins[0].Marker == pins[1].Marker || pins[0].CatalogDigest == pins[1].CatalogDigest || pins[0].CertificateSHA256 == pins[1].CertificateSHA256 {
		t.Fatal("pins not unique")
	}
	must(os.WriteFile(dir+"/clients.crt", roots, 0600))
	hub, err := accesshub.New(reg, policy, router, nil, pins)
	must(err)
	server, err := hub.Server(":9444", dir+"/clients.crt")
	must(err)
	ts := httptest.NewUnstartedServer(server.Handler)
	ts.TLS = server.TLSConfig
	ts.StartTLS()
	defer ts.Close()
	must(policy.ConfigurePilot(ctx, true))
	for _, s := range stages {
		agent := agents[s]
		must(os.WriteFile(agent.cfg.HubCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0600))
		agent.cfg.HubURL = ts.URL
		must(agent.syncOnce(ctx))
		t.Log("remote enrolled over mTLS with token request", s)
	}
	p, err := policy.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "member"})
	must(err)
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	if len(snap.Targets) != 2 || len(snap.Catalog) != 8 {
		t.Fatal("target count or catalog mismatch")
	}
	slot := func(stage, role string) string {
		for _, e := range snap.Catalog {
			if e.Role == "kc-"+role && e.TargetID == stage && e.Namespace == "blue" {
				return e.ID
			}
		}
		t.Fatal("missing slot")
		return ""
	}
	apply := func(c access.Change) access.Review {
		rev, err := policy.PreviewShadow(ctx, "alice", c)
		must(err)
		_, err = policy.CommitShadow(ctx, "alice", rev.ID, guuid.NewString())
		must(err)
		return rev
	}

	grp := apply(access.Change{Reason: "create team", CreateGroups: []access.Group{{Provider: "local", Instance: "local", Name: "team"}}}).Change.CreateGroups[0].ID
	start := time.Now()
	rev := apply(access.Change{
		Reason:  "direct dev editor plus shared group read",
		Members: []access.MemberEdit{{PrincipalID: p.ID, GroupID: grp, Add: true}},
		Add: []access.Grant{
			{EntryID: slot("dev", "editor"), PrincipalID: p.ID},
			{EntryID: slot("dev", "reader"), GroupID: grp},
			{EntryID: slot("prod", "reader"), GroupID: grp},
		},
	})
	reconcile := func() {
		for _, s := range stages {
			must(agents[s].syncOnce(ctx))
		}
		snap, err = policy.ShadowSnapshot(ctx)
		must(err)
	}
	reconcile()
	type result struct {
		target   access.Target
		digest   string
		client   kubernetes.Interface
		username string
	}
	ready := func(stage string, expected int) result {
		var target access.Target
		for _, tt := range snap.Targets {
			if tt.ID == stage {
				target = tt
			}
		}
		d, err := access.Desired(snap, target, time.Now())
		must(err)
		req, err := hub.Ready(ctx, target, d.Digest)
		must(err)
		if req.Host != configs[stage].Host || req.BearerToken == "" || len(req.CertData) != 0 {
			t.Fatal("request identity or origin mismatch")
		}
		id, err := access.ManagedIdentity(snap, target, p.ID, time.Now())
		if expected == 0 {
			if !errors.Is(err, access.ErrUnready) || len(d.Users) != 0 {
				t.Fatal("active user after removal")
			}
			return result{}
		}
		must(err)
		if len(id.Sources) != expected {
			t.Fatal("source count", stage, len(id.Sources))
		}
		req.Impersonate = rest.ImpersonationConfig{UserName: id.Username, Groups: id.Groups}
		actual, err := kubernetes.NewForConfig(req)
		must(err)
		return result{target, d.Digest, actual, id.Username}
	}
	check := func(c kubernetes.Interface, ns string, allowed bool) {
		_, err := c.CoreV1().Pods(ns).List(ctx, v1.ListOptions{})
		if allowed {
			must(err)
		} else if !apierrors.IsForbidden(err) {
			t.Fatalf("expected forbidden pods %s, got %v", ns, err)
		}
	}
	dev, prod := ready("dev", 2), ready("prod", 1)
	if dev.username == prod.username {
		t.Fatal("same synthetic identity")
	}
	for _, c := range []kubernetes.Interface{dev.client, prod.client} {
		check(c, "blue", true)
		check(c, "green", false)
		check(c, "default", false)
		_, err := c.CoreV1().Secrets("blue").List(ctx, v1.ListOptions{})
		if !apierrors.IsForbidden(err) {
			t.Fatal("expected forbidden secret access")
		}
	}
	scale := func(c kubernetes.Interface, allowed bool) {
		dep := c.AppsV1().Deployments("blue")
		_, err := dep.UpdateScale(ctx, "fixture", &autoscale.Scale{
			ObjectMeta: v1.ObjectMeta{Name: "fixture", Namespace: "blue"}, Spec: autoscale.ScaleSpec{Replicas: 0},
		}, v1.UpdateOptions{})
		if allowed {
			must(err)
		} else if !apierrors.IsForbidden(err) {
			t.Fatalf("expected forbidden scale, got %v", err)
		}
	}
	scale(dev.client, true)
	scale(prod.client, false)
	t.Log("same member can list blue on both, scale on dev only; forbidden green/default, secrets on both", time.Since(start))
	denyOld := func(prior result) {
		if _, err := hub.Ready(ctx, prior.target, prior.digest); err == nil {
			t.Fatal("stale revision accepted")
		}
	}
	start = time.Now()
	apply(access.Change{Reason: "remove membership", Members: []access.MemberEdit{{PrincipalID: p.ID, GroupID: grp, Add: false}}})
	denyOld(dev)
	denyOld(prod)
	t.Log("old revisions refused on both targets", time.Since(start))
	// Simulate loss of the prod sync channel while dev reconciles. The hub
	// must deny both the previous and the unacknowledged new digest.
	prodAgent := agents["prod"]
	prodAgent.cfg.HubURL = ts.URL + "/unavailable"
	if err := prodAgent.syncOnce(ctx); !errors.Is(err, errHub) {
		t.Fatalf("expected interrupted sync, got %v", err)
	}
	must(agents["dev"].syncOnce(ctx))
	snap, err = policy.ShadowSnapshot(ctx)
	must(err)
	denyOld(prod)
	for _, target := range snap.Targets {
		if target.ID == "prod" {
			d, err := access.Desired(snap, target, time.Now())
			must(err)
			if _, err := hub.Ready(ctx, target, d.Digest); err == nil {
				t.Fatal("unacknowledged prod revision served")
			}
		}
	}
	dev = ready("dev", 1)
	check(dev.client, "blue", true)
	scale(dev.client, true)
	t.Log("prod blocked during interrupted sync, dev retains direct editor")
	prodAgent.cfg.HubURL = ts.URL
	must(prodAgent.syncOnce(ctx))
	ready("prod", 0)
	check(prod.client, "blue", false)
	t.Log("prod recovered and native read was revoked", time.Since(start))
	start = time.Now()
	apply(access.Change{Reason: "revoke direct grant", Revoke: []string{rev.Change.Add[0].ID}})
	denyOld(dev)
	reconcile()
	ready("dev", 0)
	ready("prod", 0)
	check(dev.client, "blue", false)
	check(prod.client, "blue", false)
	t.Log("direct revoke verified on live API and both targets empty", time.Since(start))
}

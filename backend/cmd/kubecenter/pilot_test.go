package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/accesshub"
	"github.com/kubecenter/kubecenter/internal/accesswire"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/client-go/rest"
)

func pilotTestConfig() *config.Config {
	return &config.Config{ClusterID: "hub", Server: config.ServerConfig{Port: 8080, RequestTimeout: time.Minute, ShutdownTimeout: 3 * time.Second},
		Audit: config.AuditConfig{RetentionDays: 3},
		Auth:  config.AuthConfig{JWTSecret: strings.Repeat("t", 32), SetupToken: "test-setup"}}
}

func TestPilotSettings(t *testing.T) {
	cfg := pilotTestConfig()
	if err := checkPilotSettings(cfg); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*config.Config){
		"invalid retention": func(c *config.Config) { c.Audit.RetentionDays = 0 },
		"dev":               func(c *config.Config) { c.Dev = true },
		"ai":                func(c *config.Config) { c.AI.Enabled = true },
		"random-key":        func(c *config.Config) { c.Auth.JWTSecret = "" },
		"port collision":    func(c *config.Config) { c.Server.Port = 9444 },
		"plaintext ldap": func(c *config.Config) {
			c.Auth.LDAP = []config.LDAPConfig{{ID: "ldap", ImmutableIDAttr: "uuid", URL: "ldap://corp"}}
		},
		"reserved id": func(c *config.Config) {
			c.Auth.LDAP = []config.LDAPConfig{{ID: "local", ImmutableIDAttr: "uuid", URL: "ldaps://corp"}}
		},
		"insecure OIDC": func(c *config.Config) {
			c.Auth.OIDC = []config.OIDCConfig{{ID: "corp", IssuerURL: "http://corp", RedirectURL: "https://hub/cb"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := pilotTestConfig()
			change(c)
			if checkPilotSettings(c) == nil {
				t.Fatal("invalid pilot settings accepted")
			}
		})
	}
	first := accesshub.Pin{TargetID: "b"}
	second := accesshub.Pin{TargetID: "a"}
	hash := func(pins ...accesshub.Pin) [32]byte {
		t.Helper()
		got, err := pilotDigest(cfg, pins, []byte("test-ca"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := hash(first, second)
	if hash(second, first) != before {
		t.Fatal("pin ordering affects digest")
	}
	cfg.Audit.RetentionDays++
	if hash(first, second) == before {
		t.Fatal("audit retention ignored")
	}
	cfg.Audit.RetentionDays--
	first.CatalogDigest = "other"
	if hash(first, second) == before {
		t.Fatal("catalog ignored")
	}
	first.CatalogDigest = ""
	cfg.Database.EncryptionKey = strings.Repeat("x", 32)
	if hash(first, second) == before {
		t.Fatal("encryption key ignored")
	}
	cfg.Database.EncryptionKey = ""
	cfg.Auth.JWTSecret = strings.Repeat("j", 32)
	if hash(first, second) == before {
		t.Fatal("JWT key ignored")
	}
}

func TestPilotAuditRetentionContinuesAfterFailure(t *testing.T) {
	var output strings.Builder
	logger := slog.New(slog.NewTextHandler(&output, nil))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	runs := 0
	runAuditRetention(ctx, logger, ticks, func(context.Context) (int64, error) {
		runs++
		if runs == 1 {
			return 0, io.ErrUnexpectedEOF
		}
		cancel()
		return 1, nil
	})
	if runs != 2 || !strings.Contains(output.String(), "cleanup failed") || !strings.Contains(output.String(), "deleted=1") {
		t.Fatalf("expected startup failure then successful daily retry, got %d runs: %s", runs, output.String())
	}
}

func TestPilotFrontendTrust(t *testing.T) {
	var failed atomic.Bool
	k := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/apis/discovery.k8s.io/v1/namespaces/team/endpointslices" ||
			!strings.Contains(r.URL.Query().Get("labelSelector"), "kubernetes.io/service-name=web") {
			t.Errorf("unexpected discovery %s %s", r.Method, r.URL)
		}
		if failed.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSliceList","items":[
   {"metadata":{"name":"valid","namespace":"team","labels":{"kubernetes.io/service-name":"web","endpointslice.kubernetes.io/managed-by":"endpointslice-controller.k8s.io"}},"endpoints":[{"addresses":["10.0.0.3"]}]},
   {"metadata":{"name":"foreign","namespace":"team","labels":{"kubernetes.io/service-name":"web"}},"endpoints":[{"addresses":["10.0.0.4"]}]}
  ]}`)
	}))
	defer k.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.Certificate().Raw})
	peers, err := newPilotPeers("team/web", &rest.Config{Host: k.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}})
	if err != nil {
		t.Fatal(err)
	}
	if peers.current() {
		t.Fatal("ready before discovery")
	}
	if err = peers.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !peers.trusted(net.ParseIP("10.0.0.3")) || peers.trusted(net.ParseIP("10.0.0.4")) {
		t.Fatal("wrong service peer trust")
	}
	failed.Store(true)
	if peers.refresh(t.Context()) == nil || peers.current() || peers.trusted(net.ParseIP("10.0.0.3")) {
		t.Fatal("stale peer trusted after outage")
	}
}

// Each replica has its own pools, token manager, routers, limiters, HTTP
// sockets and mTLS listener. No live Kubernetes privileges are needed.
func TestPilotReplicaFailover(t *testing.T) {
	raw := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if raw == "" {
		if os.Getenv("KUBECENTER_TEST_REQUIRE_DATABASE") == "1" {
			t.Fatal("test database required")
		}
		t.Skip("requires KUBECENTER_TEST_DATABASE_URL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Query().Has("dbname") {
		t.Fatal("invalid test database URL")
	}
	admin, err := pgx.Connect(ctx, raw)
	must(err)
	defer admin.Close(context.Background())
	name := "pilot_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ident := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+ident)
	must(err)
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+ident+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	u.Path, u.RawPath = "/"+name, ""
	cfg := pilotTestConfig()
	cfg.Database.URL = u.String()
	dir := t.TempDir()
	source := httptest.NewTLSServer(http.NotFoundHandler())
	pair := source.TLS.Certificates[0]
	source.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	must(err)
	local := &rest.Config{Host: source.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}
	pins, err := json.Marshal([]accesshub.Pin{{TargetID: cfg.ClusterID, Generation: "local", Marker: "marker", Origin: local.Host, RequestSA: accesswire.RequestSA, CatalogDigest: strings.Repeat("c", 64), CertificateSHA256: strings.Repeat("a", 64)}})
	must(err)
	for file, contents := range map[string][]byte{"ca.crt": ca, "tls.crt": ca, "tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), "pins.json": pins} {
		must(os.WriteFile(filepath.Join(dir, file), contents, 0600))
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	replica := func() (string, func()) {
		t.Helper()
		db, err := store.New(ctx, cfg.Database.URL, 0, 0, logger)
		must(err)
		p, err := preparePilot(cfg, db, dir, local, logger)
		must(err)
		// A simultaneous cleanup may already hold one expired row. Startup
		// should reclaim the other and preserve the one inside retention.
		_, err = db.Pool.Exec(ctx, `INSERT INTO audit_logs(timestamp,cluster_id,"user",source_ip,action,result)
			SELECT now()-n*interval '1 day','hub','retention-'||n,'127.0.0.1','test','success'
			FROM (VALUES (2),(4),(7)) AS samples(n)`)
		must(err)
		locked, err := db.Pool.Begin(ctx)
		must(err)
		defer locked.Rollback(context.Background())
		_, err = locked.Exec(ctx, `SELECT id FROM audit_logs WHERE "user"='retention-7' FOR UPDATE`)
		must(err)
		must(p.buildAPI(ctx, cfg, db, logger, audit.NewSlogLogger(logger)))
		api, err := net.Listen("tcp", "127.0.0.1:0")
		must(err)
		syncLn, err := net.Listen("tcp", "127.0.0.1:0")
		must(err)
		lifetime, stop := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() { result <- p.serve(lifetime, api, syncLn, 3*time.Second, logger) }()
		until := time.Now().Add(5 * time.Second)
		for !p.ready.Load() {
			select {
			case err := <-result:
				t.Fatalf("unexpected startup failure: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
			if time.Now().After(until) {
				stop()
				t.Fatal("replica did not start")
			}
		}
		for {
			var expired, fresh, held int
			must(db.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE "user"='retention-4'),
				count(*) FILTER (WHERE "user"='retention-2'), count(*) FILTER (WHERE "user"='retention-7')
				FROM audit_logs`).Scan(&expired, &fresh, &held))
			if fresh == 0 || held == 0 || time.Now().After(until) {
				t.Fatalf("managed audit retention left %d expired and %d fresh rows", expired, fresh)
			}
			if expired == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		must(locked.Rollback(ctx))
		// Verify the actual secondary listener requires a client certificate,
		// with its server certificate explicitly trusted by the caller.
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(ca)
		var requested atomic.Bool
		probe := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, MinVersion: tls.VersionTLS13,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				requested.Store(true)
				return &tls.Certificate{}, nil
			},
		}}, Timeout: 3 * time.Second}
		response, err := probe.Post("https://"+syncLn.Addr().String()+"/v1/sync", "application/json", strings.NewReader("{}"))
		if err == nil {
			response.Body.Close()
			t.Fatal("sync listener accepted an anonymous TLS client")
		}
		if !requested.Load() {
			t.Fatalf("unexpected sync handshake error: %v", err)
		}
		return "http://" + api.Addr().String(), sync.OnceFunc(func() {
			stop()
			select {
			case err := <-result:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Error("shutdown timeout")
			}
			if p.ready.Load() {
				t.Error("ready after shutdown")
			}
			db.Close()
		})
	}
	first, stopFirst := replica()
	defer stopFirst()
	second, stopSecond := replica()
	defer stopSecond()
	client := &http.Client{Timeout: 4 * time.Second}
	call := func(origin, method, path, body, token string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		must(err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-K8sCenter-Client", "mobile")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		must(err)
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s got %d want %d", path, resp.StatusCode, status)
		}
		data, err := io.ReadAll(resp.Body)
		must(err)
		return data
	}
	call(first, "GET", "/readyz", "", "", 200)
	call(first, "POST", "/api/v1/setup/init", `{"username":"alice","password":"example-pass","setupToken":"test-setup"}`, "", 201)
	var tokens struct {
		Data struct{ AccessToken, RefreshToken string }
	}
	must(json.Unmarshal(call(first, "POST", "/api/v1/auth/login", `{"username":"alice","password":"example-pass"}`, "", 200), &tokens))
	if tokens.Data.AccessToken == "" || tokens.Data.RefreshToken == "" {
		t.Fatal("missing login tokens")
	}
	call(second, "GET", "/api/v1/admin/access/targets", "", tokens.Data.AccessToken, 200)
	for _, path := range []string{"/api/v1/resources/pods", "/api/v1/clusters", "/api/v1/ws/resources", "/api/v1/ws/logs", "/api/v1/notifications"} {
		call(second, "GET", path, "", tokens.Data.AccessToken, 404)
	}
	stopFirst()
	original := tokens.Data.RefreshToken
	refresh := `{"refreshToken":"` + tokens.Data.RefreshToken + `"}`
	tokens.Data.AccessToken, tokens.Data.RefreshToken = "", ""
	must(json.Unmarshal(call(second, "POST", "/api/v1/auth/refresh", refresh, "", 200), &tokens))
	if tokens.Data.RefreshToken == "" || tokens.Data.RefreshToken == original {
		t.Fatal("refresh token did not rotate")
	}
	call(second, "GET", "/api/v1/auth/me", "", tokens.Data.AccessToken, 200)
	call(second, "POST", "/api/v1/auth/refresh", refresh, "", 401)
	if err := runBackend(ctx, cfg, "", logger); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("legacy startup missed rollback gate: %v", err)
	}
	conn, err := pgx.Connect(ctx, cfg.Database.URL)
	must(err)
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, "UPDATE access_state SET pilot_config_digest=NULL")
	must(err)
	call(second, "GET", "/readyz", "", "", 503)
	call(second, "GET", "/api/v1/auth/me", "", tokens.Data.AccessToken, 503)
	call(second, "GET", "/healthz", "", "", 200)
}

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestInvestigationVertexCredential(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	dep := provider.Dependencies{Route: ai.Route{Kind: "vertex-ai"}}
	for prefix, want := range map[string]bool{" \n": true, "unexpected\n": false} {
		credential := base64.StdEncoding.AppendEncode(nil, append([]byte(prefix), block...))
		if validInvestigationCredential(dep, credential) != want {
			t.Errorf("unexpected readiness for PEM prefix %q", prefix)
		}
	}
}

func TestInvestigationBindings(t *testing.T) {
	const id = "12345678-1234-1234-1234-123456789abc"
	const common = `"routeId":"` + id + `","revision":3,`
	const hash = `"credentialSHA256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`
	const lite = `{` + common + hash + `,"kind":"litellm","endpoint":"https://gateway.example.com/v1","model":"alias","auth":"virtual","tenant":"team"}`
	const open = `{` + common + hash + `,"kind":"openrouter","endpoint":"https://openrouter.ai/api/v1","model":"vendor/model","auth":"bearer","tenant":"org","upstream":"vendor"}`
	const aws = `{` + common + `"kind":"bedrock","endpoint":"https://bedrock-runtime.us-east-1.amazonaws.com","model":"amazon.nova-lite-v1:0","region":"us-east-1","principal":"arn:aws:iam::123456789012:role/ai"}`
	manifest := func(rows string) string { return `{"routes":[` + rows + `]}` }
	path := filepath.Join(t.TempDir(), "bindings.json")
	router := &ai.Router{Destinations: &ai.DestinationPolicy{}}
	configure := func(data string) (*ai.Investigations, error) {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		i := &ai.Investigations{}
		return i, configureInvestigationProviders(i, router, path)
	}
	for name, data := range map[string]string{
		"duplicate pin":     manifest(lite + "," + lite),
		"duplicate key":     manifest(strings.Replace(lite, `"tenant"`, `"tenant":"other","tenant"`, 1)),
		"credential":        manifest(strings.Replace(lite, `"tenant"`, `"token":"secret","tenant"`, 1)),
		"missing hash":      manifest(strings.Replace(lite, hash+",", "", 1)),
		"bad upstream":      manifest(strings.Replace(open, `,"upstream":"vendor"`, "", 1)),
		"mixed identity":    manifest(strings.Replace(aws, common, common+hash+",", 1)),
		"invalid principal": manifest(strings.Replace(aws, "arn:aws:", "invalid:", 1)),
		"trailing":          manifest(aws) + "{}",
		"oversized":         manifest(aws) + strings.Repeat(" ", 256<<10),
		"empty":             manifest(""),
	} {
		t.Run(name, func(t *testing.T) {
			i, err := configure(data)
			if err == nil || i.Prepare != nil || strings.Contains(err.Error(), "secret") {
				t.Fatal("invalid manifest did not fail closed")
			}
		})
	}
	direct := &ai.Investigations{}
	if err := configureInvestigationProviders(direct, router, ""); err != nil {
		t.Fatal(err)
	}
	// One route revision can pin multiple model aliases.
	bound, err := configure(manifest(lite + "," + strings.Replace(lite, "alias", "second", 1)))
	if err != nil {
		t.Fatal(err)
	}
	openRouter, err := configure(manifest(open))
	if err != nil {
		t.Fatal(err)
	}
	bedrock, err := configure(manifest(aws))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	prepare := func(i *ai.Investigations, r ai.Route, verified, want bool) {
		t.Helper()
		s := contract.Scope{ActorID: "a", SessionID: "s", ClusterID: "c", BindingID: "b", Generation: "g", PolicyRev: 1, AgentID: "agent", AgentRev: 1, RouteID: r.ID, RouteRev: r.Revision, Model: r.Model, ExpiresAt: time.Now().Add(time.Hour)}
		q := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: "sample"}}, EvidenceIDs: []string{"one"}, MaxOutputTokens: 16}
		max := contract.Usage{Bytes: 4096, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 16, OutputKnown: true}
		m := ai.Model{ID: r.Model, Streaming: &verified, ContextLimit: new(int64(4096))}
		p, err := i.Prepare(r, contract.Decision{Scope: s, Allowed: true}, q, max, m)
		if (err == nil) != want || want && (p == nil || p.Digest() == ([32]byte{})) {
			t.Fatalf("prepare %s/%s success wanted %v: %v", r.Kind, r.Model, want, err)
		}
	}
	r := ai.Route{ID: id, Revision: 3, Kind: "openai", Origin: "https://api.openai.com", Model: "model"}
	prepare(direct, r, true, true)
	prepare(direct, r, false, false)
	r.Kind, r.Origin, r.Model = "bedrock", "https://bedrock-runtime.us-east-1.amazonaws.com", "amazon.nova-lite-v1:0"
	prepare(direct, r, true, false)
	prepare(bedrock, r, true, true)
	r.Kind, r.Origin, r.FixedPath, r.Model = "openrouter", "https://openrouter.ai", "/api/v1", "vendor/model"
	prepare(openRouter, r, true, true)
	r.Kind, r.Origin, r.FixedPath, r.Model = "litellm", "https://gateway.example.com", "/v1", "alias"
	prepare(direct, r, true, false)
	prepare(bound, r, true, true)
	r.Model = "second"
	prepare(bound, r, true, true)
	r.Model = "unknown"
	prepare(bound, r, true, false)
	r.Model, r.Revision = "alias", 4
	prepare(bound, r, true, false)
	r.Revision, r.FixedPath = 3, "/other"
	prepare(bound, r, true, false)
}

type preflightTransport func(*http.Request) (*http.Response, error)

func (f preflightTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestModelPreflightBindings(t *testing.T) {
	const id = "12345678-1234-1234-1234-123456789abc"
	const secret = "synthetic-secret"
	const local = "https://models.example/v1"
	router := &ai.Router{Destinations: &ai.DestinationPolicy{Internal: map[string]ai.InternalService{local: {Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.7")}}}}}
	for _, tc := range []struct{ kind, origin, path, model, extra, key string }{
		{"lm-studio", "https://models.example", "/v1", "meta/muse-glimmer-1.5", `"auth":"bearer"`, secret},
		{"lm-studio", "https://public.example", "/v1", "meta/muse-glimmer-1.5", `"auth":"bearer"`, secret},
		{"vllm", "https://public.example", "/v1", "model", `"auth":"bearer"`, secret},
		{"openrouter", "https://openrouter.ai", "/api/v1", "vendor/model", `"auth":"bearer","tenant":"org","upstream":"vendor"`, secret},
		{"litellm", "https://gateway.example", "/v1", "alias", `"auth":"virtual","tenant":"org"`, secret},
		{"bedrock", "https://bedrock-runtime.us-east-1.amazonaws.com", "", "amazon.nova-lite-v1:0", `"region":"us-east-1","principal":"arn:aws:iam::123456789012:role/ai"`, `{"accessKeyId":"id","secretAccessKey":"key"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pins.json")
			fields := tc.extra
			if tc.kind != "bedrock" {
				fields += fmt.Sprintf(`,"credentialSHA256":"%x"`, sha256.Sum256([]byte(tc.key)))
			}
			data := fmt.Sprintf(`{"routes":[{"routeId":%q,"revision":2,"kind":%q,"endpoint":%q,"model":%q,%s}]}`, id, tc.kind, tc.origin+tc.path, tc.model, fields)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			i := &ai.Investigations{}
			if err := configureInvestigationProviders(i, router, path); err != nil {
				t.Fatal(err)
			}
			route := ai.Route{ID: id, Revision: 2, Kind: tc.kind, Origin: tc.origin, FixedPath: tc.path, Model: tc.model}
			calls, want := 0, 0
			if tc.origin+tc.path == local {
				route.TrustRef = "internal"
				want = 1
			}
			bind := func(ctx context.Context, target string) (ai.CloudBinding, error) {
				if tc.kind != "lm-studio" || target != local+"/models" {
					t.Fatal("unexpected metadata request")
				}
				return ai.CloudBinding{Credential: []byte(secret), Provider: preflightTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != "GET" || req.URL.String() != target || req.Header.Get("Authorization") != "Bearer "+secret {
						t.Fatal("expected credential-bound GET only")
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"meta/muse-glimmer-1.5"}]}`))}, nil
				})}, nil
			}
			unpinned := &ai.Investigations{}
			if err := configureInvestigationProviders(unpinned, router, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := unpinned.CheckProvider(t.Context(), route, []byte(tc.key), bind); err != ai.ErrModelTrust {
				t.Fatalf("unapproved route: %v", err)
			}
			if listed, err := i.CheckProvider(t.Context(), route, []byte(tc.key), bind); err != nil || listed != nil || calls != want {
				t.Fatalf("approved check: %v calls %d", err, calls)
			}
			if _, err := i.CheckProvider(t.Context(), route, []byte("rotated"), bind); err != ai.ErrModelAuth {
				t.Fatalf("changed credential: %v", err)
			}
			for _, change := range []func(*ai.Route){
				func(r *ai.Route) { r.Revision++ }, func(r *ai.Route) { r.Model = "other" }, func(r *ai.Route) { r.Origin = "https://other.example" }, func(r *ai.Route) { r.TrustRef = "changed" },
			} {
				changed := route
				change(&changed)
				if _, err := i.CheckProvider(t.Context(), changed, []byte(tc.key), bind); err != ai.ErrModelTrust {
					t.Fatalf("changed pin: %v", err)
				}
			}
			if calls != want {
				t.Fatal("unexpected requests on rejected pin")
			}
		})
	}
}

type preflightSetupStore struct{ setupBindingFixture }

func (f *preflightSetupStore) ModelForAccess(_ context.Context, q contract.Scope) (contract.ModelSnapshot, error) {
	return contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model}, nil
}

func TestModelPreflightAuto(t *testing.T) {
	const endpoint = "https://models.example/v1"
	const model = "meta/muse-glimmer-1.5"
	const secret = "synthetic-key"
	u := &auth.User{ID: "admin", SessionID: "session"}
	c := contract.Connection{ID: "12345678-1234-1234-1234-123456789abc", Revision: 1, OwnerID: u.ID, Shared: true, Kind: "lm-studio", Endpoint: endpoint, TrustRef: "internal", HasCredential: true}
	f := &preflightSetupStore{setupBindingFixture{row: c, key: []byte(secret)}}
	a := contract.ModelAccess{ID: "818d8138-9d8b-4397-9fe2-89244b6f667b", Revision: 1, ClusterID: "local", Generation: "gen", BindingID: "binding", PolicyRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: model}
	i := &ai.Investigations{}
	router := &ai.Router{Store: f, Destinations: &ai.DestinationPolicy{Internal: map[string]ai.InternalService{endpoint: {Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.9")}}}}}
	svc := &ai.Service{Router: router, Investigations: i, Session: func(context.Context, string, string) (*auth.User, time.Time, error) {
		return u, time.Now().Add(time.Minute), nil
	}}
	if err := configureInvestigationProviders(i, router, ""); err != nil {
		t.Fatal(err)
	}
	check := i.CheckProvider
	var route ai.Route
	calls := 0
	i.CheckProvider = func(ctx context.Context, r ai.Route, key []byte, _ ai.MetadataBinder) (*ai.Model, error) {
		route = r
		return check(ctx, r, key, func(ctx context.Context, target string) (ai.CloudBinding, error) {
			return ai.CloudBinding{Credential: []byte(secret), Provider: preflightTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if target != endpoint+"/models" || req.URL.String() != target || req.Method != "GET" || req.Header.Get("Authorization") != "Bearer "+secret {
					t.Fatal("unexpected provider request")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"meta/muse-glimmer-1.5"}]}`))}, nil
			})}, nil
		})
	}
	m, err := svc.CheckModel(t.Context(), u, a)
	if err != nil || m.Model != model || m.Streaming != nil || m.ContextLimit != nil || calls != 1 {
		t.Fatalf("check: %v (%d requests)", err, calls)
	}
	s := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: a.ClusterID, BindingID: a.BindingID, Generation: a.Generation, PolicyRev: a.PolicyRev, AccessID: a.ID, AccessRev: a.Revision, AgentID: "sre", AgentRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: model, ExpiresAt: time.Now().Add(time.Minute)}
	d := contract.Decision{Scope: s, Allowed: true}
	q := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: "sample"}}, EvidenceIDs: []string{"one"}, MaxOutputTokens: 1024}
	max := contract.Usage{BytesKnown: true, Bytes: 4096, InputKnown: true, InputTokens: 3072, OutputKnown: true, OutputTokens: 1024}
	if p, err := i.Prepare(route, d, q, max, ai.Model{ID: m.Model}); err != nil || p == nil || calls != 1 {
		t.Fatalf("prepare: %v (%d requests)", err, calls)
	}
	legacy := ai.Route{ID: c.ID, Revision: c.Revision, Model: model, TrustRef: "internal", Origin: "https://models.example", FixedPath: "/v1", Kind: c.Kind}
	if _, err := i.Prepare(legacy, d, q, max, ai.Model{ID: m.Model}); err == nil {
		t.Fatal("unverified route accepted")
	}
	// The server-derived digest may not replace an operator's stale pin.
	path := filepath.Join(t.TempDir(), "stale.json")
	data := fmt.Sprintf(`{"routes":[{"routeId":%q,"revision":1,"kind":"lm-studio","endpoint":%q,"model":%q,"auth":"bearer","credentialSHA256":"%x"}]}`, c.ID, endpoint, model, sha256.Sum256([]byte("previous")))
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	pinned := &ai.Investigations{}
	if err := configureInvestigationProviders(pinned, router, path); err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.CheckProvider(t.Context(), route, []byte(secret), nil); err != ai.ErrModelAuth {
		t.Fatalf("stale operator digest: %v", err)
	}
	a.Model = "invalid/../model"
	f.key = []byte(secret)
	if _, err := svc.CheckModel(t.Context(), u, a); err != ai.ErrModelID || calls != 1 {
		t.Fatalf("invalid model: %v (%d requests)", err, calls)
	}
	// The saved selection and live catalog must retain a one-sided limit
	// without claiming a verified context.
	f.row.Kind, f.row.Endpoint, f.row.TrustRef = "anthropic", "https://api.anthropic.com", ""
	a.Model, f.key = "model", []byte(secret)
	i.CheckProvider = func(ctx context.Context, r ai.Route, key []byte, _ ai.MetadataBinder) (*ai.Model, error) {
		return check(ctx, r, key, func(ctx context.Context, target string) (ai.CloudBinding, error) {
			return ai.CloudBinding{Credential: []byte(secret), Provider: preflightTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" || target != f.row.Endpoint+"/v1/models?limit=100" || req.URL.String() != target {
					t.Fatal("unexpected catalog request")
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"model","max_tokens":512}]}`))}, nil
			})}, nil
		})
	}
	if m, err := svc.CheckModel(t.Context(), u, a); err != nil || m.ContextLimit != nil || m.PlanningLimit != 512 {
		t.Fatalf("one-sided limit: %+v, %v", m, err)
	}
}

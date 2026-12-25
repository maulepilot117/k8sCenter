package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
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

package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// Build all twelve adapters without resolving DNS, reading the environment,
// or calling a provider. Real credentials are never needed for this test.
func smokeFixture(t *testing.T) (smokePlan, map[string]string) {
	t.Helper()
	p := smokePlan{Environment: "dedicated-test-only", MaxCalls: 12, MaxCostMicrosUSD: 120000}
	keys := map[string]string{}
	for i, kind := range smokeKinds {
		r := smokeRoute{Kind: kind, RouteID: uuid.NewString(), WorstCaseMicrosUSD: 10000}
		var key string
		if i < 6 {
			c := recordedCloud(t, kind)
			r.Model, r.Endpoint, key = c.model, c.origin, string(c.key)
			r.Principal, r.Region, r.Project, r.Tenant = c.id.Principal, c.id.Region, c.id.Project, c.id.Tenant
		} else {
			rec := &cloudRecorder{}
			d, _ := gatewayFixture(kind, rec)
			g := d.Gateway
			r.Model, r.Endpoint, key = g.Model, g.Endpoint, string(rec.key)
			r.Auth, r.Tenant, r.Upstream, r.LocalOnly = g.Auth, g.Tenant, g.Upstream, g.LocalOnly
			if d.Route.TrustRef == "internal" {
				r.PrivateIPs = []string{"10.20.30.40"}
			}
			if kind == "ollama" {
				r.Auth, key = "none", "no-auth"
			}
		}
		r.CredentialSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
		keys[smokeCredentialEnv(kind)] = key
		p.Routes = append(p.Routes, r)
	}
	return p, keys
}

func TestAISmokePreflight(t *testing.T) {
	p, keys := smokeFixture(t)
	get := func(k string) string { return keys[k] }
	marshal := func(p smokePlan) []byte {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal("invalid test fixture")
		}
		return b
	}
	valid := marshal(p)
	attempts, err := prepareSmoke(t.Context(), bytes.NewReader(valid), get)
	if err != nil || len(attempts) != 12 {
		t.Fatalf("offline preflight failed: %v", err)
	}
	for _, a := range attempts {
		if a.adapter == nil || a.route.Model == "" || a.route.ID == "" {
			t.Fatal("missing pinned adapter")
		}
	}
	for name, change := range map[string]func(*smokePlan){
		"production":          func(p *smokePlan) { p.Environment = "production" },
		"extra call":          func(p *smokePlan) { p.MaxCalls++ },
		"over suite cap":      func(p *smokePlan) { p.MaxCostMicrosUSD = 1000001 },
		"insufficient funds":  func(p *smokePlan) { p.MaxCostMicrosUSD-- },
		"missing reservation": func(p *smokePlan) { p.Routes[0].WorstCaseMicrosUSD = 0 },
		"overflow":            func(p *smokePlan) { p.Routes[1].WorstCaseMicrosUSD = 1<<63 - 1 },
		"missing route":       func(p *smokePlan) { p.Routes = p.Routes[:11] },
		"duplicate kind":      func(p *smokePlan) { p.Routes[11].Kind = "openai" },
		"unknown kind":        func(p *smokePlan) { p.Routes[11].Kind = "aws_secret_access_key" },
		"duplicate reference": func(p *smokePlan) { p.Routes[11].RouteID = p.Routes[0].RouteID },
		"missing model":       func(p *smokePlan) { p.Routes[11].Model = "" },
		"credential as model": func(p *smokePlan) { p.Routes[11].Model = keys["KUBECENTER_AI_SMOKE_KEY_OPENAI"] },
		"wrong Azure mode": func(p *smokePlan) {
			p.Routes[3].Principal, p.Routes[3].Tenant = "", ""
		},
		"invalid route reference":  func(p *smokePlan) { p.Routes[0].RouteID = "synthetic" },
		"unapproved origin":        func(p *smokePlan) { p.Routes[0].Endpoint = "https://other.example" },
		"identity URL":             func(p *smokePlan) { p.Routes[5].Principal = "https://attacker.example" },
		"nonlocal Ollama":          func(p *smokePlan) { p.Routes[6].LocalOnly = false },
		"unbound private endpoint": func(p *smokePlan) { p.Routes[6].PrivateIPs = nil },
		"public IP":                func(p *smokePlan) { p.Routes[7].PrivateIPs = []string{"8.8.8.8"} },
		"unpinned upstream":        func(p *smokePlan) { p.Routes[9].Upstream = "" },
		"wrong key pin":            func(p *smokePlan) { p.Routes[10].CredentialSHA256 = p.Routes[0].CredentialSHA256 },
	} {
		t.Run(name, func(t *testing.T) {
			q := p
			q.Routes = append([]smokeRoute(nil), p.Routes...)
			change(&q)
			if a, err := prepareSmoke(t.Context(), bytes.NewReader(marshal(q)), get); err == nil || len(a) != 0 {
				t.Fatal("invalid plan could start probes")
			}
		})
	}
	for _, prefix := range []string{`{"credential":"bad",`, `{"maxCalls":12,`} {
		if _, err := prepareSmoke(t.Context(), bytes.NewReader(append([]byte(prefix), valid[1:]...)), get); err == nil {
			t.Fatal("ambiguous manifest accepted")
		}
	}
	delete(keys, "KUBECENTER_AI_SMOKE_KEY_CUSTOM")
	if a, err := prepareSmoke(t.Context(), bytes.NewReader(valid), get); err == nil || len(a) != 0 {
		t.Fatal("missing final credential allowed partial run")
	}
}

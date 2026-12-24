package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

var smokeKinds = []string{
	"openai", "anthropic", "gemini", "azure-openai", "bedrock", "vertex-ai",
	"ollama", "lm-studio", "vllm", "openrouter", "litellm", "custom",
}

var smokeStarted atomic.Bool

type smokePlan struct {
	Environment      string       `json:"environment"`
	MaxCalls         int          `json:"maxCalls"`
	MaxCostMicrosUSD int64        `json:"maxCostMicrosUSD"`
	Routes           []smokeRoute `json:"routes"`
}

type smokeRoute struct {
	Kind               string   `json:"kind"`
	RouteID            string   `json:"routeId"`
	Model              string   `json:"model"`
	Endpoint           string   `json:"endpoint"`
	WorstCaseMicrosUSD int64    `json:"worstCaseMicrosUSD"`
	CredentialSHA256   string   `json:"credentialSHA256"`
	PrivateIPs         []string `json:"privateIPs,omitzero"`
	Principal          string   `json:"principal,omitzero"`
	Region             string   `json:"region,omitzero"`
	Project            string   `json:"project,omitzero"`
	Tenant             string   `json:"tenant,omitzero"`
	Upstream           string   `json:"upstream,omitzero"`
	ResponseModel      string   `json:"responseModel,omitzero"`
	ResponseProvider   string   `json:"responseProvider,omitzero"`
	Auth               string   `json:"auth,omitzero"`
	LocalOnly          bool     `json:"localOnly,omitzero"`
}

type smokeAttempt struct {
	adapter Adapter
	route   ai.Route
}

// Require a targeted, uncached invocation even if the opt-in leaks into a
// general test job. A skipped test is never a credentialed release result.
func TestAIProviderSmoke(t *testing.T) {
	opt, ok := os.LookupEnv("KUBECENTER_AI_SMOKE")
	if !ok {
		t.Skip("INCOMPLETE: credentialed provider gate requires a dedicated test environment")
	}
	// The default count is also 1, but only an explicit -count disables caching.
	uncached := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "test.count" && f.Value.String() == "1" {
			uncached = true
		}
	})
	if opt != "dedicated-test-only" || flag.Lookup("test.run").Value.String() != "^TestAIProviderSmoke$" ||
		!uncached || !testing.Verbose() || smokeStarted.Swap(true) {
		t.Fatal("INCOMPLETE: require dedicated-test-only and -run '^TestAIProviderSmoke$' -count=1 -v")
	}
	f, err := os.Open(os.Getenv("KUBECENTER_AI_SMOKE_FILE"))
	if err != nil {
		t.Fatal("INCOMPLETE: missing dedicated smoke manifest")
	}
	defer f.Close()
	attempts, err := prepareSmoke(t.Context(), f, os.Getenv)
	if err != nil {
		t.Fatalf("INCOMPLETE: %v", err)
	}
	passed := 0
	for _, a := range attempts {
		r := a.route
		m, err := Probe(t.Context(), a.adapter, r, r.Model)
		if err != nil || m.ID != r.Model || m.Streaming == nil || !*m.Streaming {
			t.Errorf("INCOMPLETE: %s synthetic streaming probe failed", r.Kind)
			continue
		}
		passed++
		t.Logf("%s adapter=%s model=%s origin=%s streaming=true usageObserved=%t",
			time.Now().UTC().Format(time.DateOnly), r.Kind, r.Model, r.Origin, m.UsageSupport != nil && *m.UsageSupport)
	}
	if passed != 12 {
		t.Fatalf("INCOMPLETE: %d/12 distinct provider probes succeeded", passed)
	}
}

func smokeCredentialEnv(kind string) string {
	return "KUBECENTER_AI_SMOKE_KEY_" + strings.ToUpper(strings.ReplaceAll(kind, "-", "_"))
}

// Reserve the entire worst case before the first request. Reservations
// must cover provider framing and fees, even when usage is unavailable.
// The test operator must verify pricing and provision matching account caps.
func prepareSmoke(ctx context.Context, in io.Reader, get func(string) string) ([]smokeAttempt, error) {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	var p smokePlan
	if err != nil || len(data) > limit || json.Unmarshal(data, &p, json.RejectUnknownMembers(true)) != nil ||
		p.Environment != "dedicated-test-only" || p.MaxCalls != 12 || len(p.Routes) != p.MaxCalls || p.MaxCostMicrosUSD <= 0 || p.MaxCostMicrosUSD > 1000000 {
		return nil, errors.New("invalid test manifest or suite caps")
	}
	remaining := p.MaxCostMicrosUSD
	kinds, ids := map[string]bool{}, map[string]bool{}
	var attempts []smokeAttempt
	for _, r := range p.Routes {
		if !slices.Contains(smokeKinds, r.Kind) || kinds[r.Kind] || ids[r.RouteID] || r.WorstCaseMicrosUSD <= 0 || r.WorstCaseMicrosUSD > remaining {
			return nil, errors.New("invalid provider matrix or reservation")
		}
		kinds[r.Kind], ids[r.RouteID] = true, true
		remaining -= r.WorstCaseMicrosUSD
		key := get(smokeCredentialEnv(r.Kind))
		// Reject misplaced credentials before printing any route metadata.
		if key != "" && key != "no-auth" {
			token := strings.TrimPrefix(strings.TrimPrefix(key, "api-key:"), "entra:")
			for _, other := range p.Routes {
				if strings.Contains(other.Model, token) || strings.Contains(other.Endpoint, token) {
					return nil, errors.New("credential in test manifest")
				}
			}
		}
		a, err := prepareSmokeRoute(ctx, r, key)
		if err != nil {
			return nil, fmt.Errorf("%s test connection, approval or credential rejected", r.Kind)
		}
		attempts = append(attempts, a)
	}
	return attempts, nil
}

// No database, Kubernetes calls, ambient identity, or production stores.
// Only the one synthetic assignment below can resolve this connection.
type smokeStore struct {
	ai.PolicyStore
	ai.ConnectionStore
	policies contract.PolicySet
	row      contract.Connection
	key      string
}

func (s *smokeStore) Policies(context.Context, string) (contract.PolicySet, error) {
	return s.policies, nil
}
func (s *smokeStore) Connection(context.Context, string, string, int64) (contract.Connection, error) {
	return s.row, nil
}
func (s *smokeStore) ConnectionCredential(_ context.Context, actor string, c contract.Connection) ([]byte, error) {
	if actor != "smoke" || c != s.row {
		return nil, contract.ErrConnectionNotFound
	}
	return []byte(s.key), nil
}

func prepareSmokeRoute(ctx context.Context, r smokeRoute, key string) (smokeAttempt, error) {
	var pin [sha256.Size]byte
	if len(r.CredentialSHA256) != hex.EncodedLen(len(pin)) {
		return smokeAttempt{}, errRejected
	}
	if _, err := hex.Decode(pin[:], []byte(r.CredentialSHA256)); err != nil || key == "" || strings.ContainsAny(key, "\r\n\t") ||
		strings.TrimSpace(key) != key || sha256.Sum256([]byte(key)) != pin || (r.Auth == "none") != (key == "no-auth") {
		return smokeAttempt{}, errRejected
	}
	dest := &ai.DestinationPolicy{}
	if len(r.PrivateIPs) > 0 {
		var service ai.InternalService
		for _, ip := range r.PrivateIPs {
			addr, err := netip.ParseAddr(ip)
			if err != nil || !addr.IsPrivate() {
				return smokeAttempt{}, errRejected
			}
			service.Addresses = append(service.Addresses, addr)
		}
		dest.Internal = map[string]ai.InternalService{r.Endpoint: service}
	} else if r.Kind == "ollama" || r.Kind == "lm-studio" || r.Kind == "vllm" {
		return smokeAttempt{}, errRejected
	}
	s := contract.Scope{ActorID: "smoke", SessionID: "smoke", ClusterID: "synthetic", Generation: "synthetic", BindingID: "synthetic", PolicyRev: 1,
		RouteID: r.RouteID, RouteRev: 1, AssignmentID: uuid.NewString(), AgentID: "probe", AgentRev: 1, Model: r.Model, Profile: "restricted",
		Namespaces: []string{"synthetic"}, Targets: []string{"core/v1/pods/synthetic/probe/uid"}, Fields: []string{"status"}, ExpiresAt: time.Now().Add(10 * time.Minute)}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{s.ActorID}, Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, ExpiresAt: s.ExpiresAt}
	assignment := contract.Assignment{ID: s.AssignmentID, AgentID: s.AgentID, AgentRev: s.AgentRev, Model: r.Model}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: s.RouteID, RouteRev: s.RouteRev, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{assignment}}
	store := &smokeStore{key: key, policies: contract.PolicySet{ClusterID: s.ClusterID, BindingID: s.BindingID, Generation: s.Generation, Revision: s.PolicyRev, Grants: []contract.ExportGrant{grant}}}
	router := &ai.Router{Store: store, Policies: store, Destinations: dest}
	row, err := router.Prepare(contract.Connection{ID: s.RouteID, Revision: s.RouteRev, Kind: r.Kind, Endpoint: r.Endpoint, Shared: true, HasCredential: true})
	if err != nil || row.Endpoint != r.Endpoint {
		return smokeAttempt{}, errRejected
	}
	store.row = row
	route, err := router.Resolve(ctx, s)
	if err != nil {
		return smokeAttempt{}, errRejected
	}
	d := Dependencies{Route: route, Decision: ai.Decide(s, grant.Rules), Timeout: 30 * time.Second,
		Model: ai.Model{ID: r.Model},
		Maximum: contract.Usage{Bytes: 4096, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 128, OutputKnown: true,
			CostKnown: true, CostMicros: r.WorstCaseMicrosUSD, Currency: "USD"}}
	switch r.Kind {
	case "openai", "anthropic", "gemini", "azure-openai", "bedrock", "vertex-ai":
		if r.Auth != "" || r.LocalOnly || r.Upstream != "" || r.ResponseModel != "" || r.ResponseProvider != "" {
			return smokeAttempt{}, errRejected
		}
		if r.Kind == "azure-openai" {
			prefix := "api-key:"
			if r.Principal != "" {
				prefix = "entra:"
			}
			if !strings.HasPrefix(key, prefix) || len(key) == len(prefix) {
				return smokeAttempt{}, errRejected
			}
		}
		d.Binder = router
		if r.Principal != "" || r.Tenant != "" || r.Project != "" || r.Region != "" {
			d.Identity = ai.CloudIdentity{RouteID: s.RouteID, Revision: s.RouteRev, Model: r.Model, Principal: r.Principal, Region: r.Region, Project: r.Project, Tenant: r.Tenant}
		}
	default:
		if r.Principal != "" || r.Region != "" || r.Project != "" {
			return smokeAttempt{}, errRejected
		}
		d.Gateway = ai.GatewayPolicy{RouteID: s.RouteID, Revision: s.RouteRev, Kind: r.Kind, Endpoint: r.Endpoint, Model: r.Model, Tenant: r.Tenant,
			Upstream: r.Upstream, ResponseModel: r.ResponseModel, ResponseProvider: r.ResponseProvider, Auth: r.Auth, CredentialSHA256: pin, LocalOnly: r.LocalOnly, Manual: true}
		d.GatewayBinder = &ai.ApprovedGateway{Router: router, Policy: d.Gateway}
	}
	a, err := New(r.Kind, d)
	if err != nil {
		return smokeAttempt{}, errRejected
	}
	return smokeAttempt{adapter: a, route: route}, nil
}

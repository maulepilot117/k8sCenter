package ai

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Exercise the real header gate without contacting a provider. Successful
// admission reaches the fixture dialer and is deliberately stopped there.
func TestAICloudHeaders(t *testing.T) {
	for _, tc := range []struct{ kind, endpoint, headers string }{
		{"openai", "https://api.openai.com/v1/responses", "Authorization"},
		{"anthropic", "https://api.anthropic.com/v1/messages", "X-Api-Key Anthropic-Version"},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/models/m:streamGenerateContent?alt=sse", "X-Goog-Api-Key"},
		{"azure-openai", "https://resource.openai.azure.com/openai/v1/responses", "Api-Key"},
		{"bedrock", "https://bedrock-runtime.us-east-1.amazonaws.com/model/amazon.nova-lite-v1:0/converse-stream", "Authorization X-Amz-Date X-Amz-Security-Token X-Amz-Content-Sha256"},
		{"identity", "https://sts.us-east-1.amazonaws.com/", "Authorization X-Amz-Date User-Agent Amz-Sdk-Request Amz-Sdk-Invocation-Id"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			target, err := url.Parse(tc.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			dialed := make(chan struct{}, 1)
			tr := &boundTransport{endpoint: *target, cloudKind: tc.kind, transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				dialed <- struct{}{}
				return nil, errors.New("test dial")
			}}}
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.endpoint, strings.NewReader("test"))
			for _, key := range strings.Fields("Accept Content-Type " + tc.headers) {
				req.Header.Set(key, "test")
			}
			if _, err := tr.RoundTrip(req); err == nil || len(dialed) != 1 {
				t.Fatal("transport blocked approved request")
			}
		})
	}
}

func TestAICloudBinding(t *testing.T) {
	s := contract.Scope{ActorID: "alice", SessionID: "session", ClusterID: "local", Generation: "local", BindingID: "binding", PolicyRev: 1,
		RouteID: uuid.NewString(), RouteRev: 2, AssignmentID: uuid.NewString(), AgentID: "review", AgentRev: 1, Model: "gemini-2.5-flash", Profile: "balanced",
		Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid"}, Fields: []string{"status"}, ExpiresAt: time.Now().Add(time.Hour)}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{s.ActorID}, Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: s.Fields, ExpiresAt: s.ExpiresAt}
	assignment := contract.Assignment{ID: s.AssignmentID, AgentID: s.AgentID, AgentRev: s.AgentRev, Model: s.Model}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: s.RouteID, RouteRev: s.RouteRev, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{assignment}}
	f := &routeFixture{policy: contract.PolicySet{ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, Revision: s.PolicyRev, Grants: []contract.ExportGrant{grant}},
		row: contract.Connection{ID: s.RouteID, Revision: s.RouteRev, Shared: true, HasCredential: true, Kind: "vertex-ai", Endpoint: "https://us-central1-aiplatform.googleapis.com"}}
	id := CloudIdentity{RouteID: s.RouteID, Revision: s.RouteRev, Model: s.Model, Region: "us-central1", Project: "example-project", Principal: "vertex-agent@example-project.iam.gserviceaccount.com"}
	dialed := make(chan string, 4)
	p := &DestinationPolicy{
		lookup: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			ip := "8.8.8.8"
			if host == "oauth2.googleapis.com." {
				ip = "8.8.4.4"
			}
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		},
		dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialed <- addr
			return nil, errors.New("stop before network")
		},
	}
	router := &Router{Store: f, Policies: f, Destinations: p}
	route, err := router.Resolve(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	dest, auth, err := CloudEndpoints(route, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Route, *CloudIdentity){
		func(r *Route, _ *CloudIdentity) { r.FixedPath = "/other" },
		func(r *Route, _ *CloudIdentity) { r.OwnerID = "other" },
		func(_ *Route, i *CloudIdentity) { i.Region = "europe-west1" },
		func(_ *Route, i *CloudIdentity) { i.Project = "other-project" },
		func(_ *Route, i *CloudIdentity) { i.Revision++ },
		func(r *Route, _ *CloudIdentity) { r.connection.Shared = false },
	} {
		r, i := route, id
		change(&r, &i)
		if _, err := router.BindCloud(t.Context(), s, r, i); err == nil || f.reads != 0 {
			t.Fatal("credential exposed to changed binding")
		}
	}
	for _, tc := range []struct {
		issuer            bool
		url, header, want string
	}{
		{false, dest, "Authorization", "8.8.8.8:443"}, {true, auth, "Content-Type", "8.8.4.4:443"},
		{false, dest + "&second=1", "Authorization", ""}, {true, dest, "Authorization", ""}, {false, auth, "Authorization", ""},
		{false, dest, "X-Goog-Api-Key", ""}, {true, auth, "Anthropic-Version", ""},
	} {
		b, err := router.BindCloud(t.Context(), s, route, id)
		if err != nil {
			t.Fatal(err)
		}
		clear(b.Credential)
		tr := b.Provider
		if tc.issuer {
			tr = b.Identity
		}
		for attempt := range 2 {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, strings.NewReader("test"))
			req.Header.Set(tc.header, "synthetic")
			if _, err := tr.RoundTrip(req); err == nil {
				t.Fatal("unexpected network")
			}
			var got string
			select {
			case got = <-dialed:
			default:
			}
			if attempt == 0 && got != tc.want || attempt == 1 && got != "" {
				t.Fatalf("dial for %+v = %q attempt %d", tc, got, attempt)
			}
		}
	}
}

func TestAICloudLocations(t *testing.T) {
	r := Route{ID: "id", Kind: "bedrock", Origin: "https://bedrock-runtime.us-east-1.amazonaws.com", Revision: 1, Model: "amazon.nova-lite-v1:0"}
	id := CloudIdentity{RouteID: r.ID, Revision: 1, Region: "us-east-1", Model: r.Model, Principal: "arn:aws:iam::123456789012:role/test"}
	for _, bad := range []string{"au.anthropic.claude-v1:0", "global.amazon.nova-lite-v1:0", "amazon.nova-lite-v1:0/other", "unapproved"} {
		changed := r
		changed.Model = bad
		if _, _, err := CloudEndpoints(changed, id); err == nil {
			t.Errorf("unapproved %q", bad)
		}
		changedID := id
		changedID.Model = bad
		if _, _, err := CloudEndpoints(changed, changedID); err == nil {
			t.Errorf("invalid model %q", bad)
		}
	}
	id.Region = "us-west-2"
	if _, _, err := CloudEndpoints(r, id); err == nil {
		t.Error("region mismatch")
	}
}

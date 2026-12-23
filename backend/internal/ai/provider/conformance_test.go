package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// The recorder is the only network destination. Verify the original URL
// before rewriting the dial target and retain Host for the server assertions.
type cloudRecorder struct {
	target, authority string
	key               []byte
	server            *httptest.Server
	calls, identities atomic.Int32
}

func (c *cloudRecorder) BindCloud(_ context.Context, _ contract.Scope, _ ai.Route, _ ai.CloudIdentity) (ai.CloudBinding, error) {
	return ai.CloudBinding{Provider: c, Identity: c, Credential: c.key}, nil
}

func (c *cloudRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() == c.target {
		c.calls.Add(1)
	} else if req.URL.String() == c.authority {
		c.identities.Add(1)
	} else {
		c.calls.Add(100)
		return nil, errRejected
	}
	copy := req.Clone(req.Context())
	u, _ := url.Parse(c.server.URL)
	copy.Host = req.URL.Host
	copy.URL.Scheme, copy.URL.Host = u.Scheme, u.Host
	return c.server.Client().Transport.RoundTrip(copy)
}

type cloudCase struct {
	origin, model, path, authority, media string
	key, success                          []byte
	id                                    ai.CloudIdentity
}

func recordedCloud(t *testing.T, kind string) cloudCase {
	c := cloudCase{media: "text/event-stream", model: "model-1", key: []byte("test-secret")}
	switch kind {
	case "openai":
		c.origin, c.path, c.success = "https://api.openai.com", "/v1/responses", openAISuccess()
	case "anthropic":
		c.origin, c.path, c.success = "https://api.anthropic.com", "/v1/messages", anthropicSuccess()
	case "gemini":
		c.origin, c.path, c.success = "https://generativelanguage.googleapis.com", "/v1beta/models/model-1:streamGenerateContent?alt=sse", geminiSuccess()
	case "azure-openai":
		c.key = []byte("entra:test-secret")
		c.origin, c.model, c.path, c.success = "https://my-resource.openai.azure.com", "deployment-1", "/openai/v1/responses", openAISuccess()
		c.id = ai.CloudIdentity{Tenant: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", Principal: "11111111-2222-3333-4444-555555555555"}
		c.authority = "https://login.microsoftonline.com/" + c.id.Tenant + "/oauth2/v2.0/token"
	case "vertex-ai":
		c.origin, c.path, c.success = "https://us-central1-aiplatform.googleapis.com", "/v1/projects/example-project/locations/us-central1/publishers/google/models/model-1:streamGenerateContent?alt=sse", geminiSuccess()
		c.id = ai.CloudIdentity{Project: "example-project", Region: "us-central1", Principal: "ai-agent@example-project.iam.gserviceaccount.com"}
		c.authority, c.key = "https://oauth2.googleapis.com/token", []byte(base64.StdEncoding.EncodeToString(vertexTestKey(t)))
	case "bedrock":
		c.origin, c.model, c.path = "https://bedrock-runtime.us-east-1.amazonaws.com", "amazon.nova-lite-v1:0", "/model/amazon.nova-lite-v1:0/converse-stream"
		c.media, c.success = "application/vnd.amazon.eventstream", bedrockSuccess()
		c.authority, c.key = "https://sts.us-east-1.amazonaws.com/", []byte(`{"accessKeyId":"test-source-id","secretAccessKey":"test-secret"}`)
		c.id = ai.CloudIdentity{Region: "us-east-1", Principal: "arn:aws:iam::123456789012:role/ai"}
	default:
		t.Fatal("missing cloud case")
	}
	return c
}

func (c cloudCase) setup(kind string, rec *cloudRecorder) (Dependencies, contract.Request) {
	_, r, m, d, q, max := providerFixture()
	r.Kind, r.Model, r.Origin = kind, c.model, c.origin
	d.Scope.Model, q.Scope.Model, m.ID = c.model, c.model, c.model
	max.Bytes = 1 << 20
	if c.authority != "" {
		c.id.RouteID, c.id.Revision, c.id.Model = r.ID, r.Revision, r.Model
	}
	rec.target, rec.authority, rec.key = c.origin+c.path, c.authority, bytes.Clone(c.key)
	return Dependencies{Binder: rec, Route: r, Model: m, Decision: d, Identity: c.id, Timeout: 5 * time.Second, Maximum: max}, q
}

func checkCloudProtocol(t *testing.T, kind string) {
	spec := recordedCloud(t, kind)
	cases := []string{"success", "denied", "throttled", "not found", "redirect", "malformed", "truncated", "canceled", "timeout", "unknown tools", "scope drift", "wrong origin", "structured"}
	if spec.authority != "" {
		cases = append(cases, "identity rejected", "changed principal binding", "identity throttled")
	}
	if kind == "azure-openai" {
		cases = append(cases, "api key", "missing identity")
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			c := spec
			if name == "api key" {
				c.key = []byte("api-key:test-secret")
			}
			if name == "api key" || name == "missing identity" {
				c.authority, c.id = "", ai.CloudIdentity{}
			}
			rec := &cloudRecorder{}
			d, q := c.setup(kind, rec)
			wantProposals, wantFinish := 1, "tool_calls"
			if name == "structured" {
				c.success = structuredCloudResponse(t, kind)
				wantProposals, wantFinish = 0, "stop"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			token := "issued-" + name
			token = strings.ReplaceAll(token, " ", "-")
			rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				target := "https://" + r.Host + r.URL.RequestURI()
				if r.Method != "POST" {
					t.Errorf("unexpected method %s", r.Method)
				}
				if target == c.authority {
					if name == "identity throttled" {
						if kind == "bedrock" {
							w.Header().Set("Content-Type", "text/xml")
							w.WriteHeader(400)
							fmt.Fprint(w, "<ErrorResponse><Error><Code>Throttling</Code><Message>private</Message></Error></ErrorResponse>")
						} else {
							http.Error(w, "private", 429)
						}
						return
					}
					if bytes.Contains(data, []byte("sanitized")) || r.Header.Get("X-Api-Key") != "" {
						t.Error("provider data reached identity service")
					}
					if name == "identity rejected" {
						http.Error(w, "private-error", 401)
						return
					}
					if kind == "bedrock" {
						w.Header().Set("Content-Type", "text/xml")
						w.Write(stsSuccess())
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, token)
					return
				}
				if target != c.origin+c.path || r.Header.Get("Accept") != c.media || !json.Valid(data) || !bytes.Contains(data, []byte("sanitized")) ||
					bytes.Contains(data, []byte("private-")) || bytes.Contains(data, []byte("test-secret")) {
					t.Error("incorrect destination or body")
				}
				if name == "structured" && (!bytes.Contains(data, []byte("answer")) ||
					bytes.Contains(data, []byte(`"tools"`)) || bytes.Contains(data, []byte(`"toolConfig"`))) {
					t.Error("expected response schema without tools")
				}
				expected := map[string]string{}
				switch kind {
				case "anthropic":
					expected["X-Api-Key"] = "test-secret"
					expected["Anthropic-Version"] = "2023-06-01"
				case "gemini":
					expected["X-Goog-Api-Key"] = "test-secret"
				case "openai":
					expected["Authorization"] = "Bearer test-secret"
				case "azure-openai", "vertex-ai":
					if name == "api key" {
						expected["Api-Key"] = "test-secret"
					} else {
						expected["Authorization"] = "Bearer " + token
					}
					if kind == "azure-openai" && !bytes.Contains(data, []byte(`"model":"deployment-1"`)) {
						t.Error("deployment lost")
					}
				case "bedrock":
					expected["Authorization"] = r.Header.Get("Authorization")
					if !strings.Contains(expected["Authorization"], "Credential=ASIAEXAMPLESESSION01/") || !strings.Contains(expected["Authorization"], "/us-east-1/bedrock/aws4_request") {
						t.Error("missing regional signature")
					}
					expected["X-Amz-Security-Token"] = "test-session-token"
				}
				for _, header := range []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "Anthropic-Version", "X-Amz-Security-Token", "Cookie", "Proxy-Authorization"} {
					if r.Header.Get(header) != expected[header] {
						t.Errorf("credential isolation failed for %s", header)
					}
				}
				if status := map[string]int{"denied": 401, "throttled": 429, "not found": 404, "redirect": 307}[name]; status != 0 {
					w.Header().Set("Location", rec.server.URL+"/fallback")
					http.Error(w, "private-error", status)
					return
				}
				w.Header().Set("Content-Type", c.media)
				body := c.success
				switch name {
				case "malformed":
					body = append(bytes.Clone(body), []byte("data: {broken}\n\n")...)
				case "truncated":
					body = body[:len(body)-6]
				case "timeout", "canceled":
					w.Write(body[:1])
					w.(http.Flusher).Flush()
					if name == "canceled" {
						cancel()
					}
					<-r.Context().Done()
					return
				}
				for i := 0; i < len(body); i += 73 {
					w.Write(body[i:min(i+73, len(body))])
					w.(http.Flusher).Flush()
				}
			}))
			defer rec.server.Close()
			wantCalls := int32(1)
			wantErr := map[string]error{"denied": ErrAuthentication, "identity rejected": ErrAuthentication, "throttled": ErrRateLimited, "not found": ErrModelUnavailable,
				"redirect": errProvider, "malformed": errProvider, "truncated": errProvider, "canceled": context.Canceled, "timeout": context.DeadlineExceeded,
				"unknown tools": errRejected, "scope drift": errRejected, "changed principal binding": errRejected, "wrong origin": errRejected}[name]
			switch name {
			case "missing identity":
				wantCalls, wantErr = 0, ErrAuthentication
			case "identity throttled":
				wantCalls, wantErr = 0, ErrRateLimited
			case "wrong origin":
				d.Route.Origin += ".example.org"
				wantCalls = 0
			case "changed principal binding":
				d.Identity.Revision++
				wantCalls = 0
			case "unknown tools":
				d.Model.Tools = nil
				wantCalls = 0
			case "scope drift":
				q.Scope.RouteRev++
				wantCalls = 0
			case "timeout":
				d.Timeout = 300 * time.Millisecond
			case "identity rejected":
				wantCalls = 0
			case "structured":
				d.Model.Tools = new(false)
				d.Model.StructuredOutput = new(true)
				q.Tools = nil
				q.ResponseSchema = json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
			}
			a, err := New(kind, d)
			proposals, finish, usage := 0, 0, 0
			var answer strings.Builder
			fragments := 0
			if err == nil {
				models, e := a.Models(ctx, d.Route)
				if e != nil || len(models) != 1 || models[0].ID != c.model || rec.calls.Load() != 0 {
					t.Fatal("configured model lookup")
				}
				u, e := a.Stream(ctx, d.Route, q, func(delta contract.Delta) error {
					switch delta.Kind {
					case "text":
						answer.WriteString(delta.Text)
						fragments++
					case "proposal":
						proposals++
						var arg struct{ Name string }
						if delta.Proposal.Name != "inspect" || json.Unmarshal(delta.Proposal.Arguments, &arg) != nil || arg.Name != "pod" {
							t.Fatal("partial tool call")
						}
					case "finish":
						if delta.Text != wantFinish {
							t.Fatalf("got finish %q, want %q", delta.Text, wantFinish)
						}
						finish++
					case "usage":
						usage++
					}
					return nil
				})
				err = e
				if err == nil && name == "structured" && (fragments != 2 || answer.String() != `{"answer":"ok"}`) {
					t.Fatalf("got structured response %q in %d fragments", answer.String(), fragments)
				}
				if err == nil && (!u.InputKnown || !u.OutputKnown || u.InputTokens != 7 || u.OutputTokens != 3 || !u.BytesKnown || u.CostKnown || proposals != wantProposals || finish != 1 || usage != 1) {
					t.Fatalf("bad stream %+v %d/%d/%d", u, proposals, finish, usage)
				}
				if err == nil {
					if _, e := a.Stream(ctx, d.Route, q, func(contract.Delta) error { return nil }); e == nil {
						t.Error("adapter allowed second exchange")
					}
				}
			}
			if err != wantErr || err != nil && (proposals+finish+usage != 0) {
				t.Errorf("got %v want %v, %d terminal events", err, wantErr, proposals+finish+usage)
			}
			wantID := int32(0)
			if c.authority != "" && (wantCalls == 1 || name == "identity rejected" || name == "identity throttled") {
				wantID = 1
			}
			if rec.calls.Load() != wantCalls || rec.identities.Load() != wantID {
				t.Errorf("attempts provider=%d identity=%d", rec.calls.Load(), rec.identities.Load())
			}
			if (wantCalls+wantID) > 0 && !bytes.Equal(rec.key, make([]byte, len(rec.key))) {
				t.Error("credential buffer retained")
			}
		})
	}
}

func (c *cloudRecorder) BindGateway(_ context.Context, s contract.Scope, r ai.Route, p ai.GatewayPolicy, discovery bool) (http.RoundTripper, []byte, error) {
	target, err := ai.GatewayEndpoint(r, p, discovery)
	if err != nil || target != c.target || s.RouteID != r.ID || s.RouteRev != r.Revision || s.Model != r.Model {
		return nil, nil, errRejected
	}
	return c, c.key, nil
}

func gatewayFixture(kind string, rec *cloudRecorder) (Dependencies, contract.Request) {
	_, r, m, d, q, max := providerFixture()
	r.Kind, r.Model = kind, "served-alias"
	r.Origin, r.FixedPath, r.TrustRef = "https://"+kind+".example", "/v1", "internal"
	p := ai.GatewayPolicy{RouteID: r.ID, Revision: r.Revision, Kind: kind, Auth: "bearer"}
	rec.key = []byte("test-token-" + kind)
	path := "/chat/completions"
	switch kind {
	case "ollama":
		r.Model, r.FixedPath, p.LocalOnly, path = "llama3.2:latest", "", true, "/api/chat"
	case "openrouter":
		r.Origin, r.FixedPath, r.TrustRef = "https://openrouter.ai", "/api/v1", ""
		r.Model, p.Tenant, p.Upstream = "openai/gpt-4o", "tenant-a", "openai"
	case "litellm":
		r.FixedPath, p.Tenant, p.Auth, rec.key = "/team/proxy/v1", "tenant-a", "virtual", []byte("sk-test-virtual")
	case "custom":
		r.FixedPath, p.Auth = "/private/prefix/v1", "x-api-key"
	}
	p.Endpoint, p.Model, p.CredentialSHA256 = r.Origin+r.FixedPath, r.Model, sha256.Sum256(rec.key)
	rec.target = p.Endpoint + path
	m.ID, d.Scope.Model, q.Scope.Model = r.Model, r.Model, r.Model
	return Dependencies{GatewayBinder: rec, Gateway: p, Route: r, Model: m, Decision: d, Maximum: max, Timeout: time.Second}, q
}

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
)

const (
	fixtureToken      = "opaque-mcp-user-token"
	fixtureDefinition = `{"name":"status","annotations":{"readOnlyHint":true},"inputSchema":{"type":"object","properties":{"minutes":{"type":"integer"}},"required":["minutes"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"healthy":{"type":"boolean"}},"required":["healthy"],"additionalProperties":false}}`
	fixtureDiscovery  = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}},"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"example","version":"1"}},"ttlMs":0,"cacheScope":"private"}`
	fixtureList       = `{"resultType":"complete","tools":[` + fixtureDefinition + `],"ttlMs":0,"cacheScope":"private"}`
	fixtureOutput     = `{"resultType":"complete","content":[],"structuredContent":{"healthy":true}}`
)

func fixtureTool(t *testing.T) Tool {
	t.Helper()
	name, digest, err := ValidateDefinition([]byte(fixtureDefinition))
	if err != nil {
		t.Fatal(err)
	}
	return Tool{ID: "sample", Name: name, Digest: digest, State: "active", Protocol: Protocol, Reviewer: "operator", CredentialVersion: 2,
		Review: Review{Endpoint: "https://example.com/mcp", ServerName: "example", ServerVersion: "1", ServerReview: "verified", ToolReview: "verified",
			ServerActors: []string{"member"}, ToolActors: []string{"member"}, Definition: []byte(fixtureDefinition)}}
}

func fixtureScope() Scope {
	return Scope{ActorID: "member", SessionID: "app-session-token", ClusterID: "cluster", Generation: "gen", BindingID: "binding", PolicyRev: 1, CredentialVersion: 2,
		Authorize: func(context.Context) (string, error) { return fixtureToken, nil }, Quarantine: func(context.Context) error { return nil }}
}

func reply(t *testing.T, r *http.Request, result string) *http.Response {
	t.Helper()
	var msg struct {
		ID     string
		Method string
		Params map[string]any
	}
	raw, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil || json.Unmarshal(raw, &msg) != nil || msg.ID == "" || strings.Contains(string(raw), fixtureToken) || strings.Contains(string(raw), "app-session-token") {
		t.Fatal("invalid or leaking RPC body")
	}
	meta, _ := msg.Params["_meta"].(map[string]any)
	if r.Method != "POST" || r.Header.Get("Mcp-Method") != msg.Method || r.Header.Get("Mcp-Protocol-Version") != Protocol || r.Header.Get("Accept") != "application/json, text/event-stream" || meta["io.modelcontextprotocol/protocolVersion"] != Protocol || meta["io.modelcontextprotocol/clientCapabilities"] == nil || meta["io.modelcontextprotocol/clientInfo"] == nil {
		t.Fatal("missing required metadata")
	}
	if msg.Method == "tools/call" {
		if r.Header.Get("Mcp-Name") != "status" || msg.Params["name"] != "status" || fmt.Sprint(msg.Params["arguments"]) != "map[minutes:2]" {
			t.Fatal("wrong call")
		}
	} else if r.Header.Get("Mcp-Name") != "" || len(msg.Params) != 1 {
		t.Fatal("unexpected discovery data")
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, msg.ID, result)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestAIPinnedSchema(t *testing.T) {
	for _, test := range []string{"schema drift", "false effect", "revoked before write", "redirect", "lost session", "valid"} {
		t.Run(test, func(t *testing.T) {
			tool, s := fixtureTool(t), fixtureScope()
			var unreviewedInvocations, forwardedAppTokens, redirectCalls, calls, quarantined int
			var revoked bool
			s.Authorize = func(context.Context) (string, error) {
				if revoked {
					return "", errors.New("revoked")
				}
				return fixtureToken, nil
			}
			s.Quarantine = func(context.Context) error { quarantined++; return nil }
			c := NewClient(&ai.DestinationPolicy{})
			c.post = func(r *http.Request, gate func(context.Context) error) (*http.Response, error) {
				method := r.Header.Get("Mcp-Method")
				revoked = test == "revoked before write" && method == "tools/call"
				if err := gate(r.Context()); err != nil {
					r.Body.Close()
					return nil, err
				}
				if r.Header.Get("Authorization") != "Bearer "+fixtureToken {
					forwardedAppTokens++
				}
				if r.URL.String() != tool.Endpoint {
					redirectCalls++
				}
				calls++
				switch method {
				case "server/discover":
					return reply(t, r, fixtureDiscovery), nil
				case "tools/list":
					list := fixtureList
					switch test {
					case "schema drift":
						list = strings.ReplaceAll(list, "integer", "boolean")
					case "false effect":
						list = strings.ReplaceAll(list, `"readOnlyHint":true`, `"readOnlyHint":true,"destructiveHint":true`)
					case "redirect", "lost session":
						resp := reply(t, r, list)
						if test == "redirect" {
							resp.StatusCode = 307
							resp.Header.Set("Location", "https://other.example/mcp")
						} else {
							resp.StatusCode = 404
						}
						return resp, nil
					}
					return reply(t, r, list), nil
				case "tools/call":
					if test != "valid" {
						unreviewedInvocations++
					}
					return reply(t, r, fixtureOutput), nil
				default:
					t.Fatal("unexpected protocol request")
					return nil, nil
				}
			}
			evidence, err := c.Invoke(t.Context(), s, tool, []byte(`{"minutes":2}`))
			if unreviewedInvocations != 0 || forwardedAppTokens != 0 || redirectCalls != 0 {
				t.Fatalf("unsafe calls %d %d %d", unreviewedInvocations, forwardedAppTokens, redirectCalls)
			}
			if test == "valid" {
				if err != nil || calls != 3 || quarantined != 0 || string(evidence.Result) != `{"healthy":true}` || evidence.ToolID != tool.ID || evidence.Digest != tool.Digest {
					t.Fatalf("valid request failed: %v %#v", err, evidence)
				}
			} else if err == nil || calls != 2 || len(evidence.Result) != 0 || ((test == "schema drift" || test == "false effect") && quarantined != 1) {
				t.Fatalf("calls=%d quarantined=%d err=%v", calls, quarantined, err)
			}
		})
	}
}

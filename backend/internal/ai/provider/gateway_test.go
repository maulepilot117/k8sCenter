package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIGatewayMatrix(t *testing.T) {
	passed := 0
	for _, kind := range []string{"ollama", "lm-studio", "vllm", "openrouter", "litellm", "custom"} {
		if t.Run(kind, func(t *testing.T) { checkGatewayProtocol(t, kind) }) {
			passed++
		}
	}
	if passed != 6 {
		t.Fatalf("passed %d of 6 gateway protocols", passed)
	}
}

func checkGatewayProtocol(t *testing.T, kind string) {
	type scenario struct {
		name    string
		status  int
		wantErr error
	}
	cases := []scenario{
		{"success", 200, nil}, {"text only", 200, nil}, {"structured", 200, nil},
		{"denied", 401, ErrAuthentication}, {"throttled", 429, ErrRateLimited},
		{"unloaded", 404, ErrModelUnavailable}, {"redirect", 307, errProvider},
		{"malformed", 200, errProvider}, {"truncated", 200, errProvider},
		{"canceled", 200, context.Canceled}, {"timeout", 200, context.DeadlineExceeded},
		{"unknown tools", 0, errRejected}, {"wrong credential", 0, ErrAuthentication},
		{"no evidence", 0, errRejected},
	}
	switch kind {
	case "litellm":
		cases = append(cases, scenario{"budget", 422, contract.ErrBudgetExceeded}, scenario{"budget 429", 429, contract.ErrBudgetExceeded}, scenario{"validation", 422, errProvider})
	case "openrouter":
		cases = append(cases, scenario{"wrong upstream", 200, errProvider}, scenario{"changed model", 200, errProvider}, scenario{"unattributed", 200, errProvider})
	case "ollama", "lm-studio", "vllm", "custom":
		cases = append(cases, scenario{"no auth", 200, nil})
	}
	if kind == "custom" {
		cases = append(cases, scenario{"incomplete overage", 200, errProvider}, scenario{"total only", 200, errProvider})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &cloudRecorder{}
			d, q := gatewayFixture(kind, rec)
			media, body, text := "text/event-stream", compatibleSuccess(), compatibleText()
			if kind == "ollama" {
				media, body, text = "application/x-ndjson", ollamaSuccess(), ollamaText()
			}
			switch tc.name {
			case "text only", "structured":
				d.Model.Tools = new(false)
				q.Tools = nil
				body = text
				if tc.name == "structured" {
					d.Model.StructuredOutput = new(true)
					q.ResponseSchema = json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
					body = bytes.Replace(body, []byte(`"ok"`), []byte(`"{\"answer\":\"ok\"}"`), 1)
				}
			case "no auth":
				d.Gateway.Auth, rec.key = "none", []byte("no-auth")
				d.Gateway.CredentialSHA256 = sha256.Sum256(rec.key)
			case "unknown tools":
				d.Model.Tools = nil
			case "no evidence":
				q.EvidenceIDs = nil
			case "incomplete overage":
				body = bytes.Replace(body, []byte(`"completion_tokens":3,"total_tokens":10`), []byte(`"total_tokens":150`), 1)
			case "total only":
				body = bytes.Replace(body, []byte(`"prompt_tokens":7,"completion_tokens":3,`), nil, 1)
			case "wrong credential":
				rec.key = []byte("wrong-token")
			case "timeout":
				d.Timeout = 250 * time.Millisecond
			case "malformed":
				body = append(body, []byte("data: {broken}\n\n")...)
			case "truncated":
				body = body[:len(body)-6]
			}
			if kind == "openrouter" && tc.name != "unattributed" {
				body = routerResponse(body)
				switch tc.name {
				case "wrong upstream":
					body = bytes.Replace(body, []byte(`"OpenAI"`), []byte(`"Other"`), 1)
				case "changed model":
					at := bytes.LastIndex(body, []byte("openai/gpt-4o"))
					body = append(body[:at], bytes.Replace(body[at:], []byte("openai/gpt-4o"), []byte("other/model"), 1)...)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			key := string(rec.key)
			rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assertGatewayWire(t, r, d.Gateway, q, rec.target, media, key)
				if tc.status == 0 {
					t.Error("unexpected HTTP request")
					w.WriteHeader(500)
					return
				}
				if tc.status != 200 {
					if strings.HasPrefix(tc.name, "budget") {
						http.Error(w, `{"error":{"type":"budget_exceeded","message":"private-error"}}`, tc.status)
						return
					}
					w.Header().Set("Location", rec.server.URL+"/fallback")
					http.Error(w, "private-error", tc.status)
					return
				}
				w.Header().Set("Content-Type", media)
				if tc.name == "canceled" || tc.name == "timeout" {
					w.Write(body[:1])
					w.(http.Flusher).Flush()
					if tc.name == "canceled" {
						cancel()
					}
					select {
					case <-r.Context().Done():
					case <-time.After(3 * time.Second):
						t.Error("request not canceled")
					}
					return
				}
				for i := 0; i < len(body); i += 47 {
					w.Write(body[i:min(i+47, len(body))])
					w.(http.Flusher).Flush()
				}
			}))
			defer rec.server.Close()
			a, err := New(kind, d)
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			var answer strings.Builder
			var events []string
			u, err := a.Stream(ctx, d.Route, q, func(delta contract.Delta) error {
				if delta.Kind == "text" {
					answer.WriteString(delta.Text)
					return nil
				}
				event := delta.Kind
				if event == "finish" {
					event += " " + delta.Text
				}
				events = append(events, event)
				if delta.Kind == "proposal" {
					var arg struct{ Name string }
					p := delta.Proposal
					if p == nil || p.Name != "inspect" || json.Unmarshal(p.Arguments, &arg) != nil || arg.Name != "pod" {
						t.Error("partial or unexpected proposal")
					}
				}
				return nil
			})
			if err != tc.wantErr {
				t.Errorf("got %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if len(events) != 0 {
					t.Errorf("terminal events on failed stream: %v", events)
				}
			} else {
				want := []string{"proposal", "finish tool_calls", "usage"}
				if len(q.Tools) == 0 {
					want = []string{"finish stop", "usage"}
					expected := "ok"
					if tc.name == "structured" {
						expected = `{"answer":"ok"}`
					}
					if answer.String() != expected {
						t.Errorf("got text %q, want %q", answer.String(), expected)
					}
				}
				if !reflect.DeepEqual(events, want) || !u.InputKnown || !u.OutputKnown || u.InputTokens != 7 || u.OutputTokens != 3 || !u.BytesKnown || u.CostKnown {
					t.Errorf("bad stream events %v usage %+v", events, u)
				}
				if _, e := a.Stream(ctx, d.Route, q, func(contract.Delta) error { return nil }); e == nil {
					t.Error("second request allowed")
				}
			}
			wantCalls := int32(1)
			if tc.status == 0 {
				wantCalls = 0
			}
			if rec.calls.Load() != wantCalls || rec.identities.Load() != 0 {
				t.Errorf("unexpected attempts: provider=%d identity=%d", rec.calls.Load(), rec.identities.Load())
			}
			if tc.name != "unknown tools" && tc.name != "no evidence" && !bytes.Equal(rec.key, make([]byte, len(rec.key))) {
				t.Error("credential retained")
			}
		})
	}
}

func routerResponse(data []byte) []byte {
	return bytes.ReplaceAll(data, []byte(`"id":"chat"`), []byte(`"id":"chat","model":"openai/gpt-4o","provider":"OpenAI"`))
}

func assertGatewayWire(t *testing.T, r *http.Request, p ai.GatewayPolicy, q contract.Request, target, media, key string) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || "https://"+r.Host+r.URL.RequestURI() != target || r.Header.Get("Accept") != media || r.Header.Get("Content-Type") != "application/json" {
		t.Error("unexpected request destination, method or media")
	}
	allowed := map[string]string{}
	switch p.Auth {
	case "bearer", "virtual":
		allowed["Authorization"] = "Bearer " + key
	case "x-api-key":
		allowed["X-Api-Key"] = key
	}
	for name, value := range allowed {
		if !reflect.DeepEqual(r.Header.Values(name), []string{value}) {
			t.Errorf("incorrect credential for %s", name)
		}
	}
	for name := range r.Header {
		switch name {
		case "User-Agent", "Accept-Encoding", "Content-Length", "Content-Type", "Accept":
		default:
			if _, ok := allowed[name]; !ok {
				t.Errorf("unexpected header %s", name)
			}
		}
	}
	var req map[string]any
	expectedModel := p.Model
	if p.Kind == "ollama" {
		expectedModel += ":local"
	}
	if json.Unmarshal(data, &req) != nil || req["model"] != expectedModel || req["stream"] != true ||
		!bytes.Contains(data, []byte("sanitized")) || bytes.Contains(data, []byte("private-")) || bytes.Contains(data, []byte(key)) {
		t.Error("unexpected gateway request body")
	}
	if _, tools := req["tools"]; tools != (len(q.Tools) > 0) || tools && !bytes.Contains(data, []byte("inspect")) {
		t.Error("incorrect tool advertisement")
	}
	if len(q.ResponseSchema) > 0 && !bytes.Contains(data, []byte("answer")) {
		t.Error("missing response schema")
	}
	if p.Kind == "openrouter" {
		want := map[string]any{"only": []any{p.Upstream}, "order": []any{p.Upstream}, "allow_fallbacks": false, "require_parameters": true}
		if !reflect.DeepEqual(req["provider"], want) {
			t.Error("missing upstream restriction")
		}
	} else if _, ok := req["provider"]; ok {
		t.Error("unexpected upstream routing")
	}
	if opts, ok := req["stream_options"]; p.Kind == "lm-studio" || p.Kind == "ollama" {
		if ok {
			t.Error("unsupported stream options")
		}
	} else if !reflect.DeepEqual(opts, map[string]any{"include_usage": true}) {
		t.Error("usage not requested")
	}
}

package provider

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const compatibleDone = "data: [DONE]\n\n"
const compatibleUsage = `data: {"id":"chat","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}

`

func compatibleSuccess() []byte {
	return []byte(`data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","id":"call_1","function":{"name":"inspect","arguments":"{\"name\":"}}]},"finish_reason":null}]}

data: {"id":"chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"pod\"}"}}]}}]}

data: {"id":"chat","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

` + compatibleUsage + compatibleDone)
}

func compatibleText() []byte {
	return []byte(`data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}],"usage":null}

data: {"id":"chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

` + compatibleUsage + compatibleDone)
}

func TestAICompatible(t *testing.T) {
	schema := json.RawMessage(`{"type":"object"}`)
	q := wireRequest{Model: "approved", Messages: []contract.Message{{Role: "system", Content: "guide"}, {Role: "user", Content: "ask"}}, MaxOutputTokens: 17,
		Tools: []contract.ToolSchema{{Name: "inspect", Schema: schema}}, ResponseSchema: schema, EvidenceIDs: []string{"private"}}
	b, err := encodeCompatible(q)
	var req struct {
		Model    string
		Messages []contract.Message
		Stream   bool
		Max      int `json:"max_tokens"`
		Options  struct {
			Usage bool `json:"include_usage"`
		} `json:"stream_options"`
		Tools []struct {
			Type     string
			Function struct {
				Name       string
				Parameters json.RawMessage
			}
		}
		Format struct {
			Type string
			JSON struct {
				Name   string
				Strict bool
				Schema json.RawMessage
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err != nil || json.Unmarshal(b, &req) != nil || req.Model != q.Model || !reflect.DeepEqual(req.Messages, q.Messages) || !req.Stream || req.Max != 17 || !req.Options.Usage ||
		len(req.Tools) != 1 || req.Tools[0].Type != "function" || req.Tools[0].Function.Name != "inspect" || string(req.Tools[0].Function.Parameters) != string(schema) ||
		req.Format.Type != "json_schema" || req.Format.JSON.Name == "" || !req.Format.JSON.Strict || string(req.Format.JSON.Schema) != string(schema) || strings.Contains(string(b), "private") {
		t.Fatalf("bad chat request %s (%v)", b, err)
	}
	q.Tools, q.ResponseSchema = nil, nil
	b, err = encodeCompatible(q)
	if err != nil || strings.Contains(string(b), `"tools"`) || strings.Contains(string(b), `"response_format"`) {
		t.Fatalf("bad text request %s (%v)", b, err)
	}
	q.Messages[0].Role = "tool"
	if _, err := encodeCompatible(q); err == nil {
		t.Fatal("accepted unbound tool message")
	}
	q.Messages[0].Role = "system"
	q.Tools = []contract.ToolSchema{{Name: "inspect", Schema: json.RawMessage(`[]`)}}
	if _, err := encodeCompatible(q); err == nil {
		t.Fatal("accepted non-object schema")
	}

	calls, text := string(compatibleSuccess()), string(compatibleText())
	for code, want := range map[int]error{401: ErrAuthentication, 403: ErrAuthentication, 402: contract.ErrBudgetExceeded, 404: ErrModelUnavailable, 429: ErrRateLimited, 502: errProvider} {
		failure := fmt.Sprintf(`data: {"error":{"code":%d,"message":"private"}}`+"\n\n", code)
		s := strings.Replace(calls, compatibleUsage, failure, 1)
		if _, err := streamCompatible(ai.GatewayPolicy{}, strings.NewReader(s), func(contract.Delta) error { t.Fatal("released failed call"); return nil }); err != want {
			t.Fatalf("stream error %d: got %v, want %v", code, err, want)
		}
	}
	known := contract.Usage{InputTokens: 7, InputKnown: true, OutputTokens: 3, OutputKnown: true}
	beforeUsage := strings.TrimSuffix(text, compatibleUsage+compatibleDone)
	routerUsage := strings.Replace(compatibleUsage, `"choices":[]`, `"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}]`, 1)
	const second = `{"index":1,"id":"call_2","type":"function","function":{"name":"inspect","arguments":"{}"}}`
	parallel := strings.Replace(calls, `"tool_calls":[`, `"tool_calls":[`+second+",", 1)
	for _, tc := range []struct {
		name, stream, finish string
		usage                contract.Usage
		tools                int
	}{
		{"tools", calls, "tool_calls", known, 1},
		{"parallel calls", parallel, "tool_calls", known, 2},
		{"text", text, "stop", known, 0},
		{"openrouter", ": OPENROUTER PROCESSING\n\n" + beforeUsage + routerUsage + compatibleDone, "stop", known, 0},
		{"missing usage", strings.Replace(beforeUsage, `"stop"`, `"length"`, 1) + compatibleDone, "length", contract.Usage{}, 0},
		{"partial usage", beforeUsage + `data: {"id":"chat","choices":[],"usage":{"prompt_tokens":0}}` + "\n\n" + compatibleDone, "stop", contract.Usage{InputKnown: true}, 0},
		{"inline usage", strings.Replace(beforeUsage, `"finish_reason":"stop"}]`, `"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}`, 1) + compatibleDone, "stop", known, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []contract.Delta
			u, err := streamCompatible(ai.GatewayPolicy{}, strings.NewReader(tc.stream), func(d contract.Delta) error { got = append(got, d); return nil })
			want := []contract.Delta{{Kind: "text", Text: "ok"}}
			if tc.tools > 0 {
				want = []contract.Delta{{Kind: "proposal", Proposal: &contract.ToolProposal{ID: "call_1", Name: "inspect", Arguments: json.RawMessage(`{"name":"pod"}`)}}}
			}
			if tc.tools > 1 {
				want = append(want, contract.Delta{Kind: "proposal", Proposal: &contract.ToolProposal{ID: "call_2", Name: "inspect", Arguments: json.RawMessage(`{}`)}})
			}
			want = append(want, contract.Delta{Kind: "finish", Text: tc.finish})
			if err != nil || u != tc.usage || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v %+v %v", got, u, err)
			}
		})
	}

	for name, bad := range map[string]string{
		"missing done":         strings.TrimSuffix(calls, compatibleDone),
		"unterminated done":    strings.TrimSuffix(calls, "\n"),
		"trailing data":        calls + compatibleUsage,
		"no finish":            strings.Replace(calls, `"finish_reason":"tool_calls"`, `"finish_reason":null`, 1),
		"filtered":             strings.Replace(text, `"stop"`, `"content_filter"`, 1),
		"refusal":              strings.Replace(text, `"content"`, `"refusal"`, 1),
		"provider error":       strings.Replace(calls, `"usage":`, `"error":{"message":"private"},"usage":`, 1),
		"invalid second tool":  strings.Replace(parallel, `"arguments":"{}"`, `"arguments":"[]"`, 1),
		"reused id":            strings.Replace(parallel, "call_2", "call_1", 1),
		"truncated call":       strings.Replace(calls, `\"pod\"}`, `\"pod\"`, 1),
		"changed tool":         strings.Replace(calls, `"function":{"arguments"`, `"function":{"name":"other","arguments"`, 1),
		"changed id":           strings.Replace(calls, `"function":{"arguments"`, `"id":"other","function":{"arguments"`, 1),
		"changed stream":       strings.Replace(calls, `"chat"`, `"other"`, 1),
		"huge index":           strings.Replace(calls, `"index":0,"type"`, `"index":999999999,"type"`, 1),
		"sparse index":         strings.Replace(parallel, `"index":1`, `"index":2`, 1),
		"wrong choice":         strings.Replace(calls, `"index":0`, `"index":1`, 1),
		"missing choice index": strings.Replace(calls, `"index":0,`, "", 1),
		"length with calls":    strings.Replace(calls, `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1),
		"missing calls":        strings.Replace(text, `"stop"`, `"tool_calls"`, 1),
		"early usage":          compatibleUsage + calls,
		"duplicate usage":      strings.Replace(calls, compatibleUsage, compatibleUsage+compatibleUsage, 1),
		"negative usage":       strings.Replace(calls, `"prompt_tokens":7`, `"prompt_tokens":-1`, 1),
		"inconsistent total":   strings.Replace(calls, `"total_tokens":10`, `"total_tokens":11`, 1),
		"late content":         beforeUsage + strings.Replace(routerUsage, `"content":""`, `"content":"late"`, 1) + compatibleDone,
		"duplicate finish":     beforeUsage + beforeUsage + compatibleDone,
		"changed finish":       beforeUsage + strings.Replace(routerUsage, `"stop"`, `"length"`, 1) + compatibleDone,
	} {
		t.Run(name, func(t *testing.T) {
			u, err := streamCompatible(ai.GatewayPolicy{}, strings.NewReader(bad), func(d contract.Delta) error {
				if d.Kind != "text" {
					t.Fatalf("released terminal delta %+v", d)
				}
				return nil
			})
			if err != errProvider || u != (contract.Usage{}) {
				t.Fatalf("bad stream returned %+v %v", u, err)
			}
		})
	}
}

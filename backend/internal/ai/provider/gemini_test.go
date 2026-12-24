package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func geminiSuccess() []byte {
	return []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"inspect","args":{"name":"pod"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}

`)
}

func TestGeminiEncode(t *testing.T) {
	q := wireRequest{
		Messages: []contract.Message{
			{Role: "system", Content: "follow rules"},
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "hello"},
			{Role: "user", Content: "inspect pod"},
		},
		MaxOutputTokens: 45,
		Tools:           []contract.ToolSchema{{Name: "inspect", Schema: json.RawMessage(`{"type":"object"}`)}},
	}
	b, err := encodeGemini(q)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{
        "systemInstruction":{"parts":[{"text":"follow rules"}]},
        "contents":[
            {"role":"user","parts":[{"text":"hi"}]},
            {"role":"model","parts":[{"text":"hello"}]},
            {"role":"user","parts":[{"text":"inspect pod"}]}
        ],
        "generationConfig":{"maxOutputTokens":45},
        "tools":[{"functionDeclarations":[{"name":"inspect","parametersJsonSchema":{"type":"object"}}]}]
    }`
	var got, expected any
	if json.Unmarshal(b, &got) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(got, expected) {
		t.Fatalf("encoded request: %s", b)
	}
	q.Tools = nil
	q.ResponseSchema = json.RawMessage(`{"type":"object"}`)
	b, err = encodeGemini(q)
	if err != nil || !bytes.Contains(b, []byte(`"responseMimeType":"application/json"`)) || !bytes.Contains(b, []byte(`"responseJsonSchema":{"type":"object"}`)) || bytes.Contains(b, []byte(`"tools"`)) {
		t.Fatalf("structured request: %s, %v", b, err)
	}
	q.Messages[1].Role = "admin"
	if _, err := encodeGemini(q); !errors.Is(err, errRejected) {
		t.Fatalf("unexpected role: %v", err)
	}
}

func TestGeminiStream(t *testing.T) {
	var deltas []contract.Delta
	emit := func(d contract.Delta) error { deltas = append(deltas, d); return nil }
	usage, err := streamGemini(bytes.NewReader(geminiSuccess()), emit)
	if err != nil || usage != (contract.Usage{InputKnown: true, InputTokens: 7, OutputKnown: true, OutputTokens: 3}) || len(deltas) != 3 ||
		deltas[0] != (contract.Delta{Kind: "text", Text: "ok"}) || deltas[1].Kind != "proposal" || deltas[2] != (contract.Delta{Kind: "finish", Text: "tool_calls"}) {
		t.Fatalf("tool response: %+v, %+v, %v", usage, deltas, err)
	}
	if p := deltas[1].Proposal; p == nil || p.ID == "" || p.Name != "inspect" || string(p.Arguments) != `{"name":"pod"}` {
		t.Fatalf("proposal: %+v", p)
	}
	deltas = nil
	const text = `data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"private"},{"text":"result"}]}}],"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":1}}

data: {"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":6,"cachedContentTokenCount":3,"toolUsePromptTokenCount":1,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":12}}

`
	usage, err = streamGemini(strings.NewReader(text), emit)
	if err != nil || usage != (contract.Usage{InputKnown: true, InputTokens: 7, OutputKnown: true, OutputTokens: 5}) ||
		!reflect.DeepEqual(deltas, []contract.Delta{{Kind: "text", Text: "result"}, {Kind: "finish", Text: "length"}}) {
		t.Fatalf("text response: %+v, %+v, %v", usage, deltas, err)
	}
	deltas = nil
	usage, err = streamGemini(strings.NewReader("data: "+`{"candidates":[{"finishReason":"STOP"}]}`+"\n\n"), emit)
	if err != nil || usage != (contract.Usage{}) || !reflect.DeepEqual(deltas, []contract.Delta{{Kind: "finish", Text: "stop"}}) {
		t.Fatalf("empty success: %+v, %+v, %v", usage, deltas, err)
	}
	deltas = nil
	const trailing = `data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"abc","name":"inspect","args":{}},"thoughtSignature":"opaque"}]},"finishReason":"STOP"}]}

data: {"usageMetadata":{"promptTokenCount":0}}

`
	usage, err = streamGemini(strings.NewReader(trailing), emit)
	if err != nil || usage != (contract.Usage{InputKnown: true}) || len(deltas) != 2 || deltas[0].Proposal == nil || deltas[0].Proposal.ID != "abc" || deltas[1] != (contract.Delta{Kind: "finish", Text: "tool_calls"}) {
		t.Fatalf("trailing usage: %+v, %+v, %v", usage, deltas, err)
	}
}

func TestGeminiCumulativeUsage(t *testing.T) {
	const first = `data: {"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":`
	const stop = `data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":`
	const frameEnd = "}\n\n"
	const usage = `data: {"usageMetadata":`
	for name, events := range map[string]string{
		"output":           first + `{"candidatesTokenCount":12}` + frameEnd + stop + `{"candidatesTokenCount":1}` + frameEnd,
		"input":            first + `{"promptTokenCount":8}` + frameEnd + stop + `{"promptTokenCount":7}` + frameEnd,
		"thoughts":         first + `{"thoughtsTokenCount":8}` + frameEnd + stop + `{"candidatesTokenCount":1}` + frameEnd,
		"tool input":       first + `{"toolUsePromptTokenCount":8}` + frameEnd + stop + `{"promptTokenCount":1}` + frameEnd,
		"hidden by growth": first + `{"thoughtsTokenCount":5,"candidatesTokenCount":1}` + frameEnd + stop + `{"thoughtsTokenCount":4,"candidatesTokenCount":3}` + frameEnd,
		"total":            first + `{"totalTokenCount":15}` + frameEnd + stop + `{"promptTokenCount":7,"candidatesTokenCount":3}` + frameEnd,
		"intermediate":     usage + `{"candidatesTokenCount":5}` + frameEnd + usage + `{"candidatesTokenCount":3}` + frameEnd + stop + `{"candidatesTokenCount":6}` + frameEnd,
		"trailing":         first + `{"candidatesTokenCount":5}` + frameEnd + stop + `{}` + frameEnd + usage + `{"candidatesTokenCount":4}` + frameEnd,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := streamGemini(strings.NewReader(events), func(d contract.Delta) error {
				if d.Kind == "finish" {
					t.Error("unexpected successful finish")
				}
				return nil
			})
			if !errors.Is(err, errProvider) {
				t.Fatalf("got %v", err)
			}
		})
	}
	events := first + `{"promptTokenCount":7,"candidatesTokenCount":12,"thoughtsTokenCount":4}` + frameEnd + stop + `{"promptTokenCount":7}` + frameEnd
	u, err := streamGemini(strings.NewReader(events), func(contract.Delta) error { return nil })
	if err != nil || u != (contract.Usage{InputKnown: true, InputTokens: 7}) {
		t.Fatalf("missing final output: %+v, %v", u, err)
	}
}

func TestGeminiRejected(t *testing.T) {
	const stop = `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`
	for name, event := range map[string]string{
		"contradictory trailer": stop + "\n\ndata: " + `{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`,
		"contradictory total":   `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":7}}`,
		"blank id":              `{"candidates":[{"content":{"parts":[{"functionCall":{"id":" ","name":"inspect","args":{}}}]},"finishReason":"STOP"}]}`,
		"blocked prompt":        `{"promptFeedback":{"blockReason":"SAFETY"}}`,
		"blocked candidate":     `{"candidates":[{"finishReason":"SAFETY","content":{"parts":[{"text":"blocked"}]}}]}`,
		"safety rating":         `{"candidates":[{"finishReason":"STOP","safetyRatings":[{"blocked":true}]}]}`,
		"malformed":             `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
		"unfinished":            `{"candidates":[{"content":{"parts":[{"text":"result"}]}}]}`,
		"ambiguous":             `{"candidates":[{"finishReason":"STOP"},{"finishReason":"STOP"}]}`,
		"wrong index":           `{"candidates":[{"index":1,"finishReason":"STOP"}]}`,
		"error":                 `{"error":{"code":429},"candidates":[{"finishReason":"STOP"}]}`,
		"partial":               `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"inspect","args":{},"willContinue":true}}]},"finishReason":"STOP"}]}`,
		"fragment":              `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"inspect","partialArgs":[{}],"args":{}}}]},"finishReason":"STOP"}]}`,
		"bad args":              `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"inspect","args":[]}}]},"finishReason":"STOP"}]}`,
		"truncated call":        `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"inspect","args":{}}}]},"finishReason":"MAX_TOKENS"}]}`,
		"negative":              `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":-1}}`,
		"overflow":              `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":9223372036854775807,"thoughtsTokenCount":1}}`,
		"duplicate terminal":    `{"candidates":[{"finishReason":"STOP"}]}` + "\n\ndata: " + `{"candidates":[{"finishReason":"STOP"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := streamGemini(strings.NewReader("data: "+event+"\n\n"), func(d contract.Delta) error {
				if d.Kind != "text" || d.Text == "blocked" {
					t.Errorf("unexpected delta: %+v", d)
				}
				return nil
			})
			if !errors.Is(err, errProvider) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

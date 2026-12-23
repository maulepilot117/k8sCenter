package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Frame with the AWS encoder so tests exercise both CRCs and binary headers.
func bedrockFrame(kind, name, payload string) []byte {
	m := eventstream.Message{Payload: []byte(payload)}
	m.Headers.Set(":message-type", eventstream.StringValue(kind))
	m.Headers.Set(":content-type", eventstream.StringValue("application/json"))
	header := map[string]string{"event": ":event-type", "exception": ":exception-type", "error": ":error-code"}[kind]
	m.Headers.Set(header, eventstream.StringValue(name))
	var b bytes.Buffer
	if err := eventstream.NewEncoder().Encode(&b, m); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func bedrockEvent(name, payload string) []byte {
	return bedrockFrame("event", name, payload)
}

func bedrockSuccess() []byte {
	return bytes.Join([][]byte{
		bedrockEvent("messageStart", `{"role":"assistant"}`),
		bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"o"}}`),
		bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"k"}}`),
		bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`),
		bedrockEvent("contentBlockStart", `{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"call_1","name":"inspect"}}}`),
		bedrockEvent("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"name\":"}}}`),
		bedrockEvent("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"\"pod\"}"}}}`),
		bedrockEvent("contentBlockStop", `{"contentBlockIndex":1}`),
		bedrockEvent("messageStop", `{"stopReason":"tool_use"}`),
		bedrockEvent("metadata", `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10},"metrics":{"latencyMs":23}}`),
	}, nil)
}

func TestBedrockEncode(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	q := wireRequest{
		Model: "pinned-in-url", MaxOutputTokens: 17,
		Messages: []contract.Message{{Role: "system", Content: "guide"}, {Role: "user", Content: "question"}, {Role: "assistant", Content: "answer"}, {Role: "user", Content: "next"}},
		Tools:    []contract.ToolSchema{{Name: "inspect", Schema: schema}}, ResponseSchema: schema,
	}
	b, err := encodeBedrock(q)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`"system":[{"text":"guide"}]`, `"role":"assistant"`, `"content":[{"text":"question"}]`,
		`"inferenceConfig":{"maxTokens":17}`, `"toolConfig":{"tools":[{"toolSpec":`,
		`"inputSchema":{"json":` + string(schema), `"name":"inspect"`, `"type":"json_schema"`,
		`"structure":{"jsonSchema":`, `"schema":"{\"type\":\"object\"`,
	} {
		if !bytes.Contains(b, []byte(part)) {
			t.Fatalf("missing %q in %s", part, b)
		}
	}
	if bytes.Contains(b, []byte(q.Model)) || bytes.Contains(b, []byte(`"role":"system"`)) {
		t.Fatalf("wrong envelope: %s", b)
	}
	q.Tools, q.ResponseSchema = nil, nil
	b, err = encodeBedrock(q)
	if err != nil || bytes.Contains(b, []byte("toolConfig")) || bytes.Contains(b, []byte("outputConfig")) {
		t.Fatalf("plain: %s %v", b, err)
	}
	q.Messages[0].Role = "unknown"
	if _, err := encodeBedrock(q); err == nil {
		t.Fatal("allowed unsupported role")
	}
}

func TestBedrockStream(t *testing.T) {
	var ds []contract.Delta
	u, err := streamBedrock(iotest.OneByteReader(bytes.NewReader(bedrockSuccess())), func(d contract.Delta) error { ds = append(ds, d); return nil })
	if err != nil || !u.InputKnown || !u.OutputKnown || u.InputTokens != 7 || u.OutputTokens != 3 {
		t.Fatalf("usage: %+v %v", u, err)
	}
	if len(ds) != 4 || ds[0].Text+ds[1].Text != "ok" || ds[2].Kind != "proposal" || ds[2].Proposal == nil || ds[3].Kind != "finish" || ds[3].Text != "tool_calls" {
		t.Fatalf("deltas: %+v", ds)
	}
	if p := ds[2].Proposal; p.ID != "call_1" || p.Name != "inspect" || string(p.Arguments) != `{"name":"pod"}` {
		t.Fatalf("proposal: %+v", p)
	}
	for reason, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length"} {
		b := bytes.Join([][]byte{
			bedrockEvent("messageStart", `{"role":"assistant"}`),
			bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"ok"}}`),
			bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`),
			bedrockEvent("messageStop", `{"stopReason":"`+reason+`"}`),
			bedrockEvent("metadata", `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}`),
		}, nil)
		var finish string
		_, err := streamBedrock(bytes.NewReader(b), func(d contract.Delta) error {
			if d.Kind == "finish" {
				finish += d.Text
			}
			return nil
		})
		if err != nil || finish != want {
			t.Fatalf("%s: %s %v", reason, finish, err)
		}
	}
}

func TestBedrockFailures(t *testing.T) {
	start := bedrockEvent("messageStart", `{"role":"assistant"}`)
	tool := append(start, bedrockEvent("contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"abc","name":"inspect"}}}`)...)
	badCRC := bedrockSuccess()
	badCRC[len(badCRC)-1] ^= 1
	good := bedrockSuccess()
	replace := func(name, old, updated string) []byte {
		before := bedrockEvent(name, old)
		if !bytes.Contains(good, before) {
			t.Fatalf("missing %s fixture frame", name)
		}
		return bytes.Replace(good, before, bedrockEvent(name, updated), 1)
	}
	m, err := eventstream.NewDecoder().Decode(bytes.NewReader(start), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Headers = append(eventstream.Headers{{Name: ":message-type", Value: eventstream.StringValue("exception")}}, m.Headers...)
	var duplicate bytes.Buffer
	if err := eventstream.NewEncoder().Encode(&duplicate, m); err != nil {
		t.Fatal(err)
	}
	duplicate.Write(good[len(start):])
	const usage = `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10},"metrics":{"latencyMs":23}}`
	for _, tc := range []struct {
		name string
		b    []byte
		want error
	}{
		{"throttle", bedrockFrame("exception", "throttlingException", `{"message":"private"}`), ErrRateLimited},
		{"denied", bedrockFrame("error", "AccessDeniedException", "private"), ErrAuthentication},
		{"exception", bedrockFrame("exception", "modelStreamErrorException", `{"message":"private"}`), errProvider},
		{"crc", badCRC, errProvider},
		{"truncated", good[:len(good)-1], errProvider},
		{"trailing", append(good, 0), errProvider},
		{"bad lengths", []byte{0, 0, 0, 16, 0, 0, 1, 0, 0, 0, 0, 0}, errProvider},
		{"oversize", []byte{255, 255, 255, 255, 0, 0, 0, 0, 0, 0, 0, 0}, errProvider},
		{"duplicate frame header", duplicate.Bytes(), errProvider},
		{"duplicate role", replace("messageStart", `{"role":"assistant"}`, `{"role":"user","role":"assistant"}`), errProvider},
		{"blocked", replace("messageStop", `{"stopReason":"tool_use"}`, `{"stopReason":"guardrail_intervened"}`), errProvider},
		{"missing usage", replace("metadata", usage, `{}`), errProvider},
		{"wrong total", replace("metadata", usage, `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":11}}`), errProvider},
		{"partial", tool, errProvider},
		{"wrong block", append(tool, bedrockEvent("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"toolUse":{"input":"{}"}}}`)...), errProvider},
		{"not object", bytes.Join([][]byte{tool, bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"[]"}}}`), bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`)}, nil), errProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := streamBedrock(bytes.NewReader(tc.b), func(d contract.Delta) error {
				if d.Kind == "finish" || d.Kind == "proposal" && tc.name == "not object" {
					t.Fatalf("unexpected delta %+v", d)
				}
				return nil
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

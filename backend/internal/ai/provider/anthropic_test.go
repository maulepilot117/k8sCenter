package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func anthropicSuccess() []byte {
	return []byte(`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"inspect","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"name\":"}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"pod\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`)
}

func TestAnthropicMessages(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	q := wireRequest{Model: "bound", Messages: []contract.Message{{Role: "system", Content: "guide"}, {Role: "user", Content: "ask"}}, MaxOutputTokens: 17, Tools: []contract.ToolSchema{{Name: "inspect", Schema: schema}}, ResponseSchema: schema}
	b, err := encodeAnthropic(q)
	var req struct {
		Model, System string
		Messages      []contract.Message
		Stream        bool
		Max           int `json:"max_tokens"`
		Tools         []struct {
			Name   string
			Schema json.RawMessage `json:"input_schema"`
		}
		Output struct {
			Format struct {
				Type   string
				Schema json.RawMessage
			}
		} `json:"output_config"`
	}
	if err != nil || json.Unmarshal(b, &req) != nil || req.Model != "bound" || !req.Stream || req.Max != 17 || req.System != "guide" || len(req.Messages) != 1 || req.Messages[0] != q.Messages[1] ||
		len(req.Tools) != 1 || req.Tools[0].Name != "inspect" || string(req.Tools[0].Schema) != string(schema) ||
		req.Output.Format.Type != "json_schema" || string(req.Output.Format.Schema) != string(schema) {
		t.Fatalf("wrong Messages request %s (%v)", b, err)
	}
	valid := string(anthropicSuccess())
	var got []contract.Delta
	u, err := streamAnthropic(strings.NewReader(valid), func(d contract.Delta) error { got = append(got, d); return nil })
	if err != nil || u != (contract.Usage{InputTokens: 7, InputKnown: true, OutputTokens: 3, OutputKnown: true}) || len(got) != 3 ||
		got[0].Text != "ok" || got[1].Proposal == nil || got[1].Proposal.ID != "call_1" || string(got[1].Proposal.Arguments) != `{"name":"pod"}` || got[2].Kind != "finish" || got[2].Text != "tool_calls" {
		t.Fatalf("got %+v %+v %v", got, u, err)
	}
	cached := strings.Replace(valid, `"input_tokens":7`, `"input_tokens":7,"cache_creation_input_tokens":2,"cache_read_input_tokens":3`, 1)
	for name, bad := range map[string]string{
		"decreasing output": strings.NewReplacer(`"output_tokens":1`, `"output_tokens":12`, `"output_tokens":3`, `"output_tokens":1`).Replace(valid),
		"decreasing input":  strings.Replace(valid, `"output_tokens":3`, `"input_tokens":6,"output_tokens":3`, 1),
		"decreasing read":   strings.Replace(cached, `"output_tokens":3`, `"cache_read_input_tokens":2,"output_tokens":3`, 1),
		"decreasing write":  strings.Replace(cached, `"output_tokens":3`, `"cache_creation_input_tokens":1,"output_tokens":3`, 1),
		"overflow":          strings.Replace(cached, `"output_tokens":3`, `"cache_read_input_tokens":9223372036854775807,"output_tokens":3`, 1),
		"truncated":         strings.Split(valid, "event: message_stop")[0],
		"refusal":           strings.Replace(valid, `"stop_reason":"tool_use"`, `"stop_reason":"refusal"`, 1),
		"truncated call":    strings.Replace(valid, `"stop_reason":"tool_use"`, `"stop_reason":"max_tokens"`, 1),
		"missing index":     strings.Replace(valid, `"index":0,`, "", 1),
		"duplicate start":   strings.Replace(valid, `"index":1`, `"index":0`, 1),
		"wrong type":        strings.Replace(valid, "input_json_delta", "text_delta", 1),
		"bad arguments":     strings.Replace(valid, `\"pod\"}`, `\"pod\"`, 1),
		"non-object":        strings.NewReplacer(`{\"name\":`, "[", `\"pod\"}`, "]").Replace(valid),
		"unclosed":          strings.Replace(valid, `"type":"content_block_stop","index":1`, `"type":"ping"`, 1),
		"duplicate stop":    strings.Replace(valid, `"type":"content_block_stop","index":1`, `"type":"content_block_stop","index":0`, 1),
		"negative":          strings.Replace(valid, `"input_tokens":7`, `"input_tokens":-1`, 1),
		"error":             valid + "data: {\"type\":\"error\"}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := streamAnthropic(strings.NewReader(bad), func(d contract.Delta) error {
				if d.Kind == "finish" || d.Kind == "proposal" {
					t.Fatalf("premature %s", d.Kind)
				}
				return nil
			})
			if err != errProvider {
				t.Fatalf("bad stream: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		stream string
		want   int64
	}{
		{strings.Replace(valid, `"output_tokens":3`, `"input_tokens":8,"cache_read_input_tokens":3,"output_tokens":3`, 1), 11},
		{strings.Replace(cached, `"output_tokens":3`, `"cache_creation_input_tokens":5,"output_tokens":3`, 1), 15},
	} {
		u, err = streamAnthropic(strings.NewReader(tc.stream), func(contract.Delta) error { return nil })
		if err != nil || !u.InputKnown || u.InputTokens != tc.want {
			t.Errorf("cumulative input %+v %v, want %d tokens", u, err, tc.want)
		}
	}
	u, err = streamAnthropic(strings.NewReader(cached), func(contract.Delta) error { return nil })
	if err != nil || !u.InputKnown || u.InputTokens != 12 {
		t.Fatalf("cached tokens %+v %v", u, err)
	}
	multi := strings.Replace(valid, "event: message_delta", "data: {\"type\":\"message_delta\",\"delta\":{},\"usage\":{\"output_tokens\":2}}\n\nevent: message_delta", 1)
	u, err = streamAnthropic(strings.NewReader(multi), func(contract.Delta) error { return nil })
	if err != nil || !u.OutputKnown || u.OutputTokens != 3 {
		t.Fatalf("cumulative usage %+v %v", u, err)
	}
}

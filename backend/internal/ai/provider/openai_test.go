package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func openAISuccess() []byte {
	return []byte(`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}

data: {"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"o"}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"k"}

data: {"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"ok"}

data: {"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"ok"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}

data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"inspect","arguments":""}}

data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"name\":"}

data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"\"pod\"}"}

data: {"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"name":"inspect","arguments":"{\"name\":\"pod\"}"}

data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"inspect","arguments":"{\"name\":\"pod\"}","status":"completed"}}

data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"inspect","arguments":"{\"name\":\"pod\"}","status":"completed"}],"usage":{"input_tokens":7,"output_tokens":3}}}

`)
}

func TestOpenAIResponses(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
	q := wireRequest{Model: "bound", Messages: []contract.Message{{Role: "system", Content: "guide"}, {Role: "user", Content: "ask"}}, MaxOutputTokens: 17, Tools: []contract.ToolSchema{{Name: "inspect", Schema: schema}}, ResponseSchema: schema}
	b, err := encodeOpenAI(q)
	var req struct {
		Model  string
		Input  []contract.Message
		Stream bool
		Store  *bool
		Max    int `json:"max_output_tokens"`
		Tools  []struct {
			Type, Name string
			Parameters json.RawMessage
		}
		Text struct {
			Format struct {
				Type, Name string
				Strict     bool
				Schema     json.RawMessage
			}
		}
	}
	if err != nil || json.Unmarshal(b, &req) != nil || req.Model != "bound" || !req.Stream || req.Store == nil || *req.Store || req.Max != 17 || len(req.Input) != 2 || req.Input[0] != q.Messages[0] || req.Input[1] != q.Messages[1] ||
		len(req.Tools) != 1 || req.Tools[0].Type != "function" || req.Tools[0].Name != "inspect" || string(req.Tools[0].Parameters) != string(schema) ||
		req.Text.Format.Type != "json_schema" || req.Text.Format.Name == "" || !req.Text.Format.Strict || string(req.Text.Format.Schema) != string(schema) {
		t.Fatalf("wrong Responses request %s (%v)", b, err)
	}
	valid := string(openAISuccess())
	var got []contract.Delta
	u, err := streamOpenAI(strings.NewReader(valid), func(d contract.Delta) error { got = append(got, d); return nil })
	if err != nil || u != (contract.Usage{InputTokens: 7, InputKnown: true, OutputTokens: 3, OutputKnown: true}) || len(got) != 4 ||
		got[0].Text != "o" || got[1].Text != "k" || got[2].Proposal == nil || got[2].Proposal.ID != "call_1" || string(got[2].Proposal.Arguments) != `{"name":"pod"}` || got[3].Kind != "finish" || got[3].Text != "tool_calls" {
		t.Fatalf("got %+v %+v %v", got, u, err)
	}
	const capped = `"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`
	created, _, _ := strings.Cut(valid, `data: {"type":"response.output_item.added"`)
	empty := created + "data: {" + capped + `,"output":[],"usage":null}}` + "\n\n"
	text, _, _ := strings.Cut(valid, `data: {"type":"response.output_item.added","output_index":1`)
	partial := strings.Replace(text, `"status":"completed"`, `"status":"incomplete"`, 1) + "data: {" + capped +
		`,"output":[{"type":"message","id":"msg_1","status":"incomplete","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":7,"output_tokens":3}}}` + "\n\n"
	for _, tc := range []struct {
		name, stream, text string
		usage              contract.Usage
	}{
		{"empty at token limit", empty, "", contract.Usage{}},
		{"text at token limit", partial, "ok", contract.Usage{InputTokens: 7, InputKnown: true, OutputTokens: 3, OutputKnown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var streamed string
			var finishes int
			usage, err := streamOpenAI(strings.NewReader(tc.stream), func(d contract.Delta) error {
				switch {
				case d.Kind == "text" && finishes == 0:
					streamed += d.Text
				case d.Kind == "finish" && d.Text == "length":
					finishes++
				default:
					t.Fatalf("unexpected delta %+v", d)
				}
				return nil
			})
			if err != nil || usage != tc.usage || finishes != 1 || streamed != tc.text {
				t.Fatalf("got %q, %d finishes, %+v, %v", streamed, finishes, usage, err)
			}
		})
	}
	for name, bad := range map[string]string{
		"content filter":             strings.Replace(partial, "max_output_tokens", "content_filter", 1),
		"unspecified reason":         strings.Replace(empty, "max_output_tokens", "", 1),
		"tool at token limit":        strings.Replace(valid, `"type":"response.completed","response":{"id":"resp_1","status":"completed"`, capped, 1),
		"incomplete text on success": strings.Replace(valid, `"status":"completed"`, `"status":"incomplete"`, 1),
		"truncated":                  strings.Split(valid, `data: {"type":"response.completed"`)[0],
		"failed":                     strings.Replace(valid, "response.completed", "response.failed", 1),
		"incomplete":                 strings.Replace(valid, "response.completed", "response.incomplete", 1),
		"refusal":                    strings.Replace(valid, "response.output_text.delta", "response.refusal.delta", 1),
		"wrong item":                 strings.Replace(valid, `"item_id":"fc_1"`, `"item_id":"fc_2"`, 1),
		"wrong index":                strings.Replace(valid, `"output_index":1`, `"output_index":-1`, 1),
		"wrong arguments":            strings.Replace(valid, "pod", "node", 1),
		"non-object":                 strings.NewReplacer(`{\"name\":`, "[", `\"pod\"}`, "]").Replace(valid),
		"wrong call":                 strings.Replace(valid, "call_1", "call_2", 1),
		"missing argument end":       strings.Replace(valid, "function_call_arguments.done", "function_call_arguments.delta", 1),
		"negative":                   strings.Replace(valid, `"input_tokens":7`, `"input_tokens":-1`, 1),
		"duplicate terminal":         valid + valid,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := streamOpenAI(strings.NewReader(bad), func(d contract.Delta) error {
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
}

package provider

import (
	"bytes"
	"testing"
)

// Exercise the providers' text protocols independently of tool arguments.
// Each returns {"answer":"ok"} in two separate content deltas.
func structuredCloudResponse(t *testing.T, kind string) []byte {
	t.Helper()
	switch kind {
	case "openai", "azure-openai":
		return []byte(`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}

data: {"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"{\"answer\":"}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"\"ok\"}"}

data: {"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"{\"answer\":\"ok\"}"}

data: {"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"{\"answer\":\"ok\"}"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"answer\":\"ok\"}"}]}}

data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"answer\":\"ok\"}"}]}],"usage":{"input_tokens":7,"output_tokens":3}}}

`)
	case "anthropic":
		return []byte(`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":7,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"answer\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"\"ok\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`)
	case "gemini", "vertex-ai":
		return []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"{\"answer\":"}]}}]}

data: {"candidates":[{"content":{"role":"model","parts":[{"text":"\"ok\"}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}

`)
	case "bedrock":
		return bytes.Join([][]byte{
			bedrockEvent("messageStart", `{"role":"assistant"}`),
			bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"{\"answer\":"}}`),
			bedrockEvent("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"\"ok\"}"}}`),
			bedrockEvent("contentBlockStop", `{"contentBlockIndex":0}`),
			bedrockEvent("messageStop", `{"stopReason":"end_turn"}`),
			bedrockEvent("metadata", `{"usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}`),
		}, nil)
	default:
		t.Fatalf("missing structured response for %s", kind)
		return nil
	}
}

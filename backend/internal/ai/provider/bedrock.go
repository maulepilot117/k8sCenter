package provider

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// ConverseStream takes the model ID in the signed regional URL.
func encodeBedrock(q wireRequest) ([]byte, error) {
	type textBlock struct {
		Text string `json:"text"`
	}
	type message struct {
		Role    string      `json:"role"`
		Content []textBlock `json:"content"`
	}
	var system []textBlock
	var messages []message
	for _, m := range q.Messages {
		block := textBlock{m.Content}
		switch m.Role {
		case "system":
			system = append(system, block)
		case "user", "assistant":
			messages = append(messages, message{m.Role, []textBlock{block}})
		default:
			return nil, errRejected
		}
	}
	if len(messages) == 0 {
		return nil, errRejected
	}
	body := map[string]any{
		"messages":        messages,
		"inferenceConfig": map[string]int64{"maxTokens": q.MaxOutputTokens},
	}
	if len(system) > 0 {
		body["system"] = system
	}
	if len(q.Tools) > 0 {
		tools := make([]map[string]any, 0, len(q.Tools))
		for _, t := range q.Tools {
			if !jsonObject(t.Schema) {
				return nil, errRejected
			}
			tools = append(tools, map[string]any{"toolSpec": map[string]any{
				"name": t.Name, "inputSchema": map[string]json.RawMessage{"json": t.Schema},
			}})
		}
		body["toolConfig"] = map[string]any{"tools": tools}
	}
	if len(q.ResponseSchema) > 0 {
		if !jsonObject(q.ResponseSchema) {
			return nil, errRejected
		}
		// Unlike tool input schemas, output schemas are JSON-encoded strings.
		body["outputConfig"] = map[string]any{"textFormat": map[string]any{
			"type":      "json_schema",
			"structure": map[string]any{"jsonSchema": map[string]string{"name": "response", "schema": string(q.ResponseSchema)}},
		}}
	}
	return json.Marshal(body)
}

func bedrockStreamError(code eventstream.Value) error {
	name, _ := code.(eventstream.StringValue)
	switch strings.ToLower(string(name)) {
	case "throttlingexception":
		return ErrRateLimited
	case "accessdeniedexception", "unrecognizedclientexception", "expiredtokenexception", "invalidsignatureexception":
		return ErrAuthentication
	default:
		return errProvider
	}
}

// Check the unsigned lengths against the remaining response budget before
// letting the SDK decode a frame and verify its prelude and message CRCs.
func readBedrockFrame(r *bufio.Reader, decoder *eventstream.Decoder, left *uint32) (string, []byte, error) {
	prelude, err := r.Peek(8)
	if err != nil {
		return "", nil, errProvider
	}
	total, headers := binary.BigEndian.Uint32(prelude), binary.BigEndian.Uint32(prelude[4:])
	if total < 16 || total > *left || headers > total-16 || headers > 4096 {
		return "", nil, errProvider
	}
	*left -= total
	m, err := decoder.Decode(r, nil)
	if err != nil {
		return "", nil, errProvider
	}
	// The SDK collapses duplicate headers. A shorter encoding means the
	// frame was ambiguous, even if its checksums were valid.
	var encoded bytes.Buffer
	if eventstream.EncodeHeaders(&encoded, m.Headers) != nil || encoded.Len() != int(headers) {
		return "", nil, errProvider
	}
	switch m.Headers.Get(":message-type") {
	case eventstream.StringValue("exception"):
		return "", nil, bedrockStreamError(m.Headers.Get(":exception-type"))
	case eventstream.StringValue("error"):
		return "", nil, bedrockStreamError(m.Headers.Get(":error-code"))
	case eventstream.StringValue("event"):
		name, ok := m.Headers.Get(":event-type").(eventstream.StringValue)
		if ok && m.Headers.Get(":content-type") == eventstream.StringValue("application/json") && validEvent(m.Payload) {
			return string(name), m.Payload, nil
		}
	}
	return "", nil, errProvider
}

type bedrockPayload struct {
	Role              string
	ContentBlockIndex *int
	Start             struct {
		ToolUse struct{ ToolUseID, Name string }
	}
	Delta struct {
		Text    *string
		ToolUse *struct{ Input *string }
	}
	StopReason string
	Usage      struct{ InputTokens, OutputTokens, TotalTokens *int64 }
}

// ConverseStream groups events by block. Only tool blocks get an explicit
// start. The adapter holds proposals until the entire stream is accepted.
func streamBedrock(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	var zero contract.Usage
	in := bufio.NewReader(r)
	decoder := eventstream.NewDecoder()
	left := uint32(maxResponseBytes)
	var started, text, hasTools bool
	var index int
	var tool *contract.ToolProposal
	var finish string
	for {
		kind, b, err := readBedrockFrame(in, decoder, &left)
		if err != nil {
			return zero, err
		}
		var e bedrockPayload
		if json.Unmarshal(b, &e) != nil || !started && kind != "messageStart" || finish != "" && kind != "metadata" {
			return zero, errProvider
		}
		if strings.HasPrefix(kind, "contentBlock") && (e.ContentBlockIndex == nil || *e.ContentBlockIndex != index) {
			return zero, errProvider
		}
		switch kind {
		case "messageStart":
			if started || e.Role != "assistant" {
				return zero, errProvider
			}
			started = true
		case "contentBlockStart":
			t := e.Start.ToolUse
			if text || tool != nil || t.ToolUseID == "" || t.Name == "" {
				return zero, errProvider
			}
			tool = &contract.ToolProposal{ID: t.ToolUseID, Name: t.Name}
		case "contentBlockDelta":
			d := e.Delta
			switch {
			case tool != nil && d.Text == nil && d.ToolUse != nil && d.ToolUse.Input != nil:
				tool.Arguments = append(tool.Arguments, (*d.ToolUse.Input)...)
			case tool == nil && d.ToolUse == nil && d.Text != nil:
				text = true
				if err := emit(contract.Delta{Kind: "text", Text: *d.Text}); err != nil {
					return zero, err
				}
			default:
				return zero, errProvider
			}
		case "contentBlockStop":
			if tool != nil {
				if !jsonObject(tool.Arguments) {
					return zero, errProvider
				}
				if err := emit(contract.Delta{Kind: "proposal", Proposal: tool}); err != nil {
					return zero, err
				}
				tool = nil
				hasTools = true
			} else if !text {
				return zero, errProvider
			}
			text = false
			index++
		case "messageStop":
			if index == 0 || text || tool != nil || hasTools != (e.StopReason == "tool_use") {
				return zero, errProvider
			}
			switch e.StopReason {
			case "end_turn", "stop_sequence":
				finish = "stop"
			case "max_tokens":
				finish = "length"
			case "tool_use":
				finish = "tool_calls"
			default:
				return zero, errProvider
			}
		case "metadata":
			u := e.Usage
			if finish == "" || u.InputTokens == nil || u.OutputTokens == nil || u.TotalTokens == nil {
				return zero, errProvider
			}
			usage := contract.Usage{InputTokens: *u.InputTokens, OutputTokens: *u.OutputTokens, InputKnown: true, OutputKnown: true}
			if !usage.Valid() || usage.Tokens() != *u.TotalTokens {
				return zero, errProvider
			}
			if _, err := in.Peek(1); err != io.EOF {
				return zero, errProvider
			}
			if err := emit(contract.Delta{Kind: "finish", Text: finish}); err != nil {
				return zero, err
			}
			return usage, nil
		default:
			return zero, errProvider
		}
	}
}

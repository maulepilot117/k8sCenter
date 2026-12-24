package provider

import (
	"encoding/json"
	"io"
	"math"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func encodeAnthropic(q wireRequest) ([]byte, error) {
	var system []string
	for _, m := range q.Messages {
		if m.Role != "system" {
			break
		}
		system = append(system, m.Content)
	}
	messages := q.Messages[len(system):]
	if len(messages) == 0 {
		return nil, errRejected
	}
	for _, m := range messages {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, errRejected
		}
	}
	body := map[string]any{"model": q.Model, "messages": messages, "max_tokens": q.MaxOutputTokens, "stream": true}
	if len(system) > 0 {
		body["system"] = strings.Join(system, "\n\n")
	}
	if len(q.Tools) > 0 {
		tools := make([]map[string]any, 0, len(q.Tools))
		for _, tool := range q.Tools {
			tools = append(tools, map[string]any{"name": tool.Name, "input_schema": tool.Schema})
		}
		body["tools"] = tools
	}
	if len(q.ResponseSchema) > 0 {
		body["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": q.ResponseSchema}}
	}
	return json.Marshal(body)
}

type anthropicUsage struct {
	Input  *int64 `json:"input_tokens"`
	Read   *int64 `json:"cache_read_input_tokens"`
	Write  *int64 `json:"cache_creation_input_tokens"`
	Output *int64 `json:"output_tokens"`
}

type anthropicEvent struct {
	Type    string
	Index   *int
	Message struct {
		ID, Role string
		Usage    anthropicUsage
	}
	Block struct {
		Type, Name, ID, Text string
		Input                json.RawMessage
	} `json:"content_block"`
	Delta struct {
		Type    string
		Text    *string
		Partial *string `json:"partial_json"`
		Stop    string  `json:"stop_reason"`
	}
	Usage anthropicUsage
}

type anthropicBlock struct {
	proposal *contract.ToolProposal
	args     strings.Builder
	closed   bool
}

func streamAnthropic(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	blocks := map[int]*anthropicBlock{}
	ids := map[string]bool{}
	var started, finalizing, stopped bool
	var open int
	var finish string
	var usage contract.Usage
	// Each counter is cumulative. An omitted counter retains its last
	// value, including the provisional lower bound from message_start.
	var input, read, write, output int64
	update := func(previous *int64, next *int64) bool {
		if next == nil {
			return true
		}
		if *next < *previous {
			return false
		}
		*previous = *next
		return true
	}
	updateUsage := func(u anthropicUsage) error {
		if !update(&input, u.Input) || !update(&read, u.Read) ||
			!update(&write, u.Write) || !update(&output, u.Output) {
			return errProvider
		}
		usage.InputKnown = usage.InputKnown || u.Input != nil
		return nil
	}
	err := readSSE(r, func(data []byte) error {
		var e anthropicEvent
		if stopped || json.Unmarshal(data, &e) != nil {
			return errProvider
		}
		if e.Type == "ping" {
			return nil
		}
		if !started {
			if e.Type != "message_start" || e.Message.ID == "" || e.Message.Role != "assistant" {
				return errProvider
			}
			started = true
			return updateUsage(e.Message.Usage)
		}
		if e.Type == "message_stop" {
			if finish == "" {
				return errProvider
			}
			stopped = true
			return nil
		}
		if e.Type == "message_delta" {
			if open != 0 || finish != "" && e.Delta.Stop != "" {
				return errProvider
			}
			finalizing = true
			switch e.Delta.Stop {
			case "": // Usage-only updates can precede or follow the stop reason.
			case "end_turn", "stop_sequence":
				finish = "stop"
			case "tool_use":
				finish = "tool_calls"
			case "max_tokens", "model_context_window_exceeded":
				finish = "length"
			default:
				return errProvider
			}
			if finish != "" && (finish == "tool_calls") != (len(ids) > 0) {
				return errProvider
			}
			if e.Usage.Output != nil {
				usage.OutputTokens, usage.OutputKnown = *e.Usage.Output, true
			}
			return updateUsage(e.Usage)
		}
		if finalizing || e.Index == nil || *e.Index < 0 {
			return errProvider
		}
		block := blocks[*e.Index]
		switch e.Type {
		case "content_block_start":
			if block != nil {
				return errProvider
			}
			block = &anthropicBlock{}
			blocks[*e.Index] = block
			open++
			b := e.Block
			switch b.Type {
			case "text":
				if b.Text != "" {
					return emit(contract.Delta{Kind: "text", Text: b.Text})
				}
			case "tool_use":
				if b.Name == "" || b.ID == "" || ids[b.ID] || !jsonObject(b.Input) {
					return errProvider
				}
				ids[b.ID] = true
				block.proposal = &contract.ToolProposal{ID: b.ID, Name: b.Name, Arguments: b.Input}
			default:
				return errProvider
			}
		case "content_block_delta":
			if block == nil || block.closed {
				return errProvider
			}
			if block.proposal == nil {
				if e.Delta.Type != "text_delta" || e.Delta.Text == nil {
					return errProvider
				}
				return emit(contract.Delta{Kind: "text", Text: *e.Delta.Text})
			}
			if e.Delta.Type != "input_json_delta" || e.Delta.Partial == nil {
				return errProvider
			}
			block.args.WriteString(*e.Delta.Partial)
		case "content_block_stop":
			if block == nil || block.closed {
				return errProvider
			}
			block.closed = true
			open--
			if block.args.Len() > 0 {
				args := json.RawMessage(block.args.String())
				if !jsonObject(args) {
					return errProvider
				}
				block.proposal.Arguments = args
			}
		default:
			return errProvider
		}
		return nil
	})
	// Anthropic reports uncached input, cache reads and cache writes separately.
	if err != nil || !stopped || input > math.MaxInt64-read || input+read > math.MaxInt64-write {
		return contract.Usage{}, errProvider
	}
	usage.InputTokens = input + read + write
	if !usage.Valid() {
		return contract.Usage{}, errProvider
	}
	for i := 0; i < len(blocks); i++ {
		b := blocks[i]
		if b == nil {
			return contract.Usage{}, errProvider
		}
		if b.proposal != nil {
			if err := emit(contract.Delta{Kind: "proposal", Proposal: b.proposal}); err != nil {
				return contract.Usage{}, err
			}
		}
	}
	return usage, emit(contract.Delta{Kind: "finish", Text: finish})
}

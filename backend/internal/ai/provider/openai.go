package provider

import (
	"encoding/json"
	"io"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Both OpenAI and Azure use Responses, including its flat function tool
// definition. Disable provider-side storage for each independent attempt.
func encodeOpenAI(q wireRequest) ([]byte, error) {
	for _, m := range q.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			return nil, errRejected
		}
	}
	body := map[string]any{"model": q.Model, "input": q.Messages, "stream": true, "store": false, "max_output_tokens": q.MaxOutputTokens}
	if len(q.Tools) > 0 {
		tools := make([]map[string]any, 0, len(q.Tools))
		for _, tool := range q.Tools {
			tools = append(tools, map[string]any{"type": "function", "name": tool.Name, "parameters": tool.Schema, "strict": false})
		}
		body["tools"] = tools
	}
	if len(q.ResponseSchema) > 0 {
		body["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": "response", "strict": true, "schema": q.ResponseSchema}}
	}
	return json.Marshal(body)
}

type openAIItem struct {
	Type, ID, Name, Status, Arguments string
	CallID                            string `json:"call_id"`
	Content                           []struct{ Type, Text string }
}

type openAIEvent struct {
	Type, Arguments, Name string
	Delta                 *string
	Index                 *int   `json:"output_index"`
	ItemID                string `json:"item_id"`
	Item                  openAIItem
	Response              struct {
		ID, Status string
		Error      *json.RawMessage
		Incomplete *struct{ Reason string } `json:"incomplete_details"`
		Output     []openAIItem
		Usage      struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
		}
	}
}

// A completed argument sequence is still provisional until the output item
// and response both succeed. Bind fragments to item IDs, not tool call IDs.
func streamOpenAI(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	type output struct {
		item           openAIItem
		data           strings.Builder
		argsDone, done bool
	}
	items := map[int]*output{}
	ids := map[string]bool{}
	matches := func(o *output, item openAIItem) bool {
		if item.ID != o.item.ID || item.Type != o.item.Type || item.Status != "" && item.Status != "completed" && item.Status != "incomplete" {
			return false
		}
		switch item.Type {
		case "function_call":
			return o.argsDone && item.CallID == o.item.CallID && item.Name == o.item.Name && item.Arguments == o.data.String()
		case "message":
			var text strings.Builder
			for _, part := range item.Content {
				if part.Type != "output_text" {
					return false
				}
				text.WriteString(part.Text)
			}
			return text.String() == o.data.String()
		case "reasoning":
			return true
		}
		return false
	}
	var usage contract.Usage
	var responseID string
	finish := "stop"
	var complete, done bool
	err := readSSE(r, func(data []byte) error {
		if complete && !done && string(data) == "[DONE]" {
			done = true
			return nil
		}
		var e openAIEvent
		if complete || json.Unmarshal(data, &e) != nil {
			return errProvider
		}
		switch e.Type {
		case "response.created":
			if responseID != "" || e.Response.ID == "" || e.Response.Error != nil {
				return errProvider
			}
			responseID = e.Response.ID
			return nil
		case "response.in_progress", "response.queued":
			if e.Response.ID == "" || e.Response.ID != responseID || e.Response.Error != nil {
				return errProvider
			}
			return nil
		case "response.completed", "response.incomplete":
			resp := e.Response
			if responseID == "" || resp.ID != responseID || resp.Error != nil || resp.Output == nil || len(resp.Output) != len(items) {
				return errProvider
			}
			if e.Type == "response.incomplete" {
				if resp.Status != "incomplete" || resp.Incomplete == nil || resp.Incomplete.Reason != "max_output_tokens" {
					return errProvider
				}
				finish = "length"
			} else if resp.Status != "completed" || resp.Incomplete != nil {
				return errProvider
			}
			for i, item := range resp.Output {
				o := items[i]
				if o == nil || !matches(o, item) {
					return errProvider
				}
				// A token limit can end a message mid-item. Never expose a
				// function call from an incomplete response, even if closed.
				if finish == "length" {
					if item.Type == "function_call" {
						return errProvider
					}
				} else if !o.done || o.item.Status == "incomplete" || item.Status == "incomplete" {
					return errProvider
				}
			}
			if resp.Usage.Input != nil {
				usage.InputTokens, usage.InputKnown = *resp.Usage.Input, true
			}
			if resp.Usage.Output != nil {
				usage.OutputTokens, usage.OutputKnown = *resp.Usage.Output, true
			}
			complete = true
			return nil
		}
		if responseID == "" || e.Index == nil || *e.Index < 0 {
			return errProvider
		}
		o := items[*e.Index]
		if e.Type == "response.output_item.added" {
			item := e.Item
			if o != nil || item.ID == "" || ids[item.ID] {
				return errProvider
			}
			ids[item.ID] = true
			switch item.Type {
			case "function_call":
				if item.CallID == "" || item.Name == "" || item.Arguments != "" || ids[item.CallID] {
					return errProvider
				}
				ids[item.CallID] = true
			case "message", "reasoning":
			default:
				return errProvider
			}
			items[*e.Index] = &output{item: item}
			return nil
		}
		if o == nil || o.done {
			return errProvider
		}
		if e.Type == "response.output_item.done" {
			if !matches(o, e.Item) {
				return errProvider
			}
			o.done = true
			o.item.Status = e.Item.Status
			return nil
		}
		if e.ItemID != o.item.ID {
			return errProvider
		}
		switch e.Type {
		case "response.output_text.delta":
			if o.item.Type != "message" || e.Delta == nil {
				return errProvider
			}
			o.data.WriteString(*e.Delta)
			return emit(contract.Delta{Kind: "text", Text: *e.Delta})
		case "response.content_part.added", "response.content_part.done", "response.output_text.done":
			if o.item.Type != "message" {
				return errProvider
			}
		case "response.function_call_arguments.delta":
			if o.item.Type != "function_call" || o.argsDone || e.Delta == nil {
				return errProvider
			}
			o.data.WriteString(*e.Delta)
		case "response.function_call_arguments.done":
			if o.item.Type != "function_call" || o.argsDone || e.Name != "" && e.Name != o.item.Name || e.Arguments != o.data.String() || !jsonObject([]byte(e.Arguments)) {
				return errProvider
			}
			o.argsDone = true
		default:
			return errProvider
		}
		return nil
	})
	if err != nil || !complete || !usage.Valid() {
		return contract.Usage{}, errProvider
	}
	for i := 0; i < len(items); i++ {
		o := items[i]
		if o.argsDone {
			finish = "tool_calls"
			proposal := &contract.ToolProposal{ID: o.item.CallID, Name: o.item.Name, Arguments: json.RawMessage(o.data.String())}
			if err := emit(contract.Delta{Kind: "proposal", Proposal: proposal}); err != nil {
				return contract.Usage{}, err
			}
		}
	}
	return usage, emit(contract.Delta{Kind: "finish", Text: finish})
}

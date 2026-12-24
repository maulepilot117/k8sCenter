package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const maxCompatibleTools = 128

// Chat Completions uses nested function definitions and the common max_tokens
// cap on compatible servers. Only advertise features authorized by the adapter.
func encodeCompatible(q wireRequest) ([]byte, error) {
	if len(q.Tools) > maxCompatibleTools {
		return nil, errRejected
	}
	for _, m := range q.Messages {
		switch m.Role {
		case "system", "user", "assistant":
		default:
			return nil, errRejected
		}
	}
	body := map[string]any{
		"model": q.Model, "messages": q.Messages, "max_tokens": q.MaxOutputTokens,
		"stream": true, "stream_options": map[string]bool{"include_usage": true},
	}
	if len(q.Tools) > 0 {
		tools := make([]map[string]any, 0, len(q.Tools))
		for _, t := range q.Tools {
			if !jsonObject(t.Schema) {
				return nil, errRejected
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "parameters": t.Schema}})
		}
		body["tools"] = tools
	}
	if len(q.ResponseSchema) > 0 {
		body["response_format"] = map[string]any{
			"type": "json_schema", "json_schema": map[string]any{"name": "response", "strict": true, "schema": q.ResponseSchema},
		}
	}
	return json.Marshal(body)
}

type compatibleFragment struct {
	Index    *int
	ID, Type string
	Function *struct{ Name, Arguments string }
}

// An index may reappear across chunks, but it must stay bound to the same
// call. Subsequent fragments normally omit the ID, type and function name.
func appendCompatibleCall(calls map[int]*contract.ToolProposal, ids map[string]bool, f compatibleFragment) error {
	if f.Index == nil || *f.Index < 0 || *f.Index >= maxCompatibleTools || f.Function == nil {
		return errProvider
	}
	call := calls[*f.Index]
	if call == nil {
		if f.ID == "" || ids[f.ID] || f.Type != "function" || f.Function.Name == "" {
			return errProvider
		}
		call = &contract.ToolProposal{ID: f.ID, Name: f.Function.Name}
		calls[*f.Index] = call
		ids[f.ID] = true
	} else if (f.ID != "" && f.ID != call.ID) || (f.Type != "" && f.Type != "function") ||
		(f.Function.Name != "" && f.Function.Name != call.Name) {
		return errProvider
	}
	if len(f.Function.Arguments) > maxResponseBytes-len(call.Arguments) {
		return errProvider
	}
	call.Arguments = append(call.Arguments, f.Function.Arguments...)
	return nil
}

type compatibleChunk struct {
	ID              string
	Model, Provider json.RawMessage
	Error           *struct{ Code int }
	Choices         []struct {
		Index  *int
		Finish string `json:"finish_reason"`
		Error  *json.RawMessage
		Delta  *struct {
			Role, Content string
			Refusal       *string
			Legacy        *json.RawMessage     `json:"function_call"`
			Calls         []compatibleFragment `json:"tool_calls"`
		}
	}
	Usage *struct {
		Input  *int64 `json:"prompt_tokens"`
		Output *int64 `json:"completion_tokens"`
		Total  *int64 `json:"total_tokens"`
	}
}

// Require attribution before accepting any OpenRouter content. Metadata
// may be omitted on later chunks, but must never contradict the approval.
func (c compatibleChunk) matchesRoute(p ai.GatewayPolicy, first bool) bool {
	if c.Model != nil || first && (p.Kind == "openrouter" || p.ResponseModel != "") {
		expected := p.Model
		if p.ResponseModel != "" {
			expected = p.ResponseModel
		}
		var model string
		if json.Unmarshal(c.Model, &model) != nil || model == "" || model != expected {
			return false
		}
	}
	if p.Kind == "openrouter" && (first || c.Provider != nil) {
		var provider string
		if json.Unmarshal(c.Provider, &provider) != nil || provider == "" {
			return false
		}
		if p.ResponseProvider != "" {
			return provider == p.ResponseProvider
		}
		return strings.EqualFold(provider, p.Upstream)
	}
	return true
}

// Hold proposals until every index has a complete JSON object and the
// accounting frame (if present), [DONE] and EOF have all been validated.
func streamCompatible(policy ai.GatewayPolicy, r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	calls := map[int]*contract.ToolProposal{}
	ids := map[string]bool{}
	var usage contract.Usage
	var id, finish string
	var accounted, done bool
	err := readSSE(r, func(raw []byte) error {
		if done {
			return errProvider
		}
		if bytes.Equal(raw, []byte("[DONE]")) {
			done = true
			return nil
		}
		var c compatibleChunk
		if json.Unmarshal(raw, &c) != nil {
			return errProvider
		}
		if c.Error != nil {
			return gatewayError(c.Error.Code)
		}
		if c.ID == "" || (id != "" && c.ID != id) || c.Choices == nil || len(c.Choices) > 1 || accounted || !c.matchesRoute(policy, id == "") {
			return errProvider
		}
		id = c.ID
		if len(c.Choices) == 0 {
			if c.Usage == nil || finish == "" {
				return errProvider
			}
		} else {
			choice := c.Choices[0]
			d := choice.Delta
			if choice.Index == nil || *choice.Index != 0 || choice.Error != nil || d == nil ||
				(d.Role != "" && d.Role != "assistant") || d.Refusal != nil || d.Legacy != nil || len(d.Calls) > maxCompatibleTools {
				return errProvider
			}
			// OpenRouter repeats the finish reason on its content-free usage chunk.
			if finish != "" && (c.Usage == nil || choice.Finish != finish || d.Content != "" || len(d.Calls) != 0) {
				return errProvider
			}
			switch choice.Finish {
			case "", "stop", "length", "tool_calls":
				finish = choice.Finish
			default:
				return errProvider
			}
			for _, f := range d.Calls {
				if err := appendCompatibleCall(calls, ids, f); err != nil {
					return err
				}
			}
			if d.Content != "" {
				if err := emit(contract.Delta{Kind: "text", Text: d.Content}); err != nil {
					return err
				}
			}
		}
		if u := c.Usage; u != nil {
			if finish == "" {
				return errProvider
			}
			accounted = true
			if u.Input != nil {
				usage.InputTokens, usage.InputKnown = *u.Input, true
			}
			if u.Output != nil {
				usage.OutputTokens, usage.OutputKnown = *u.Output, true
			}
			if !usage.Valid() {
				return errProvider
			}
			// A reported total must be fully accounted for before the adapter
			// checks the independent input and output reservations.
			if u.Total != nil && (!usage.InputKnown || !usage.OutputKnown || *u.Total != usage.Tokens()) {
				return errProvider
			}
		}
		return nil
	})
	if err != nil {
		return contract.Usage{}, err
	}
	if !done || finish == "" || (len(calls) > 0) != (finish == "tool_calls") {
		return contract.Usage{}, errProvider
	}
	for i := range len(calls) {
		if calls[i] == nil || !jsonObject(calls[i].Arguments) {
			return contract.Usage{}, errProvider
		}
	}
	for i := range len(calls) {
		if err := emit(contract.Delta{Kind: "proposal", Proposal: calls[i]}); err != nil {
			return contract.Usage{}, err
		}
	}
	return usage, emit(contract.Delta{Kind: "finish", Text: finish})
}

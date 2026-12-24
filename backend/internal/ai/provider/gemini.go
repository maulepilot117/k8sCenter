package provider

import (
	"encoding/json"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Gemini and Vertex both take the model in the streamGenerateContent path.
func encodeGemini(q wireRequest) ([]byte, error) {
	type geminiText struct {
		Text string `json:"text"`
	}
	type geminiContent struct {
		Role  string       `json:"role,omitempty"`
		Parts []geminiText `json:"parts"`
	}
	var system geminiContent
	contents := make([]geminiContent, 0, len(q.Messages))
	for _, m := range q.Messages {
		part := geminiText{Text: m.Content}
		role := m.Role
		switch role {
		case "system":
			if len(contents) > 0 {
				return nil, errRejected
			}
			system.Parts = append(system.Parts, part)
			continue
		case "assistant":
			role = "model"
		case "user":
		default:
			return nil, errRejected
		}
		contents = append(contents, geminiContent{Role: role, Parts: []geminiText{part}})
	}
	if len(contents) == 0 {
		return nil, errRejected
	}
	config := map[string]any{"maxOutputTokens": q.MaxOutputTokens}
	body := map[string]any{"contents": contents, "generationConfig": config}
	if len(system.Parts) > 0 {
		body["systemInstruction"] = system
	}
	if len(q.ResponseSchema) > 0 {
		if !jsonObject(q.ResponseSchema) {
			return nil, errRejected
		}
		config["responseMimeType"] = "application/json"
		config["responseJsonSchema"] = q.ResponseSchema
	}
	if len(q.Tools) > 0 {
		declarations := make([]map[string]any, 0, len(q.Tools))
		for _, tool := range q.Tools {
			if !jsonObject(tool.Schema) {
				return nil, errRejected
			}
			declarations = append(declarations, map[string]any{"name": tool.Name, "parametersJsonSchema": tool.Schema})
		}
		body["tools"] = []map[string]any{{"functionDeclarations": declarations}}
	}
	return json.Marshal(body)
}

type geminiPart struct {
	Text             *string
	Thought          bool
	ThoughtSignature string
	FunctionCall     *struct {
		ID, Name     string
		Args         json.RawMessage
		PartialArgs  json.RawMessage
		WillContinue bool
	}
}

type geminiSafety struct {
	SafetyRatings []struct{ Blocked bool }
}

type geminiChunk struct {
	Error          json.RawMessage
	PromptFeedback struct {
		BlockReason string
		geminiSafety
	}
	Candidates []struct {
		Index        int
		FinishReason string
		geminiSafety
		Content struct {
			Role  string
			Parts []geminiPart
		}
	}
	UsageMetadata *struct {
		PromptTokenCount, CandidatesTokenCount      *int32
		ToolUsePromptTokenCount, ThoughtsTokenCount *int32
		TotalTokenCount                             *int32
	}
}

// Nonterminal measurements bound subsequent counts but cannot settle usage.
type geminiCounts struct {
	prompt, tool, candidates, thoughts, total int32
}

func geminiUsage(c geminiChunk, floor *geminiCounts) (contract.Usage, error) {
	var u contract.Usage
	m := c.UsageMetadata
	if m == nil {
		return u, nil
	}
	advance := func(previous *int32, next *int32) bool {
		if next == nil {
			return true
		}
		if *next < *previous {
			return false
		}
		*previous = *next
		return true
	}
	if !advance(&floor.prompt, m.PromptTokenCount) || !advance(&floor.tool, m.ToolUsePromptTokenCount) ||
		!advance(&floor.candidates, m.CandidatesTokenCount) || !advance(&floor.thoughts, m.ThoughtsTokenCount) ||
		!advance(&floor.total, m.TotalTokenCount) {
		return u, errProvider
	}
	// Prompt already includes cached tokens. Widen the API's int32 counters
	// before summing, and preserve unknown directions if fields are absent.
	input := int64(floor.prompt) + int64(floor.tool)
	output := int64(floor.candidates) + int64(floor.thoughts)
	if m.PromptTokenCount != nil {
		if m.ToolUsePromptTokenCount == nil && floor.tool > 0 {
			return u, errProvider
		}
		u.InputKnown = true
		u.InputTokens = input
	}
	if m.CandidatesTokenCount != nil {
		if m.ThoughtsTokenCount == nil && floor.thoughts > 0 {
			return u, errProvider
		}
		u.OutputKnown = true
		u.OutputTokens = output
	}
	if m.TotalTokenCount != nil && int64(floor.total) < input+output ||
		u.InputKnown && u.OutputKnown && int64(floor.total) > input+output {
		return contract.Usage{}, errProvider
	}
	return u, nil
}

func streamGemini(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	var usage contract.Usage
	var floor geminiCounts
	var finish string
	ids := map[string]bool{}
	err := readSSE(r, func(data []byte) error {
		var chunk geminiChunk
		if json.Unmarshal(data, &chunk) != nil || chunk.Error != nil || chunk.PromptFeedback.BlockReason != "" {
			return errProvider
		}
		for _, rating := range chunk.PromptFeedback.SafetyRatings {
			if rating.Blocked {
				return errProvider
			}
		}
		// Only final, cumulative usage is authoritative. An early chunk may
		// report just a fraction of the generated tokens.
		u, err := geminiUsage(chunk, &floor)
		if err != nil {
			return err
		}
		if len(chunk.Candidates) == 0 && chunk.UsageMetadata != nil {
			if finish != "" {
				if usage.InputKnown && (!u.InputKnown || usage.InputTokens != u.InputTokens) ||
					usage.OutputKnown && (!u.OutputKnown || usage.OutputTokens != u.OutputTokens) {
					return errProvider
				}
				usage = u
			}
			return nil
		}
		if len(chunk.Candidates) != 1 || finish != "" {
			return errProvider
		}
		c := chunk.Candidates[0]
		if c.Index != 0 || c.Content.Role != "" && c.Content.Role != "model" {
			return errProvider
		}
		for _, rating := range c.SafetyRatings {
			if rating.Blocked {
				return errProvider
			}
		}
		switch c.FinishReason {
		case "", "FINISH_REASON_UNSPECIFIED":
			if len(c.Content.Parts) == 0 {
				return errProvider
			}
		case "STOP":
			finish = "stop"
		case "MAX_TOKENS":
			finish = "length"
		default:
			return errProvider
		}
		for _, part := range c.Content.Parts {
			if call := part.FunctionCall; call != nil {
				// Partial argument streaming is never requested. A fragment
				// must not be interpreted as a complete tool proposal.
				if part.Thought || part.Text != nil || call.WillContinue || call.PartialArgs != nil ||
					strings.TrimSpace(call.Name) == "" || !jsonObject(call.Args) || finish == "length" {
					return errProvider
				}
				if call.ID == "" {
					call.ID = uuid.NewString()
				}
				if strings.TrimSpace(call.ID) != call.ID || ids[call.ID] {
					return errProvider
				}
				ids[call.ID] = true
				proposal := &contract.ToolProposal{ID: call.ID, Name: call.Name, Arguments: call.Args}
				if err := emit(contract.Delta{Kind: "proposal", Proposal: proposal}); err != nil {
					return err
				}
			} else if part.Text != nil {
				if !part.Thought && *part.Text != "" {
					if err := emit(contract.Delta{Kind: "text", Text: *part.Text}); err != nil {
						return err
					}
				}
			} else if part.ThoughtSignature == "" {
				return errProvider
			}
		}
		if finish != "" {
			usage = u
		}
		return nil
	})
	if err != nil {
		return contract.Usage{}, err
	}
	if finish == "" || len(ids) > 0 && finish == "length" {
		return contract.Usage{}, errProvider
	}
	if len(ids) > 0 {
		finish = "tool_calls"
	}
	if err := emit(contract.Delta{Kind: "finish", Text: finish}); err != nil {
		return contract.Usage{}, err
	}
	return usage, nil
}

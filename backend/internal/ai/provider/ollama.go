package provider

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Only bare local names with an optional exact tag. Registry paths, pulls,
// digests and source overrides are outside this adapter's contract.
var ollamaNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,79}(:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,79})?$`)

func localOllamaModel(model string) bool {
	if !ollamaNamePattern.MatchString(model) {
		return false
	}
	name, tag, _ := strings.Cut(strings.ToLower(model), ":")
	return name != "pull" && !strings.HasSuffix(name, "-cloud") && tag != "local" && tag != "cloud" && !strings.HasSuffix(tag, "-cloud")
}

func ollamaModelName(model string) string {
	if !strings.Contains(model, ":") {
		return model + ":latest"
	}
	return model
}

func encodeOllama(q wireRequest) ([]byte, error) {
	if !localOllamaModel(q.Model) || q.MaxOutputTokens <= 0 {
		return nil, errRejected
	}
	for _, m := range q.Messages {
		switch m.Role {
		case "user", "system", "assistant":
		default:
			return nil, errRejected
		}
	}
	// Pin the source as well as the tag. A local manifest can alias a remote
	// model. Ollama's :local source selector rejects that before forwarding.
	body := map[string]any{
		"model":    ollamaModelName(q.Model) + ":local",
		"messages": q.Messages,
		"stream":   true,
		"options":  map[string]int64{"num_predict": q.MaxOutputTokens},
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
		body["format"] = q.ResponseSchema
	}
	return json.Marshal(body)
}

// /api/tags includes remote aliases. Only presence of the selected, local
// model is relevant here. Capabilities remain bound to the verified route.
func ollamaModelListed(r io.Reader, model string) (bool, error) {
	var list struct {
		Error  json.RawMessage
		Models []struct {
			Name, Model string
			RemoteModel json.RawMessage `json:"remote_model"`
			RemoteHost  json.RawMessage `json:"remote_host"`
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil || !localOllamaModel(model) || len(raw) > maxResponseBytes || !validEvent(raw) || json.Unmarshal(raw, &list) != nil || list.Error != nil || list.Models == nil {
		return false, errProvider
	}
	found := false
	for _, entry := range list.Models {
		if entry.Name == "" || entry.Model != "" && ollamaModelName(entry.Model) != ollamaModelName(entry.Name) {
			return false, errProvider
		}
		if ollamaModelName(entry.Name) != ollamaModelName(model) {
			continue
		}
		if found || entry.RemoteModel != nil || entry.RemoteHost != nil {
			return false, errProvider
		}
		found = true
	}
	if !found {
		return false, ErrModelUnavailable
	}
	return true, nil
}

type ollamaEvent struct {
	Model       string
	Error       json.RawMessage
	RemoteModel json.RawMessage `json:"remote_model"`
	RemoteHost  json.RawMessage `json:"remote_host"`
	Done        *bool
	Reason      string `json:"done_reason"`
	Input       *int64 `json:"prompt_eval_count"`
	Cached      *int64 `json:"prompt_eval_cached_count"`
	Output      *int64 `json:"eval_count"`
	Message     struct {
		Role    string
		Content *string
		Calls   []struct {
			ID, Type string
			Function struct {
				Index     *int
				Name      string
				Arguments json.RawMessage
			}
		} `json:"tool_calls"`
	}
}

func streamOllama(r io.Reader, model string, emit func(contract.Delta) error) (contract.Usage, error) {
	if !localOllamaModel(model) {
		return contract.Usage{}, errProvider
	}
	name := ollamaModelName(model)
	// Require a line terminator even on the done frame. A final unterminated
	// object must not release a tool proposal from a truncated response.
	in := &io.LimitedReader{R: r, N: maxResponseBytes + 1}
	br := bufio.NewReader(in)
	var calls []contract.ToolProposal
	ids := make(map[string]bool)
	var usage contract.Usage
	var finish string
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		var e ollamaEvent
		if err != nil || in.N == 0 || finish != "" || !validEvent(line) || json.Unmarshal(line, &e) != nil ||
			e.Error != nil || e.RemoteHost != nil || e.RemoteModel != nil || e.Done == nil ||
			(e.Model != name+":local" && ollamaModelName(e.Model) != name) || e.Message.Role != "assistant" || e.Message.Content == nil {
			return contract.Usage{}, errProvider
		}
		if e.Input != nil {
			if *e.Input < usage.InputTokens {
				return contract.Usage{}, errProvider
			}
			usage.InputTokens = *e.Input
		}
		// Cache reads are a subset of the prompt total, not extra input.
		if e.Cached != nil && (*e.Cached < 0 || e.Input != nil && *e.Cached > *e.Input) {
			return contract.Usage{}, errProvider
		}
		if e.Output != nil {
			if *e.Output < usage.OutputTokens {
				return contract.Usage{}, errProvider
			}
			usage.OutputTokens = *e.Output
		}
		for _, c := range e.Message.Calls {
			f := c.Function
			if len(calls) >= 128 || c.Type != "" && c.Type != "function" || f.Index != nil && *f.Index != len(calls) || f.Name == "" || !jsonObject(f.Arguments) {
				return contract.Usage{}, errProvider
			}
			// Older Ollama versions omit IDs. Native calls carry a complete
			// object, so one deterministic ID per call suffices for this attempt.
			if c.ID == "" {
				c.ID = "ollama-" + strconv.Itoa(len(calls))
			}
			if ids[c.ID] {
				return contract.Usage{}, errProvider
			}
			ids[c.ID] = true
			calls = append(calls, contract.ToolProposal{ID: c.ID, Name: f.Name, Arguments: f.Arguments})
		}
		if *e.Done {
			if e.Reason != "stop" && e.Reason != "length" || len(calls) > 0 && e.Reason != "stop" {
				return contract.Usage{}, errProvider
			}
			finish = e.Reason
			if len(calls) > 0 {
				finish = "tool_calls"
			}
			// Only the terminal metrics can establish final totals.
			usage.InputKnown, usage.OutputKnown = e.Input != nil, e.Output != nil
			if !usage.Valid() {
				return contract.Usage{}, errProvider
			}
		} else if e.Reason != "" {
			return contract.Usage{}, errProvider
		}
		if *e.Message.Content != "" {
			if err := emit(contract.Delta{Kind: "text", Text: *e.Message.Content}); err != nil {
				return contract.Usage{}, err
			}
		}
	}
	if finish == "" {
		return contract.Usage{}, errProvider
	}
	for i := range calls {
		if err := emit(contract.Delta{Kind: "proposal", Proposal: &calls[i]}); err != nil {
			return contract.Usage{}, err
		}
	}
	return usage, emit(contract.Delta{Kind: "finish", Text: finish})
}

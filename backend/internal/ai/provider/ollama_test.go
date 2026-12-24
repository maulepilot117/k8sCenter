package provider

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func ollamaSuccess() []byte {
	return []byte(`{"model":"llama3.2:latest","message":{"role":"assistant","content":"ok"},"done":false}
{"model":"llama3.2:latest","message":{"role":"assistant","content":"","tool_calls":[{"function":{"index":0,"name":"inspect","arguments":{"name":"pod"}}}]},"done":false}
{"model":"llama3.2:latest","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":3}
`)
}

func ollamaText() []byte {
	return []byte(`{"model":"llama3.2:latest","message":{"role":"assistant","content":"ok"},"done":false}
{"model":"llama3.2:latest","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":3}
`)
}

func TestOllamaModel(t *testing.T) {
	for _, model := range []string{"llama3.2", "llama3.2:latest", "qwen3:4b-instruct-2507-q4_K_M"} {
		if !localOllamaModel(model) {
			t.Errorf("rejected local model %q", model)
		}
	}
	for _, model := range []string{"", "pull", "pull:llama", "api/pull", "user/model:7b", "https://ollama.com", "../model", " model", "x:", ":x", "a:b:c", "m:cloud", "m:Cloud", "m:120b-CLOUD", "m-cloud:latest", "m@cloud", "m?pull=1", "m:local", "m:8b:local"} {
		if localOllamaModel(model) {
			t.Errorf("accepted %q", model)
		}
	}
	for _, tc := range []struct {
		tags string
		want error
	}{
		{`{"models":[{"name":"other:cloud"},{"name":"llama3.2","model":"llama3.2:latest"}]}`, nil},
		{`{"models":[{"name":"llama3.2:8b"}]}`, ErrModelUnavailable},
		{`{"models":[]}`, ErrModelUnavailable},
		{`{"models":[{"name":"llama3.2","model":"other"}]}`, errProvider},
		{`{"models":[{"name":"llama3.2","remote_host":"https://ollama.com"}]}`, errProvider},
		{`{"models":[{"name":"llama3.2","remote_model":"other"}]}`, errProvider},
		{`{"models":[{"name":"llama3.2"},{"name":"llama3.2:latest"}]}`, errProvider},
		{`{"models":[{"name":"llama3.2","Name":"other"}]}`, errProvider},
		{`{"models":null}`, errProvider},
		{`{"models":[],"error":"private"}`, errProvider},
		{`{"models":[]}{}`, errProvider},
	} {
		found, err := ollamaModelListed(strings.NewReader(tc.tags), "llama3.2:latest")
		if found != (tc.want == nil) || err != tc.want {
			t.Errorf("%s: listed=%v, err=%v", tc.tags, found, err)
		}
	}
}

func TestOllamaEncode(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{}}`)
	q := wireRequest{Model: "llama3.2:latest", Messages: []contract.Message{{Role: "user", Content: "ask"}}, MaxOutputTokens: 17, Tools: []contract.ToolSchema{{Name: "inspect", Schema: schema}}, ResponseSchema: schema}
	b, err := encodeOllama(q)
	var req struct {
		Model    string
		Messages []contract.Message
		Stream   bool
		Options  struct {
			Max int `json:"num_predict"`
		}
		Format json.RawMessage
		Tools  []struct {
			Type     string
			Function struct {
				Name       string
				Parameters json.RawMessage
			}
		}
	}
	if err != nil || json.Unmarshal(b, &req) != nil || req.Model != "llama3.2:latest:local" || len(req.Messages) != 1 || req.Messages[0] != q.Messages[0] || !req.Stream || req.Options.Max != 17 ||
		string(req.Format) != string(schema) || len(req.Tools) != 1 || req.Tools[0].Type != "function" || req.Tools[0].Function.Name != "inspect" || string(req.Tools[0].Function.Parameters) != string(schema) {
		t.Fatalf("wrong chat request %s (%v)", b, err)
	}
	q.Messages[0].Role = "other"
	if _, err = encodeOllama(q); err != errRejected {
		t.Error("accepted unknown role")
	}
	q.Messages[0].Role = "user"
	q.Model = "llama3.2:cloud"
	if _, err = encodeOllama(q); err != errRejected {
		t.Error("accepted cloud model")
	}
}

func TestOllamaStream(t *testing.T) {
	valid := string(ollamaSuccess())
	var got []contract.Delta
	collect := func(d contract.Delta) error { got = append(got, d); return nil }
	u, err := streamOllama(iotest.OneByteReader(strings.NewReader(valid)), "llama3.2", collect)
	if err != nil || u != (contract.Usage{InputTokens: 7, InputKnown: true, OutputTokens: 3, OutputKnown: true}) || len(got) != 3 || got[0].Text != "ok" ||
		got[1].Proposal == nil || got[1].Proposal.ID == "" || got[1].Proposal.Name != "inspect" || string(got[1].Proposal.Arguments) != `{"name":"pod"}` ||
		got[2].Kind != "finish" || got[2].Text != "tool_calls" {
		t.Fatalf("got %+v %+v %v", got, u, err)
	}
	got = nil
	limited := strings.NewReplacer(`"stop"`, `"length"`, `,"eval_count":3`, "", "llama3.2:latest", "llama3.2:latest:local").Replace(string(ollamaText()))
	u, err = streamOllama(strings.NewReader(limited), "llama3.2", collect)
	if err != nil || !u.InputKnown || u.OutputKnown || len(got) != 2 || got[1].Kind != "finish" || got[1].Text != "length" {
		t.Fatalf("limited response %+v %+v %v", got, u, err)
	}
	parallel := strings.Replace(valid, `{"function":{"index":0`, `{"id":"first","function":{"index":0,"name":"inspect","arguments":{}}},{"id":"second","function":{"index":1`, 1)
	got = nil
	_, err = streamOllama(strings.NewReader(parallel), "llama3.2", collect)
	if err != nil || len(got) != 4 || got[1].Proposal == nil || got[1].Proposal.ID != "first" || got[2].Proposal == nil || got[2].Proposal.ID != "second" {
		t.Fatalf("parallel proposals %+v %v", got, err)
	}
	for name, bad := range map[string]string{
		"duplicate id":         strings.Replace(parallel, "second", "first", 1),
		"oversized":            strings.Repeat(" ", maxResponseBytes) + valid,
		"invalid cached count": strings.Replace(valid, `"prompt_eval_count":7`, `"prompt_eval_count":7,"prompt_eval_cached_count":8`, 1),
		"unterminated":         strings.TrimSuffix(valid, "\n"),
		"truncated":            strings.Join(strings.Split(valid, "\n")[:2], "\n") + "\n",
		"after done":           valid + valid,
		"error":                strings.Replace(valid, `"done":true`, `"done":true,"error":"secret"`, 1),
		"remote":               strings.Replace(valid, `"done":true`, `"done":true,"remote_host":"cloud"`, 1),
		"missing done":         strings.Replace(valid, `,"done":false`, "", 1),
		"wrong model":          strings.Replace(valid, "llama3.2:latest", "llama3.2:8b", 1),
		"wrong role":           strings.Replace(valid, "assistant", "system", 1),
		"blocked":              strings.Replace(valid, "stop", "blocked", 1),
		"truncated tool":       strings.Replace(valid, "stop", "length", 1),
		"non-object":           strings.Replace(valid, `{"name":"pod"}`, "[]", 1),
		"alias":                strings.Replace(valid, `"eval_count":3`, `"eval_count":3,"Eval_Count":1`, 1),
		"negative":             strings.Replace(valid, `"eval_count":3`, `"eval_count":-3`, 1),
		"decreasing":           strings.Replace(valid, `"done":false`, `"done":false,"eval_count":4`, 1),
		"bad index":            strings.Replace(valid, `"index":0`, `"index":-1`, 1),
		"wrong type":           strings.Replace(valid, `"function":`, `"type":"another","function":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := streamOllama(strings.NewReader(bad), "llama3.2", func(d contract.Delta) error {
				if d.Kind != "text" {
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

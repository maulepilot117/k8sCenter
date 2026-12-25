package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestCatalogProbe(t *testing.T) {
	rec := &cloudRecorder{}
	d, q := recordedCloud(t, "anthropic").setup("anthropic", rec)
	d.Model = ai.Model{ID: d.Route.Model, ContextLimit: new(d.Maximum.Tokens())}
	probe := contract.Request{Scope: q.Scope, Messages: []contract.Message{{Role: "user", Content: "Reply with exactly OK."}}, MaxOutputTokens: q.MaxOutputTokens}
	if _, err := PrepareTransfer(d, probe, "probe"); err != nil {
		t.Fatalf("probe with known limit and unknown streaming: %v", err)
	}
	q.Tools = nil
	if _, err := PrepareTransfer(d, q, "investigation"); err == nil {
		t.Fatal("unverified streaming enabled for investigations")
	}
	*d.Model.ContextLimit--
	if _, err := PrepareTransfer(d, probe, "probe"); err == nil {
		t.Fatal("probe exceeded catalog limit")
	}
	d.Model.ContextLimit = nil
	d.Model.Streaming = new(false)
	if _, err := PrepareTransfer(d, probe, "probe"); err == nil {
		t.Fatal("probe accepted unsupported streaming")
	}
	if rec.calls.Load() != 0 {
		t.Fatal("preview performed provider I/O")
	}
}

func TestCatalogAnthropicProbe(t *testing.T) {
	list, err, calls := catalogFixture(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[{"id":"model-1","type":"model","max_input_tokens":200000,"max_tokens":8192}]}`)
	})
	if err != nil || calls != 1 || len(list.Models) != 1 || list.Models[0].Streaming != nil {
		t.Fatalf("catalog: %+v %v", list, err)
	}
	response := structuredCloudResponse(t, "anthropic")
	rec := &cloudRecorder{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || string(raw) != `{"max_tokens":28,"messages":[{"role":"user","content":"Reply with exactly OK."}],"model":"model-1","stream":true}` {
			t.Error("unexpected synthetic probe payload")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write(response)
	}))
	defer rec.server.Close()
	d, _ := recordedCloud(t, "anthropic").setup("anthropic", rec)
	d.Model = list.Models[0]
	a, err := New("anthropic", d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(t.Context(), a, d.Route, "different"); err == nil || rec.calls.Load() != 0 {
		t.Fatal("unlisted model was probed")
	}
	m, err := Probe(t.Context(), a, d.Route, d.Model.ID)
	if err != nil || m.Streaming == nil || !*m.Streaming || m.UsageSupport == nil || !*m.UsageSupport || m.ContextLimit == nil || *m.ContextLimit != 8192 || m.Tools != nil || m.StructuredOutput != nil || rec.calls.Load() != 1 {
		t.Fatalf("observations: %+v %v", m, err)
	}
	if _, err := Probe(t.Context(), a, d.Route, d.Model.ID); err == nil || rec.calls.Load() != 1 {
		t.Fatal("probe attempted twice")
	}
}

// Record the bound URL separately from the actual request so the tests also
// verify that no query, hostname or credential changed after binding.
func catalogFixture(t *testing.T, kind string, serve func(http.ResponseWriter, *http.Request)) (CatalogResult, error, int32) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(serve))
	defer server.Close()
	rec := &cloudRecorder{server: server}
	var keys [][]byte
	result, err := Catalog(t.Context(), kind, func(ctx context.Context, endpoint string) (ai.CloudBinding, error) {
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > 10*time.Second {
			t.Fatal("no bounded catalog deadline")
		}
		rec.target = endpoint
		key := []byte("test-secret")
		keys = append(keys, key)
		return ai.CloudBinding{Provider: rec, Credential: key}, nil
	})
	for _, key := range keys {
		if !bytes.Equal(key, make([]byte, len(key))) {
			t.Fatal("credential retained")
		}
	}
	return result, err, rec.calls.Load()
}

func TestCatalog(t *testing.T) {
	for _, tc := range []struct {
		kind, first, next, auth, value, page, more string
		limit                                      int64
	}{
		{"anthropic", "api.anthropic.com/v1/models?limit=100", "api.anthropic.com/v1/models?after_id=model-1&limit=100", "X-Api-Key", "test-secret",
			`{"data":[{"type":"model","id":"model-1","max_input_tokens":200000,"max_tokens":8192,"capabilities":{"code_execution":{"supported":true}}}],"has_more":true,"last_id":"model-1","next":"https://wrong.example"}`,
			`{"data":[{"id":"model-2","max_input_tokens":null,"max_tokens":123}],"has_more":false}`, 8192},
		{"gemini", "generativelanguage.googleapis.com/v1beta/models?pageSize=100", "generativelanguage.googleapis.com/v1beta/models?pageSize=100&pageToken=a%2Bb%26c", "X-Goog-Api-Key", "test-secret",
			`{"models":[{"name":"models/embedding","supportedGenerationMethods":["embedContent"]},{"name":"models/model-1","supportedGenerationMethods":["generateContent"],"inputTokenLimit":7000,"outputTokenLimit":8000}],"nextPageToken":"a+b&c"}`,
			`{"models":[{"name":"models/model-2","supportedGenerationMethods":["generateContent"]}]}`, 7000},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			result, err, calls := catalogFixture(t, tc.kind, func(w http.ResponseWriter, r *http.Request) {
				payload, _ := io.ReadAll(r.Body)
				if r.Method != "GET" || len(payload) != 0 || r.Header.Get("Accept") != "application/json" || r.Header.Get(tc.auth) != tc.value || tc.kind == "anthropic" && r.Header.Get("Anthropic-Version") != "2023-06-01" {
					t.Error("bad catalog request")
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				switch r.Host + r.URL.RequestURI() {
				case tc.first:
					io.WriteString(w, tc.page)
				case tc.next:
					io.WriteString(w, tc.more)
				default:
					t.Error("unexpected catalog destination")
				}
			})
			if err != nil || result.Partial || result.Manual || calls != 2 || len(result.Models) != 2 {
				t.Fatalf("catalog %+v calls %d err %v", result, calls, err)
			}
			for i, m := range result.Models {
				if m.ID != fmt.Sprintf("model-%d", i+1) || m.Streaming != nil || m.Tools != nil || m.StructuredOutput != nil || m.UsageSupport != nil {
					t.Fatalf("unsupported inference: %+v", m)
				}
				if i == 0 && tc.limit > 0 {
					if m.ContextLimit == nil || *m.ContextLimit != tc.limit {
						t.Fatal("missing conservative catalog limit")
					}
				} else if m.ContextLimit != nil {
					t.Fatal("untrusted limit")
				}
			}
		})
	}
}

func TestCatalogOpenAIList(t *testing.T) {
	for _, count := range []int{101, 400, 401} {
		list, err, calls := catalogFixture(t, "openai", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.Host+r.URL.RequestURI() != "api.openai.com/v1/models" || r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("Accept") != "application/json" {
				t.Error("unexpected OpenAI catalog request")
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[`)
			for i := range count {
				if i > 0 {
					io.WriteString(w, ",")
				}
				fmt.Fprintf(w, `{"id":"model-%d","object":"model","max_input_tokens":200000,"max_tokens":8192}`, i)
			}
			io.WriteString(w, `]}`)
		})
		if err != nil || calls != 1 || list.Partial != (count > 400) || len(list.Models) != min(count, 400) || list.Manual {
			t.Fatalf("%d models: got %d, partial=%v, calls=%d, err=%v", count, len(list.Models), list.Partial, calls, err)
		}
		for i, m := range list.Models {
			if m.ID != fmt.Sprintf("model-%d", i) || m.ContextLimit != nil || m.Streaming != nil || m.Tools != nil || m.StructuredOutput != nil || m.UsageSupport != nil {
				t.Fatalf("unexpected OpenAI candidate: %+v", m)
			}
		}
	}
}

func TestCatalogManual(t *testing.T) {
	for _, kind := range []string{"azure-openai", "bedrock", "vertex-ai", "ollama", "lm-studio", "vllm", "litellm", "openrouter", "custom"} {
		r, err := Catalog(t.Context(), kind, nil)
		if err != nil || !r.Manual || len(r.Models) != 0 || r.Partial {
			t.Fatalf("%s %+v %v", kind, r, err)
		}
	}
	if _, err := Catalog(t.Context(), "unknown", nil); err == nil {
		t.Fatal("unrecognized kind")
	}
}

func TestCatalogBounds(t *testing.T) {
	r, err, calls := catalogFixture(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := "m" + r.URL.Query().Get("after_id")
		fmt.Fprintf(w, `{"data":[{"id":%q}],"has_more":true,"last_id":%q}`, id, id)
	})
	if err != nil || !r.Partial || calls != 4 || len(r.Models) != 4 {
		t.Fatalf("page bound %+v %d %v", r, calls, err)
	}
	for _, raw := range []string{`{"data":[]}`, `{"data":[{"id":"a","max_input_tokens":-1,"max_tokens":30},{"id":"b","max_input_tokens":100,"max_tokens":0},{"id":"c","max_input_tokens":2147483648,"max_tokens":30},{"id":"d","max_input_tokens":100,"max_tokens":null}]}`} {
		r, err, calls := catalogFixture(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, raw)
		})
		if err != nil || r.Manual || r.Partial || calls != 1 || len(r.Models) != strings.Count(raw, `"id"`) {
			t.Fatalf("empty catalog or invalid limits: %+v %v", r, err)
		}
		for _, m := range r.Models {
			if m.ContextLimit != nil {
				t.Fatal("trusted invalid metadata")
			}
		}
	}
}

func TestCatalogDenied(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{401, "test-secret", ErrAuthentication}, {429, "test-secret", ErrRateLimited}, {302, "test-secret", errProvider},
		{200, `{"data":[{"id":"a","id":"b"}]}`, errProvider},
		{200, `{"data":[{"id":"a"},{"id":"a"}]}`, errProvider},
		{200, `{"data":[{"id":"a"}],"has_more":true,"last_id":"https://wrong.example"}`, errProvider},
		{200, `{"data":[{"id":"test-secret"}]}`, errProvider},
		{200, `{"error":"test-secret"}`, errProvider},
		{200, `{"data":[]}{}`, errProvider},
		{200, `{"data":[]}` + strings.Repeat(" ", maxResponseBytes), errProvider},
	} {
		r, err, calls := catalogFixture(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://wrong.example")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		})
		if err != tc.want || calls != 1 || len(r.Models) != 0 {
			t.Fatalf("status %d calls %d err %v", tc.status, calls, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Catalog(ctx, "anthropic", func(context.Context, string) (ai.CloudBinding, error) {
		t.Fatal("bound after cancellation")
		return ai.CloudBinding{}, nil
	}); err != context.Canceled {
		t.Fatalf("canceled: %v", err)
	}
	key := []byte("test-secret")
	_, err := Catalog(t.Context(), "anthropic", func(context.Context, string) (ai.CloudBinding, error) {
		return ai.CloudBinding{Credential: key}, errors.New("private binder error")
	})
	if err != ErrAuthentication || !bytes.Equal(key, make([]byte, len(key))) {
		t.Fatal("leaked binder details")
	}
}

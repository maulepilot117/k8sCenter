package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type metadataTransport func(*http.Request) (*http.Response, error)

func (m metadataTransport) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestModelPreflight(t *testing.T) {
	const model = "meta/muse-glimmer-1.5"
	const secret = "test-secret"
	for _, tc := range []struct {
		name, kind, id, target, body string
		status                       int
		want                         error
		limit                        int64
	}{
		{"exact", "lm-studio", model, "/models", `{"data":[{"id":"meta/muse-glimmer-1.5"}]}`, 200, nil, 0},
		{"wrong ID", "lm-studio", model, "/models", `{"data":[{"id":"Meta/muse-glimmer-1.5"}]}`, 200, ErrModelUnavailable, 0},
		{"unsupported", "lm-studio", model, "/models", "", 405, nil, 0},
		{"auth", "lm-studio", model, "/models", secret, 401, ErrAuthentication, 0},
		{"redirect", "vllm", model, "/models", "", 302, errProvider, 0},
		{"malformed", "lm-studio", model, "/models", `{"data":[]}` + "x", 200, errProvider, 0},
		{"oversized", "lm-studio", model, "/models", `{"data":[{"id":"meta/muse-glimmer-1.5"}]}` + strings.Repeat(" ", maxResponseBytes), 200, errProvider, 0},
		{"local", "ollama", "model:latest", "/api/tags", `{"models":[{"name":"model:latest"}]}`, 200, nil, 0},
		{"remote", "ollama", "model:latest", "/api/tags", `{"models":[{"name":"model:latest","remote_host":"bad"}]}`, 200, errProvider, 0},
		{"cloud", "anthropic", "model", "/v1/models?limit=100", `{"data":[{"id":"model","max_input_tokens":7000,"max_tokens":1234}]}`, 200, nil, 1234},
		{"cloud miss", "openai", "model", "/v1/models", `{"data":[{"id":"model-1"}]}`, 200, ErrModelUnavailable, 0},
		{"cloud unsupported", "openai", "model", "/v1/models", "", 501, nil, 0},
		{"cloud denied", "openai", "model", "/v1/models", secret, 403, ErrAuthentication, 0},
		{"cloud malformed", "openai", "model", "/v1/models", `{"data":[{"id":"model"}],"error":"bad"}`, 200, errProvider, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ai.Route{ID: "r", Revision: 1, Kind: tc.kind, Model: tc.id, Origin: "https://models.example", TrustRef: "internal"}
			d := Dependencies{}
			switch tc.kind {
			case "anthropic", "openai":
				r.Origin = "https://api." + tc.kind + ".com"
				r.TrustRef = ""
				d.Binder = &ai.Router{}
			default:
				d.Gateway = ai.GatewayPolicy{RouteID: r.ID, Revision: 1, Kind: r.Kind, Endpoint: r.Origin, Model: r.Model, Auth: "bearer", CredentialSHA256: sha256.Sum256([]byte(secret)), Manual: true, LocalOnly: r.Kind == "ollama"}
				d.GatewayBinder = &ai.ApprovedGateway{Policy: d.Gateway}
			}
			d.Route = r
			key := []byte(secret)
			calls := 0
			listed, err := CheckMetadata(t.Context(), d, func(ctx context.Context, target string) (ai.CloudBinding, error) {
				if end, ok := ctx.Deadline(); !ok || time.Until(end) > 10*time.Second || target != r.Origin+tc.target {
					t.Fatal("unbounded or wrong metadata target")
				}
				return ai.CloudBinding{Credential: key, Provider: metadataTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != "GET" || req.URL.String() != target || req.ContentLength != 0 || req.Header.Get("Accept") != "application/json" {
						t.Fatal("unexpected provider request")
					}
					if tc.kind == "anthropic" && req.Header.Get("X-Api-Key") != secret || tc.kind != "anthropic" && req.Header.Get("Authorization") != "Bearer "+secret {
						t.Fatal("wrong credential")
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}, "Location": {"https://wrong.example"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})}, nil
			})
			var limit *int64
			if listed != nil {
				limit = listed.ContextLimit
			}
			if err != tc.want || calls != 1 || !bytes.Equal(key, make([]byte, len(key))) || tc.limit == 0 && limit != nil || tc.limit > 0 && (limit == nil || *limit != tc.limit) {
				t.Fatalf("error %v calls %d limit %v", err, calls, limit)
			}
		})
	}
}

func TestModelPreflightBrokenPagination(t *testing.T) {
	result, err, calls := catalogFixture(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("after_id") != "" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		io.WriteString(w, `{"data":[{"id":"model"}],"has_more":true,"last_id":"model"}`)
	})
	if calls != 2 || err != errProvider || result.Manual || len(result.Models) != 0 {
		t.Fatalf("partial listing permitted manual setup: %v (%d requests)", err, calls)
	}
}

func TestModelPreflightPartial(t *testing.T) {
	q := contract.Scope{AccessID: "818d8138-9d8b-4397-9fe2-89244b6f667b", AccessRev: 1}
	for _, tc := range []struct {
		kind, body string
		ceiling    int64
	}{
		{"anthropic", `{"data":[{"id":"model","max_tokens":512}]}`, 512},
		{"anthropic", `{"data":[{"id":"model","max_input_tokens":700}]}`, 700},
		{"gemini", `{"models":[{"name":"models/model","supportedGenerationMethods":["generateContent"],"inputTokenLimit":384}]}`, 384},
		{"gemini", `{"models":[{"name":"models/model","supportedGenerationMethods":["generateContent"],"outputTokenLimit":9000}]}`, 4096},
	} {
		list, _, err := decodeCatalog(tc.kind, []byte(tc.body), "", nil)
		if err != nil || len(list.Models) != 1 {
			t.Fatalf("decode: %v", err)
		}
		model := list.Models[0]
		if got := model.InvestigationContext(q); got != tc.ceiling {
			t.Errorf("%s planning limit %d, want %d", tc.kind, got, tc.ceiling)
		}
		raw, err := json.Marshal(model)
		if err != nil || model.ContextLimit != nil || bytes.Contains(raw, []byte("PlanningLimit")) || !bytes.Contains(raw, []byte(`"ContextLimit":null`)) {
			t.Fatalf("partial limit became observable: %s", raw)
		}
	}
}

func TestModelPreflightOpenAI(t *testing.T) {
	var prefix strings.Builder
	prefix.WriteString(`{"data":[`)
	for n := range catalogMaxPages * catalogPageSize {
		fmt.Fprintf(&prefix, `{"id":"model-%d"},`, n)
	}
	for _, tc := range []struct {
		name, tail string
		want       error
	}{
		{"exact", `{"id":"target"}`, nil},
		{"absent", `{"id":"Target"}`, ErrModelUnavailable},
		{"duplicate", `{"id":"target"},{"id":"target"}`, errProvider},
		{"malformed", `{"id":"target"},{"id":7}`, errProvider},
		{"reflection", `{"id":"target"},{"id":"test-secret"}`, errProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Dependencies{Route: ai.Route{Kind: "openai", ID: "r", Revision: 1, Origin: "https://api.openai.com", Model: "target"}, Binder: &ai.Router{}}
			key := []byte("test-secret")
			calls := 0
			listed, err := CheckMetadata(t.Context(), d, func(ctx context.Context, target string) (ai.CloudBinding, error) {
				return ai.CloudBinding{Credential: key, Provider: metadataTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != "GET" || req.URL.String() != target || target != "https://api.openai.com/v1/models" {
						t.Fatal("unexpected metadata target")
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(prefix.String() + tc.tail + `]}`))}, nil
				})}, nil
			})
			if err != tc.want || calls != 1 || !bytes.Equal(key, make([]byte, len(key))) || err == nil && (listed == nil || listed.ID != "target") || err != nil && listed != nil {
				t.Fatalf("membership: %v, calls: %d", err, calls)
			}
		})
	}
}

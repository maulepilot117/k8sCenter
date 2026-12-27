package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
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
			limit, err := CheckMetadata(t.Context(), d, func(ctx context.Context, target string) (ai.CloudBinding, error) {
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

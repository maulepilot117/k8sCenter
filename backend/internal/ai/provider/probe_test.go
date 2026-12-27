package provider

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestGatewayProbe(t *testing.T) {
	for _, kind := range []string{"custom", "ollama", "vllm", "litellm", "lm-studio", "openrouter"} {
		t.Run(kind, func(t *testing.T) {
			rec := &cloudRecorder{}
			d, _ := gatewayFixture(kind, rec)
			d.Model = ai.Model{ID: d.Route.Model}
			d.Gateway.Manual = true
			if kind == "custom" {
				d.Gateway.Auth = "none"
				rec.key = []byte("no-auth")
				d.Gateway.CredentialSHA256 = sha256.Sum256(rec.key)
			}
			rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if !bytes.Contains(raw, []byte("Reply with exactly OK.")) || bytes.Contains(raw, []byte("private-")) || bytes.Contains(raw, []byte("tools")) || bytes.Contains(raw, []byte("sanitized")) {
					t.Error("non-synthetic probe")
				}
				if kind == "custom" && (r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "") {
					t.Error("unexpected credential")
				}
				if kind == "ollama" {
					w.Header().Set("Content-Type", "application/x-ndjson")
					w.Write(ollamaText())
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if kind == "openrouter" {
					w.Write(routerResponse(compatibleText()))
				} else {
					w.Write(compatibleText())
				}
			}))
			defer rec.server.Close()
			a, err := New(kind, d)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Probe(t.Context(), a, d.Route, "other"); err == nil || rec.calls.Load() != 0 {
				t.Fatal("unpinned model probe")
			}
			base := a.(interface{ probeAdapter() *boundedAdapter }).probeAdapter()
			base.decision.Scope.AccessRev = 1
			if _, err := Probe(t.Context(), a, d.Route, d.Route.Model); err == nil || rec.calls.Load() != 0 {
				t.Fatal("model read entered probe path")
			}
			base.decision.Scope.AccessRev = 0
			m, err := Probe(t.Context(), a, d.Route, d.Route.Model)
			if err != nil || m.Streaming == nil || !*m.Streaming || m.UsageSupport == nil || !*m.UsageSupport || m.Tools != nil || m.StructuredOutput != nil || m.ContextLimit != nil || rec.calls.Load() != 1 {
				t.Fatalf("observed capabilities %+v, err %v", m, err)
			}
		})
	}
}

func TestGatewayResponseIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, kind, model, provider string
		allowed                     bool
	}{
		{"canonical names", "openrouter", "vendor/model-v2", "Approved Provider", true},
		{"wrong model", "openrouter", "openai/gpt-4o", "Approved Provider", false},
		{"wrong provider", "openrouter", "vendor/model-v2", "OpenAI", false},
		{"missing attribution", "openrouter", "vendor/model-v2", "", false},
		{"gateway alias", "litellm", "vendor/model-v2", "", true},
		{"gateway substitution", "litellm", "vendor/other", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &cloudRecorder{}
			d, _ := gatewayFixture(tc.kind, rec)
			d.Gateway.ResponseModel = "vendor/model-v2"
			if tc.kind == "openrouter" {
				d.Gateway.ResponseProvider = "Approved Provider"
			}
			rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fields := fmt.Sprintf(`"id":"chat","model":%q`, tc.model)
				if tc.provider != "" {
					fields += fmt.Sprintf(`,"provider":%q`, tc.provider)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Write(bytes.Replace(compatibleText(), []byte(`"id":"chat"`), []byte(fields), 1))
			}))
			defer rec.server.Close()
			a, err := New(tc.kind, d)
			if err != nil {
				t.Fatal(err)
			}
			m, err := Probe(t.Context(), a, d.Route, d.Route.Model)
			if tc.allowed && (err != nil || m.ID != d.Route.Model) || !tc.allowed && (err != errProvider || m.ID != "") {
				t.Fatalf("model %q err %v", m.ID, err)
			}
		})
	}
}

func TestGatewayOverrideUsage(t *testing.T) {
	rec := &cloudRecorder{}
	d, _ := gatewayFixture("custom", rec)
	d.Model.UsageSupport = new(true)
	d.Override = &ai.Model{ID: d.Route.Model, UsageSupport: new(false)}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("stream_options")) {
			t.Error("usage requested after override")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write(compatibleText())
	}))
	defer rec.server.Close()
	a, err := New("custom", d)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Probe(t.Context(), a, d.Route, d.Route.Model)
	if err != nil || m.UsageSupport == nil || *m.UsageSupport {
		t.Fatal("probe widened override")
	}
}

func TestGatewayDiscovery(t *testing.T) {
	for _, kind := range []string{"custom", "ollama", "vllm", "litellm", "lm-studio", "openrouter"} {
		for _, tc := range []struct {
			name   string
			status int
			want   error
		}{
			{"listed", 200, nil}, {"missing", 200, ErrModelUnavailable}, {"unauthorized", 403, ErrAuthentication},
			{"unavailable", 405, ErrDiscoveryUnsupported}, {"manual", 0, nil}, {"invalid", 200, errProvider},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				rec := &cloudRecorder{}
				d, _ := gatewayFixture(kind, rec)
				d.Model.Tools = nil
				d.Gateway.Manual = tc.name == "manual"
				rec.target = d.Gateway.Endpoint + "/models"
				if kind == "ollama" {
					rec.target = d.Gateway.Endpoint + "/api/tags"
				}
				rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" || r.ContentLength != 0 {
						t.Error("nonempty discovery request")
					}
					if tc.status != 200 {
						http.Error(w, "private-error", tc.status)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					model := d.Route.Model
					if tc.name == "missing" {
						model = "missing"
					}
					if kind == "ollama" {
						fmt.Fprintf(w, `{"models":[{"name":"unapproved"},{"name":%q}]}`, model)
					} else {
						fmt.Fprintf(w, `{"data":[{"id":"unapproved"},{"id":%q,"tools":true,"context_length":999999}]}`, model)
					}
					if tc.name == "invalid" {
						fmt.Fprint(w, "trailing")
					}
				}))
				defer rec.server.Close()
				a, err := New(kind, d)
				if err != nil {
					t.Fatal(err)
				}
				got, err := a.Models(t.Context(), d.Route)
				wantCalls := int32(1)
				if d.Gateway.Manual {
					wantCalls = 0
				}
				if err != tc.want || rec.calls.Load() != wantCalls {
					t.Fatalf("got %v, calls %d", err, rec.calls.Load())
				}
				if err == nil && (len(got) != 1 || got[0].ID != d.Model.ID || got[0].Tools != nil || *got[0].ContextLimit != *d.Model.ContextLimit) {
					t.Fatalf("unexpected discovery: %+v", got)
				}
				if err != nil && len(got) != 0 {
					t.Fatal("failed lookup leaked catalog")
				}
			})
		}
	}
}

func TestGatewayPolicies(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		change func(*Dependencies)
	}{
		{"ollama", func(d *Dependencies) { d.Gateway.LocalOnly = false }},
		{"ollama", func(d *Dependencies) { d.Route.TrustRef = "" }},
		{"ollama", func(d *Dependencies) {
			d.Gateway.Model = "llama:cloud"
			d.Route.Model = d.Gateway.Model
			d.Decision.Scope.Model = d.Route.Model
			d.Model.ID = d.Route.Model
		}},
		{"litellm", func(d *Dependencies) { d.Gateway.Auth = "master" }},
		{"litellm", func(d *Dependencies) { d.Gateway.Tenant = "" }},
		{"litellm", func(d *Dependencies) { d.Gateway.Upstream = "unverifiable" }},
		{"openrouter", func(d *Dependencies) { d.Gateway.Upstream = "" }},
		{"openrouter", func(d *Dependencies) { d.Gateway.Upstream = "unapproved,other" }},
		{"openrouter", func(d *Dependencies) { d.Gateway.Model = "other/model" }},
		{"custom", func(d *Dependencies) { d.Gateway.Auth = "none"; d.Route.TrustRef = "" }},
		{"custom", func(d *Dependencies) { d.Model.Tools = nil; d.Override = &ai.Model{ID: d.Model.ID, Tools: new(true)} }},
		{"custom", func(d *Dependencies) { d.Override = &ai.Model{ID: d.Model.ID, ContextLimit: new(int64(1000))} }},
	} {
		rec := &cloudRecorder{}
		d, _ := gatewayFixture(tc.kind, rec)
		tc.change(&d)
		if _, err := New(tc.kind, d); err == nil {
			t.Errorf("invalid policy accepted for %s", tc.kind)
		}
	}
	rec := &cloudRecorder{}
	d, q := gatewayFixture("custom", rec)
	d.Gateway.Manual = true
	d.Override = &ai.Model{ID: d.Model.ID, Tools: new(false), ContextLimit: new(int64(127))}
	a, err := New("custom", d)
	if err != nil {
		t.Fatal(err)
	}
	*d.Override.Tools = true
	ms, err := a.Models(t.Context(), d.Route)
	if err != nil || len(ms) != 1 || *ms[0].Tools || *ms[0].ContextLimit != 127 {
		t.Fatal("override was not pinned")
	}
	if _, err := a.Stream(t.Context(), d.Route, q, func(contract.Delta) error { return nil }); err == nil || rec.calls.Load() != 0 {
		t.Fatal("override failed to disable tools")
	}
}

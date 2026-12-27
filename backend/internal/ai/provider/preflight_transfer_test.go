package provider

import (
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestModelPreflightTransfer(t *testing.T) {
	for _, kind := range []string{"lm-studio", "ollama", "vllm", "custom", "litellm", "openrouter", "openai", "azure-openai", "gemini", "anthropic", "vertex-ai", "bedrock"} {
		t.Run(kind, func(t *testing.T) {
			rec := &cloudRecorder{}
			var d Dependencies
			var q contract.Request
			switch kind {
			case "openai", "azure-openai", "gemini", "anthropic", "vertex-ai", "bedrock":
				d, q = recordedCloud(t, kind).setup(kind, rec)
			default:
				d, q = gatewayFixture(kind, rec)
			}
			d.Model = ai.Model{ID: d.Model.ID}
			tools := q.Tools
			q.Tools = nil
			q.MaxOutputTokens = 1024
			d.Maximum.InputTokens, d.Maximum.OutputTokens = 3072, 1024
			reject := func(reason string) {
				t.Helper()
				d.Decision.Scope = q.Scope
				if _, err := PrepareTransfer(d, q, "investigation"); err == nil {
					t.Errorf("allowed %s", reason)
				}
			}
			reject("legacy sparse snapshot")
			q.Scope.AccessRev = 1
			reject("missing access ID")
			q.Scope.AccessID = "818d8138-9d8b-4397-9fe2-89244b6f667b"
			d.Decision.Scope = q.Scope
			p, err := PrepareTransfer(d, q, "investigation")
			if err != nil || p.Digest() == ([32]byte{}) {
				t.Errorf("plain transfer: %v", err)
			}
			d.Maximum.InputTokens, d.Maximum.OutputTokens, q.MaxOutputTokens = 2047, 2049, 2049
			reject("more than half the context for output")
			d.Maximum.InputTokens, d.Maximum.OutputTokens, q.MaxOutputTokens = 3072, 1024, 1024
			q.Tools = tools
			reject("unobserved tool")
			q.Tools = nil
			q.ResponseSchema = []byte("{}")
			reject("unobserved schema")
			q.ResponseSchema = nil
			d.Maximum.InputTokens++
			reject("excess context")
			d.Maximum.InputTokens--
			d.Model.ContextLimit = new(int64(4095))
			reject("lower observed ceiling")
			d.Model.ContextLimit = nil
			d.Model.Streaming = new(false)
			reject("incompatible streaming")
			if rec.calls.Load() != 0 || rec.identities.Load() != 0 {
				t.Fatal("preparation performed I/O")
			}
		})
	}
}

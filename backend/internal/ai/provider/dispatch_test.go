package provider

import (
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"testing"
)

func TestPreparedTransfer(t *testing.T) {
	for _, kind := range []string{"openai", "azure-openai", "gemini", "anthropic", "bedrock", "vertex-ai", "ollama", "lm-studio", "vllm", "openrouter", "litellm", "custom"} {
		t.Run(kind, func(t *testing.T) {
			rec := &cloudRecorder{}
			var d Dependencies
			var q contract.Request
			switch kind {
			case "ollama", "lm-studio", "vllm", "openrouter", "litellm", "custom":
				d, q = gatewayFixture(kind, rec)
			default:
				d, q = recordedCloud(t, kind).setup(kind, rec)
			}
			q.Tools = nil
			p, err := PrepareTransfer(d, q, "investigation")
			if err != nil || p.Digest() == ([32]byte{}) {
				t.Fatalf("preview: %v", err)
			}
			again, err := PrepareTransfer(d, q, "investigation")
			if err != nil || again.Digest() != p.Digest() {
				t.Fatalf("unstable preview: %v", err)
			}
			q.Messages[0].Content += " changed"
			changed, err := PrepareTransfer(d, q, "investigation")
			if err != nil || changed.Digest() == p.Digest() {
				t.Fatalf("payload change: %v", err)
			}
			if _, err := PrepareTransfer(d, q, "probe"); err == nil {
				t.Fatal("probe accepted caller content")
			}
			if rec.calls.Load() != 0 || rec.identities.Load() != 0 {
				t.Fatal("preview performed I/O")
			}
			if kind == "openai" || kind == "litellm" {
				if _, err := p.Stream(t.Context(), func(contract.Delta) error { return nil }); err == nil || rec.calls.Load() != 0 {
					t.Fatal("sent without dispatch")
				}
			}
		})
	}
}

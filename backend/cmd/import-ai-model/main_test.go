package main

import (
	"strings"
	"testing"
)

func TestReadReport(t *testing.T) {
	valid := `{"connectionId":"80c9630a-bb81-46c5-b6ef-00404a62feb0","connectionRevision":1,"model":"review","kind":"litellm","streaming":true,"observedAt":"2026-01-01T00:00:00Z"}`
	r, err := readReport(strings.NewReader(valid))
	if err != nil || r.Tools != nil || r.Streaming == nil || !*r.Streaming {
		t.Fatal("capability presence")
	}
	for _, raw := range []string{"null", valid + valid, strings.Replace(valid, "{", `{"model":"other",`, 1), strings.Replace(valid, "{", `{"apiKey":"extra",`, 1), strings.Replace(valid, "model", "Model", 1), valid + strings.Repeat(" ", 65537)} {
		if _, err := readReport(strings.NewReader(raw)); err == nil {
			t.Fatal("accepted malformed report")
		}
	}
}

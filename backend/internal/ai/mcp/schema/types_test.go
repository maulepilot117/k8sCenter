package schema

import (
	"encoding/json"
	"testing"
)

// The workspace consumes structured values directly. A successful call must
// never return the full review, transport metadata or the original envelope.
func TestAIMCPEvidenceContract(t *testing.T) {
	e := Evidence{ToolID: "tool", Digest: "pinned", Result: json.RawMessage(`{"healthy":false,"count":0}`)}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 || string(fields["toolId"]) != `"tool"` ||
		string(fields["digest"]) != `"pinned"` || string(fields["result"]) != string(e.Result) {
		t.Fatal("unexpected workspace evidence shape")
	}
	e.Result = json.RawMessage(`{"healthy":false}{"unreviewed":true}`)
	if _, err := json.Marshal(e); err == nil {
		t.Fatal("serialized trailing unreviewed result")
	}
}

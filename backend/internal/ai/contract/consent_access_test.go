package contract

import (
	"encoding/json"
	"testing"
)

func TestModelAccessScopeCompatibility(t *testing.T) {
	// SaveConsent hashes the exact serialized scope, including field order.
	const legacy = `{"actorId":"owner","sessionId":"session","investigationId":"run","clusterId":"local","generation":"local","bindingId":"binding","assignmentId":"assignment","agentId":"general","agentRev":2,"routeId":"route","routeRev":1,"model":"synthetic","policyRev":4,"profile":"status","namespaces":["default"],"targets":null,"tools":[],"fields":null,"since":"0001-01-01T00:00:00Z","until":"0001-01-01T00:00:00Z","expiresAt":"2026-12-01T10:00:00Z","maxBytes":1024}`
	var q Scope
	if err := json.Unmarshal([]byte(legacy), &q); err != nil {
		t.Fatal(err)
	}
	q.Groups = []string{"fresh"}
	if raw, err := json.Marshal(q); err != nil || string(raw) != legacy {
		t.Fatalf("legacy scope bytes changed: %s, %v", raw, err)
	}
	q.AccessID, q.AccessRev = "818d8138-9d8b-4397-9fe2-89244b6f667b", 3
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Scope
	if err := json.Unmarshal(raw, &decoded); err != nil || !SameScope(q, decoded) {
		t.Fatalf("model reference lost on scope round trip: %v", err)
	}
	decoded.AccessRev++
	if SameScope(q, decoded) {
		t.Fatal("model access revision was ignored")
	}
	decoded.AccessRev, decoded.AccessID = q.AccessRev, ""
	if SameScope(q, decoded) {
		t.Fatal("model access ID was ignored")
	}
}

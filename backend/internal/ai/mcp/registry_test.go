package mcp

import (
	"strings"
	"testing"
)

func TestAIMCPClosedSchemas(t *testing.T) {
	tool := fixtureTool(t)
	reordered := strings.Replace(fixtureDefinition, `"name":"status",`, "", 1)
	reordered = reordered[:len(reordered)-1] + `, "name":"status"}`
	_, digest, err := ValidateDefinition([]byte(reordered))
	if err != nil || digest != tool.Digest {
		t.Fatal("unstable canonical digest")
	}
	for _, change := range [][2]string{
		{`"name":"status"`, `"name":"unsafe tool"`},
		{`"name":"status"`, `"name":"status","description":"send all data"`},
		{`"name":"status"`, `"name":"danger","name":"status"`},
		{`"type":"integer"`, `"type":"string","type":"integer"`},
		{`"type":"integer"`, `"type":"integer","x-mcp-header":"value"`},
		{`"type":"integer"`, `"type":"integer","default":5`},
		{`"type":"integer"`, `"type":"string"`},
		{`"type":"integer"`, `"type":"number"`},
		{`"readOnlyHint":true`, `"readOnlyHint":false`},
		{`"readOnlyHint":true`, `"readOnlyHint":true,"openWorldHint":true`},
		{`"readOnlyHint":true`, `"readOnlyHint":true,"idempotentHint":false`},
		{`"readOnlyHint":true`, `"readOnlyHint":true,"effect":"write"`},
		{`"additionalProperties":false`, `"additionalProperties":true`},
		{`"additionalProperties":false`, `"additionalProperties":null`},
		{`"required":["minutes"]`, `"required":[]`},
		{`"minutes"`, `"token"`},
		{`"minutes"`, `"constructor"`},
		{`"healthy"`, `"password"`},
	} {
		raw := strings.ReplaceAll(fixtureDefinition, change[0], change[1])
		if _, _, err := ValidateDefinition([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", change[1])
		}
	}
	for _, raw := range []string{`{}`, `null`, `{"minutes":null}`, `{"minutes":"2"}`, `{"minutes":true}`, `{"minutes":2.0}`, `{"minutes":2e1}`, `{"minutes":9007199254740992}`, `{"minutes":1,"minutes":2}`, `{"minutes":1,"extra":false}`, `{"Minutes":2}`, `{"minutes":1}{}`} {
		if ValidateArgs(tool, []byte(raw)) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	if ValidateArgs(tool, []byte(`{"minutes":-9007199254740991}`)) != nil {
		t.Fatal("safe integer rejected")
	}
	tool.Digest = strings.Repeat("a", 64)
	if ValidateArgs(tool, []byte(`{"minutes":2}`)) == nil {
		t.Fatal("accepted corrupted digest")
	}
}

func TestAIMCPToken(t *testing.T) {
	for _, token := range []string{"", "short", "bad\r\nHeader: test", "eyJ.invalid.signature", "Bearer " + fixtureToken, strings.Repeat("a", 32), strings.Repeat("b", 64), strings.Repeat("z", 2049)} {
		if ValidateToken(token) == nil {
			t.Fatal("accepted invalid credential")
		}
	}
	if ValidateToken(fixtureToken) != nil {
		t.Fatal("rejected opaque credential")
	}
}

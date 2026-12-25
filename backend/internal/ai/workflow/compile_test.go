package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestMappingGrammar(t *testing.T) {
	for _, raw := range []string{`{"value":false}`, `{"value":0}`, `{"value":-9007199254740991}`, `{"from":"check","field":"ready"}`} {
		var input Input
		if err := json.Unmarshal([]byte(raw), &input); err != nil {
			t.Fatal(raw, err)
		}
		if out, err := json.Marshal(input); err != nil || string(out) != raw {
			t.Fatalf("%s round trip: %s %v", raw, out, err)
		}
	}
	for _, raw := range []string{`{}`, `null`, `{"Value":0}`, `{"value":null}`, `{"value":true,"from":null}`, `{"value":0,"field":""}`, `{"value":0,"value":1}`, `{"value":"script()"}`, `{"value":{"read":true}}`, `{"value":1e1}`, `{"value":1.0}`, `{"value":9007199254740992}`, `{"from":"step"}`, `{"from":"step","field":null}`, `{"from":"step","field":"a","code":true}`} {
		var input Input
		if json.Unmarshal([]byte(raw), &input) == nil {
			t.Errorf("accepted mapping %s", raw)
		}
	}
}

func TestCompileAndSynthetic(t *testing.T) {
	d, tools, _ := fixture()
	// New steps can reuse a reviewed tool. The approval list stays ordered and unique.
	other := tools[0]
	other.ID = "other"
	tools = append(tools, other)
	d.Steps[1].ToolID = other.ID
	last := d.Steps[0]
	last.ID = "last"
	d.Steps = append(d.Steps, last)
	d.Budget = 10
	w, err := Compile(d, tools)
	if err != nil {
		t.Fatal(err)
	}
	d.Actors[0] = "bob"
	d.Steps[0].ID = "changed"
	d.Steps[0].Inputs["count"].Value[0] = '9'
	delete(d.Steps[0].Inputs, "ready")
	if w.Actors[0] != "member" || w.Steps[0].ID != "start" || string(w.Steps[0].Inputs["count"].Value) != "0" || len(w.Steps[0].Inputs) != 2 {
		t.Fatal("compiled sequence aliases caller memory")
	}
	if w.Cost != 7 || !slices.Equal(w.Required, []string{"check", "other"}) {
		t.Fatalf("plan: %+v", w)
	}
	for i := range tools {
		tools[i].CredentialVersion = 0
	}
	results, err := Synthetic(w, tools)
	if err != nil || len(results) != 3 {
		t.Fatalf("synthetic: %+v %v", results, err)
	}
	for i, r := range results {
		step := w.Steps[i]
		if r.Step != step.ID || r.ToolID != step.ToolID || r.Digest != step.Digest || string(r.Output) != `{"count":0,"ready":false}` {
			t.Fatalf("result %d: %+v", i, r)
		}
	}
	tools[1].State = "disabled"
	if out, err := Synthetic(w, tools); err == nil || out != nil {
		t.Fatal("synthetic ignored current review")
	}
}

func TestCompileRejectsInvalidDefinitions(t *testing.T) {
	for name, change := range map[string]func(*Definition, *Tool){
		"identifier": func(d *Definition, _ *Tool) { d.ID = "untrusted()" },
		"version":    func(d *Definition, _ *Tool) { d.Version = 1 << 31 },
		"empty":      func(d *Definition, _ *Tool) { d.Steps = nil },
		"size": func(d *Definition, _ *Tool) {
			for i := 0; i < 19; i++ {
				s := d.Steps[0]
				s.ID = string(rune('a' + i))
				d.Steps = append(d.Steps, s)
			}
			d.Budget = 300
		},
		"duplicate ID": func(d *Definition, _ *Tool) { d.Steps[1].ID = "start" },
		"timeout":      func(d *Definition, _ *Tool) { d.Steps[1].Timeout = 16; d.Budget = 300 },
		"budget":       func(d *Definition, _ *Tool) { d.Budget = 4 },
		"no actors":    func(d *Definition, _ *Tool) { d.Actors = nil },
		"server scope": func(_ *Definition, t *Tool) { t.ServerActors = []string{"else"} },
		"tool scope":   func(_ *Definition, t *Tool) { t.ToolActors = []string{"else"} },
		"wildcard": func(d *Definition, t *Tool) {
			d.Actors = []string{"*"}
			t.ServerActors = d.Actors
			t.ToolActors = d.Actors
		},
		"unchecked tool": func(d *Definition, _ *Tool) { d.Steps[1].ToolID = d.ID },
		"drift":          func(d *Definition, _ *Tool) { d.Steps[1].Digest = strings.Repeat("0", 64) },
		"quarantine":     func(_ *Definition, t *Tool) { t.State = "quarantined" },
		"missing":        func(d *Definition, _ *Tool) { delete(d.Steps[1].Inputs, "count") },
		"extra":          func(d *Definition, _ *Tool) { d.Steps[1].Inputs["code"] = Input{Value: json.RawMessage("true")} },
		"bad type":       func(d *Definition, _ *Tool) { d.Steps[0].Inputs["count"] = Input{Value: json.RawMessage("false")} },
		"self":           func(d *Definition, _ *Tool) { d.Steps[1].Inputs["count"] = Input{From: "end", Field: "count"} },
		"bad reference":  func(d *Definition, _ *Tool) { d.Steps[1].Inputs["count"] = Input{From: "start", Field: "missing"} },
		"type mismatch":  func(d *Definition, _ *Tool) { d.Steps[1].Inputs["count"] = Input{From: "start", Field: "ready"} },
		"ambiguous": func(d *Definition, _ *Tool) {
			d.Steps[1].Inputs["count"] = Input{From: "start", Field: "count", Value: json.RawMessage("1")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, tools, _ := fixture()
			change(&d, &tools[0])
			if _, err := Compile(d, tools); err == nil {
				t.Error("accepted invalid definition")
			}
		})
	}
	for _, change := range [][2]string{
		{`"readOnlyHint":true`, `"readOnlyHint":false`},
		{`"readOnlyHint":true`, `"readOnlyHint":true,"destructiveHint":true`},
		{`"readOnlyHint":true`, `"readOnlyHint":true,"effect":"write"`},
		{`"additionalProperties":false`, `"additionalProperties":true`},
		{`"integer"`, `"string"`},
		{`"required":["count","ready"]`, `"required":[]`},
	} {
		d, tools, _ := fixture()
		tools[0].Definition = json.RawMessage(strings.ReplaceAll(string(tools[0].Definition), change[0], change[1]))
		if _, err := Compile(d, tools); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
}

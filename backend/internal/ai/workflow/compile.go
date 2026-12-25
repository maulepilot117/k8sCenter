package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	mcp "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"
	strictjson "sigs.k8s.io/json"
)

var (
	errInvalid = errors.New("invalid workflow definition or review")
	identifier = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	digest     = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func strict(raw []byte, dst any) bool {
	failures, err := strictjson.UnmarshalStrict(raw, dst)
	return err == nil && len(failures) == 0
}

// UnmarshalJSON distinguishes absent fields from explicit nulls or empty
// strings. Either form must be complete, with no additional keys.
func (in *Input) UnmarshalJSON(raw []byte) error {
	var obj map[string]json.RawMessage
	if !strict(raw, &obj) {
		return errInvalid
	}
	if value, ok := obj["value"]; ok && len(obj) == 1 && literalKind(value) != "" {
		*in = Input{Value: value}
		return nil
	}
	var src Input
	if len(obj) != 2 || !strict(obj["from"], &src.From) || !strict(obj["field"], &src.Field) || src.From == "" || src.Field == "" {
		return errInvalid
	}
	*in = src
	return nil
}

func literalKind(raw json.RawMessage) string {
	var value any
	if !strict(raw, &value) {
		return ""
	}
	switch v := value.(type) {
	case bool:
		return "boolean"
	case int64:
		const maxSafe = 1<<53 - 1
		if v >= -maxSafe && v <= maxSafe {
			return "integer"
		}
	}
	return ""
}

// A typed view of MCP's closed, required-only object schemas. The registry
// verifies identifiers and the canonical review digest before compilation.
type shape struct {
	Type       string `json:"type"`
	Properties map[string]struct {
		Type string `json:"type"`
	} `json:"properties"`
	Required   []string `json:"required"`
	Additional *bool    `json:"additionalProperties"`
}

func (s shape) valid() bool {
	if s.Type != "object" || s.Additional == nil || *s.Additional || s.Required == nil || s.Properties == nil || len(s.Properties) > 16 || len(s.Required) != len(s.Properties) {
		return false
	}
	for i, key := range s.Required {
		kind := s.Properties[key].Type
		if key == "" || slices.Contains(s.Required[:i], key) || (kind != "boolean" && kind != "integer") {
			return false
		}
	}
	return true
}

type adapter struct {
	Name   string         `json:"name"`
	Hints  map[string]any `json:"annotations"`
	Input  shape          `json:"inputSchema"`
	Output shape          `json:"outputSchema"`
}

func (a adapter) readOnly() bool {
	if a.Hints["readOnlyHint"] != true {
		return false
	}
	for k, v := range a.Hints {
		switch k {
		case "readOnlyHint", "idempotentHint":
			if v != true {
				return false
			}
		case "destructiveHint", "openWorldHint":
			if v != false {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func reviewed(t Tool, actors []string) (adapter, error) {
	var a adapter
	if t.ID == "" || t.State != "active" || t.Reviewer == "" || t.ServerReview == "" || t.ToolReview == "" || t.Protocol != mcp.Protocol ||
		!digest.MatchString(t.Digest) || len(t.Definition) > 16<<10 || !strict(t.Definition, &a) || a.Name == "" || a.Name != t.Name ||
		!a.readOnly() || !a.Input.valid() || !a.Output.valid() || len(a.Output.Required) == 0 {
		return adapter{}, errInvalid
	}
	for _, id := range actors {
		if !slices.Contains(t.ServerActors, id) || !slices.Contains(t.ToolActors, id) {
			return adapter{}, errInvalid
		}
	}
	return a, nil
}

type plan struct {
	Workflow
	adapters map[string]adapter
}

// Compile freezes a sequence against the supplied approved MCP revisions.
// No workflow or expression can be a target. Only earlier outputs are in scope.
func Compile(def Definition, allowed []Tool) (Workflow, error) {
	p, err := compile(def, allowed)
	return p.Workflow, err
}

func compile(def Definition, allowed []Tool) (plan, error) {
	if !identifier.MatchString(def.ID) || def.Version < 1 || def.Version > math.MaxInt32 || def.Budget < 1 || def.Budget > 300 ||
		len(def.Steps) < 1 || len(def.Steps) > 20 || len(def.Actors) < 1 || len(def.Actors) > 64 {
		return plan{}, errInvalid
	}
	for i, id := range def.Actors {
		if id == "" || len(id) > 256 || strings.TrimSpace(id) != id || strings.Contains(id, "*") || strings.IndexFunc(id, unicode.IsControl) >= 0 || slices.Contains(def.Actors[:i], id) {
			return plan{}, errInvalid
		}
	}
	tools := make(map[string]Tool, len(allowed))
	for _, tool := range allowed {
		if _, exists := tools[tool.ID]; exists {
			return plan{}, errInvalid
		}
		tools[tool.ID] = tool
	}
	def.Actors = slices.Clone(def.Actors)
	def.Steps = slices.Clone(def.Steps)
	p := plan{Workflow: Workflow{Definition: def}, adapters: make(map[string]adapter)}
	outputs := make(map[string]shape)
	for i, s := range def.Steps {
		tool, ok := tools[s.ToolID]
		if !ok || tool.Digest != s.Digest || !identifier.MatchString(s.ID) || outputs[s.ID].Properties != nil ||
			s.Timeout < 1 || s.Timeout > 15 || s.Inputs == nil || p.Cost+s.Timeout > def.Budget {
			return plan{}, errInvalid
		}
		a, exists := p.adapters[s.ToolID]
		if !exists {
			var err error
			a, err = reviewed(tool, def.Actors)
			if err != nil {
				return plan{}, err
			}
			p.adapters[s.ToolID] = a
			p.Required = append(p.Required, s.ToolID)
		}
		if len(s.Inputs) != len(a.Input.Required) {
			return plan{}, errInvalid
		}
		inputs := make(map[string]Input, len(s.Inputs))
		for key, prop := range a.Input.Properties {
			in := s.Inputs[key]
			if in.Value != nil {
				if in.From != "" || in.Field != "" || literalKind(in.Value) != prop.Type {
					return plan{}, errInvalid
				}
				in.Value = bytes.Clone(in.Value)
			} else if outputs[in.From].Properties[in.Field].Type != prop.Type {
				return plan{}, errInvalid
			}
			inputs[key] = in
		}
		p.Steps[i].Inputs = inputs
		outputs[s.ID] = a.Output
		p.Cost += s.Timeout
	}
	return p, nil
}

func recheck(w Workflow, allowed []Tool) (plan, error) {
	p, err := compile(w.Definition, allowed)
	if err != nil || p.Cost != w.Cost || !slices.Equal(p.Required, w.Required) {
		return plan{}, errInvalid
	}
	return p, nil
}

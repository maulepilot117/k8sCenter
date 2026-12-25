package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kubecenter/kubecenter/internal/ai"
	strictjson "sigs.k8s.io/json"
)

var (
	errInvalid   = errors.New("unsupported MCP definition or value")
	identifier   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	opaqueBearer = regexp.MustCompile(`^[A-Za-z0-9_~+/-]+={0,2}$`)
	appIdentity  = regexp.MustCompile(`(?i)^([a-f0-9]{32}|[a-f0-9]{64})$`)
)

// ValidateToken permits only a dedicated opaque credential. The grammar
// excludes JWTs as well as the app's hex session and refresh token formats.
func ValidateToken(token string) error {
	if len(token) < 16 || len(token) > 2048 || !opaqueBearer.MatchString(token) || appIdentity.MatchString(token) {
		return errInvalid
	}
	return nil
}

func validName(s string) bool {
	switch strings.ToLower(s) {
	case "prototype", "constructor", "tostring", "valueof", "hasownproperty":
		return false
	}
	return identifier.MatchString(s) && ai.SafeMCPIdentifier(s)
}

type object = map[string]any

// Case-sensitive keys, no duplicate keys (including in nested objects) and
// no floating-point coercion of integers. Keep parser errors out of logs.
func decodeObject(raw []byte) (object, error) {
	if !utf8.Valid(raw) {
		return nil, errInvalid
	}
	var obj object
	if failures, err := strictjson.UnmarshalStrict(raw, &obj); err != nil || len(failures) > 0 || obj == nil {
		return nil, errInvalid
	}
	return obj, nil
}

const maxSafeInteger = 1<<53 - 1

// A closed subset makes each consent screen exhaustive. No references,
// defaults, extra properties or header annotations can alter what is sent.
type schema map[string]string

func parseSchema(raw any) (schema, error) {
	o, _ := raw.(object)
	props, _ := o["properties"].(object)
	required, _ := o["required"].([]any)
	if len(o) != 4 || o["type"] != "object" || o["additionalProperties"] != false || props == nil || required == nil || len(props) > 16 || len(required) != len(props) {
		return nil, errInvalid
	}
	fields := make(schema, len(props))
	for _, item := range required {
		key, _ := item.(string)
		field, _ := props[key].(object)
		kind, _ := field["type"].(string)
		if !validName(key) || fields[key] != "" || len(field) != 1 || (kind != "integer" && kind != "boolean") {
			return nil, errInvalid
		}
		fields[key] = kind
	}
	return fields, nil
}

func (fields schema) accepts(values object) bool {
	if values == nil || len(values) != len(fields) {
		return false
	}
	for key, kind := range fields {
		switch v := values[key].(type) {
		case int64:
			if kind != "integer" || v < -maxSafeInteger || v > maxSafeInteger {
				return false
			}
		case bool:
			if kind != "boolean" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type definition struct {
	name, digest  string
	input, output schema
}

func parseDefinition(o object) (definition, error) {
	name, _ := o["name"].(string)
	hints, _ := o["annotations"].(object)
	if len(o) != 4 || !validName(name) || hints["readOnlyHint"] != true {
		return definition{}, errInvalid
	}
	for key, value := range hints {
		switch key {
		case "readOnlyHint", "idempotentHint":
			if value != true {
				return definition{}, errInvalid
			}
		case "destructiveHint", "openWorldHint":
			if value != false {
				return definition{}, errInvalid
			}
		default:
			return definition{}, errInvalid
		}
	}
	input, err := parseSchema(o["inputSchema"])
	if err != nil {
		return definition{}, err
	}
	output, err := parseSchema(o["outputSchema"])
	if err != nil || len(output) == 0 {
		return definition{}, errInvalid
	}
	// All accepted strings are ASCII and all maps encode in sorted key order.
	// Keep the complete definition, including the order of each required list.
	canonical, err := json.Marshal(o)
	if err != nil {
		return definition{}, errInvalid
	}
	sum := sha256.Sum256(canonical)
	return definition{name, hex.EncodeToString(sum[:]), input, output}, nil
}

func readDefinition(raw json.RawMessage) (definition, error) {
	if len(raw) > 16<<10 {
		return definition{}, errInvalid
	}
	obj, err := decodeObject(raw)
	if err != nil {
		return definition{}, err
	}
	return parseDefinition(obj)
}

// ValidateDefinition returns the name and canonical digest of the exact review.
func ValidateDefinition(raw json.RawMessage) (name, digest string, err error) {
	d, err := readDefinition(raw)
	return d.name, d.digest, err
}

func checkedArgs(tool Tool, raw json.RawMessage) (definition, object, error) {
	d, err := readDefinition(tool.Definition)
	if err != nil || d.name != tool.Name || d.digest != tool.Digest || tool.Protocol != Protocol || len(raw) > 4096 {
		return definition{}, nil, errInvalid
	}
	args, err := decodeObject(raw)
	if err != nil || !d.input.accepts(args) {
		return definition{}, nil, errInvalid
	}
	return d, args, nil
}

// ValidateArgs binds user input to the stored, reviewed definition.
func ValidateArgs(tool Tool, raw json.RawMessage) error {
	_, _, err := checkedArgs(tool, raw)
	return err
}

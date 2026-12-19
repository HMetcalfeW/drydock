package mockllm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
)

const (
	structuredInvalidMarker = "DRYDOCK-MOCK-STRUCTURED-INVALID"
	structuredInvalidJSON   = `{"drydock_mock_invalid":true}`
	maxSchemaDepth          = 16
	maxSchemaNodes          = 256
)

var unsupportedConstraintKeywords = []string{
	"allOf", "oneOf", "not",
	"minLength", "maxLength",
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minItems", "maxItems", "uniqueItems",
	"minProperties", "maxProperties",
	"if", "then", "else",
	"dependentRequired", "dependentSchemas",
	"patternProperties", "propertyNames", "contains",
}

type responseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *jsonSchemaFormat `json:"json_schema"`
}

type jsonSchemaFormat struct {
	Name   string          `json:"name"`
	Strict *bool           `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

func decodeSingleJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return v, nil
}

// decodeSingleJSONFloat decodes without UseNumber so canonicalJSONSHA256
// matches kagent v1.0.1's float64 JSON canonicalization for numeric literals
// such as 1, 1.0, and 1e0.
func decodeSingleJSONFloat(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return v, nil
}

func canonicalJSONSHA256(raw []byte) (string, bool) {
	v, err := decodeSingleJSONFloat(raw)
	if err != nil {
		return "", false
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), true
}

// prepareStructuredOutput validates req.ResponseFormat, builds bounded stats
// metadata, and (for type "json_schema") validates and synthesizes the reply
// before checking DRYDOCK-MOCK-STRUCTURED-INVALID. Errors return before any
// stats are recorded so HTTP 400 requests leave /stats completely unchanged.
func prepareStructuredOutput(req *chatRequest, lastMsg json.RawMessage) (StructuredOutputLast, string, error) {
	rf := req.ResponseFormat
	summary := StructuredOutputLast{Type: rf.Type}
	if rf.Type != "json_schema" {
		if rf.JSONSchema != nil {
			summary.Name = rf.JSONSchema.Name
			summary.Strict = cloneBoolPtr(rf.JSONSchema.Strict)
			if len(bytes.TrimSpace(rf.JSONSchema.Schema)) > 0 {
				if digest, ok := canonicalJSONSHA256(rf.JSONSchema.Schema); ok {
					summary.SchemaSHA256 = digest
				}
			}
		}
		return summary, "", nil
	}

	if rf.JSONSchema == nil || len(bytes.TrimSpace(rf.JSONSchema.Schema)) == 0 {
		return StructuredOutputLast{}, "", errors.New("response_format.json_schema.schema is required")
	}
	doc, err := decodeSingleJSON(rf.JSONSchema.Schema)
	if err != nil {
		return StructuredOutputLast{}, "", errors.New("response_format.json_schema.schema is not valid JSON")
	}
	root, ok := doc.(map[string]any)
	if !ok || len(root) == 0 {
		return StructuredOutputLast{}, "", errors.New("response_format.json_schema.schema must be a non-empty JSON object")
	}
	digest, ok := canonicalJSONSHA256(rf.JSONSchema.Schema)
	if !ok {
		return StructuredOutputLast{}, "", errors.New("response_format.json_schema.schema could not be canonicalized")
	}

	content, err := synthesizeFromRoot(root, req.Model)
	if err != nil {
		return StructuredOutputLast{}, "", err
	}

	summary.Name = rf.JSONSchema.Name
	summary.Strict = cloneBoolPtr(rf.JSONSchema.Strict)
	summary.SchemaSHA256 = digest

	if bytes.Contains(lastMsg, []byte(structuredInvalidMarker)) {
		return summary, structuredInvalidJSON, nil
	}
	return summary, content, nil
}

type schemaSynth struct {
	root   map[string]any
	model  string
	nodes  int
	active map[string]bool
}

func synthesizeFromRoot(root map[string]any, model string) (string, error) {
	s := &schemaSynth{
		root:   root,
		model:  model,
		active: make(map[string]bool),
	}
	val, err := s.value(root, 0)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(val)
	if err != nil {
		return "", errors.New("could not marshal synthesized structured output")
	}
	return string(data), nil
}

func (s *schemaSynth) value(node map[string]any, depth int) (any, error) {
	if depth > maxSchemaDepth {
		return nil, errors.New("response_format.json_schema.schema exceeds maximum depth")
	}
	s.nodes++
	if s.nodes > maxSchemaNodes {
		return nil, errors.New("response_format.json_schema.schema exceeds maximum node count")
	}
	if rawRef, hasRef := node["$ref"]; hasRef {
		return s.resolveAndSynthRef(rawRef, depth)
	}
	if v, hasConst := node["const"]; hasConst {
		if err := checkPattern(node, v); err != nil {
			return nil, err
		}
		return v, nil
	}
	if rawEnum, hasEnum := node["enum"]; hasEnum {
		vals, ok := rawEnum.([]any)
		if !ok || len(vals) == 0 {
			return nil, errors.New("response_format.json_schema.schema enum must be a non-empty array")
		}
		if err := checkPattern(node, vals[0]); err != nil {
			return nil, err
		}
		return vals[0], nil
	}
	for _, kw := range unsupportedConstraintKeywords {
		if _, exists := node[kw]; exists {
			return nil, errors.New("response_format.json_schema.schema uses an unsupported constraint keyword")
		}
	}
	if rawAnyOf, hasAnyOf := node["anyOf"]; hasAnyOf {
		branches, ok := rawAnyOf.([]any)
		if !ok || len(branches) == 0 {
			return nil, errors.New("response_format.json_schema.schema anyOf must be a non-empty array")
		}
		first, ok := branches[0].(map[string]any)
		if !ok {
			return nil, errors.New("response_format.json_schema.schema anyOf branch must be an object")
		}
		return s.value(first, depth+1)
	}
	typ, err := resolveSchemaType(node)
	if err != nil {
		return nil, err
	}
	if _, hasPattern := node["pattern"]; hasPattern && typ != "string" {
		return nil, errors.New("response_format.json_schema.schema pattern requires string type")
	}
	switch typ {
	case "object":
		return s.synthObject(node, depth)
	case "array":
		return s.synthArray(node, depth)
	case "string":
		return s.synthString(node)
	case "integer":
		return int64(1), nil
	case "number":
		return 1.5, nil
	case "boolean":
		return true, nil
	case "null":
		return nil, nil
	default:
		return nil, errors.New("response_format.json_schema.schema contains an unsupported type")
	}
}

func (s *schemaSynth) resolveAndSynthRef(rawRef any, depth int) (any, error) {
	ref, ok := rawRef.(string)
	if !ok {
		return nil, errors.New("response_format.json_schema.schema $ref must be a string")
	}
	if s.active[ref] {
		return nil, errors.New("response_format.json_schema.schema contains cyclic $ref")
	}
	target, err := s.resolveDef(ref)
	if err != nil {
		return nil, err
	}
	s.active[ref] = true
	defer delete(s.active, ref)
	return s.value(target, depth+1)
}

func (s *schemaSynth) resolveDef(ref string) (map[string]any, error) {
	name, ok := strings.CutPrefix(ref, "#/$defs/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return nil, errors.New("response_format.json_schema.schema $ref must target #/$defs/<name>")
	}
	// RFC 6901 unescaping: ~1 before ~0 so ~01 becomes ~1 rather than /.
	name = strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")
	defs, ok := s.root["$defs"].(map[string]any)
	if !ok {
		return nil, errors.New("response_format.json_schema.schema missing $defs")
	}
	target, ok := defs[name].(map[string]any)
	if !ok {
		return nil, errors.New("response_format.json_schema.schema $ref target not found")
	}
	return target, nil
}

func isSupportedSchemaType(typ string) bool {
	switch typ {
	case "object", "array", "string", "integer", "number", "boolean", "null":
		return true
	default:
		return false
	}
}

func resolveSchemaType(node map[string]any) (string, error) {
	rawType, hasType := node["type"]
	if !hasType {
		if _, ok := node["properties"]; ok {
			return "object", nil
		}
		if _, ok := node["required"]; ok {
			return "object", nil
		}
		if _, ok := node["items"]; ok {
			return "array", nil
		}
		return "", errors.New("response_format.json_schema.schema node requires a supported type")
	}
	switch t := rawType.(type) {
	case string:
		if t == "" {
			return "", errors.New("response_format.json_schema.schema type must not be empty")
		}
		if !isSupportedSchemaType(t) {
			return "", errors.New("response_format.json_schema.schema contains an unsupported type")
		}
		return t, nil
	case []any:
		if len(t) == 0 {
			return "", errors.New("response_format.json_schema.schema type array must not be empty")
		}
		chosen := ""
		sawNull := false
		for _, elem := range t {
			name, ok := elem.(string)
			if !ok || name == "" {
				return "", errors.New("response_format.json_schema.schema type array entries must be non-empty strings")
			}
			if !isSupportedSchemaType(name) {
				return "", errors.New("response_format.json_schema.schema contains an unsupported type")
			}
			if name == "null" {
				sawNull = true
				continue
			}
			if chosen == "" {
				chosen = name
			}
		}
		if chosen != "" {
			return chosen, nil
		}
		if sawNull {
			return "null", nil
		}
		return "", errors.New("response_format.json_schema.schema type array has no supported type")
	default:
		return "", errors.New("response_format.json_schema.schema type must be a string or array of strings")
	}
}

func (s *schemaSynth) synthObject(node map[string]any, depth int) (map[string]any, error) {
	var props map[string]any
	if rawProps, ok := node["properties"]; ok {
		props, ok = rawProps.(map[string]any)
		if !ok {
			return nil, errors.New("response_format.json_schema.schema properties must be an object")
		}
	}
	keySet := make(map[string]struct{}, len(props))
	for k := range props {
		keySet[k] = struct{}{}
	}
	if rawReq, ok := node["required"]; ok {
		reqList, ok := rawReq.([]any)
		if !ok {
			return nil, errors.New("response_format.json_schema.schema required must be an array")
		}
		for _, elem := range reqList {
			k, ok := elem.(string)
			if !ok {
				return nil, errors.New("response_format.json_schema.schema required entries must be strings")
			}
			keySet[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	additionalFalse := false
	var additionalSchema map[string]any
	if rawAP, hasAP := node["additionalProperties"]; hasAP {
		switch ap := rawAP.(type) {
		case bool:
			additionalFalse = !ap
		case map[string]any:
			additionalSchema = ap
		default:
			return nil, errors.New("response_format.json_schema.schema additionalProperties must be a boolean or object")
		}
	}

	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if rawSub, exists := props[k]; exists {
			sub, ok := rawSub.(map[string]any)
			if !ok {
				return nil, errors.New("response_format.json_schema.schema property must be an object")
			}
			v, err := s.value(sub, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = v
			continue
		}
		if additionalFalse {
			return nil, errors.New("response_format.json_schema.schema required key disallowed by additionalProperties: false")
		}
		if additionalSchema != nil {
			v, err := s.value(additionalSchema, depth+1)
			if err != nil {
				return nil, err
			}
			out[k] = v
			continue
		}
		s.nodes++
		if s.nodes > maxSchemaNodes {
			return nil, errors.New("response_format.json_schema.schema exceeds maximum node count")
		}
		out[k] = replyMarker + s.model
	}
	return out, nil
}

func (s *schemaSynth) synthArray(node map[string]any, depth int) ([]any, error) {
	rawItems, hasItems := node["items"]
	if !hasItems {
		return []any{}, nil
	}
	itemsMap, ok := rawItems.(map[string]any)
	if !ok || len(itemsMap) == 0 {
		return []any{}, nil
	}
	// Terminate recursive array references (e.g. tree children) cleanly with an empty array.
	if ref, isRef := itemsMap["$ref"].(string); isRef && s.active[ref] {
		return []any{}, nil
	}
	item, err := s.value(itemsMap, depth+1)
	if err != nil {
		return nil, err
	}
	return []any{item}, nil
}

func (s *schemaSynth) synthString(node map[string]any) (string, error) {
	candidate := replyMarker + s.model
	if rawFormat, hasFormat := node["format"]; hasFormat {
		format, ok := rawFormat.(string)
		if !ok {
			return "", errors.New("response_format.json_schema.schema format must be a string")
		}
		switch format {
		case "date-time":
			candidate = "2026-01-01T00:00:00Z"
		case "date":
			candidate = "2026-01-01"
		case "time":
			candidate = "00:00:00Z"
		case "email":
			candidate = "mock@example.test"
		case "uri":
			candidate = "https://example.test/mock"
		case "uuid":
			candidate = "00000000-0000-4000-8000-000000000000"
		case "ipv4":
			candidate = "192.0.2.1"
		case "ipv6":
			candidate = "2001:db8::1"
		case "hostname":
			candidate = "mock.example.test"
		default:
			return "", errors.New("response_format.json_schema.schema contains an unsupported string format")
		}
	}
	if err := checkPattern(node, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

func checkPattern(node map[string]any, val any) error {
	rawPattern, hasPattern := node["pattern"]
	if !hasPattern {
		return nil
	}
	pat, ok := rawPattern.(string)
	if !ok {
		return errors.New("response_format.json_schema.schema pattern must be a string")
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return errors.New("response_format.json_schema.schema contains an invalid regular expression")
	}
	str, ok := val.(string)
	if !ok {
		return errors.New("response_format.json_schema.schema pattern requires string type")
	}
	if !re.MatchString(str) {
		return errors.New("response_format.json_schema.schema string pattern cannot be satisfied by mock synthesizer")
	}
	return nil
}

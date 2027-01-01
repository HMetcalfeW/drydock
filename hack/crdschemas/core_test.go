package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// coreSchema has a description wherever a published schema can have one, and the names that only look
// like one: a property called description, and that key inside enum and default values.
const coreSchema = `{
 "description": "root",
 "type": "object",
 "required": ["spec"],
 "properties": {
  "metadata": {"type": ["object", "null"], "description": "meta", "additionalProperties": false,
   "properties": {"description": {"type": "string", "description": "a property of that name"}}},
  "spec": {"type": "object", "description": "spec", "additionalProperties": false, "required": ["ports"],
   "properties": {
    "ports": {"type": "array", "items": {"type": "object", "description": "port", "required": ["port"],
     "additionalProperties": false, "properties": {"port": {"type": "integer", "description": "n"}}}},
    "labels": {"type": "object", "additionalProperties": {"type": "string", "description": "value"}},
    "size": {"oneOf": [{"type": "string", "description": "s"}, {"type": "integer", "description": "i"}]},
    "big": {"type": "integer", "maximum": 9223372036854775807},
    "mode": {"enum": [{"description": "kept"}], "default": {"description": "kept"}}
   }}
 }
}`

func compile(t *testing.T, schema []byte) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	c.UseLoader(nil)
	require.NoError(t, c.AddResource("mem:///schema.json", doc))
	compiled, err := c.Compile("mem:///schema.json")
	require.NoError(t, err)
	return compiled
}

func TestStripDocumentKeepsEveryVerdict(t *testing.T) {
	stripped, err := stripDocument([]byte(coreSchema))
	require.NoError(t, err)
	original, without := compile(t, []byte(coreSchema)), compile(t, stripped)

	tests := []struct {
		name  string
		doc   string
		valid bool
	}{
		{"valid", `{"spec":{"ports":[{"port":1}],"labels":{"a":"b"},"size":"x"}}`, true},
		{"valid with a description property", `{"metadata":{"description":"d"},"spec":{"ports":[]}}`, true},
		{"valid enum object", `{"spec":{"ports":[],"mode":{"description":"kept"}}}`, true},
		{"other enum value", `{"spec":{"ports":[],"mode":{}}}`, false},
		{"unknown field", `{"spec":{"ports":[],"bogus":1}}`, false},
		{"unknown field in an item", `{"spec":{"ports":[{"port":1,"bogus":1}]}}`, false},
		{"wrong type", `{"spec":{"ports":[{"port":"1"}]}}`, false},
		{"wrong type of a map value", `{"spec":{"ports":[],"labels":{"a":1}}}`, false},
		{"wrong type under oneOf", `{"spec":{"ports":[],"size":true}}`, false},
		{"wrong type of the description property", `{"metadata":{"description":1},"spec":{"ports":[]}}`, false},
		{"above the maximum", `{"spec":{"ports":[],"big":9223372036854775808}}`, false},
		{"missing required field", `{}`, false},
		{"missing required field in an item", `{"spec":{"ports":[{}]}}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader([]byte(tc.doc)))
			require.NoError(t, err)
			assert.Equal(t, tc.valid, original.Validate(doc) == nil, "original")
			assert.Equal(t, tc.valid, without.Validate(doc) == nil, "stripped")
		})
	}
}

func TestStripDocumentRemovesOnlyAnnotations(t *testing.T) {
	stripped, err := stripDocument([]byte(coreSchema))
	require.NoError(t, err)
	assert.Equal(t, 2, bytes.Count(stripped, []byte(`"description": "kept"`)), "enum and default values are data")
	assert.Equal(t, 3, bytes.Count(stripped, []byte(`"description"`)), "those two and the property's name, no annotation")
	assert.Contains(t, string(stripped), "9223372036854775807", "a number is written as published")

	var schema map[string]any
	require.NoError(t, json.Unmarshal(stripped, &schema))
	again, err := stripDocument(stripped)
	require.NoError(t, err)
	assert.Equal(t, string(stripped), string(again), "stable output")
}

func TestStripDocumentRefuses(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", "EOF"},
		{"an error page", "<html>429</html>", "invalid character"},
		{"truncated", `{"properties":{"a":{`, "unexpected EOF"},
		{"not an object", `[1]`, "cannot unmarshal"},
		{"a schema that accepts everything", `{}`, "not an object schema"},
		{"no properties", `{"type":"object","properties":{}}`, "not an object schema"},
		{"data after it", `{"properties":{"a":{}}} {}`, "data after the schema"},
		{"a reference", `{"properties":{"a":{"$ref":"https://example.com/s.json"}}}`, "$ref"},
		{"a reference in items", `{"properties":{"a":{"items":{"$ref":"x.json"}}}}`, "$ref"},
		{"a reference under anyOf", `{"properties":{"a":{"anyOf":[{"$ref":"x.json"}]}}}`, "$ref"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stripDocument([]byte(tc.in))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestStripCore(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "in", "configmap-v1.json")
	bad := filepath.Join(dir, "in", "service-v1.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(good), 0o750))
	require.NoError(t, os.WriteFile(good, []byte(coreSchema), 0o600))
	require.NoError(t, os.WriteFile(bad, []byte("{}"), 0o600))

	t.Run("writes each schema under its own name", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out")
		require.NoError(t, stripCore(out, []string{good}))
		got, err := os.ReadFile(filepath.Join(out, "configmap-v1.json")) //nolint:gosec // temp file
		require.NoError(t, err)
		want, err := stripDocument([]byte(coreSchema))
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got))
	})
	t.Run("a bad schema fails, naming its file", func(t *testing.T) {
		err := stripCore(t.TempDir(), []string{good, bad})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "service-v1.json")
	})
	t.Run("a missing file fails", func(t *testing.T) {
		assert.Error(t, stripCore(t.TempDir(), []string{filepath.Join(dir, "none.json")}))
	})
	t.Run("an output that is a file fails", func(t *testing.T) {
		assert.Error(t, stripCore(good, []string{good}))
	})
}

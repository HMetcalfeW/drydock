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
// like one: a property called description, and keywords inside an enum value.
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
    "big": {"type": "integer", "enum": [9223372036854775807]},
    "mode": {"enum": [{"description": "kept", "$ref": "data", "properties": 5}]}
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
		{"valid enum object", `{"spec":{"ports":[],"mode":{"description":"kept","$ref":"data","properties":5}}}`, true},
		{"other enum value", `{"spec":{"ports":[],"mode":{}}}`, false},
		{"unknown field", `{"spec":{"ports":[],"bogus":1}}`, false},
		{"unknown field in an item", `{"spec":{"ports":[{"port":1,"bogus":1}]}}`, false},
		{"wrong type", `{"spec":{"ports":[{"port":"1"}]}}`, false},
		{"wrong type of a map value", `{"spec":{"ports":[],"labels":{"a":1}}}`, false},
		{"wrong type under oneOf", `{"spec":{"ports":[],"size":true}}`, false},
		{"wrong type of the description property", `{"metadata":{"description":1},"spec":{"ports":[]}}`, false},
		{"valid large number", `{"spec":{"ports":[],"big":9223372036854775807}}`, true},
		{"the next large number", `{"spec":{"ports":[],"big":9223372036854775808}}`, false},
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
	assert.Contains(t, string(stripped), `"description": "kept"`, "an enum value is data")
	assert.Contains(t, string(stripped), `"$ref": "data"`, "an enum value is data")
	assert.Equal(t, 2, bytes.Count(stripped, []byte(`"description"`)), "that one and the property's name, no annotation")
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
		{"a reference", `{"properties":{"a":{"$ref":"https://example.com/s.json"}}}`, "/properties/a/$ref: unsupported"},
		{"a reference in items", `{"properties":{"a":{"items":{"$ref":"x.json"}}}}`, "/properties/a/items/$ref: unsupported"},
		{"a reference under oneOf", `{"properties":{"a":{"oneOf":[{"$ref":"x.json"}]}}}`, "/properties/a/oneOf/0/$ref: unsupported"},
		{"a reference in additionalProperties", `{"properties":{"a":{"additionalProperties":{"$ref":"x.json"}}}}`,
			"/properties/a/additionalProperties/$ref: unsupported"},
		{"a reference under propertyNames", `{"properties":{"a":{"propertyNames":{"$ref":"x.json"}}}}`,
			"/properties/a/propertyNames: unsupported keyword"},
		{"a description under if", `{"properties":{"a":{"if":{"description":"d"}}}}`, "/properties/a/if: unsupported keyword"},
		{"a keyword of the root", `{"properties":{"a":{}},"contains":{}}`, "/contains: unsupported keyword"},
		{"another $schema", `{"$schema":"https://example.com/s.json","properties":{"a":{}}}`, "/$schema: https://example.com/s.json is not"},
		{"a $schema that is no string", `{"$schema":["x"],"properties":{"a":{}}}`, "/$schema: [x] is not"},
		{"properties that are a list", `{"properties":{"a":{"properties":["x"]}}}`, "/properties/a/properties: not an object"},
		{"a property that is a number", `{"properties":{"a":{"properties":{"b":5}}}}`,
			"/properties/a/properties/b: not a schema"},
		{"oneOf that is an object", `{"properties":{"a":{"oneOf":{"type":"string"}}}}`, "/properties/a/oneOf: not a list"},
		{"a oneOf branch that is a string", `{"properties":{"a":{"oneOf":[{},"x"]}}}`, "/properties/a/oneOf/1: not a schema"},
		{"items that are a list", `{"properties":{"a":{"items":[{}]}}}`, "/properties/a/items: not a schema"},
		{"additionalProperties that is null", `{"properties":{"a":{"additionalProperties":null}}}`,
			"/properties/a/additionalProperties: not a schema"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stripDocument([]byte(tc.in))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestStripDocumentTakesTheCommittedSchemas: every keyword of the committed files is known, and stripping
// one again changes nothing.
func TestStripDocumentTakesTheCommittedSchemas(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "install", "core-schemas", "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f) //nolint:gosec // repo file
			require.NoError(t, err)
			again, err := stripDocument(data)
			require.NoError(t, err)
			assert.Equal(t, string(data), string(again))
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

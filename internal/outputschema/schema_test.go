package outputschema

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	constCanary      = "DRYDOCK-CONST-CANARY-7711"
	richStrictSchema = `{
  "$defs": {
    "item": {
      "type": "object",
      "additionalProperties": false,
      "required": ["label", "priority", "score"],
      "properties": {
        "label": {"type": "string"},
        "priority": {"type": "integer", "enum": [0, 1, 2, 100]},
        "score": {"type": "number"}
      }
    }
  },
  "type": "object",
  "additionalProperties": false,
  "required": ["kind", "ok", "items", "meta"],
  "properties": {
    "kind": {"type": "string", "const": "` + constCanary + `"},
    "ok": {"type": "boolean"},
    "items": {
      "type": "array",
      "items": {"$ref": "#/$defs/item"}
    },
    "meta": {
      "type": "object",
      "additionalProperties": false,
      "required": ["version", "note"],
      "properties": {
        "version": {"type": "integer"},
        "note": {"type": "string"}
      }
    }
  }
}`
)

func TestCompileAndValidateJSON(t *testing.T) {
	t.Parallel()
	sch, err := Compile([]byte(richStrictSchema))
	require.NoError(t, err)
	require.NotNil(t, sch)

	t.Run("valid payload", func(t *testing.T) {
		t.Parallel()
		payload := `{
			"kind": "` + constCanary + `",
			"ok": true,
			"items": [{"label": "a", "priority": 100, "score": 1.5}],
			"meta": {"version": 1, "note": "done"}
		}`
		assert.NoError(t, ValidateJSON(sch, []byte(payload)))
	})

	const inputCanary = "DRYDOCK-INPUT-CANARY-9922"
	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{"wrong const", `{"kind":"` + inputCanary + `","ok":true,"items":[],"meta":{"version":1,"note":"x"}}`},
		{"wrong enum value", `{"kind":"` + constCanary + `","ok":true,"items":[{"label":"` + inputCanary + `","priority":3,"score":1.5}],"meta":{"version":1,"note":"x"}}`},
		{"wrong type for integer", `{"kind":"` + constCanary + `","ok":true,"items":[{"label":"a","priority":1.5,"score":1.5}],"meta":{"version":1,"note":"x"}}`},
		{"extra property", `{"kind":"` + constCanary + `","ok":true,"items":[],"meta":{"version":1,"note":"x"},"` + inputCanary + `":1}`},
		{"missing required", `{"kind":"` + constCanary + `","ok":true,"items":[]}`},
		{"malformed JSON", `{"kind":"` + inputCanary},
		{"trailing JSON", `{"kind":"` + constCanary + `","ok":true,"items":[],"meta":{"version":1,"note":"x"}} {}`},
		{"trailing token with canary", `{"kind":"` + constCanary + `","ok":true,"items":[],"meta":{"version":1,"note":"x"}} ` + inputCanary},
	}
	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateJSON(sch, []byte(tc.raw))
			require.ErrorIs(t, err, ErrValidation)
			assert.NotContains(t, err.Error(), constCanary, "schema const value must never leak in validation error")
			assert.NotContains(t, err.Error(), inputCanary, "caller input must never leak in validation error")
		})
	}

	t.Run("nil schema", func(t *testing.T) {
		t.Parallel()
		assert.Error(t, ValidateJSON(nil, []byte(`{}`)))
	})
}

func TestCompileRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	const canary = "DRYDOCK-SCHEMA-CANARY-SECRET-1234"
	oversized := `{"type":"object","description":"` + strings.Repeat("a", MaxBytes) + `"}`
	require.Greater(t, len(oversized), MaxBytes)

	tests := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"under min bytes", "{}"},
		{"single char", "a"},
		{"two chars", "12"},
		{"oversized", oversized},
		{"null", "null"},
		{"padded empty object", "   {}   "},
		{"array", "[1, 2]"},
		{"string", `"hello"`},
		{"number", "12345"},
		{"boolean", "true"},
		{"invalid JSON", `{"secret":"` + canary},
		{"trailing object", `{"type":"object"} {}`},
		{"trailing garbage", `{"type":"object"} trailing`},
		{"trailing canary token", `{"type":"object"} "` + canary + `"`},
		{"trailing bare canary", `{"type":"object"} ` + canary},
		{"invalid schema keyword type", `{"type": 123, "description": "` + canary + `"}`},
		{"invalid regex with canary", `{"type":"string","pattern":"[` + canary + `"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sch, err := Compile([]byte(tc.raw))
			assert.Nil(t, sch)
			require.ErrorIs(t, err, ErrInvalidSchema)
			assert.NotContains(t, err.Error(), canary)
		})
	}
}

func TestCompileHermeticLoader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const canaryFile = "canary-secret-file.json"
	canaryPath := filepath.Join(dir, canaryFile)
	require.NoError(t, os.WriteFile(canaryPath, []byte(`{"type":"string"}`), 0o600))
	fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(canaryPath)}).String()

	tests := []struct {
		name   string
		schema string
	}{
		{"http ref", `{"$ref":"http://example.invalid/schema.json"}`},
		{"https ref", `{"$ref":"https://example.invalid/schema.json"}`},
		{"file ref to real canary", `{"$ref":` + mustQuoteJSON(t, fileURL) + `}`},
		{"relative ref bare filename", `{"$ref":"` + canaryFile + `"}`},
		{"relative ref dot slash", `{"$ref":"./` + canaryFile + `"}`},
		{
			"nested ref in properties",
			`{"type":"object","properties":{"a":{"$ref":` + mustQuoteJSON(t, fileURL) + `}}}`,
		},
		{
			"nested ref in defs",
			`{"$defs":{"ext":{"$ref":` + mustQuoteJSON(t, fileURL) + `}},"type":"object","properties":{"a":{"$ref":"#/$defs/ext"}}}`,
		},
		{
			"nested ref in items",
			`{"type":"array","items":{"$ref":` + mustQuoteJSON(t, fileURL) + `}}`,
		},
		{"custom http metaschema", `{"$schema":"http://example.invalid/meta.json","type":"object"}`},
		{"custom file metaschema", `{"$schema":` + mustQuoteJSON(t, fileURL) + `,"type":"object"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sch, err := Compile([]byte(tc.schema))
			assert.Nil(t, sch)
			require.ErrorIs(t, err, ErrExternalRef)
			assert.NotContains(t, err.Error(), canaryPath)
			assert.NotContains(t, err.Error(), canaryFile)
			assert.NotContains(t, err.Error(), "example.invalid")
		})
	}
}

func TestCompileValuesSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const canaryFile = "canary-values.json"
	canaryPath := filepath.Join(dir, canaryFile)
	require.NoError(t, os.WriteFile(canaryPath, []byte(`{"type":"string"}`), 0o600))
	fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(canaryPath)}).String()

	t.Run("valid draft-07 schema", func(t *testing.T) {
		t.Parallel()
		raw := `{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type": "object",
			"additionalProperties": false,
			"required": ["name"],
			"properties": {"name": {"type": "string"}}
		}`
		sch, err := CompileValuesSchema([]byte(raw))
		require.NoError(t, err)
		assert.NoError(t, ValidateJSON(sch, []byte(`{"name":"drydock"}`)))
		assert.ErrorIs(t, ValidateJSON(sch, []byte(`{"name":"drydock","extra":1}`)), ErrValidation)
	})

	t.Run("rejects empty and non-object", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"", "{}", "null", "[]", "{bad", `{"type":"object"} {}`} {
			sch, err := CompileValuesSchema([]byte(raw))
			assert.Nil(t, sch)
			assert.ErrorIs(t, err, ErrInvalidSchema)
		}
	})

	t.Run("rejects file ref without leaking path", func(t *testing.T) {
		t.Parallel()
		sch, err := CompileValuesSchema([]byte(`{"$ref":` + mustQuoteJSON(t, fileURL) + `}`))
		assert.Nil(t, sch)
		require.ErrorIs(t, err, ErrExternalRef)
		assert.NotContains(t, err.Error(), canaryPath)
		assert.NotContains(t, err.Error(), canaryFile)
	})
}

func TestCanonicalSHA256(t *testing.T) {
	t.Parallel()
	a := `{"b": 1, "a": {"d": true, "c": [1, 2, 1.5]}}`
	b := `{ "a" : { "c" : [ 1 , 2 , 1.5 ] , "d" : true } , "b" : 1 }`

	ha, err := CanonicalSHA256([]byte(a))
	require.NoError(t, err)
	hb, err := CanonicalSHA256([]byte(b))
	require.NoError(t, err)
	assert.Equal(t, ha, hb)

	wantSum := sha256.Sum256([]byte(`{"a":{"c":[1,2,1.5],"d":true},"b":1}`))
	assert.Equal(t, hex.EncodeToString(wantSum[:]), ha)

	t.Run("numeric normalization matches kagent float64 canonicalization", func(t *testing.T) {
		t.Parallel()
		hInt, err := CanonicalSHA256([]byte(`{"n":1}`))
		require.NoError(t, err)
		hFloat, err := CanonicalSHA256([]byte(`{"n":1.0}`))
		require.NoError(t, err)
		hSci, err := CanonicalSHA256([]byte(`{"n":1e0}`))
		require.NoError(t, err)
		wantOne := sha256.Sum256([]byte(`{"n":1}`))
		assert.Equal(t, hex.EncodeToString(wantOne[:]), hInt)
		assert.Equal(t, hInt, hFloat)
		assert.Equal(t, hInt, hSci)
	})

	for _, bad := range []string{"", "{bad", `{"a":1} {"b":2}`, `{"a":1} trailing`} {
		_, err := CanonicalSHA256([]byte(bad))
		assert.Error(t, err, bad)
	}
}

func TestEqualJSON(t *testing.T) {
	t.Parallel()
	equalCases := []struct {
		name string
		a, b string
		want bool
	}{
		{"key order and whitespace", `{"b":2,"a":1}`, `{ "a" : 1 , "b" : 2 }`, true},
		{"nested mixed types", `{"n":null,"b":false,"s":"hi","a":[0,1,2,100,1.5]}`, `{"a":[0,1,2,100,1.5],"s":"hi","b":false,"n":null}`, true},
		{"int vs float token", `{"n":1}`, `{"n":1.0}`, false},
		{"decimal vs scientific token", `{"n":1000000}`, `{"n":1e+06}`, false},
		{"64-bit precision difference", `{"n":9007199254740993}`, `{"n":9007199254740992}`, false},
		{"different bool", `true`, `false`, false},
		{"different string", `"a"`, `"b"`, false},
		{"null vs false", `null`, `false`, false},
		{"different array length", `[1,2]`, `[1]`, false},
		{"different array order", `[1,2]`, `[2,1]`, false},
		{"different object length", `{"a":1}`, `{"a":1,"b":2}`, false},
		{"different object key", `{"a":1}`, `{"b":1}`, false},
		{"array vs object", `[]`, `{}`, false},
	}
	for _, tc := range equalCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := EqualJSON([]byte(tc.a), []byte(tc.b))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	errCases := []struct {
		name string
		a, b string
	}{
		{"invalid first", `{bad`, `{}`},
		{"invalid second", `{}`, `{bad`},
		{"trailing first", `{} {}`, `{}`},
		{"trailing second", `{}`, `{} trailing`},
		{"empty first", ``, `{}`},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := EqualJSON([]byte(tc.a), []byte(tc.b))
			assert.False(t, got)
			assert.Error(t, err)
		})
	}
}

func mustQuoteJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

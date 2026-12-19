package mockllm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/outputschema"
)

func structuredChatBody(model, message string, stream bool, rf string) string {
	extra := `,"response_format":` + rf
	if stream {
		extra += `,"stream":true,"stream_options":{"include_usage":true}`
	}
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]%s}`, model, message, extra)
}

func extractChatReply(t *testing.T, resp reply, stream bool) string {
	t.Helper()
	if !stream {
		var got struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(resp.body), &got), resp.body)
		require.Len(t, got.Choices, 1)
		return got.Choices[0].Message.Content
	}
	events := sseEvents(t, resp.body)
	require.GreaterOrEqual(t, len(events), 4)
	require.Equal(t, "[DONE]", events[len(events)-1])
	var sb strings.Builder
	for _, ev := range events[:len(events)-1] {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(ev), &chunk), ev)
		for _, ch := range chunk.Choices {
			sb.WriteString(ch.Delta.Content)
		}
	}
	return sb.String()
}

func TestStructuredOutputAbsentLeavesStatsNil(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-haiku-5-5", ""), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-haiku-5-5", extractChatReply(t, resp, false))

	st := getStats(t, ts.URL)
	assert.Nil(t, st.StructuredOutput)
}

func TestStructuredOutputSynthesisAndStats(t *testing.T) {
	t.Parallel()

	const schemaA = `{
		"$defs": {
			"detail~a/b": {
				"type": "object",
				"additionalProperties": false,
				"required": ["label", "count", "ratio", "flag", "nullable", "only_null", "choice", "tag"],
				"properties": {
					"label": {"type": "string"},
					"count": {"type": "integer"},
					"ratio": {"type": "number"},
					"flag": {"type": "boolean"},
					"nullable": {"type": ["null", "string"]},
					"only_null": {"type": ["null"]},
					"choice": {"anyOf": [{"type": "integer"}, {"type": "string"}]},
					"tag": {"type": "string", "enum": ["alpha", "beta"]}
				}
			},
			"tree": {
				"type": "object",
				"additionalProperties": false,
				"required": ["name", "children"],
				"properties": {
					"name": {"type": "string"},
					"children": {"type": "array", "items": {"$ref": "#/$defs/tree"}}
				}
			}
		},
		"type": "object",
		"additionalProperties": false,
		"required": ["kind", "summary", "items", "tree", "formats", "empty_list"],
		"properties": {
			"kind": {"type": "string", "const": "mock-report"},
			"summary": {"type": "string"},
			"items": {"type": "array", "items": {"$ref": "#/$defs/detail~0a~1b"}},
			"tree": {"$ref": "#/$defs/tree"},
			"empty_list": {"type": "array"},
			"formats": {
				"type": "object",
				"additionalProperties": false,
				"required": ["dt", "d", "t", "email", "uri", "uuid", "ipv4", "ipv6", "host"],
				"properties": {
					"dt": {"type": "string", "format": "date-time"},
					"d": {"type": "string", "format": "date"},
					"t": {"type": "string", "format": "time"},
					"email": {"type": "string", "format": "email"},
					"uri": {"type": "string", "format": "uri"},
					"uuid": {"type": "string", "format": "uuid"},
					"ipv4": {"type": "string", "format": "ipv4"},
					"ipv6": {"type": "string", "format": "ipv6"},
					"host": {"type": "string", "format": "hostname"}
				}
			}
		}
	}`

	// Same schema with reordered top-level keys to prove canonical SHA-256 independence.
	var schemaObj map[string]any
	require.NoError(t, json.Unmarshal([]byte(schemaA), &schemaObj))
	reorderedSchemaBytes, err := json.Marshal(schemaObj)
	require.NoError(t, err)
	wantDigest, err := outputschema.CanonicalSHA256([]byte(schemaA))
	require.NoError(t, err)
	compiled, err := outputschema.Compile([]byte(schemaA))
	require.NoError(t, err)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			rf := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":%s}}`, schemaA)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-haiku-5-5", "produce json", stream, rf),
				map[string]string{"X-Drydock-Via": "agentgateway"})
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

			content := extractChatReply(t, resp, stream)
			require.NoError(t, outputschema.ValidateJSON(compiled, []byte(content)), content)
			assert.Contains(t, content, "DRYDOCK-MOCK-OK model=claude-haiku-5-5")

			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(content), &parsed))
			assert.Equal(t, "mock-report", parsed["kind"])
			assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-haiku-5-5", parsed["summary"])
			assert.Empty(t, parsed["empty_list"])

			tree, ok := parsed["tree"].(map[string]any)
			require.True(t, ok)
			assert.Empty(t, tree["children"], "recursive array ref must terminate with []")

			formats, ok := parsed["formats"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "2026-01-01T00:00:00Z", formats["dt"])
			assert.Equal(t, "2026-01-01", formats["d"])
			assert.Equal(t, "00:00:00Z", formats["t"])
			assert.Equal(t, "mock@example.test", formats["email"])
			assert.Equal(t, "https://example.test/mock", formats["uri"])
			assert.Equal(t, "00000000-0000-4000-8000-000000000000", formats["uuid"])
			assert.Equal(t, "192.0.2.1", formats["ipv4"])
			assert.Equal(t, "2001:db8::1", formats["ipv6"])
			assert.Equal(t, "mock.example.test", formats["host"])

			st := getStats(t, ts.URL)
			require.NotNil(t, st.StructuredOutput)
			assert.Equal(t, 1, st.StructuredOutput.Requests)
			require.NotNil(t, st.StructuredOutput.Last)
			assert.Equal(t, "json_schema", st.StructuredOutput.Last.Type)
			assert.Equal(t, "kagent_output", st.StructuredOutput.Last.Name)
			require.NotNil(t, st.StructuredOutput.Last.Strict)
			assert.True(t, *st.StructuredOutput.Last.Strict)
			assert.Equal(t, wantDigest, st.StructuredOutput.Last.SchemaSHA256)

			// Second request with reordered keys and another model yields the exact same canonical schema_sha256.
			rf2 := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"kagent_output","strict":false,"schema":%s}}`, string(reorderedSchemaBytes))
			resp2 := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-sonnet-5-5", "produce json again", stream, rf2), nil)
			require.Equal(t, http.StatusOK, resp2.StatusCode, resp2.body)
			assert.Contains(t, extractChatReply(t, resp2, stream), "DRYDOCK-MOCK-OK model=claude-sonnet-5-5")
			st2 := getStats(t, ts.URL)
			require.NotNil(t, st2.StructuredOutput)
			assert.Equal(t, 2, st2.StructuredOutput.Requests)
			require.NotNil(t, st2.StructuredOutput.Last.Strict)
			assert.False(t, *st2.StructuredOutput.Last.Strict)
			assert.Equal(t, wantDigest, st2.StructuredOutput.Last.SchemaSHA256)
		})
	}
}

func TestStructuredOutputInvalidMarker(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","additionalProperties":false,"required":["ok"],"properties":{"ok":{"type":"boolean"}}}`
	rf := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":%s}}`, schema)
	wantDigest, err := outputschema.CanonicalSHA256([]byte(schema))
	require.NoError(t, err)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-haiku-5-5", "please fail "+structuredInvalidMarker, stream, rf), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.JSONEq(t, structuredInvalidJSON, extractChatReply(t, resp, stream))

			st := getStats(t, ts.URL)
			require.NotNil(t, st.StructuredOutput)
			assert.Equal(t, 1, st.StructuredOutput.Requests)
			require.NotNil(t, st.StructuredOutput.Last)
			assert.Equal(t, wantDigest, st.StructuredOutput.Last.SchemaSHA256)
		})
	}
}

func TestStructuredOutputInferredAndRequiredOnlyKeys(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	tests := []struct {
		name   string
		schema string
		want   string
	}{
		{
			name:   "inferred object with required-only key and additionalProperties schema",
			schema: `{"required":["a"],"additionalProperties":{"type":"integer"}}`,
			want:   `{"a":1}`,
		},
		{
			name:   "inferred object with required-only key and no additionalProperties schema",
			schema: `{"required":["a"]}`,
			want:   `{"a":"DRYDOCK-MOCK-OK model=claude-haiku-5-5"}`,
		},
		{
			name:   "inferred array with non-object items",
			schema: `{"items":false}`,
			want:   `[]`,
		},
		{
			name:   "inferred object via properties",
			schema: `{"properties":{"x":{"type":"null"}}}`,
			want:   `{"x":null}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rf := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"test","schema":%s}}`, tc.schema)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-haiku-5-5", "hi", false, rf), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.JSONEq(t, tc.want, extractChatReply(t, resp, false))
		})
	}
}

func TestStructuredOutputNonJSONSchemaTypePassesThrough(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
		structuredChatBody("claude-haiku-5-5", "hi", false, `{"type":"json_object"}`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
	assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-haiku-5-5", extractChatReply(t, resp, false))

	st := getStats(t, ts.URL)
	require.NotNil(t, st.StructuredOutput)
	assert.Equal(t, 1, st.StructuredOutput.Requests)
	require.NotNil(t, st.StructuredOutput.Last)
	assert.Equal(t, "json_object", st.StructuredOutput.Last.Type)
	assert.Empty(t, st.StructuredOutput.Last.Name)
	assert.Nil(t, st.StructuredOutput.Last.Strict)
	assert.Empty(t, st.StructuredOutput.Last.SchemaSHA256)
}

func TestStructuredOutputErrorsAndBounds(t *testing.T) {
	t.Parallel()

	deepSchema := func(depth int) string {
		s := `{"type":"string"}`
		for range depth {
			s = `{"type":"object","properties":{"n":` + s + `}}`
		}
		return s
	}

	wideProps := make([]string, maxSchemaNodes+2)
	for i := range wideProps {
		wideProps[i] = fmt.Sprintf(`"p%03d":{"type":"integer"}`, i)
	}
	tooManyNodes := `{"type":"object","properties":{` + strings.Join(wideProps, ",") + `}}`

	wideReq := make([]string, maxSchemaNodes+2)
	for i := range wideReq {
		wideReq[i] = fmt.Sprintf(`"r%03d"`, i)
	}
	tooManyRequired := `{"type":"object","required":[` + strings.Join(wideReq, ",") + `]}`

	tests := []struct {
		name string
		rf   string
	}{
		{"missing json_schema", `{"type":"json_schema"}`},
		{"empty schema", `{"type":"json_schema","json_schema":{"name":"x"}}`},
		{"null schema", `{"type":"json_schema","json_schema":{"name":"x","schema":null}}`},
		{"empty object schema", `{"type":"json_schema","json_schema":{"name":"x","schema":{}}}`},
		{"array schema", `{"type":"json_schema","json_schema":{"name":"x","schema":[1,2]}}`},
		{"direct cyclic ref", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$defs":{"a":{"$ref":"#/$defs/a"}},"$ref":"#/$defs/a"}}}`},
		{"object cyclic ref", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$defs":{"a":{"type":"object","properties":{"self":{"$ref":"#/$defs/a"}}}},"$ref":"#/$defs/a"}}}`},
		{"external ref", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$ref":"file:///etc/passwd"}}}`},
		{"missing defs", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$ref":"#/$defs/a"}}}`},
		{"missing def target", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$defs":{},"$ref":"#/$defs/a"}}}`},
		{"non-string ref", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$ref":123}}}`},
		{"empty enum", `{"type":"json_schema","json_schema":{"name":"x","schema":{"enum":[]}}}`},
		{"empty anyOf", `{"type":"json_schema","json_schema":{"name":"x","schema":{"anyOf":[]}}}`},
		{"non-object anyOf branch", `{"type":"json_schema","json_schema":{"name":"x","schema":{"anyOf":[123]}}}`},
		{"missing type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"description":"none"}}}`},
		{"empty type string", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":""}}}`},
		{"empty type array", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":[]}}}`},
		{"invalid type array element", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":[1]}}}`},
		{"numeric type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":5}}}`},
		{"unsupported type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"DRYDOCK-CANARY-WIDGET"}}}`},
		{"type array with non-string tail", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":["string",123]}}}`},
		{"type array with unsupported tail", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":["string","bogus"]}}}`},
		{"required missing from properties with additionalProperties false", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","additionalProperties":false,"required":["missing"],"properties":{"present":{"type":"string"}}}}}`},
		{"invalid additionalProperties type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","additionalProperties":123,"properties":{}}}}`},
		{"unknown string format", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","format":"DRYDOCK-CANARY-FORMAT"}}}}}`},
		{"non-string format", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","format":123}}}}}`},
		{"unsatisfiable pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","pattern":"^OPS-[0-9]+$"}}}}}`},
		{"invalid regex pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","pattern":"[unclosed"}}}}}`},
		{"non-string pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","pattern":123}}}}}`},
		{"pattern on non-string type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"n":{"type":"integer","pattern":"^1$"}}}}}`},
		{"const violating pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","const":"bar","pattern":"^foo$"}}}}}`},
		{"enum violating pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","enum":["bar","foo"],"pattern":"^foo$"}}}}}`},
		{"unsupported constraint minLength", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"s":{"type":"string","minLength":500}}}}}`},
		{"unsupported constraint allOf", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","allOf":[{"required":["a"]}]}}}`},
		{"non-object properties", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":[]}}}`},
		{"non-object property value", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"a":1}}}}`},
		{"non-array required", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","required":{}}}}`},
		{"non-string required entry", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","required":[1]}}}`},
		{"excessive depth", `{"type":"json_schema","json_schema":{"name":"x","schema":` + deepSchema(maxSchemaDepth+2) + `}}`},
		{"excessive nodes", `{"type":"json_schema","json_schema":{"name":"x","schema":` + tooManyNodes + `}}`},
		{"excessive required-only nodes", `{"type":"json_schema","json_schema":{"name":"x","schema":` + tooManyRequired + `}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			before := getStats(t, ts.URL)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-haiku-5-5", "hi", false, tc.rf), nil)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, resp.body)
			assert.NotContains(t, resp.body, "DRYDOCK-CANARY-WIDGET")
			assert.NotContains(t, resp.body, "DRYDOCK-CANARY-FORMAT")
			assert.Equal(t, before, getStats(t, ts.URL), "rejected response_format must leave entire /stats snapshot unchanged")
		})
	}
}

func TestStructuredOutputPatternAndPreValidation(t *testing.T) {
	t.Parallel()

	t.Run("matching pattern succeeds for JSON and SSE", func(t *testing.T) {
		t.Parallel()
		const schema = `{"type":"object","additionalProperties":false,"required":["ok","tag"],"properties":{"ok":{"type":"string","pattern":"^DRYDOCK-MOCK-OK model=claude-haiku-5-5$"},"tag":{"type":"string","const":"OPS-42","pattern":"^OPS-[0-9]+$"}}}`
		compiled, err := outputschema.Compile([]byte(schema))
		require.NoError(t, err)
		rf := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":` + schema + `}}`

		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
				t.Parallel()
				ts, _ := newTestServer(t)
				resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
					structuredChatBody("claude-haiku-5-5", "hi", stream, rf), nil)
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
				content := extractChatReply(t, resp, stream)
				require.NoError(t, outputschema.ValidateJSON(compiled, []byte(content)), content)
			})
		}
	})

	t.Run("invalid schema rejects 400 even with invalid marker or fault across JSON and SSE", func(t *testing.T) {
		t.Parallel()
		badSchemas := []struct {
			name string
			rf   string
		}{
			{"unsupported type", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"bogus"}}}`},
			{"cyclic ref", `{"type":"json_schema","json_schema":{"name":"x","schema":{"$defs":{"a":{"$ref":"#/$defs/a"}},"$ref":"#/$defs/a"}}}`},
			{"unsatisfied pattern", `{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","properties":{"id":{"type":"string","pattern":"^OPS-[0-9]+$"}}}}}`},
		}
		msgs := []struct {
			name string
			msg  string
		}{
			{"invalid marker", structuredInvalidMarker + " force invalid"},
			{"invalid marker and fault", structuredInvalidMarker + " DRYDOCK-MOCK-FAULT status=503 until=1"},
		}
		for _, bs := range badSchemas {
			for _, m := range msgs {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t", bs.name, m.name, stream), func(t *testing.T) {
						t.Parallel()
						ts, _ := newTestServer(t)
						before := getStats(t, ts.URL)
						resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
							structuredChatBody("claude-haiku-5-5", m.msg, stream, bs.rf),
							map[string]string{"X-Drydock-Via": "agentgateway"})
						assert.Equal(t, http.StatusBadRequest, resp.StatusCode, resp.body)
						assert.Equal(t, before, getStats(t, ts.URL), "invalid schema must fail 400 without mutating any /stats counter")
					})
				}
			}
		}
	})
}

func TestStructuredOutputDigestParityFaultsAndNoLeak(t *testing.T) {
	t.Parallel()

	t.Run("numeric literals 1, 1.0, and 1e0 share canonical digest with outputschema", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		wantDigest, err := outputschema.CanonicalSHA256([]byte(`{"type":"object","properties":{"n":{"type":"number","const":1}}}`))
		require.NoError(t, err)
		for i, lit := range []string{"1", "1.0", "1e0"} {
			schema := `{"type":"object","properties":{"n":{"type":"number","const":` + lit + `}}}`
			rf := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":` + schema + `}}`
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				structuredChatBody("claude-haiku-5-5", "hi", false, rf), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			st := getStats(t, ts.URL)
			require.NotNil(t, st.StructuredOutput)
			assert.Equal(t, i+1, st.StructuredOutput.Requests)
			require.NotNil(t, st.StructuredOutput.Last)
			assert.Equal(t, wantDigest, st.StructuredOutput.Last.SchemaSHA256, "literal %s", lit)
		}
	})

	t.Run("invalid response_format does not increment or overwrite prior valid stats", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		const validSchema = `{"type":"object","additionalProperties":false,"required":["ok"],"properties":{"ok":{"type":"boolean"}}}`
		wantDigest, err := outputschema.CanonicalSHA256([]byte(validSchema))
		require.NoError(t, err)

		goodRF := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":` + validSchema + `}}`
		resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			structuredChatBody("claude-haiku-5-5", "hi", false, goodRF), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
		afterGood := getStats(t, ts.URL)

		badRF := `{"type":"json_schema","json_schema":{"name":"corrupt","strict":false,"schema":{"$defs":{"a":{"$ref":"#/$defs/a"}},"$ref":"#/$defs/a"}}}`
		badResp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			structuredChatBody("claude-haiku-5-5", "hi", false, badRF), nil)
		require.Equal(t, http.StatusBadRequest, badResp.StatusCode, badResp.body)

		st := getStats(t, ts.URL)
		assert.Equal(t, afterGood, st, "rejected request must not mutate general or structured stats")
		require.NotNil(t, st.StructuredOutput)
		assert.Equal(t, 1, st.StructuredOutput.Requests)
		require.NotNil(t, st.StructuredOutput.Last)
		assert.Equal(t, "kagent_output", st.StructuredOutput.Last.Name)
		require.NotNil(t, st.StructuredOutput.Last.Strict)
		assert.True(t, *st.StructuredOutput.Last.Strict)
		assert.Equal(t, wantDigest, st.StructuredOutput.Last.SchemaSHA256)
	})

	t.Run("fault injection retries count in structured_output stats and then synthesize", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		const schema = `{"type":"object","additionalProperties":false,"required":["ok"],"properties":{"ok":{"type":"boolean"}}}`
		compiled, err := outputschema.Compile([]byte(schema))
		require.NoError(t, err)
		wantDigest, err := outputschema.CanonicalSHA256([]byte(schema))
		require.NoError(t, err)

		rf := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":` + schema + `}}`
		body := structuredChatBody("claude-haiku-5-5", "DRYDOCK-MOCK-FAULT status=503 until=1", false, rf)

		first := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, map[string]string{"X-Retry-Attempt": "0"})
		require.Equal(t, http.StatusServiceUnavailable, first.StatusCode, first.body)
		st1 := getStats(t, ts.URL)
		require.NotNil(t, st1.StructuredOutput)
		assert.Equal(t, 1, st1.StructuredOutput.Requests)
		assert.Equal(t, wantDigest, st1.StructuredOutput.Last.SchemaSHA256)

		second := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, map[string]string{"X-Retry-Attempt": "1"})
		require.Equal(t, http.StatusOK, second.StatusCode, second.body)
		content := extractChatReply(t, second, false)
		require.NoError(t, outputschema.ValidateJSON(compiled, []byte(content)), content)
		st2 := getStats(t, ts.URL)
		require.NotNil(t, st2.StructuredOutput)
		assert.Equal(t, 2, st2.StructuredOutput.Requests)
		assert.Equal(t, wantDigest, st2.StructuredOutput.Last.SchemaSHA256)
	})

	t.Run("logs and stats never contain prompt or raw schema canaries", func(t *testing.T) {
		t.Parallel()
		ts, logs := newTestServer(t)
		const promptCanary = "PROMPT-CANARY-SECRET-4411"
		const schemaCanary = "SCHEMA-CANARY-SECRET-8822"
		schema := `{"type":"object","description":"` + schemaCanary + `","properties":{"ok":{"type":"boolean"}}}`
		rf := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":` + schema + `}}`
		resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			structuredChatBody("claude-haiku-5-5", promptCanary, false, rf), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

		rawStats := do(t, http.MethodGet, ts.URL+"/stats", "", nil)
		require.Equal(t, http.StatusOK, rawStats.StatusCode)
		assert.NotContains(t, logs.String(), promptCanary)
		assert.NotContains(t, logs.String(), schemaCanary)
		assert.NotContains(t, rawStats.body, promptCanary)
		assert.NotContains(t, rawStats.body, schemaCanary)
	})
}

func TestStructuredOutputClampsLongFieldsAndIsRaceFree(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)

	longType := strings.Repeat("t", maxModelNameLen+20)
	// Prefixing one ASCII byte shifts every 2-byte 'é' onto odd boundaries so byte
	// 128 lands mid-rune and exercises the UTF-8 continuation-byte rewind loop.
	longName := "a" + strings.Repeat("é", maxModelNameLen)
	rf := fmt.Sprintf(`{"type":%q,"json_schema":{"name":%q,"strict":true,"schema":{"type":"object","properties":{"a":{"type":"string"}}}}}`, longType, longName)
	resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
		structuredChatBody("claude-haiku-5-5", "hi", false, rf), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

	st := getStats(t, ts.URL)
	require.NotNil(t, st.StructuredOutput)
	require.NotNil(t, st.StructuredOutput.Last)
	assert.Len(t, st.StructuredOutput.Last.Type, maxModelNameLen)
	assert.Len(t, st.StructuredOutput.Last.Name, maxModelNameLen-1)
	assert.True(t, utf8.ValidString(st.StructuredOutput.Last.Name))

	const workers, perWorker = 8, 10
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			strict := id%2 == 0
			reqRF := fmt.Sprintf(`{"type":"json_schema","json_schema":{"name":"kagent_output","strict":%t,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}`, strict)
			for range perWorker {
				r, err := doErr(t.Context(), http.MethodPost, ts.URL+"/v1/chat/completions",
					structuredChatBody("claude-haiku-5-5", "hi", false, reqRF), nil)
				if assert.NoError(t, err) {
					assert.Equal(t, http.StatusOK, r.StatusCode)
				}
				_, err = doErr(t.Context(), http.MethodGet, ts.URL+"/stats", "", nil)
				assert.NoError(t, err)
			}
		}(w)
	}
	wg.Wait()

	final := getStats(t, ts.URL)
	require.NotNil(t, final.StructuredOutput)
	assert.Equal(t, 1+workers*perWorker, final.StructuredOutput.Requests)
}

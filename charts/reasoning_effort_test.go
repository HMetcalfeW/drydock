package charts_test

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	effortModel = "claude-sonnet-5-5"
	// effortInjection would add a baseUrl line to the ModelConfig if the value were written unchecked.
	effortInjection = "high\n    baseUrl: http://evil.test"
	effortPath      = "/models/" + effortModel + "/reasoningEffort"
	crdPath         = "install/crd-schemas/api.kagent.dev/modelconfig_v1alpha3.json"
)

// kagentEfforts reads the values kagent's ModelConfig accepts for spec.openAI.reasoningEffort from a CRD
// schema document. It reports an error when the field is not where kagent keeps it, so a moved field fails
// the test and cannot pass as an empty list.
func kagentEfforts(raw []byte) ([]string, error) {
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	cur := doc
	for _, key := range []string{"properties", "spec", "properties", "openAI", "properties", "reasoningEffort", "enum"} {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, errors.New("no reasoningEffort enum in the CRD schema: missing " + key)
		}
		if cur, ok = m[key]; !ok {
			return nil, errors.New("no reasoningEffort enum in the CRD schema: missing " + key)
		}
	}
	list, ok := cur.([]any)
	if !ok || len(list) == 0 {
		return nil, errors.New("the reasoningEffort enum in the CRD schema is not a list of values")
	}
	var out []string
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			return nil, errors.New("the reasoningEffort enum in the CRD schema holds a non-string")
		}
		out = append(out, s)
	}
	return out, nil
}

func committedKagentEfforts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoDir, crdPath))
	require.NoError(t, err)
	efforts, err := kagentEfforts(raw)
	require.NoError(t, err)
	return efforts
}

// withEffort appends the --set-string that gives a model an effort.
func withEffort(args []string, model, effort string) []string {
	return append(append([]string{}, args...), "--set-string", "models."+model+".reasoningEffort="+effort)
}

// stripEffort removes the reasoningEffort of the named ModelConfig, so the rest can be compared with a
// render that never had it.
func stripEffort(t *testing.T, docs []rendered, model string) []rendered {
	t.Helper()
	openAI, ok := at2(find(docs, "ModelConfig", model), "spec", "openAI").(object)
	require.True(t, ok, "ModelConfig %s has no openAI", model)
	delete(openAI, "reasoningEffort")
	return docs
}

func TestReasoningEffortRenders(t *testing.T) {
	t.Parallel()
	gateway := "http://inference-gateway." + releaseNS + ".svc.cluster.local:8080/v1"
	tests := []struct {
		name  string
		args  []string
		model string
	}{
		{"the defaults", nil, effortModel},
		{"the mock profile", mockArgs(), effortModel},
		{"the anthropic profile", []string{"-f", overlay("anthropic")}, effortModel},
		{"the bedrock profile", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, effortModel},
		{"the openrouter profile on an OpenRouter model", []string{"-f", overlay("openrouter")}, "deepseek-v4-pro"},
		{"the openrouter profile on a Claude model", []string{"-f", overlay("openrouter")}, effortModel},
		{"anthropic,openrouter on an OpenRouter model", combinationArgs(), "deepseek-v4-pro"},
		{"anthropic,openrouter on a Claude model", combinationArgs(), "claude-opus-5-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := renderOK(t, tt.args...)
			out := renderOK(t, withEffort(tt.args, tt.model, "high")...)

			assert.Equal(t, 1, strings.Count(out, "reasoningEffort"), "the key renders once, on one ModelConfig")
			assert.Contains(t, out, "  openAI:\n    baseUrl: "+gateway+"\n    reasoningEffort: \"high\"\n",
				"the line follows baseUrl, quoted")

			docs := parseDocs(t, out)
			spec := at(t, find(docs, "ModelConfig", tt.model), "spec", "openAI")
			assert.Equal(t, object{"baseUrl": gateway, "reasoningEffort": "high"}, spec)
			assert.Equal(t, parseDocs(t, base), stripEffort(t, docs, tt.model),
				"every other document, the AgentgatewayModels included, equals the render without the key")
		})
	}

	t.Run("each value kagent accepts renders as the same string", func(t *testing.T) {
		t.Parallel()
		for _, effort := range committedKagentEfforts(t) {
			t.Run(effort, func(t *testing.T) {
				t.Parallel()
				docs := parseDocs(t, renderOK(t, withEffort(nil, effortModel, effort)...))
				assert.Equal(t, effort, at(t, find(docs, "ModelConfig", effortModel), "spec", "openAI", "reasoningEffort"))
			})
		}
	})

	t.Run("the fixture renders the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		args := []string{"-f", fixture("reasoning-effort")}
		assert.Equal(t, renderOK(t, args...), renderOK(t, append([]string{"--skip-schema-validation"}, args...)...))
	})

	t.Run("the fixture renders high on Sonnet only", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, "-f", fixture("reasoning-effort")))
		for _, name := range allModels {
			want := any(nil)
			if name == effortModel {
				want = "high"
			}
			assert.Equal(t, want, at2(find(docs, "ModelConfig", name), "spec", "openAI", "reasoningEffort"), name)
		}
	})
}

func TestReasoningEffortNullIsUnset(t *testing.T) {
	t.Parallel()
	null := func(model string) []string { return []string{"--set", "models." + model + ".reasoningEffort=null"} }
	tests := []struct {
		name string
		base []string
		args []string
	}{
		{"no key", nil, nil},
		{"null on a default model", nil, null(effortModel)},
		{"the fixture, then null", nil, append([]string{"-f", fixture("reasoning-effort")}, null(effortModel)...)},
		{"null on the mock profile's decision model", mockArgs(), append(mockArgs(), null("jev-1-14")...)},
		{"null on an OpenRouter model", []string{"-f", overlay("openrouter")}, append([]string{"-f", overlay("openrouter")}, null("deepseek-v4-pro")...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := renderOK(t, tt.args...)
			assert.Equal(t, renderOK(t, tt.base...), out, "the render is byte-identical to one without the key")
			assert.NotContains(t, out, "reasoningEffort")
		})
	}
}

// effortBadValues are values the schema and drydock.validate both refuse, written as YAML.
var effortBadValues = []struct{ name, yaml string }{
	{"an unknown level", "turbo"},
	{"a level in the wrong case", "High"},
	{"an empty string", `""`},
	{"a number", "5"},
	{"a boolean", "true"},
	{"a list", "[high]"},
	{"an object", "{level: high}"},
}

func effortValues(value string) string {
	return "models:\n  " + effortModel + ":\n    provider: mock\n    reasoningEffort: " + value + "\n"
}

func TestReasoningEffortRejections(t *testing.T) {
	t.Parallel()
	const wantMessage = "reasoningEffort: must be one of none, minimal, low, medium, high, xhigh"

	t.Run("the schema refuses a bad value and nothing renders", func(t *testing.T) {
		t.Parallel()
		for _, tt := range effortBadValues {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, "-f", valuesFile(t, effortValues(tt.yaml)))
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, effortPath)
			})
		}
	})

	t.Run("drydock.validate refuses a bad value with the schema skipped", func(t *testing.T) {
		t.Parallel()
		bad := append([]struct{ name, yaml string }{}, effortBadValues...)
		bad = append(bad, struct{ name, yaml string }{"a YAML injection", `"` + strings.ReplaceAll(effortInjection, "\n", `\n`) + `"`})
		for _, tt := range bad {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, effortValues(tt.yaml)))
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Regexp(t, regexp.QuoteMeta("models."+effortModel+"."+wantMessage)+"\n", res.stderr,
					"the whole message, so a value appended to the list fails")
				assert.NotContains(t, res.stderr, "evil.test", "the value is never echoed")
			})
		}
	})

	t.Run("a decision model has no ModelConfig to carry it", func(t *testing.T) {
		t.Parallel()
		const wantErr = "models.jev-1-14.reasoningEffort: a decision model has no ModelConfig to carry it; set it on a chat model"
		tests := []struct {
			name string
			args []string
		}{
			{"the mock profile", mockArgs()},
			{"the openrouter profile", []string{"-f", overlay("openrouter")}},
		}
		for _, tt := range tests {
			for _, skip := range []bool{false, true} {
				name := tt.name + ", schema on"
				args := withEffort(tt.args, "jev-1-14", "high")
				if skip {
					name = tt.name + ", schema skipped"
					args = append([]string{"--skip-schema-validation"}, args...)
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					res := helmTemplate(t, args...)
					assert.NotEqual(t, 0, res.exit, "must be rejected")
					assert.Empty(t, res.stdout, "nothing renders")
					assert.Contains(t, res.stderr, wantErr)
				})
			}
		}
	})

	t.Run("the key has no effect anywhere else, so the schema refuses it", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			values  string
			wantErr string
		}{
			{"on an agent", "agents:\n  sample:\n    reasoningEffort: high", "reasoningEffort"},
			{
				"inside an agent's model list",
				"agents:\n  sample:\n    models:\n      - use: claude-opus-5-5\n        reasoningEffort: high",
				"reasoningEffort",
			},
			{"on a provider", "providers:\n  mock:\n    type: mock\n    reasoningEffort: high", "reasoningEffort"},
			{"at the top level", "reasoningEffort: high", "reasoningEffort"},
			{
				"as a raw openAI passthrough",
				"models:\n  " + effortModel + ":\n    provider: mock\n    openAI:\n      reasoningEffort: high",
				"openAI",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				res := helmTemplate(t, "-f", valuesFile(t, tt.values))
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, tt.wantErr)
			})
		}
	})
}

// sameEfforts is the comparison the chart's list must pass against kagent's: the same values in the same
// order. Every check of the list, real or synthetic, goes through it.
func sameEfforts(a, b []string) bool { return slices.Equal(a, b) }

// effortMessagePattern matches the whole validation message for a list, to the end of the line, so a value
// added to the template's list does not match the shorter list.
func effortMessagePattern(list []string) string {
	return regexp.QuoteMeta("must be one of "+strings.Join(list, ", ")) + "\n"
}

func schemaEfforts(t *testing.T) []string {
	t.Helper()
	got, ok := at(t, loadSchema(t), "definitions", "model", "properties", "reasoningEffort", "anyOf", 0, "enum").([]any)
	require.True(t, ok)
	var out []string
	for _, v := range got {
		s, ok := v.(string)
		require.True(t, ok)
		out = append(out, s)
	}
	return out
}

// effortCRD is a CRD schema document that lists the given values for spec.openAI.reasoningEffort.
func effortCRD(t *testing.T, list []string) []byte {
	t.Helper()
	doc := map[string]any{"properties": map[string]any{"spec": map[string]any{"properties": map[string]any{
		"openAI": map[string]any{"properties": map[string]any{"reasoningEffort": map[string]any{"enum": list}}},
	}}}}
	raw, err := yaml.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func TestReasoningEffortEnumMatchesKagent(t *testing.T) {
	t.Parallel()
	crd := committedKagentEfforts(t)

	t.Run("the schema enum equals the CRD enum", func(t *testing.T) {
		t.Parallel()
		assert.True(t, sameEfforts(crd, schemaEfforts(t)), "same values in kagent's order")
		assert.Equal(t, map[string]any{"type": "null"},
			at(t, loadSchema(t), "definitions", "model", "properties", "reasoningEffort", "anyOf", 1), "null stays allowed")
	})

	t.Run("the template's list equals the CRD enum", func(t *testing.T) {
		t.Parallel()
		res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, effortValues("turbo")))
		assert.NotEqual(t, 0, res.exit)
		assert.Regexp(t, effortMessagePattern(crd), res.stderr)
	})

	t.Run("the check reports a CRD whose list differs", func(t *testing.T) {
		t.Parallel()
		schema := schemaEfforts(t)
		res := helmTemplate(t, "--skip-schema-validation", "-f", valuesFile(t, effortValues("turbo")))
		require.NotEqual(t, 0, res.exit)
		require.True(t, sameEfforts(crd, schema), "the real lists agree before they are compared with synthetic ones")
		require.Regexp(t, effortMessagePattern(crd), res.stderr)

		tests := []struct {
			name string
			list []string
		}{
			{"a value added at the end", append(append([]string{}, crd...), "max")},
			{"a value added at the start", append([]string{"max"}, crd...)},
			{"the first value removed", crd[1:]},
			{"the last value removed", crd[:len(crd)-1]},
			{"the order reversed", func() []string { r := slices.Clone(crd); slices.Reverse(r); return r }()},
			{"one value replaced", append([]string{"max"}, crd[1:]...)},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				got, err := kagentEfforts(effortCRD(t, tt.list))
				require.NoError(t, err)
				assert.Equal(t, tt.list, got, "the parser reads back what the document holds")
				assert.False(t, sameEfforts(got, schema), "the schema enum no longer matches the CRD")
				assert.NotRegexp(t, effortMessagePattern(got), res.stderr, "the template's message no longer matches the CRD")
			})
		}
	})

	t.Run("the check reports a CRD that moved the field", func(t *testing.T) {
		t.Parallel()
		tests := []struct{ name, doc string }{
			{"the field moved", `{"properties":{"spec":{"properties":{"openAI":{"properties":{"effort":{"enum":["low","high"]}}}}}}}`},
			{"the field has no enum", `{"properties":{"spec":{"properties":{"openAI":{"properties":{"reasoningEffort":{"type":"string"}}}}}}}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, err := kagentEfforts([]byte(tt.doc))
				require.Error(t, err)
			})
		}
	})
}

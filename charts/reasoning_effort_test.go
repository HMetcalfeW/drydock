package charts_test

import (
	"errors"
	"maps"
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

// firstSorted is the first model of the table, by name; empty when the table is empty.
func firstSorted(efforts map[string]string) string {
	names := slices.Sorted(maps.Keys(efforts))
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// unlistedOpenRouterModel is the first OpenRouter chat model, by name, that the example gives no level;
// empty when it gives every one a level.
func unlistedOpenRouterModel() string {
	efforts := loadExampleFacts().efforts
	for _, name := range loadExampleFacts().chat {
		if _, ok := efforts[name]; !ok {
			return name
		}
	}
	return ""
}

// listedOpenRouterModel is the first OpenRouter chat model, by name, that the example gives a level.
func listedOpenRouterModel() string {
	efforts := loadExampleFacts().efforts
	for _, name := range loadExampleFacts().chat {
		if _, ok := efforts[name]; ok {
			return name
		}
	}
	return ""
}

// effortSelection is a profile selection as hack/profile.sh applies it: its chart arguments, the models
// that render under it, each with the provider type behind it, and the levels it gives them. The chart
// ships no level, so only a selection that passes the example has any.
type effortSelection struct {
	name    string
	args    []string
	models  map[string]string
	efforts map[string]string
}

func effortSelections() []effortSelection {
	return []effortSelection{
		{"the defaults", nil, uniform("mock"), nil},
		{"the mock profile", mockArgs(), uniform("mock"), nil},
		{"the anthropic profile", []string{"-f", overlay("anthropic")}, uniform("anthropic"), nil},
		{"the bedrock profile", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, uniform("bedrock"), nil},
		{"the openrouter profile with the example", openrouterArgs(), openrouterModels(), exampleEfforts()},
		{"anthropic,openrouter", combinationArgs(), anthropicOpenrouterModels(), exampleEfforts()},
		{"bedrock,openrouter", bedrockCombinationArgs(), bedrockOpenrouterModels(), exampleEfforts()},
	}
}

// renderedEfforts maps every ModelConfig of a render to its spec.openAI.reasoningEffort, "" when it has none.
func renderedEfforts(t *testing.T, out string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, doc := range ofKind(parseDocs(t, out), "ModelConfig") {
		name := str(doc.obj, "metadata", "name")
		got[name], _ = at2(doc.obj, "spec", "openAI", "reasoningEffort").(string)
	}
	return got
}

func TestShippedReasoningEfforts(t *testing.T) {
	t.Parallel()
	for _, sel := range effortSelections() {
		t.Run(sel.name, func(t *testing.T) {
			t.Parallel()
			want := map[string]string{}
			for name := range sel.models {
				want[name] = sel.efforts[name]
			}
			assert.Equal(t, want, renderedEfforts(t, renderOK(t, sel.args...)),
				"each ModelConfig carries the level its selection gives it, or none")
		})
	}

	readModels := func(t *testing.T, path string) object {
		t.Helper()
		data, err := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, err)
		var doc object
		require.NoError(t, yaml.Unmarshal(data, &doc))
		models, _ := doc["models"].(object)
		require.NotNil(t, models)
		return models
	}

	t.Run("values.yaml holds the three Claude models, their output limit and no level", func(t *testing.T) {
		t.Parallel()
		want := object{}
		for _, name := range allModels {
			want[name] = object{"provider": "mock", "maxOutputTokens": float64(defaultOutputLimit)}
		}
		assert.Equal(t, want, readModels(t, filepath.Join(chartDir, "values.yaml")))
	})

	t.Run("no profile file sets a level", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"mock", "anthropic", "bedrock", "openrouter"} {
			data, err := os.ReadFile(overlay(name))
			require.NoError(t, err)
			assert.NotContains(t, string(data), "reasoningEffort", name)
		}
	})

	t.Run("the example sets levels, and each is one kagent accepts", func(t *testing.T) {
		t.Parallel()
		accepted := committedKagentEfforts(t)
		require.NotEmpty(t, exampleEfforts())
		for name, effort := range exampleEfforts() {
			assert.Contains(t, accepted, effort, name)
		}
	})

	t.Run("no decision model carries a level", func(t *testing.T) {
		t.Parallel()
		for name, path := range map[string]string{"mock": overlay("mock"), "the example": exampleDeploymentPath()} {
			for model, entry := range readModels(t, path) {
				if e, _ := entry.(object); e["api"] == "decisions" {
					assert.NotContains(t, exampleEfforts(), model, name)
					assert.NotContains(t, e, "reasoningEffort", name+" "+model)
				}
			}
		}
	})

	t.Run("the selections render a level on each model the example names", func(t *testing.T) {
		t.Parallel()
		seen := map[string]bool{}
		for _, sel := range effortSelections() {
			for name, effort := range renderedEfforts(t, renderOK(t, sel.args...)) {
				if effort != "" {
					seen[name] = true
				}
			}
		}
		assert.ElementsMatch(t, slices.Collect(maps.Keys(exampleEfforts())), slices.Collect(maps.Keys(seen)))
	})
}

func TestReasoningEffortRenders(t *testing.T) {
	t.Parallel()
	gateway := "http://inference-gateway." + releaseNS + ".svc.cluster.local:8080/v1"
	listed, unlisted := listedOpenRouterModel(), unlistedOpenRouterModel()
	require.NotEmpty(t, listed, "the example gives an OpenRouter model a level")
	claudeListed := firstSorted(exampleEfforts())
	type row struct {
		name   string
		args   []string
		model  string
		levels map[string]string
	}
	var tests []row
	add := func(sel effortSelection, name, model string) {
		tests = append(tests, row{sel.name + name, sel.args, model, sel.efforts})
	}
	for _, sel := range effortSelections() {
		if _, ok := sel.models[effortModel]; ok {
			add(sel, " on a model with no level", effortModel)
		}
		if _, ok := sel.efforts[claudeListed]; ok {
			add(sel, " over a level of the example on a Claude name", claudeListed)
		}
		if _, ok := sel.efforts[listed]; ok {
			add(sel, " over a level of the example on an OpenRouter model", listed)
		}
		if _, ok := sel.models[unlisted]; ok && unlisted != "" {
			add(sel, " on an OpenRouter model with no level", unlisted)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := renderOK(t, tt.args...)
			out := renderOK(t, withEffort(tt.args, tt.model, effortOverride)...)

			wantCount := strings.Count(base, "reasoningEffort")
			if tt.levels[tt.model] == "" {
				wantCount++
			}
			assert.Equal(t, wantCount, strings.Count(out, "reasoningEffort"), "one key more only when the model had none")
			assert.Contains(t, out, "  openAI:\n    baseUrl: "+gateway+"\n    reasoningEffort: \""+effortOverride+"\"\n",
				"the line follows baseUrl, quoted")

			docs := parseDocs(t, out)
			spec := at(t, find(docs, "ModelConfig", tt.model), "spec", "openAI")
			want := object{"baseUrl": gateway, "reasoningEffort": effortOverride}
			if limit := outputLimit(tt.model); limit != 0 {
				want["maxTokens"] = limit
			}
			assert.Equal(t, want, spec, "the operator's level wins over the example's")
			assert.Equal(t, stripEffort(t, parseDocs(t, base), tt.model), stripEffort(t, docs, tt.model),
				"every other document, the AgentgatewayModels included, equals the render without the level")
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

	t.Run("the fixture gives Sonnet a level, and no other model has one", func(t *testing.T) {
		t.Parallel()
		c := caseNamed(t, "mock-reasoning-effort")
		docs := parseDocs(t, renderOK(t, c.args()...))
		for _, name := range allModels {
			got, _ := at2(find(docs, "ModelConfig", name), "spec", "openAI", "reasoningEffort").(string)
			assert.Equal(t, c.wantEffort(name), got, name)
		}
		assert.Equal(t, map[string]string{effortModel: "high"}, c.efforts, "the chart ships no level, so this is the fixture's alone")
	})
}

func TestReasoningEffortNullIsUnset(t *testing.T) {
	t.Parallel()
	null := func(model string) []string { return []string{"--set", "models." + model + ".reasoningEffort=null"} }
	nullFile := func(t *testing.T, model string) []string {
		t.Helper()
		return []string{"-f", valuesFile(t, "models:\n  "+model+":\n    reasoningEffort: null\n")}
	}
	listed, unlisted := listedOpenRouterModel(), unlistedOpenRouterModel()
	require.NotEmpty(t, listed, "the example gives an OpenRouter model a level")

	type row struct {
		name string
		base []string
		args []string
		// gone is the model whose level must be absent; identical says the render must also equal the base byte for byte.
		gone      string
		identical bool
	}
	tests := []row{
		{"null on a model with no level", nil, null(effortModel), effortModel, true},
		{"the fixture, then null", nil, append([]string{"-f", fixture("reasoning-effort")}, null(effortModel)...), effortModel, true},
		{"null on the mock profile's decision model", mockArgs(), append(mockArgs(), null("jev-1-14")...), "", true},
	}
	if unlisted != "" {
		tests = append(tests, row{"null on an OpenRouter model with no level",
			openrouterArgs(), append(openrouterArgs(), null(unlisted)...), unlisted, true})
	}
	for _, sel := range effortSelections() {
		leveled := firstSorted(sel.efforts)
		if leveled == "" {
			continue
		}
		tests = append(tests, row{sel.name + ": null by --set removes the example's level",
			sel.args, append(slices.Clone(sel.args), null(leveled)...), leveled, false})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := renderOK(t, tt.args...)
			base := renderOK(t, tt.base...)
			if tt.identical {
				assert.Equal(t, base, out, "the render is byte-identical to one without the key")
			}
			if tt.gone == "" {
				return
			}
			docs := parseDocs(t, out)
			assert.NotContains(t, at(t, find(docs, "ModelConfig", tt.gone), "spec", "openAI"), "reasoningEffort")
			assert.Equal(t, stripEffort(t, parseDocs(t, base), tt.gone), docs,
				"every other document, every other level included, equals the base")
		})
	}

	t.Run("null in a last values file removes the example's level", func(t *testing.T) {
		t.Parallel()
		for _, sel := range effortSelections() {
			leveled := firstSorted(sel.efforts)
			if leveled == "" {
				continue
			}
			t.Run(sel.name, func(t *testing.T) {
				t.Parallel()
				out := renderOK(t, append(slices.Clone(sel.args), nullFile(t, leveled)...)...)
				docs := parseDocs(t, out)
				assert.NotContains(t, at(t, find(docs, "ModelConfig", leveled), "spec", "openAI"), "reasoningEffort")
				assert.Equal(t, stripEffort(t, parseDocs(t, renderOK(t, sel.args...)), leveled), docs)
			})
		}
	})

	t.Run("null on a listed OpenRouter model removes the example's level and no other", func(t *testing.T) {
		t.Parallel()
		for _, sel := range effortSelections() {
			if _, ok := sel.models[listed]; !ok || sel.models[listed] != "openrouter" {
				continue
			}
			for _, how := range []string{"--set", "a last values file"} {
				t.Run(sel.name+" by "+how, func(t *testing.T) {
					t.Parallel()
					extra := null(listed)
					if how != "--set" {
						extra = nullFile(t, listed)
					}
					docs := parseDocs(t, renderOK(t, append(slices.Clone(sel.args), extra...)...))
					assert.NotContains(t, at(t, find(docs, "ModelConfig", listed), "spec", "openAI"), "reasoningEffort")
					assert.Equal(t, stripEffort(t, parseDocs(t, renderOK(t, sel.args...)), listed), docs,
						"the other listed models keep their level")
				})
			}
		}
	})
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
			{"the openrouter profile with the example", openrouterArgs()},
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
				"inside an agent's model list under another name",
				"agents:\n  sample:\n    models:\n      - use: claude-opus-5-6\n        effort: high",
				"effort",
			},
			{
				"as the gateway's reasoning object on an agent's model",
				"agents:\n  sample:\n    models:\n      - use: claude-opus-5-6\n        reasoning: {effort: max}",
				"reasoning",
			},
			{"on an agent's prompt", "agents:\n  sample:\n    prompt:\n      reasoningEffort: high", "reasoningEffort"},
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

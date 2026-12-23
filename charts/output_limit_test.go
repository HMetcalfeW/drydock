package charts_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// A chat model states its output limit in models.<name>.maxOutputTokens. Every ModelConfig made from the
// model carries it as spec.openAI.maxTokens: its own, and each "<model>.<level>" one.

const (
	defaultOutputLimit = 32000
	limitModel         = "claude-sonnet-5-5"
	limitPath          = "/models/" + limitModel + "/maxOutputTokens"
)

// outputLimit is the maxTokens a ModelConfig of the model carries under the chart's defaults: the limit
// values.yaml sets on the three Claude names, and 0, meaning none, on any other model.
func outputLimit(model string) float64 {
	if slices.Contains(allModels, model) {
		return defaultOutputLimit
	}
	return 0
}

// renderedLimits maps every ModelConfig of a render to its spec.openAI.maxTokens, 0 when it has none.
func renderedLimits(t *testing.T, docs []rendered) map[string]float64 {
	t.Helper()
	got := map[string]float64{}
	for _, doc := range ofKind(docs, "ModelConfig") {
		var limit float64
		if value := at2(doc.obj, "spec", "openAI", "maxTokens"); value != nil {
			var ok bool
			limit, ok = value.(float64)
			require.True(t, ok, "maxTokens is a number, got %T", value)
		}
		got[str(doc.obj, "metadata", "name")] = limit
	}
	return got
}

// stripLimit removes the maxTokens of the named ModelConfigs, so the rest can be compared with a render
// that never had it.
func stripLimit(t *testing.T, docs []rendered, configs ...string) []rendered {
	t.Helper()
	for _, config := range configs {
		openAI, ok := at2(find(docs, "ModelConfig", config), "spec", "openAI").(object)
		require.True(t, ok, "ModelConfig %s has no openAI", config)
		delete(openAI, "maxTokens")
	}
	return docs
}

func limitValues(t *testing.T, model, value string) []string {
	t.Helper()
	return []string{"-f", valuesFile(t, "models:\n  "+model+":\n    maxOutputTokens: "+value+"\n")}
}

func TestOutputLimitDefaults(t *testing.T) {
	t.Parallel()
	for _, sel := range effortSelections() {
		t.Run(sel.name, func(t *testing.T) {
			t.Parallel()
			want := map[string]float64{}
			for name := range sel.models {
				want[name] = outputLimit(name)
			}
			out := renderOK(t, sel.args...)
			assert.Equal(t, want, renderedLimits(t, parseDocs(t, out)),
				"the three Claude names carry the default, and a model without the key carries none")
			assert.Equal(t, len(allModels), strings.Count(out, "    maxTokens: 32000\n"), "written as a number")
		})
	}

	t.Run("a model of the operator's own on a Claude backend gets none", func(t *testing.T) {
		t.Parallel()
		args := []string{
			"-f", overlay("anthropic"),
			"-f", valuesFile(t, "models:\n  opus-own: {provider: anthropic}\n"),
		}
		got := renderedLimits(t, parseDocs(t, renderOK(t, args...)))
		assert.Zero(t, got["opus-own"])
		assert.Contains(t, got, "opus-own")
	})

	t.Run("no profile file sets a limit", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"mock", "anthropic", "bedrock", "openrouter"} {
			data, err := os.ReadFile(overlay(name))
			require.NoError(t, err)
			assert.NotContains(t, string(data), "maxOutputTokens", name)
		}
	})

	t.Run("the pinned kagent takes the field as an integer of at least 1", func(t *testing.T) {
		t.Parallel()
		raw, err := os.ReadFile(filepath.Join(repoDir, crdPath))
		require.NoError(t, err)
		var crd any
		require.NoError(t, yaml.Unmarshal(raw, &crd))
		field := at(t, crd, "properties", "spec", "properties", "openAI", "properties", "maxTokens")
		assert.Equal(t, "integer", at(t, field, "type"))
		assert.EqualValues(t, 1, at(t, field, "minimum"))
	})
}

func TestOutputLimitRenders(t *testing.T) {
	t.Parallel()
	selections := []struct {
		name string
		args []string
	}{
		{"the mock profile", mockArgs()},
		{"the anthropic profile", []string{"-f", overlay("anthropic")}},
		{"the bedrock profile", bedrockArgs()},
	}
	// 1024 and 128000 are the ends of the range.
	for _, sel := range selections {
		for _, limit := range []string{"1024", "48000", "128000"} {
			for _, how := range []string{"--set", "a values file"} {
				t.Run(sel.name+": "+limit+" by "+how, func(t *testing.T) {
					t.Parallel()
					extra := []string{"--set", "models." + limitModel + ".maxOutputTokens=" + limit}
					if how != "--set" {
						extra = limitValues(t, limitModel, limit)
					}
					base := parseDocs(t, renderOK(t, sel.args...))
					out := renderOK(t, append(slices.Clone(sel.args), extra...)...)
					assert.Contains(t, out, "    maxTokens: "+limit+"\n", "written as a number, without an exponent")
					docs := parseDocs(t, out)
					want := renderedLimits(t, base)
					require.NotZero(t, want[limitModel])
					n, err := strconv.Atoi(limit)
					require.NoError(t, err)
					want[limitModel] = float64(n)
					assert.Equal(t, want, renderedLimits(t, docs), "the override applies to that model alone")
					assert.Equal(t, stripLimit(t, base, limitModel), stripLimit(t, docs, limitModel),
						"every other document, the AgentgatewayModels included, is unchanged")
				})
			}
		}

		for _, how := range []string{"--set", "a last values file"} {
			t.Run(sel.name+": null removes the default by "+how, func(t *testing.T) {
				t.Parallel()
				extra := []string{"--set", "models." + limitModel + ".maxOutputTokens=null"}
				if how != "--set" {
					extra = limitValues(t, limitModel, "null")
				}
				base := parseDocs(t, renderOK(t, sel.args...))
				docs := parseDocs(t, renderOK(t, append(slices.Clone(sel.args), extra...)...))
				require.Contains(t, at(t, find(base, "ModelConfig", limitModel), "spec", "openAI"), "maxTokens")
				assert.NotContains(t, at(t, find(docs, "ModelConfig", limitModel), "spec", "openAI"), "maxTokens")
				assert.Equal(t, stripLimit(t, base, limitModel), docs, "nothing else changes")
			})
		}
	}

	t.Run("null on a model without a default renders as no key", func(t *testing.T) {
		t.Parallel()
		base := renderOK(t, openrouterArgs()...)
		out := renderOK(t, append(openrouterArgs(), limitValues(t, maxEffortModel, "null")...)...)
		assert.Equal(t, base, out)
	})

	t.Run("it stands beside reasoningEffort", func(t *testing.T) {
		t.Parallel()
		values := "models:\n  " + limitModel + ":\n    reasoningEffort: high\n    maxOutputTokens: 64000\n"
		out := renderOK(t, "-f", valuesFile(t, values))
		gateway := "http://inference-gateway." + releaseNS + ".svc.cluster.local:8080/v1"
		assert.Contains(t, out, "    baseUrl: "+gateway+"\n    reasoningEffort: \"high\"\n    maxTokens: 64000\n")
		assert.Equal(t, object{"baseUrl": gateway, "reasoningEffort": "high", "maxTokens": float64(64000)},
			at(t, find(parseDocs(t, out), "ModelConfig", limitModel), "spec", "openAI"))
	})

	t.Run("the render is the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		args := limitValues(t, limitModel, "48000")
		assert.Equal(t, renderOK(t, args...), renderOK(t, append([]string{"--skip-schema-validation"}, args...)...))
	})
}

// The "<model>.<level>" ModelConfigs come from a second block of the template, so each case here names the
// levels and checks every one of them.
func TestOutputLimitOnLevelModelConfigs(t *testing.T) {
	t.Parallel()
	claude := "claude-opus-5-6"
	allowed := valuesFile(t, "agents:\n  delta:\n    harness: kagent\n    workspace: true\n    models:\n"+
		"      - use: "+claude+"\n        allowedEfforts: [low, xhigh]\n    prompt:\n      text: Be brief.\n")
	claudeAgents := func(t *testing.T) []string {
		t.Helper()
		return append(levelAgents(t,
			levelAgent{"alpha", claude, "high"},
			levelAgent{"beta", claude, "medium"},
		), "-f", allowed)
	}
	claudeConfigs := []string{claude, claude + ".high", claude + ".medium", claude + ".low", claude + ".xhigh"}
	openrouterAgents := func(t *testing.T) []string {
		t.Helper()
		return append(openrouterArgs(), levelAgents(t,
			levelAgent{"alpha", maxEffortModel, "max"},
			levelAgent{"beta", maxEffortModel, "high"},
		)...)
	}
	openrouterConfigs := []string{maxEffortModel, maxEffortModel + ".high", maxEffortModel + ".max"}

	tests := []struct {
		name string
		args func(*testing.T) []string
		// model and value are a last values file's maxOutputTokens; no model writes no file.
		model, value string
		configs      []string
		want         float64
	}{
		{"the default at levels an agent states or allows", claudeAgents, "", "", claudeConfigs, defaultOutputLimit},
		{"an override", claudeAgents, claude, "96000", claudeConfigs, 96000},
		{"null", claudeAgents, claude, "null", claudeConfigs, 0},
		{"an OpenRouter model without the key (.max included)", openrouterAgents, "", "", openrouterConfigs, 0},
		{"an OpenRouter model with the key (.max included)", openrouterAgents, maxEffortModel, "64000", openrouterConfigs, 64000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := tt.args(t)
			if tt.model != "" {
				args = append(args, limitValues(t, tt.model, tt.value)...)
			}
			got := renderedLimits(t, parseDocs(t, renderOK(t, args...)))
			for _, config := range tt.configs {
				require.Contains(t, got, config)
				assert.InDelta(t, tt.want, got[config], 0, config)
			}
		})
	}
}

// outputLimitBadValues are values the schema and drydock.validate both refuse, written as YAML.
var outputLimitBadValues = []struct{ name, yaml string }{
	{"zero", "0"},
	{"a negative number", "-1"},
	{"one under the range", "1023"},
	{"one over the range", "128001"},
	{"a number far over the range", "1e30"},
	{"a decimal", "2048.5"},
	{"a number as a string", `"32000"`},
	{"an empty string", `""`},
	{"a YAML injection", `"32000\n    baseUrl: http://evil.test"`},
	{"a boolean", "true"},
	{"a list", "[32000]"},
	{"an object", "{tokens: 32000}"},
}

func TestOutputLimitRejections(t *testing.T) {
	t.Parallel()
	const wantMessage = "models." + limitModel + ".maxOutputTokens: must be an integer from 1024 to 128000\n"
	refused := func(t *testing.T, args []string) string {
		t.Helper()
		res := helmTemplate(t, args...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		return res.stderr
	}

	for _, tt := range outputLimitBadValues {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := limitValues(t, limitModel, tt.yaml)
			assert.Contains(t, refused(t, args), limitPath, "the schema refuses it")
			stderr := refused(t, append(args, "--skip-schema-validation"))
			assert.Contains(t, stderr, wantMessage, "the template refuses it too")
			assert.NotContains(t, stderr, "evil.test", "the value is never echoed")
		})
	}

	t.Run("by --set", func(t *testing.T) {
		t.Parallel()
		for _, value := range []string{"0", "1023", "128001"} {
			args := []string{"--set", "models." + limitModel + ".maxOutputTokens=" + value}
			assert.Contains(t, refused(t, args), limitPath, value)
			assert.Contains(t, refused(t, append(args, "--skip-schema-validation")), wantMessage, value)
		}
	})

	t.Run("a decision model has no ModelConfig to carry it", func(t *testing.T) {
		t.Parallel()
		const wantErr = "models.jev-1-14.maxOutputTokens: a decision model has no ModelConfig to carry it; set it on a chat model"
		for name, args := range map[string][]string{
			"the mock profile":                    mockArgs(),
			"the openrouter profile with example": openrouterArgs(),
		} {
			for _, skip := range []bool{false, true} {
				full := append(slices.Clone(args), limitValues(t, "jev-1-14", "32000")...)
				if skip {
					full = append(full, "--skip-schema-validation")
				}
				assert.Contains(t, refused(t, full), wantErr, "%s, schema skipped %v", name, skip)
			}
		}
	})

	t.Run("a decision model accepts null", func(t *testing.T) {
		t.Parallel()
		out := renderOK(t, append(mockArgs(), limitValues(t, "jev-1-14", "null")...)...)
		assert.Equal(t, renderOK(t, mockArgs()...), out)
	})

	t.Run("the schema refuses the key anywhere else", func(t *testing.T) {
		t.Parallel()
		tests := []struct{ name, values, wantErr string }{
			{"on an agent", "agents:\n  sample:\n    maxOutputTokens: 32000", "maxOutputTokens"},
			{
				"on an agent's model",
				"agents:\n  sample:\n    models:\n      - use: claude-opus-5-6\n        maxOutputTokens: 32000",
				"maxOutputTokens",
			},
			{"on a provider", "providers:\n  mock:\n    type: mock\n    maxOutputTokens: 32000", "maxOutputTokens"},
			{"at the top level", "maxOutputTokens: 32000", "maxOutputTokens"},
			{"under kagent's name", "models:\n  " + limitModel + ":\n    maxTokens: 32000", "maxTokens"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				assert.Contains(t, refused(t, []string{"-f", valuesFile(t, tt.values)}), tt.wantErr)
			})
		}
	})
}

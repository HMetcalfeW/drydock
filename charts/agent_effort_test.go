package charts_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agent states its own reasoning level: agents.<name>.models[].reasoningEffort, kagent's list and max.
// A level adds a ModelConfig "<model>.<level>"; max, which kagent's ModelConfig cannot carry, adds the
// gateway model "<model>.max" too.

const (
	levelModel     = "claude-haiku-5-5"
	maxEffortModel = "deepseek-v4-pro"
)

// levelAgent is one agent of a values file; an empty level writes no reasoningEffort key.
type levelAgent struct{ name, model, level string }

func levelAgents(t *testing.T, agents ...levelAgent) []string {
	t.Helper()
	var b strings.Builder
	b.WriteString("agents:\n")
	for _, a := range agents {
		fmt.Fprintf(&b, "  %s:\n    harness: kagent\n    models:\n      - use: %s\n", a.name, a.model)
		if a.level != "" {
			fmt.Fprintf(&b, "        reasoningEffort: %s\n", a.level)
		}
		b.WriteString("    prompt:\n      text: Be brief.\n")
	}
	return []string{"-f", valuesFile(t, b.String())}
}

func templateConfig(t *testing.T, docs []rendered, agent string) string {
	t.Helper()
	return str(named(t, docs, "AgentTemplate", agent), "spec", "modelConfig", "name")
}

// documentNames lists the objects of a kind in render order.
func documentNames(docs []rendered, kind string) []string {
	var out []string
	for _, d := range ofKind(docs, kind) {
		out = append(out, str(d.obj, "metadata", "name"))
	}
	return out
}

func wantConfig(model, level string) object {
	openAI := object{"baseUrl": "http://inference-gateway." + releaseNS + ".svc.cluster.local:8080/v1"}
	if level != "" {
		openAI["reasoningEffort"] = level
	}
	if limit := outputLimit(model); limit != 0 {
		openAI["maxTokens"] = limit
	}
	return object{"provider": "OpenAI", "model": model, "openAI": openAI}
}

func TestAgentReasoningEffortRenders(t *testing.T) {
	t.Parallel()

	t.Run("each level kagent accepts gets a ModelConfig and no gateway object", func(t *testing.T) {
		t.Parallel()
		for _, level := range committedKagentEfforts(t) {
			t.Run(level, func(t *testing.T) {
				t.Parallel()
				base := parseDocs(t, renderOK(t, levelAgents(t, levelAgent{"alpha", levelModel, ""})...))
				docs := parseDocs(t, renderOK(t, levelAgents(t, levelAgent{"alpha", levelModel, level})...))
				config := levelModel + "." + level
				assert.Equal(t, config, templateConfig(t, docs, "alpha"))
				assert.Equal(t, wantConfig(levelModel, level), named(t, docs, "ModelConfig", config)["spec"])
				assert.Equal(t, wantConfig(levelModel, ""), named(t, docs, "ModelConfig", levelModel)["spec"],
					"the model's own ModelConfig is unchanged")
				assert.Equal(t, ofKind(base, "AgentgatewayModel"), ofKind(docs, "AgentgatewayModel"))
				require.Len(t, docs, len(base)+1)
			})
		}
	})

	t.Run("null is unset: the render equals one without the key", func(t *testing.T) {
		t.Parallel()
		without := renderOK(t, levelAgents(t, levelAgent{"alpha", levelModel, ""})...)
		null := renderOK(t, levelAgents(t, levelAgent{"alpha", levelModel, "null"})...)
		assert.Equal(t, without, null)
		assert.Equal(t, levelModel, templateConfig(t, parseDocs(t, null), "alpha"))
	})

	t.Run("agents that share a pair share one ModelConfig, and two levels get two, in name order", func(t *testing.T) {
		t.Parallel()
		args := levelAgents(t,
			levelAgent{"alpha", levelModel, "low"},
			levelAgent{"beta", levelModel, "high"},
			levelAgent{"gamma", levelModel, "low"},
			levelAgent{"delta", levelModel, ""},
		)
		out := renderOK(t, args...)
		docs := parseDocs(t, out)
		assert.Equal(t, []string{
			"claude-haiku-5-5", "claude-opus-5-6", "claude-sonnet-5-5", "claude-haiku-5-5.high", "claude-haiku-5-5.low",
		}, documentNames(docs, "ModelConfig"))
		for agent, config := range map[string]string{
			"alpha": levelModel + ".low", "beta": levelModel + ".high", "gamma": levelModel + ".low", "delta": levelModel,
		} {
			assert.Equal(t, config, templateConfig(t, docs, agent), agent)
		}
		for range 3 {
			assert.Equal(t, out, renderOK(t, args...), "the order is stable")
		}
	})

	t.Run("the agent's level wins over the model's default", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "xhigh", exampleEfforts()[maxEffortModel], "the example gives the model a default")
		base := parseDocs(t, renderOK(t, openrouterArgs()...))
		args := append(openrouterArgs(), levelAgents(t,
			levelAgent{"alpha", maxEffortModel, "low"},
			levelAgent{"beta", maxEffortModel, "xhigh"},
			levelAgent{"gamma", maxEffortModel, ""},
		)...)
		docs := parseDocs(t, renderOK(t, args...))
		assert.Equal(t, maxEffortModel+".low", templateConfig(t, docs, "alpha"))
		assert.Equal(t, wantConfig(maxEffortModel, "low"), named(t, docs, "ModelConfig", maxEffortModel+".low")["spec"])
		assert.Equal(t, maxEffortModel+".xhigh", templateConfig(t, docs, "beta"), "a stated level equal to the default is still stated")
		assert.Equal(t, wantConfig(maxEffortModel, "xhigh"), named(t, docs, "ModelConfig", maxEffortModel+".xhigh")["spec"])
		assert.Equal(t, maxEffortModel, templateConfig(t, docs, "gamma"))
		assert.Equal(t, named(t, base, "ModelConfig", maxEffortModel), named(t, docs, "ModelConfig", maxEffortModel))
		assert.Equal(t, ofKind(base, "AgentgatewayModel"), ofKind(docs, "AgentgatewayModel"))
	})
}

// maxViolations runs every chart invariant over a render that holds agents at max on the OpenRouter models.
func maxViolations(t *testing.T, base string, docs []rendered, levels []string, ownWorkspace ...string) []string {
	t.Helper()
	c := caseNamed(t, base)
	c.levels, c.ownWorkspace = levels, ownWorkspace
	return violations(t, docs, c, releaseNS)
}

func TestAgentMaxEffortRenders(t *testing.T) {
	t.Parallel()
	config := maxEffortModel + ".max"
	two := []levelAgent{{"alpha", maxEffortModel, "max"}, {"beta", maxEffortModel, "max"}}

	for _, name := range []string{"openrouter", "openrouter-mock-endpoint", "anthropic-openrouter"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := caseNamed(t, name)
			base := parseDocs(t, renderOK(t, c.args()...))
			docs := parseDocs(t, renderOK(t, append(c.args(), levelAgents(t, two...)...)...))
			require.Len(t, docs, len(base)+6, "two agents, one ModelConfig and one gateway model")
			for _, agent := range []string{"alpha", "beta"} {
				assert.Equal(t, config, templateConfig(t, docs, agent))
			}
			assert.Equal(t, wantConfig(config, ""), named(t, docs, "ModelConfig", config)["spec"],
				"no reasoningEffort, whatever the model's default is")

			plain := named(t, docs, "AgentgatewayModel", maxEffortModel)
			assert.Equal(t, named(t, base, "AgentgatewayModel", maxEffortModel), plain, "the model itself is unchanged")
			want := clone(t, []rendered{{obj: plain}})[0].obj
			want["metadata"].(object)["name"] = config
			policies := want["spec"].(object)["policies"].(object)
			for _, list := range []string{"transformations", "finalTransformations"} {
				policies[list] = append(policies[list].([]any), maxReasoningEntry())
			}
			assert.Equal(t, want, named(t, docs, "AgentgatewayModel", config),
				"the same slug, hosts, auth and authorization, and reasoning in both lists")
			assert.Empty(t, maxViolations(t, name, docs, []string{config}))
		})
	}

	t.Run("max on two models adds a pair for each, beside a kagent level", func(t *testing.T) {
		t.Parallel()
		other := "deepseek-v4-1-flash"
		docs := parseDocs(t, renderOK(t, append(openrouterArgs(), levelAgents(t,
			levelAgent{"alpha", maxEffortModel, "max"},
			levelAgent{"beta", other, "max"},
			levelAgent{"gamma", other, "high"},
		)...)...))
		assert.Empty(t, maxViolations(t, "openrouter", docs,
			[]string{config, other + ".high", other + ".max"}))
	})

	t.Run("with no agent at max there is no max object", func(t *testing.T) {
		t.Parallel()
		out := renderOK(t, append(openrouterArgs(), levelAgents(t, levelAgent{"alpha", maxEffortModel, "xhigh"})...)...)
		assert.NotContains(t, out, ".max")
		assert.NotContains(t, out, "field: reasoning")
	})

	t.Run("a null model takes its max objects with it", func(t *testing.T) {
		t.Parallel()
		args := append(openrouterArgs(), levelAgents(t, two...)...)
		res := helmTemplate(t, append(args, nullModels(maxEffortModel)...)...)
		assert.NotZero(t, res.exit)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, fmt.Sprintf("agents.alpha.models: %q is not declared under models", maxEffortModel))
	})

	t.Run("the render is the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		args := append(openrouterArgs(), levelAgents(t, two...)...)
		assert.Equal(t, renderOK(t, args...), renderOK(t, append([]string{"--skip-schema-validation"}, args...)...))
	})
}

func TestAgentReasoningEffortRejections(t *testing.T) {
	t.Parallel()
	const (
		list    = "agents.alpha.models: reasoningEffort must be one of none, minimal, low, medium, high, xhigh, max"
		onlyMax = "agents.alpha.models: reasoningEffort max is set by the gateway, and only for an OpenRouter model"
		path    = "/agents/alpha/models/0/reasoningEffort"
	)
	refused := func(t *testing.T, args []string) string {
		t.Helper()
		res := helmTemplate(t, args...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		return res.stderr
	}

	t.Run("max needs an OpenRouter model", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, model string
			args        []string
		}{
			{"mock", levelModel, nil},
			{"the mock profile", levelModel, mockArgs()},
			{"anthropic", "claude-opus-5-6", []string{"-f", overlay("anthropic")}},
			{"bedrock", "claude-opus-5-6", bedrockArgs()},
			{"a mock model beside openrouter", "claude-opus-5-6", openrouterArgs()},
		} {
			for _, skip := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, schema skipped %v", tt.name, skip), func(t *testing.T) {
					t.Parallel()
					args := append(slices.Clone(tt.args), levelAgents(t, levelAgent{"alpha", tt.model, "max"})...)
					if skip {
						args = append(args, "--skip-schema-validation")
					}
					assert.Contains(t, refused(t, args), onlyMax)
				})
			}
		}
	})

	t.Run("an unknown level or a wrong type", func(t *testing.T) {
		t.Parallel()
		for _, tt := range effortBadValues {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				args := levelAgents(t, levelAgent{"alpha", levelModel, tt.yaml})
				assert.Contains(t, refused(t, args), path, "the schema refuses it")
				stderr := refused(t, append(args, "--skip-schema-validation"))
				assert.Regexp(t, regexp.QuoteMeta(list)+"\n", stderr, "the template refuses it too, with the whole list")
			})
		}
		t.Run("a YAML injection is not echoed", func(t *testing.T) {
			t.Parallel()
			value := `"` + strings.ReplaceAll(effortInjection, "\n", `\n`) + `"`
			args := append(levelAgents(t, levelAgent{"alpha", levelModel, value}), "--skip-schema-validation")
			stderr := refused(t, args)
			assert.Contains(t, stderr, list)
			assert.NotContains(t, stderr, "evil.test")
		})
	})

	t.Run("a level on a decision model", func(t *testing.T) {
		t.Parallel()
		for _, level := range []string{"high", "max"} {
			for _, skip := range []bool{false, true} {
				args := append(openrouterArgs(), levelAgents(t, levelAgent{"alpha", "jev-1-14", level})...)
				if skip {
					args = append(args, "--skip-schema-validation")
				}
				assert.Contains(t, refused(t, args), `agents.alpha.models: "jev-1-14" is a decision model; an agent needs a chat model`)
			}
		}
	})
}

// agentEffortProblem says how the chart's list of agent levels differs from what it must be: kagent's, then
// max, which only the gateway can set today.
func agentEffortProblem(kagent, chart []string) string {
	if slices.Contains(kagent, "max") {
		return "kagent's ModelConfig now accepts max: render it in the ModelConfig (templates/kagent/modelconfigs.yaml) " +
			"and drop the <model>.max gateway object (templates/inference/models.yaml)"
	}
	if want := append(slices.Clone(kagent), "max"); !slices.Equal(chart, want) {
		return fmt.Sprintf("the agent levels are %v, want kagent's and then max: %v", chart, want)
	}
	return ""
}

func TestAgentReasoningEffortEnumMatchesKagent(t *testing.T) {
	t.Parallel()
	crd := committedKagentEfforts(t)
	raw, ok := at(t, loadSchema(t), "definitions", "agent", "properties", "models", "items",
		"properties", "reasoningEffort", "anyOf", 0, "enum").([]any)
	require.True(t, ok)
	var schema []string
	for _, v := range raw {
		s, ok := v.(string)
		require.True(t, ok)
		schema = append(schema, s)
	}
	assert.Empty(t, agentEffortProblem(crd, schema), "the schema")

	res := helmTemplate(t, append(levelAgents(t, levelAgent{"alpha", levelModel, "turbo"}), "--skip-schema-validation")...)
	require.NotEqual(t, 0, res.exit)
	found := regexp.MustCompile(`reasoningEffort must be one of ([a-z, ]+)\n`).FindStringSubmatch(res.stderr)
	require.Len(t, found, 2, res.stderr)
	assert.Empty(t, agentEffortProblem(crd, strings.Split(found[1], ", ")), "the template")

	t.Run("a kagent that gains max says to drop the gateway object", func(t *testing.T) {
		t.Parallel()
		got, err := kagentEfforts(effortCRD(t, append(slices.Clone(crd), "max")))
		require.NoError(t, err)
		assert.Contains(t, agentEffortProblem(got, schema), "drop the <model>.max gateway object")
	})
	t.Run("a kagent list that otherwise differs is reported", func(t *testing.T) {
		t.Parallel()
		for name, list := range map[string][]string{
			"one more":  append(slices.Clone(crd), "ultra"),
			"one fewer": crd[1:],
		} {
			assert.Contains(t, agentEffortProblem(list, schema), "want kagent's and then max", name)
		}
	})
}

// TestShippedPersonaLevels pins the level each persona file states, so a new file needs a decision here.
func TestShippedPersonaLevels(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"security-audit-max": "max",
		"security-audit":     "xhigh",
		"general-deep":       "xhigh",
		"general-fast":       "xhigh",
		"review":             "high",
		"security-review":    "high",
		"security-verify":    "high",
		"triage":             "",
		"test-gaps":          "",
		"docs-check":         "xhigh",
		"finding-check":      "high",
		"threat-model":       "high",
		"build":              "",
	}
	entries, err := os.ReadDir(personaDir)
	require.NoError(t, err)
	got := map[string]string{}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".yaml")
		agent, _ := loadPersona(t, name)
		level, _ := at(t, agent, "models", 0).(object)["reasoningEffort"].(string)
		got[name] = level
		// A file states the level the example gives its model, so installing it changes nothing there.
		if level != "" && level != "max" {
			use := str(at(t, agent, "models", 0).(object), "use")
			assert.Equal(t, exampleEfforts()[use], level, name)
		}
	}
	assert.Equal(t, want, got)

	for _, name := range []string{"triage", "test-gaps"} {
		file, err := os.ReadFile(filepath.Join(personaDir, name+".yaml")) //nolint:gosec // repo file
		require.NoError(t, err)
		comment := strings.Join(strings.Fields(strings.ReplaceAll(string(file), "#", " ")), " ")
		assert.Contains(t, comment, "runs at the provider's default", "%s says why it states none", name)
	}

	for _, name := range []string{"review", "security-review", "security-verify"} {
		for profile, args := range map[string][]string{"anthropic": {"-f", overlay("anthropic")}, "bedrock": bedrockArgs()} {
			docs := parseDocs(t, renderOK(t, append(args, personaArgs(name)...)...))
			assert.Equal(t, wantConfig("claude-opus-5-6", "high"), named(t, docs, "ModelConfig", "claude-opus-5-6.high")["spec"], "%s on %s", name, profile)
		}
	}
}

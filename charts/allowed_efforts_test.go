package charts_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agents.<name>.models[].allowedEfforts lists the levels a caller may choose for a repository run. Each one
// adds an AgentTemplate "<agent>.<level>" with no Agent of its own, and the ModelConfig (and for max the
// gateway model) of the pair.

// effortAgent is one agent of a values file, which takes a repository. level and allowed are written as YAML;
// empty writes no key.
type effortAgent struct{ name, model, level, allowed string }

func effortAgents(t *testing.T, agents ...effortAgent) []string {
	t.Helper()
	var b strings.Builder
	b.WriteString("agents:\n")
	for _, a := range agents {
		fmt.Fprintf(&b, "  %s:\n    description: Reads <one> repository.\n    harness: kagent\n    workspace: true\n    models:\n      - use: %s\n", a.name, a.model)
		if a.level != "" {
			fmt.Fprintf(&b, "        reasoningEffort: %s\n", a.level)
		}
		if a.allowed != "" {
			fmt.Fprintf(&b, "        allowedEfforts: %s\n", a.allowed)
		}
		b.WriteString("    prompt:\n      text: Be brief.\n    outputSchemaJSON: '{\"type\":\"object\"}'\n    outputSchemaStrict: false\n")
	}
	return []string{"-f", valuesFile(t, b.String())}
}

// admissionTemplates is the per-request policy's closed list of AgentTemplates.
func admissionTemplates(t *testing.T, docs []rendered) string {
	t.Helper()
	policy := named(t, docs, "ValidatingAdmissionPolicy", perRequestPolicy)
	return str(at(t, policy, "spec", "variables", 0).(object), "expression")
}

// allowedObjects is what an agent's allowed levels add to a render: each level's template and ModelConfig,
// and the gateway model of max.
func allowedObjects(t *testing.T, docs []rendered, agent, model string, levels ...string) []object {
	t.Helper()
	var out []object
	for _, level := range levels {
		out = append(out, named(t, docs, "AgentTemplate", agent+"."+level), named(t, docs, "ModelConfig", model+"."+level))
		if level == "max" {
			out = append(out, named(t, docs, "AgentgatewayModel", model+".max"))
		}
	}
	return out
}

// without is docs but for the objects given.
func without(docs []rendered, objects ...object) []rendered {
	return slices.DeleteFunc(slices.Clone(docs), func(d rendered) bool {
		return slices.ContainsFunc(objects, func(o object) bool { return identity(o) == identity(d.obj) })
	})
}

// Only the two personas that are served by OpenRouter wherever they are installed let a caller choose.
func TestShippedPersonaAllowedEfforts(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(personaDir)
	require.NoError(t, err)
	got := map[string]any{}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".yaml")
		agent, _ := loadPersona(t, name)
		if allowed, ok := at(t, agent, "models", 0).(object)["allowedEfforts"]; ok {
			got[name] = allowed
		}
	}
	levels := []any{"high", "max"}
	assert.Equal(t, map[string]any{"security-audit": levels, "general-deep": levels}, got)
}

func TestAllowedEffortsRender(t *testing.T) {
	t.Parallel()
	const (
		high  = maxEffortModel + ".high"
		atMax = maxEffortModel + ".max"
	)

	t.Run("each level gets a template that differs only in its name and model and no Agent", func(t *testing.T) {
		t.Parallel()
		alpha := effortAgent{"alpha", maxEffortModel, "xhigh", ""}
		base := parseDocs(t, renderOK(t, append(openrouterArgs(), effortAgents(t, alpha)...)...))
		alpha.allowed = "[high, max]"
		docs := parseDocs(t, renderOK(t, append(openrouterArgs(), effortAgents(t, alpha)...)...))

		require.Len(t, docs, len(base)+5, "two templates, two ModelConfigs and the gateway model of max")
		assert.Equal(t, named(t, base, "AgentTemplate", "alpha"), named(t, docs, "AgentTemplate", "alpha"))
		assert.Equal(t, ofKind(base, "Agent"), ofKind(docs, "Agent"), "no Agent for a level")
		for level, config := range map[string]string{"high": high, "max": atMax} {
			want := clone(t, []rendered{{obj: named(t, docs, "AgentTemplate", "alpha")}})[0].obj
			want["metadata"].(object)["name"] = "alpha." + level
			want["spec"].(object)["modelConfig"].(object)["name"] = config
			assert.Equal(t, want, named(t, docs, "AgentTemplate", "alpha."+level))
		}
		assert.Equal(t, wantConfig(maxEffortModel, "high"), named(t, docs, "ModelConfig", high)["spec"])
		assert.Equal(t, wantConfig(atMax, ""), named(t, docs, "ModelConfig", atMax)["spec"])
		assert.NotNil(t, find(docs, "AgentgatewayModel", atMax))
		assert.Nil(t, find(base, "AgentgatewayModel", atMax))
		assert.Empty(t, maxViolations(t, "openrouter", docs, []string{maxEffortModel + ".xhigh", high, atMax}, "alpha"))
	})

	t.Run("a pair that several agents name as a level or an allowed one renders once", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(openrouterArgs(), effortAgents(t,
			effortAgent{"alpha", maxEffortModel, "xhigh", "[high]"},
			effortAgent{"beta", maxEffortModel, "high", "[max]"},
			effortAgent{"gamma", maxEffortModel, "", "[high, max]"},
			effortAgent{"delta", maxEffortModel, "max", ""},
		)...)...))
		assert.Empty(t, maxViolations(t, "openrouter", docs, []string{maxEffortModel + ".xhigh", high, atMax},
			"alpha", "beta", "gamma", "delta"),
			"one ModelConfig for each pair and one gateway model for max")
		assert.Equal(t, []string{"alpha", "alpha.high", "beta", "beta.max", "delta", "gamma", "gamma.high", "gamma.max", "sample"},
			releaseTemplates(docs))
	})

	t.Run("the admission list gains the names and nothing else changes", func(t *testing.T) {
		t.Parallel()
		base := parseDocs(t, renderOK(t, append(openrouterArgs(), effortAgents(t, effortAgent{"alpha", maxEffortModel, "xhigh", ""})...)...))
		docs := parseDocs(t, renderOK(t, append(openrouterArgs(), effortAgents(t, effortAgent{"alpha", maxEffortModel, "xhigh", "[max, high]"})...)...))
		assert.Equal(t, `["alpha","sample"]`, admissionTemplates(t, base))
		assert.Equal(t, `["alpha","alpha.high","alpha.max","sample"]`, admissionTemplates(t, docs))
		assert.Empty(t, admissionViolations(docs, false, "alpha"), "the policy is the pinned one, and the quota counts agents only")
	})

	t.Run("the render is the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		args := append(openrouterArgs(), effortAgents(t, effortAgent{"alpha", maxEffortModel, "xhigh", "[high, max]"})...)
		assert.Equal(t, renderOK(t, args...), renderOK(t, append([]string{"--skip-schema-validation"}, args...)...))
	})

	t.Run("a name of 63 characters is accepted", func(t *testing.T) {
		t.Parallel()
		name := strings.Repeat("a", 58)
		docs := parseDocs(t, renderOK(t, effortAgents(t, effortAgent{name, levelModel, "", "[high]"})...))
		assert.NotNil(t, find(docs, "AgentTemplate", name+".high"))
	})
}

func TestAllowedEffortsFilterEnv(t *testing.T) {
	t.Parallel()
	const key = "DRYDOCK_AGENT_EFFORTS"
	render := func(t *testing.T, allowed string, agents ...effortAgent) []rendered {
		t.Helper()
		args := append(openrouterArgs(), orchestrationArgs()...)
		args = append(args, effortAgents(t, agents...)...)
		args = append(args, "-f", valuesFile(t, "orchestration:\n  allowedAgents: ["+allowed+"]\n"))
		return parseDocs(t, renderOK(t, args...))
	}

	t.Run("every declared agent with a list whether named or not and its default from the agent or else the model", func(t *testing.T) {
		t.Parallel()
		docs := render(t, "sample, review, alpha, beta, gamma, delta, ghost",
			effortAgent{"alpha", maxEffortModel, "low", "[high, max]"},
			effortAgent{"beta", maxEffortModel, "", "[low]"},
			effortAgent{"gamma", levelModel, "", "[high]"},
			effortAgent{"delta", maxEffortModel, "max", ""},
			effortAgent{"epsilon", maxEffortModel, "", "[low]"},
		)
		env := envOf(t, docs)
		var got map[string]map[string]any
		require.NoError(t, json.Unmarshal([]byte(env[key]), &got))
		assert.Equal(t, map[string]map[string]any{
			"alpha":   {"default": "low", "allowed": []any{"high", "max"}},
			"beta":    {"default": exampleEfforts()[maxEffortModel], "allowed": []any{"low"}},
			"gamma":   {"allowed": []any{"high"}},
			"epsilon": {"default": exampleEfforts()[maxEffortModel], "allowed": []any{"low"}},
		}, got, "epsilon is declared and not named; not delta, which has no list, nor ghost, which is named and not declared")
		var defs map[string]map[string]any
		require.NoError(t, json.Unmarshal([]byte(env["DRYDOCK_AGENT_DEFINITIONS"]), &defs))
		for name, def := range defs {
			assert.ElementsMatch(t, []string{"model", "provider"}, slices.Collect(maps.Keys(def)),
				"an older filter refuses any other member of the definition of %s", name)
		}
	})

	t.Run("a declared agent with a list counts though allowedAgents omits it", func(t *testing.T) {
		t.Parallel()
		docs := render(t, "sample, review, alpha",
			effortAgent{"alpha", maxEffortModel, "high", ""},
			effortAgent{"beta", maxEffortModel, "", "[low]"},
		)
		var got map[string]map[string]any
		require.NoError(t, json.Unmarshal([]byte(envOf(t, docs)[key]), &got))
		assert.Equal(t, map[string]map[string]any{
			"beta": {"default": exampleEfforts()[maxEffortModel], "allowed": []any{"low"}},
		}, got)
	})

	t.Run("absent when no callable agent has a list", func(t *testing.T) {
		t.Parallel()
		docs := render(t, "sample, review, alpha, ghost", effortAgent{"alpha", maxEffortModel, "high", ""})
		assert.NotContains(t, envOf(t, docs), key)
	})
}

func TestAllowedEffortsRejections(t *testing.T) {
	t.Parallel()
	const (
		list    = "agents.alpha.models: allowedEfforts must be a list of one or more of none, minimal, low, medium, high, xhigh, max"
		twice   = "agents.alpha.models: allowedEfforts lists a level twice"
		asUsual = "agents.alpha.models: allowedEfforts lists the level a run without effort already uses; leave it out"
		onlyMax = "agents.alpha.models: allowedEfforts max is set by the gateway, and only for an OpenRouter model"
		long    = "allowedEfforts makes an AgentTemplate name longer than 63 characters"
		path    = "/agents/alpha/models/0/allowedEfforts"
	)
	refused := func(t *testing.T, args []string) string {
		t.Helper()
		res := helmTemplate(t, args...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		return res.stderr
	}
	alpha := func(model, level, allowed string) []effortAgent {
		return []effortAgent{{"alpha", model, level, allowed}}
	}

	// The schema and drydock.validate both refuse these.
	for _, tt := range []struct{ name, allowed, want string }{
		{"an unknown level", "[turbo]", list},
		{"a level in the wrong case", "[High]", list},
		{"a string", "high", list},
		{"an object", "{high: true}", list},
		{"null", "null", list},
		{"a number in the list", "[5]", list},
		{"a list in the list", "[[high]]", list},
		{"an empty list", "[]", list},
		{"a repeated level", "[high, high]", twice},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := effortAgents(t, alpha(levelModel, "", tt.allowed)...)
			assert.Contains(t, refused(t, args), path, "the schema refuses it")
			assert.Contains(t, refused(t, append(args, "--skip-schema-validation")), tt.want, "and so does the template")
		})
	}

	// A schema cannot say these, so drydock.validate does, with or without it.
	for _, tt := range []struct {
		name string
		args []string
		of   []effortAgent
		want string
	}{
		{"the agent's own level", openrouterArgs(), alpha(maxEffortModel, "high", "[low, high]"), asUsual},
		{"the model's level on an agent that states none", openrouterArgs(), alpha(maxEffortModel, "", "[xhigh]"), asUsual},
		{"max on the mock", nil, alpha(levelModel, "", "[max]"), onlyMax},
		{"max on anthropic", []string{"-f", overlay("anthropic")}, alpha("claude-opus-5-6", "", "[high, max]"), onlyMax},
		{"max on bedrock", bedrockArgs(), alpha("claude-opus-5-6", "", "[max]"), onlyMax},
		{"a decision model", openrouterArgs(), alpha("jev-1-14", "", "[high]"),
			`agents.alpha.models: "jev-1-14" is a decision model; an agent needs a chat model`},
		{"a template name of 64 characters", nil, []effortAgent{{strings.Repeat("a", 59), levelModel, "", "[high]"}}, long},
	} {
		for _, skip := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s with the schema skipped %v", tt.name, skip), func(t *testing.T) {
				t.Parallel()
				args := append(slices.Clone(tt.args), effortAgents(t, tt.of...)...)
				if skip {
					args = append(args, "--skip-schema-validation")
				}
				assert.Contains(t, refused(t, args), tt.want)
			})
		}
	}

	t.Run("a YAML injection is not echoed", func(t *testing.T) {
		t.Parallel()
		value := `["` + strings.ReplaceAll(effortInjection, "\n", `\n`) + `"]`
		stderr := refused(t, append(effortAgents(t, alpha(levelModel, "", value)...), "--skip-schema-validation"))
		assert.Contains(t, stderr, list)
		assert.NotContains(t, stderr, "evil.test")
	})

	t.Run("the schema's list is the one reasoningEffort has", func(t *testing.T) {
		t.Parallel()
		entry := at(t, loadSchema(t), "definitions", "agent", "properties", "models", "items", "properties").(object)
		assert.Equal(t, at(t, entry, "reasoningEffort", "anyOf", 0, "enum"), at(t, entry, "allowedEfforts", "items", "enum"))
	})
}

// An agent of each kind: the key and levels, the key alone and neither.
func TestAllowedEffortsNeedTheWorkspaceKey(t *testing.T) {
	t.Parallel()
	const levels = "        allowedEfforts: [high]\n"
	agent := func(name, key, allowed string) string {
		return "  " + name + ":\n    harness: kagent\n" + key + "    models:\n      - use: " + levelModel + "\n" + allowed +
			"    prompt:\n      text: hi\n"
	}
	const takes = "    workspace: true\n"

	for _, tc := range []struct{ name, key, wantErr string }{
		{"levels and no key", "", "at '/agents/alpha': missing property 'workspace'"},
		{"levels and the key false", "    workspace: false\n", "at '/agents/alpha/workspace': value must be true"},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, "-f", valuesFile(t, "agents:\n"+agent("alpha", tc.key, levels)))
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tc.wantErr)
		})
	}

	lists := func(t *testing.T, values string, extra ...string) (string, map[string]string) {
		t.Helper()
		args := append(orchestrationArgs(), "-f", valuesFile(t, values+
			"orchestration:\n  allowedAgents: [sample, both, plain, neither, stripped]\n"))
		docs := parseDocs(t, renderOK(t, append(args, extra...)...))
		return admissionTemplates(t, docs), envOf(t, docs)
	}

	t.Run("one agent of each kind", func(t *testing.T) {
		t.Parallel()
		policy, env := lists(t, "agents:\n"+agent("both", takes, levels)+agent("plain", takes, "")+agent("neither", "", ""))
		assert.Equal(t, `["both","both.high","plain","sample"]`, policy)
		assert.Equal(t, `["both","plain","sample"]`, env["DRYDOCK_WORKSPACE_AGENTS"])
		assert.JSONEq(t, `{"both":{"allowed":["high"]}}`, env["DRYDOCK_AGENT_EFFORTS"])
	})

	// Without the schema such an agent renders its level's template, which nothing lists.
	t.Run("levels without the key are listed nowhere with the schema skipped", func(t *testing.T) {
		t.Parallel()
		policy, env := lists(t, "agents:\n"+agent("stripped", "", levels), "--skip-schema-validation")
		assert.Equal(t, `["sample"]`, policy)
		assert.Equal(t, `["sample"]`, env["DRYDOCK_WORKSPACE_AGENTS"])
		assert.NotContains(t, env, "DRYDOCK_AGENT_EFFORTS")
	})
}

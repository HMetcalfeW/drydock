package charts_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	variantFast = "general-fast"
	variantDeep = "general-deep"
	// variantSlug is the one OpenRouter slug that both model keys of the example serve.
	variantSlug = "deepseek/deepseek-v4.1-flash"
)

func variantsExamplePath() string {
	return filepath.Join(repoDir, "examples", "general-purpose-variants.yaml")
}

// variantsAllowed adds the two variants to the orchestration fixture's allowedAgents (Helm replaces lists).
func variantsAllowed(t *testing.T) string {
	t.Helper()
	return valuesFile(t, "orchestration:\n  allowedAgents: [sample, review, "+variantFast+", "+variantDeep+"]\n")
}

// variantsArgs is the openrouter profile with the orchestration fixture and the example, as an operator
// applies it. The fixture's list admits only sample and review until a later file names the variants.
func variantsArgs(extra ...string) []string {
	args := []string{"-f", overlay("openrouter")}
	args = append(args, orchestrationArgs()...)
	args = append(args, "-f", variantsExamplePath())
	return append(args, extra...)
}

// variantEnv returns the DRYDOCK_AGENT_DEFINITIONS and DRYDOCK_AGENT_DESCRIPTIONS the filter gets.
func variantEnv(t *testing.T, docs []rendered) (defs map[string]definition, descs map[string]string, allowed []string) {
	t.Helper()
	env := envOf(t, docs)
	require.NoError(t, json.Unmarshal([]byte(env["DRYDOCK_AGENT_DEFINITIONS"]), &defs))
	require.NoError(t, json.Unmarshal([]byte(env["DRYDOCK_AGENT_DESCRIPTIONS"]), &descs))
	return defs, descs, strings.Split(env["DRYDOCK_ALLOWED_AGENTS"], ",")
}

func TestGeneralPurposeVariants(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, variantsArgs("-f", variantsAllowed(t))...))

	variants := []struct {
		name, model, effort string
		// routing words the description must carry so that the decision model can tell the variants apart
		hints []string
	}{
		{variantFast, "deepseek-v4-1-flash-low", "low", []string{"quick", "low-reasoning"}},
		{variantDeep, "deepseek-v4-1-flash-high", "high", []string{"hard", "high-reasoning", "multi-step"}},
	}

	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			template := named(t, docs, "AgentTemplate", v.name)
			assert.Equal(t, v.model, str(template, "spec", "modelConfig", "name"), "the variant names its own model key")

			config := named(t, docs, "ModelConfig", v.model)
			assert.Equal(t, v.model, str(config, "spec", "model"))
			assert.Equal(t, v.effort, str(config, "spec", "openAI", "reasoningEffort"), "the level belongs to the model key")

			// Both keys serve one slug, so only the level tells the variants apart.
			gw := named(t, docs, "AgentgatewayModel", v.model)
			first, ok := at(t, gw, "spec", "policies", "transformations", 0).(object)
			require.True(t, ok)
			assert.Equal(t, "model", str(first, "field"))
			assert.Equal(t, `"`+variantSlug+`"`, str(first, "expression"))

			// An Agent that points at the template, on the harness without a shell.
			agent := named(t, docs, "Agent", v.name)
			assert.Equal(t, v.name, str(agent, "spec", "template", "ref", "name"))
			assert.Equal(t, "kagent-default", str(agent, "spec", "harnessRef", "name"))

			desc := str(template, "spec", "description")
			assert.LessOrEqual(t, len(desc), 256)
			for _, hint := range v.hints {
				assert.Contains(t, desc, hint, "the description is the routing input")
			}

			prompt := str(template, "spec", "systemPrompt")
			assert.Contains(t, prompt, "no shell and no other tools")
			assert.Contains(t, prompt, "never say\nthat you ran, tested or fetched anything")
			for _, claim := range []string{"you can run", "you have a shell", "use the bash tool", "browse the web for"} {
				assert.NotContains(t, strings.ToLower(prompt), claim, "no tool the variant lacks")
			}
		})
	}

	t.Run("the variants differ in description, prompt and level, and share a slug", func(t *testing.T) {
		t.Parallel()
		fast, deep := named(t, docs, "AgentTemplate", variantFast), named(t, docs, "AgentTemplate", variantDeep)
		assert.NotEqual(t, str(fast, "spec", "description"), str(deep, "spec", "description"))
		assert.NotEqual(t, str(fast, "spec", "systemPrompt"), str(deep, "spec", "systemPrompt"))
		assert.NotEqual(t, str(fast, "spec", "modelConfig", "name"), str(deep, "spec", "modelConfig", "name"))
	})

	t.Run("the filter admits both, describes both and lets both take a workspace", func(t *testing.T) {
		t.Parallel()
		defs, descs, allowed := variantEnv(t, docs)
		for _, v := range variants {
			assert.Contains(t, allowed, v.name)
			assert.Equal(t, definition{Model: v.model, Provider: "openrouter"}, defs[v.name])
			assert.Equal(t, str(named(t, docs, "AgentTemplate", v.name), "spec", "description"), descs[v.name])
			route := named(t, docs, "HTTPRoute", "orchestration")
			assert.Contains(t, collectStrings(route), "/agents/kagent/"+v.name)
		}
	})

	t.Run("the per-request admission policy and the quota take them in", func(t *testing.T) {
		t.Parallel()
		assert.Empty(t, admissionViolations(docs, true))
		policy := named(t, docs, "ValidatingAdmissionPolicy", "drydock-per-request-agents")
		var templates []string
		for _, s := range collectStrings(policy) {
			if strings.Contains(s, variantFast) {
				templates = append(templates, s)
			}
		}
		require.NotEmpty(t, templates, "the allow-list of AgentTemplates names the variant")
		assert.Contains(t, templates[0], variantDeep)
	})

	t.Run("the example only adds objects", func(t *testing.T) {
		t.Parallel()
		without := renderOK(t, append([]string{"-f", overlay("openrouter")}, append(orchestrationArgs(), "-f", variantsAllowed(t))...)...)
		with := renderOK(t, variantsArgs("-f", variantsAllowed(t))...)
		want := []string{
			"agentgateway.dev/v1alpha1|AgentgatewayModel|drydock-inference|deepseek-v4-1-flash-high",
			"agentgateway.dev/v1alpha1|AgentgatewayModel|drydock-inference|deepseek-v4-1-flash-low",
			"api.kagent.dev/v1alpha3|Agent|kagent|general-deep",
			"api.kagent.dev/v1alpha3|Agent|kagent|general-fast",
			"api.kagent.dev/v1alpha3|AgentTemplate|kagent|general-deep",
			"api.kagent.dev/v1alpha3|AgentTemplate|kagent|general-fast",
			"api.kagent.dev/v1alpha3|ModelConfig|kagent|deepseek-v4-1-flash-high",
			"api.kagent.dev/v1alpha3|ModelConfig|kagent|deepseek-v4-1-flash-low",
			// the filter's environment (definitions and descriptions), the policy's allow-list and the Agent quota
			"v1|ResourceQuota|kagent|drydock-agents",
			"apps/v1|Deployment|kagent|orchestration-filter",
			"admissionregistration.k8s.io/v1|ValidatingAdmissionPolicy||drydock-per-request-agents",
		}
		got := differingDocs(t, without, with)
		slices.Sort(got)
		slices.Sort(want)
		assert.Equal(t, want, got)
	})
}

func TestGeneralPurposeVariantsNeedAnAllowedName(t *testing.T) {
	t.Parallel()
	// The orchestration fixture admits sample and review only: a declared variant is neither routable nor
	// described to the decision model until the operator adds its name.
	docs := parseDocs(t, renderOK(t, variantsArgs()...))
	require.NotNil(t, find(docs, "AgentTemplate", variantFast), "declared")
	defs, descs, allowed := variantEnv(t, docs)
	route := collectStrings(named(t, docs, "HTTPRoute", "orchestration"))
	for _, name := range []string{variantFast, variantDeep} {
		assert.NotContains(t, allowed, name)
		assert.NotContains(t, defs, name)
		assert.NotContains(t, descs, name)
		assert.NotContains(t, route, "/agents/kagent/"+name)
	}
}

func TestGeneralPurposeVariantsRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		message string
	}{
		{"a variant that names a model the release does not declare", append(variantsArgs(), "--set", "agents."+variantFast+".models[0].use=undeclared-model"),
			`agents.general-fast.models: "undeclared-model" is not declared under models`},
		{"a variant on the decision model", append(variantsArgs(), "--set", "agents."+variantFast+".models[0].use=jev-1-14"),
			`"jev-1-14" is a decision model`},
		{"a variant with a level of its own", append(variantsArgs(), "--set-string", "agents."+variantFast+".reasoningEffort=high"),
			"additional properties 'reasoningEffort' not allowed"},
		{"a variant with a model field", append(variantsArgs(), "--set-string", "agents."+variantFast+".model=claude-opus-5-5"),
			"additional properties 'model' not allowed"},
		{"a variant that sets a level on its model entry", append(variantsArgs(), "--set-string", "agents."+variantFast+".models[0].reasoningEffort=high"),
			"additional properties 'reasoningEffort' not allowed"},
		{"a variant with two models", append(variantsArgs(), "--set", "agents."+variantFast+".models[1].use=claude-opus-5-5"),
			"maxItems: got 2, want 1"},
		{"a model key with a level that does not exist", append(variantsArgs(), "--set-string", "models.deepseek-v4-1-flash-low.reasoningEffort=extreme"),
			"/models/deepseek-v4-1-flash-low"},
		{"a variant named like a per-request Agent", append(variantsArgs(), "--set", "agents.dd-run-general.harness=kagent"),
			"invalid propertyName 'dd-run-general'"},
		{"a variant named like the subscription probe", []string{
			"--set", "agents.subscription-probe.harness=kagent",
			"--set", "agents.subscription-probe.models[0].use=claude-opus-5-5",
			"--set", "agents.subscription-probe.prompt.text=hi",
		}, "subscription-probe"},
		{"the example without the openrouter profile", []string{"-f", variantsExamplePath()},
			"at '/providers/openrouter': missing property 'type'"},
		{"the example on the mock profile", []string{"-f", overlay("mock"), "-f", variantsExamplePath()},
			"at '/providers/openrouter': missing property 'type'"},
		{"a second key for the slug with no modelIds entry", append(variantsArgs(), "--set", "models.deepseek-v4-1-flash-mid.provider=openrouter"),
			`models.deepseek-v4-1-flash-mid: provider "openrouter" has no modelIds entry for it`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, tt.args...)
			assert.NotZero(t, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.message)
		})
	}
}

// TestGeneralPurposeVariantsOnClaudeNames shows the variants without a new model key: two agents on
// models the operator already declares, which works under every profile (a provider that has no modelIds,
// such as anthropic, cannot serve one model under two keys).
func TestGeneralPurposeVariantsOnClaudeNames(t *testing.T) {
	t.Parallel()
	const values = `agents:
  general-fast:
    description: General-purpose assistant for quick answers on a small model.
    harness: kagent
    models:
      - use: claude-haiku-5-5
    prompt:
      text: You are a general-purpose assistant. You have no shell and no other tools.
  general-deep:
    description: General-purpose assistant for hard problems on the largest model.
    harness: kagent
    models:
      - use: claude-opus-5-5
    prompt:
      text: You are a general-purpose assistant. You have no shell and no other tools.
`
	for _, tt := range []struct {
		name string
		args []string
		kind string
	}{
		{"the defaults", nil, "mock"},
		{"the anthropic profile", []string{"-f", overlay("anthropic")}, "anthropic"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := parseDocs(t, renderOK(t, tt.args...))
			docs := parseDocs(t, renderOK(t, append(slices.Clone(tt.args), "-f", valuesFile(t, values))...))
			assert.Equal(t, "claude-haiku-5-5", str(named(t, docs, "AgentTemplate", variantFast), "spec", "modelConfig", "name"))
			assert.Equal(t, "claude-opus-5-5", str(named(t, docs, "AgentTemplate", variantDeep), "spec", "modelConfig", "name"))
			assert.Equal(t, "high", str(named(t, docs, "ModelConfig", "claude-opus-5-5"), "spec", "openAI", "reasoningEffort"))
			assert.Empty(t, str(named(t, docs, "ModelConfig", "claude-haiku-5-5"), "spec", "openAI", "reasoningEffort"))
			assert.Len(t, ofKind(docs, "ModelConfig"), len(ofKind(base, "ModelConfig")), "no model key is added")
			assert.Len(t, ofKind(docs, "AgentgatewayModel"), len(ofKind(base, "AgentgatewayModel")), "the gateway serves no new model")
		})
	}
}

// TestGeneralPurposeExampleIsClosed reads the example as data: it sets only the keys an operator's
// deployment file may set for variants, and an agent in it carries only the closed agent keys.
func TestGeneralPurposeExampleIsClosed(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(variantsExamplePath())
	require.NoError(t, err)
	var doc struct {
		Providers map[string]map[string]any `json:"providers"`
		Models    map[string]map[string]any `json:"models"`
		Agents    map[string]map[string]any `json:"agents"`
	}
	require.NoError(t, yaml.UnmarshalStrict(raw, &doc))

	assert.Equal(t, []string{"openrouter"}, mapKeys(doc.Providers))
	assert.Equal(t, []string{"modelIds"}, mapKeys(doc.Providers["openrouter"]), "no host, Secret or URL")
	assert.Equal(t, []string{variantDeep, variantFast}, mapKeys(doc.Agents))
	for name, agent := range doc.Agents {
		for key := range agent {
			assert.Contains(t, overlayAgentKeys, key, "agents.%s.%s", name, key)
		}
	}
	for name, model := range doc.Models {
		assert.Equal(t, []string{"provider", "reasoningEffort"}, mapKeys(model), name)
	}
	var top map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &top))
	assert.Equal(t, []string{"agents", "models", "providers"}, mapKeys(top), "no orchestration list: the operator owns it")
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

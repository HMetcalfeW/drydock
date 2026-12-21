package charts_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestModelCatalog pins when the catalog overlay renders and under which upstream id. The pinned gateway's
// catalog lacks claude-opus-5-6, so without its entry a reasoning effort would reach the model as a token
// budget, which it refuses. TestInvariants checks the same for every render case.
func TestModelCatalog(t *testing.T) {
	t.Parallel()
	const opus = "claude-opus-5-6"
	anthropic := []string{"-f", overlay("anthropic")}
	// An id with every character class the schema admits: the JSON must carry it unchanged.
	const oddID = "synthetic/anthropic.claude-example_1:0"

	tests := []struct {
		name string
		args []string
		want map[string]string // catalog provider -> upstream id; nil means no overlay
	}{
		{name: "defaults", args: nil},
		{name: "mock", args: mockArgs()},
		{name: "openrouter alone leaves Opus on the mock", args: openrouterArgs()},
		{name: "anthropic", args: anthropic, want: map[string]string{"anthropic": opus}},
		{name: "bedrock", args: bedrockArgs(), want: map[string]string{"aws.bedrock": fixtureModelID(opus)}},
		{
			name: "bedrock with another id",
			args: append(bedrockArgs(), "--set", "providers.bedrock.modelIds."+opus+"="+oddID),
			want: map[string]string{"aws.bedrock": oddID},
		},
		{
			name: "Opus on Anthropic, the other Claude names on the mock",
			args: append(append([]string{}, anthropic...), "--set", "models.claude-sonnet-5-5.provider=mock", "--set", "models.claude-haiku-5-5.provider=mock"),
			want: map[string]string{"anthropic": opus},
		},
		{
			name: "Opus moved to the mock beside Claude names on Anthropic",
			args: append(append([]string{}, anthropic...), "--set", "models."+opus+".provider=mock"),
		},
		{
			name: "Opus removed",
			args: append(append([]string{}, anthropic...), "--set", "agents.sample.models[0].use=claude-sonnet-5-5", "--set", "models."+opus+"=null"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, tc.args...))
			assert.Empty(t, catalogViolations(docs, releaseNS, tc.want))
			params := named(t, docs, "AgentgatewayParameters", "inference-gateway")
			assert.Equal(t, tc.want != nil, hasKey(params, "modelCatalog"), "the inference gateway names the overlay exactly when it renders")
		})
	}

	t.Run("a bedrock variant is recognized by its id", func(t *testing.T) {
		t.Parallel()
		const main, variant, hidden = "us.anthropic.claude-opus-5-6", "global.anthropic.claude-opus-5-6", "synthetic/opaque-profile"
		file := valuesFile(t, "providers:\n  bedrock:\n    modelIds:\n      "+opus+": "+main+"\n      opus-high: "+variant+"\n      opus-hidden: "+hidden+
			"\nmodels:\n  opus-high: {provider: bedrock, reasoningEffort: high}\n  opus-hidden: {provider: bedrock}\n")
		docs := parseDocs(t, renderOK(t, append(bedrockArgs(), "-f", file)...))
		data, _ := named(t, docs, "ConfigMap", "inference-model-catalog")["data"].(object)
		text, _ := data["catalog.json"].(string)
		assert.JSONEq(t, `{"providers":{"aws.bedrock":{"models":{"`+main+`":{"tags":["adaptive_thinking"]},"`+variant+`":{"tags":["adaptive_thinking"]}}}}}`, text)
	})

	t.Run("the orchestration gateway never names it", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(decisionOrchestrationArgs(), anthropic...)...))
		assert.False(t, hasKey(named(t, docs, "AgentgatewayParameters", "orchestration"), "modelCatalog"))
	})

	t.Run("it follows the release namespace", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append([]string{"--namespace", "other"}, anthropic...)...))
		assert.Empty(t, catalogViolations(docs, "other", map[string]string{"anthropic": opus}))
	})

	t.Run("the detector fires", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, anthropic...))
		want := map[string]string{"anthropic": opus}
		require.Empty(t, catalogViolations(docs, releaseNS, want))
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, nil), "an overlay where none is wanted")
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, map[string]string{"aws.bedrock": opus}), "the wrong catalog provider")
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, map[string]string{"anthropic": "claude-opus-5-5"}), "the wrong id")
		assert.NotEmpty(t, catalogViolations(parseDocs(t, renderOK(t)), releaseNS, want), "a missing overlay")
		assert.NotEmpty(t, gatewayViolations(t, docs, releaseNS, false, nil), "modelCatalog where none is wanted")
		assert.NotEmpty(t, gatewayViolations(t, parseDocs(t, renderOK(t)), releaseNS, false, want), "modelCatalog missing")
	})
}

// TestOpusRename pins the two claims of the upgrade note in docs/deployment.md: a file that still names the
// old Opus is refused, and a deployment can keep claude-opus-5-5 by removing the new name.
func TestOpusRename(t *testing.T) {
	t.Parallel()
	const old, opus = "claude-opus-5-5", "claude-opus-5-6"
	anthropic := []string{"-f", overlay("anthropic")}

	t.Run("a level on the old name alone is refused", func(t *testing.T) {
		t.Parallel()
		file := valuesFile(t, "models:\n  "+old+":\n    reasoningEffort: high\n")
		res := helmTemplate(t, append(append([]string{}, anthropic...), "-f", file)...)
		assert.NotEqual(t, 0, res.exit)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "at '/models/"+old+"': missing property 'provider'")
	})

	t.Run("a bedrock file that maps only the old name is refused", func(t *testing.T) {
		t.Parallel()
		file := valuesFile(t, "providers:\n  bedrock:\n    region: "+fixtureRegion+"\n    modelIds:\n      "+old+": "+fixtureModelID(opus)+
			"\n      claude-sonnet-5-5: "+fixtureModelID("claude-sonnet-5-5")+"\n      claude-haiku-5-5: "+fixtureModelID("claude-haiku-5-5")+"\n")
		res := helmTemplate(t, "-f", overlay("bedrock"), "-f", file)
		assert.NotEqual(t, 0, res.exit)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, `models.`+opus+`: provider "bedrock" has no modelIds entry for it`)
	})

	t.Run("an in-place upgrade that reuses the earlier profile's values", func(t *testing.T) {
		t.Parallel()
		// What the anthropic profile of the previous version left in a release, below this version's files.
		stored := valuesFile(t, "models:\n  "+old+": {provider: anthropic}\nagents:\n  sample:\n    models:\n      - use: "+old+"\n")
		remove := valuesFile(t, "models:\n  "+old+": null\n")
		move := valuesFile(t, "agents:\n  sample:\n    models:\n      - use: "+opus+"\n")
		args := append([]string{"-f", stored}, anthropic...)

		docs := parseDocs(t, renderOK(t, args...))
		assert.NotNil(t, find(docs, "AgentgatewayModel", old), "the old model stays")
		assert.NotNil(t, find(docs, "AgentgatewayModel", opus), "beside the new one")

		res := helmTemplate(t, append(append([]string{}, args...), "-f", remove)...)
		assert.NotEqual(t, 0, res.exit, "sample still names the old model")
		assert.Contains(t, res.stderr, `agents.sample.models: "`+old+`" is not declared under models`)

		assert.NotContains(t, renderOK(t, append(append([]string{}, args...), "-f", remove, "-f", move)...), old)
	})

	t.Run("a deployment keeps the old name", func(t *testing.T) {
		t.Parallel()
		rebind := "    models:\n      - use: " + old + "\n"
		file := valuesFile(t, "models:\n  "+opus+": null\n  "+old+":\n    provider: anthropic\nagents:\n  sample:\n"+rebind+
			"  review:\n"+rebind+"  security-review:\n"+rebind+"  security-verify:\n"+rebind)
		args := append([]string{}, anthropic...)
		for _, persona := range []string{"review", "security-review", "security-verify"} {
			args = append(args, "-f", filepath.Join(chartDir, "personas", persona+".yaml"))
		}
		res := helmTemplate(t, append(args, "-f", file)...)
		require.Equal(t, 0, res.exit, res.stderr)
		assert.NotContains(t, res.stdout, opus)
		docs := parseDocs(t, res.stdout)
		assert.NotNil(t, find(docs, "AgentgatewayModel", old))
		assert.NotNil(t, find(docs, "ModelConfig", old))
		assert.Empty(t, catalogViolations(docs, releaseNS, nil), "the pinned gateway's catalog already has "+old)
	})
}

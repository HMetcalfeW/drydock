package charts_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestModelCatalog pins when the catalog overlay renders and under which upstream id. The pinned gateway's
// catalog lacks many bedrock ids (every ARN, and some geographies), and without an entry a reasoning effort
// would reach the model as a token budget, which it refuses. It has the three names that the anthropic provider
// sends, so those get no entry. TestInvariants checks the same for every render case.
func TestModelCatalog(t *testing.T) {
	t.Parallel()
	const opus = "claude-opus-5-6"
	anthropic := []string{"-f", overlay("anthropic")}
	// An id with every character class the schema admits: the JSON must carry it unchanged.
	const oddID = "synthetic/anthropic.claude-opus-5-6_1:0"

	tests := []struct {
		name string
		args []string
		want map[string]string // catalog provider -> upstream id; nil means no overlay
	}{
		{name: "defaults", args: nil},
		{name: "mock", args: mockArgs()},
		{name: "openrouter alone leaves Opus on the mock", args: openrouterArgs()},
		{name: "anthropic: the catalog has every shipped name", args: anthropic},
		{name: "bedrock", args: bedrockArgs(), want: map[string]string{"aws.bedrock": fixtureModelID(opus)}},
		{
			name: "bedrock with another id",
			args: append(bedrockArgs(), "--set", "providers.bedrock.modelIds."+opus+"="+oddID),
			want: map[string]string{"aws.bedrock": oddID},
		},
		{
			name: "an Opus ID that names no model and is no ARN",
			args: append(bedrockArgs(), "--set", "providers.bedrock.modelIds."+opus+"=synthetic/anthropic.claude-example_1:0"),
		},
		{
			// An older model takes a budget and refuses adaptive thinking, under the Opus name too.
			name: "an older model under the Opus name",
			args: append(bedrockArgs(), "--set", "providers.bedrock.modelIds."+opus+"=us.anthropic.claude-opus-4-1-20250805-v1:0"),
		},
		{
			// Opus 5.5 is another model, so it takes neither Opus 5.6's entry nor its tags (docs/bedrock.md).
			name: "an ARN under the Opus name that names another Claude model",
			args: append(bedrockArgs(), "--set", "providers.bedrock.modelIds."+opus+"=arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-opus-5-5"),
		},
		{
			name: "Opus on Anthropic, the other Claude names on the mock",
			args: append(append([]string{}, anthropic...), "--set", "models.claude-sonnet-5-5.provider=mock", "--set", "models.claude-haiku-5-5.provider=mock"),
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
		want, err := json.Marshal(object{"providers": object{"aws.bedrock": object{"models": object{
			main: object{"tags": catalogTags[opus]}, variant: object{"tags": catalogTags[opus]},
		}}}})
		require.NoError(t, err)
		assert.JSONEq(t, string(want), text)
	})

	// The gateway looks an ID up whole. Its catalog holds no ARN and not every geography, so on bedrock Sonnet
	// and Haiku can need an entry too.
	const (
		application = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/"
		system      = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/"
	)
	ids := []struct {
		name   string
		ids    map[string]string // modelIds, on top of the fixture's three plain ids
		extra  []string          // models declared beside the shipped ones
		tagged []string          // the names whose id gets an entry
		as     map[string]string // the shipped model whose tags an entry takes, where that is not its name
	}{
		{
			name:   "Sonnet behind an application inference profile",
			ids:    map[string]string{"claude-sonnet-5-5": application + "a1b2c3d4e5f6"},
			tagged: []string{opus, "claude-sonnet-5-5"},
		},
		{
			name:   "Haiku behind an application inference profile",
			ids:    map[string]string{"claude-haiku-5-5": application + "a1b2c3d4e5f6"},
			tagged: []string{opus, "claude-haiku-5-5"},
		},
		{
			name: "all three behind inference profiles of both kinds",
			ids: map[string]string{
				opus:                application + "a1b2c3d4e5f6",
				"claude-sonnet-5-5": system + "us.anthropic.claude-sonnet-5-5",
				"claude-haiku-5-5":  "arn:aws-us-gov:bedrock:us-gov-west-1:123456789012:application-inference-profile/f6e5d4c3b2a1",
			},
			tagged: []string{opus, "claude-sonnet-5-5", "claude-haiku-5-5"},
		},
		{
			// An ID has one entry, so on a shared opaque ARN the name that sorts last gives the tags (docs/bedrock.md).
			name:   "Opus and Sonnet behind one application inference profile",
			ids:    map[string]string{opus: application + "a1b2c3d4e5f6", "claude-sonnet-5-5": application + "a1b2c3d4e5f6"},
			tagged: []string{"claude-sonnet-5-5"},
		},
		{
			name:   "a plain ID for a geography the catalog lacks",
			ids:    map[string]string{"claude-sonnet-5-5": "jp.anthropic.claude-sonnet-5-5"},
			tagged: []string{opus, "claude-sonnet-5-5"},
		},
		{
			name: "each name under an ID for a geography the catalog lacks",
			ids: map[string]string{
				opus:                "apac.anthropic.claude-opus-5-6",
				"claude-sonnet-5-5": "apac.anthropic.claude-sonnet-5-5",
				"claude-haiku-5-5":  "apac.anthropic.claude-haiku-5-5",
			},
			tagged: []string{opus, "claude-sonnet-5-5", "claude-haiku-5-5"},
		},
		{
			// The gateway sends to the model that the ID names, whatever drydock calls it.
			name: "an ID goes by the name it contains and not by its key",
			ids: map[string]string{
				opus:                system + "us.anthropic.claude-sonnet-5-5",
				"claude-sonnet-5-5": "eu.anthropic.claude-haiku-5-5",
				"claude-haiku-5-5":  "eu.anthropic.claude-opus-5-6",
			},
			tagged: []string{opus, "claude-sonnet-5-5", "claude-haiku-5-5"},
			as:     map[string]string{opus: "claude-sonnet-5-5", "claude-sonnet-5-5": "claude-haiku-5-5", "claude-haiku-5-5": opus},
		},
		{
			name:   "an ARN of another kind that names no Claude model",
			ids:    map[string]string{"claude-haiku-5-5": "arn:aws:bedrock:us-east-1:123456789012:provisioned-model/a1b2c3d4e5f6"},
			tagged: []string{opus, "claude-haiku-5-5"},
		},
		{
			// Only an ARN hides its model. A plain ID says which it is.
			name:   "a plain ID that is not a Claude model",
			ids:    map[string]string{"claude-sonnet-5-5": "amazon.nova-example-v1:0"},
			tagged: []string{opus},
		},
		{
			// An older model takes a budget and refuses adaptive thinking, so the drydock name alone is no reason.
			name: "IDs that name another model",
			ids: map[string]string{
				"claude-haiku-5-5":  "us.anthropic.claude-haiku-4-5-20251001-v1:0",
				"claude-sonnet-5-5": system + "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			},
			tagged: []string{opus},
		},
		{
			name: "a variant is recognized only by an ID that names a shipped model",
			ids: map[string]string{
				"sonnet-high": system + "global.anthropic.claude-sonnet-5-5",
				"haiku-low":   "eu.anthropic.claude-haiku-5-5",
				"opaque":      application + "a1b2c3d4e5f6",
				"older":       system + "us.anthropic.claude-sonnet-4-5-20250929-v1:0",
			},
			extra:  []string{"sonnet-high", "haiku-low", "opaque", "older"},
			tagged: []string{opus, "sonnet-high", "haiku-low"},
			as:     map[string]string{"sonnet-high": "claude-sonnet-5-5", "haiku-low": "claude-haiku-5-5"},
		},
	}
	t.Run("the overlay renders for Sonnet alone when the mock serves Opus", func(t *testing.T) {
		t.Parallel()
		const id = application + "a1b2c3d4e5f6"
		file := valuesFile(t, "providers:\n  mock: {type: mock}\n  bedrock:\n    modelIds: {claude-sonnet-5-5: '"+id+"'}\nmodels:\n  "+opus+": {provider: mock}\n")
		docs := parseDocs(t, renderOK(t, append(bedrockArgs(), "-f", file)...))
		data, _ := named(t, docs, "ConfigMap", "inference-model-catalog")["data"].(object)
		text, _ := data["catalog.json"].(string)
		want, err := json.Marshal(object{"providers": object{"aws.bedrock": object{"models": object{id: object{"tags": catalogTags["claude-sonnet-5-5"]}}}}})
		require.NoError(t, err)
		assert.JSONEq(t, string(want), text)
	})
	for _, tc := range ids {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			served := object{}
			for _, name := range tc.extra {
				served[name] = object{"provider": "bedrock"}
			}
			file, err := json.Marshal(object{"providers": object{"bedrock": object{"modelIds": tc.ids}}, "models": served})
			require.NoError(t, err)
			docs := parseDocs(t, renderOK(t, append(bedrockArgs(), "-f", valuesFile(t, string(file)))...))

			entries := object{}
			for _, name := range tc.tagged {
				id, given := tc.ids[name]
				if !given {
					id = fixtureModelID(name)
				}
				model, other := tc.as[name]
				if !other {
					model = name
				}
				require.Contains(t, catalogTags, model)
				entries[id] = object{"tags": catalogTags[model]}
			}
			want, err := json.Marshal(object{"providers": object{"aws.bedrock": object{"models": entries}}})
			require.NoError(t, err)
			data, _ := named(t, docs, "ConfigMap", "inference-model-catalog")["data"].(object)
			assert.JSONEq(t, string(want), str(data, "catalog.json"))
		})
	}

	t.Run("the orchestration gateway never names it", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(decisionOrchestrationArgs(), bedrockArgs()...)...))
		require.NotNil(t, find(docs, "ConfigMap", "inference-model-catalog"), "the inference gateway has an overlay to name")
		assert.False(t, hasKey(named(t, docs, "AgentgatewayParameters", "orchestration"), "modelCatalog"))
	})

	t.Run("it follows the release namespace", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append([]string{"--namespace", "other"}, bedrockArgs()...)...))
		assert.Empty(t, catalogViolations(docs, "other", map[string]string{"aws.bedrock": fixtureModelID(opus)}))
	})

	t.Run("the detector fires", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, bedrockArgs()...))
		want := map[string]string{"aws.bedrock": fixtureModelID(opus)}
		require.Empty(t, catalogViolations(docs, releaseNS, want))
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, nil), "an overlay where none is wanted")
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, map[string]string{"anthropic": fixtureModelID(opus)}), "the wrong catalog provider")
		assert.NotEmpty(t, catalogViolations(docs, releaseNS, map[string]string{"aws.bedrock": opus}), "the wrong id")
		assert.NotEmpty(t, catalogViolations(parseDocs(t, renderOK(t)), releaseNS, want), "a missing overlay")
		retagged := func(tags ...any) []rendered {
			changed := parseDocs(t, renderOK(t, bedrockArgs()...))
			data, ok := named(t, changed, "ConfigMap", "inference-model-catalog")["data"].(object)
			require.True(t, ok)
			body, err := json.Marshal(object{"providers": object{"aws.bedrock": object{"models": object{fixtureModelID(opus): object{"tags": tags}}}}})
			require.NoError(t, err)
			data["catalog.json"] = string(body)
			return changed
		}
		require.Empty(t, catalogViolations(retagged(catalogTags[opus]...), releaseNS, want), "the rewrite itself changes nothing")
		assert.NotEmpty(t, catalogViolations(retagged("adaptive_thinking"), releaseNS, want), "a missing tag")
		assert.NotEmpty(t, catalogViolations(retagged("adaptive_thinking", "between_tools_thinking"), releaseNS, want), "a wrong tag")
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

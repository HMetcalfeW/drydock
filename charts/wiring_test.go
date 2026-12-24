package charts_test

import (
	"fmt"
	"io/fs"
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

// The chart ships mechanism. A profile file is wiring (a provider's type and Secret, and which provider
// serves the three Claude names); every choice a deployment makes (hosts, slugs, models, levels, agents)
// is in a deployment file the caller passes. These tests keep it that way.

var profileNames = []string{"mock", "anthropic", "bedrock", "openrouter"}

func readYAMLObject(t *testing.T, path string) object {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // repo file
	require.NoError(t, err)
	return parseYAMLObject(t, string(data))
}

func parseYAMLObject(t *testing.T, text string) object {
	t.Helper()
	var doc object
	require.NoError(t, yaml.UnmarshalStrict([]byte(text), &doc))
	return doc
}

// wiringViolations lists what a profile file holds beyond wiring: providers.<n>.type,
// providers.<n>.secretRef.name and models.<claude name>.provider. The mock file may also hold one model with
// api: decisions and orchestration.decisionModel naming it.
func wiringViolations(name string, doc object) []string {
	var bad []string
	for _, key := range slices.Sorted(maps.Keys(doc)) {
		switch key {
		case "providers", "models":
		case "orchestration":
			if name != "mock" {
				bad = append(bad, "orchestration")
			}
		default:
			bad = append(bad, key)
		}
	}

	providers, _ := doc["providers"].(object)
	for _, pn := range slices.Sorted(maps.Keys(providers)) {
		provider, _ := providers[pn].(object)
		for _, key := range slices.Sorted(maps.Keys(provider)) {
			switch key {
			case "type":
			case "secretRef":
				ref, _ := provider[key].(object)
				if len(ref) != 1 || ref["name"] == nil {
					bad = append(bad, "providers."+pn+".secretRef holds more than name")
				}
			default:
				bad = append(bad, "providers."+pn+"."+key)
			}
		}
	}

	var decisionModels []string
	models, _ := doc["models"].(object)
	for _, mn := range slices.Sorted(maps.Keys(models)) {
		model, _ := models[mn].(object)
		if slices.Contains(allModels, mn) {
			for _, key := range slices.Sorted(maps.Keys(model)) {
				if key != "provider" {
					bad = append(bad, "models."+mn+"."+key)
				}
			}
			continue
		}
		if name == "mock" && model["api"] == "decisions" {
			decisionModels = append(decisionModels, mn)
			for _, key := range slices.Sorted(maps.Keys(model)) {
				if key != "provider" && key != "api" {
					bad = append(bad, "models."+mn+"."+key)
				}
			}
			continue
		}
		bad = append(bad, "models."+mn)
	}
	if len(decisionModels) > 1 {
		bad = append(bad, fmt.Sprintf("%d decision models", len(decisionModels)))
	}
	if orchestration, ok := doc["orchestration"].(object); ok && name == "mock" {
		if len(orchestration) != 1 || len(decisionModels) != 1 || orchestration["decisionModel"] != decisionModels[0] {
			bad = append(bad, "orchestration holds more than decisionModel naming the decision model")
		}
	}
	return bad
}

func TestProfileFilesHoldOnlyWiring(t *testing.T) {
	t.Parallel()
	for _, name := range profileNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Empty(t, wiringViolations(name, readYAMLObject(t, overlay(name))))
		})
	}

	// Each row is a profile file with one thing added that is a deployment's choice; the check names it.
	cases := []struct {
		name, profile, text string
		want                []string
	}{
		{
			name: "openrouter with a host", profile: "openrouter",
			text: "providers:\n  openrouter:\n    type: openrouter\n    secretRef:\n      name: k\n    hosts: [deepinfra]\n",
			want: []string{"providers.openrouter.hosts"},
		},
		{
			name: "openrouter with a slug", profile: "openrouter",
			text: "providers:\n  openrouter:\n    modelIds:\n      m: a/b\n",
			want: []string{"providers.openrouter.modelIds"},
		},
		{
			name: "openrouter with a base URL", profile: "openrouter",
			text: "providers:\n  openrouter:\n    baseURL: http://x\n",
			want: []string{"providers.openrouter.baseURL"},
		},
		{
			name: "bedrock with a region", profile: "bedrock",
			text: "providers:\n  bedrock:\n    region: x\n",
			want: []string{"providers.bedrock.region"},
		},
		{
			name: "a secretRef with a key", profile: "anthropic",
			text: "providers:\n  anthropic:\n    secretRef:\n      name: a\n      key: b\n",
			want: []string{"providers.anthropic.secretRef holds more than name"},
		},
		{
			name: "a model of its own", profile: "openrouter",
			text: "models:\n  deepseek-v4-pro:\n    provider: openrouter\n",
			want: []string{"models.deepseek-v4-pro"},
		},
		{
			name: "a level on a Claude name", profile: "anthropic",
			text: "models:\n  claude-opus-5-6:\n    provider: anthropic\n    reasoningEffort: high\n",
			want: []string{"models.claude-opus-5-6.reasoningEffort"},
		},
		{
			name: "an agent", profile: "mock",
			text: "agents:\n  sample:\n    models:\n      - use: claude-opus-5-6\n",
			want: []string{"agents"},
		},
		{
			name: "a decision model in a file other than mock", profile: "openrouter",
			text: "models:\n  jev-1-14:\n    provider: openrouter\n    api: decisions\norchestration:\n  decisionModel: jev-1-14\n",
			want: []string{"orchestration", "models.jev-1-14"},
		},
		{
			name: "a second decision model in mock", profile: "mock",
			text: "models:\n  a:\n    provider: mock\n    api: decisions\n  b:\n    provider: mock\n    api: decisions\n",
			want: []string{"2 decision models"},
		},
		{
			name: "a level on the mock decision model", profile: "mock",
			text: "models:\n  jev-1-14:\n    provider: mock\n    api: decisions\n    reasoningEffort: high\n",
			want: []string{"models.jev-1-14.reasoningEffort"},
		},
		{
			name: "orchestration beyond the decision model", profile: "mock",
			text: "models:\n  jev-1-14:\n    provider: mock\n    api: decisions\norchestration:\n  decisionModel: jev-1-14\n  enabled: true\n",
			want: []string{"orchestration holds more than decisionModel naming the decision model"},
		},
		{
			name: "a subscription block", profile: "anthropic",
			text: "subscription:\n  enabled: true\n",
			want: []string{"subscription"},
		},
	}
	for _, tc := range cases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, tc.want, wiringViolations(tc.profile, parseYAMLObject(t, tc.text)))
		})
	}
}

// flatKeys lists the dotted path of every leaf of a document.
func flatKeys(prefix string, v any) []string {
	m, ok := v.(object)
	if !ok {
		return []string{prefix}
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		out = append(out, flatKeys(path, m[k])...)
	}
	return out
}

// TestProfileOrderDoesNotMatter proves the profile files hold disjoint keys, so hack/profile.sh may pass
// them in any order: the render is the same either way. The two Claude backends set the same three keys, and
// a selection never names both.
func TestProfileOrderDoesNotMatter(t *testing.T) {
	t.Parallel()

	t.Run("no two profile files hold the same key", func(t *testing.T) {
		t.Parallel()
		keys := map[string][]string{}
		for _, name := range profileNames {
			keys[name] = flatKeys("", readYAMLObject(t, overlay(name)))
		}
		for i, a := range profileNames {
			for _, b := range profileNames[i+1:] {
				if a == "anthropic" && b == "bedrock" {
					continue
				}
				for _, key := range keys[a] {
					assert.NotContains(t, keys[b], key, "%s and %s", a, b)
				}
			}
		}
	})

	// Each pair is rendered with what makes it complete: the example when openrouter is in it, the bedrock
	// fixture when bedrock is.
	pairs := [][2]string{
		{"mock", "anthropic"}, {"mock", "bedrock"}, {"mock", "openrouter"},
		{"anthropic", "openrouter"}, {"bedrock", "openrouter"},
	}
	for _, pair := range pairs {
		t.Run(pair[0]+" and "+pair[1], func(t *testing.T) {
			t.Parallel()
			var tail []string
			if pair[1] == "openrouter" {
				tail = append(tail, "-f", exampleDeploymentPath())
			}
			if pair[0] == "bedrock" || pair[1] == "bedrock" {
				tail = append(tail, "-f", fixture("bedrock"))
			}
			forward := slices.Concat([]string{"-f", overlay(pair[0]), "-f", overlay(pair[1])}, tail)
			backward := slices.Concat([]string{"-f", overlay(pair[1]), "-f", overlay(pair[0])}, tail)
			assert.Equal(t, renderOK(t, forward...), renderOK(t, backward...))
		})
	}

	t.Run("a render that depends on the order is caught", func(t *testing.T) {
		t.Parallel()
		// The two Claude backends do set the same keys, so putting both in either order differs. This
		// is the comparison the pairs above rely on, shown to be able to fail.
		forward := renderOK(t, "-f", overlay("anthropic"), "-f", overlay("bedrock"), "-f", fixture("bedrock"))
		backward := renderOK(t, "-f", overlay("bedrock"), "-f", fixture("bedrock"), "-f", overlay("anthropic"))
		assert.NotEqual(t, forward, backward)
	})
}

// valuesViolations lists what charts/drydock/values.yaml holds that a deployment should choose: a
// reasoningEffort anywhere, a model beyond the three Claude names, a provider beyond the mock and an agent
// beyond sample.
func valuesViolations(doc object) []string {
	var bad []string
	for _, key := range flatKeys("", doc) {
		if strings.HasSuffix(key, ".reasoningEffort") {
			bad = append(bad, key)
		}
	}
	models, _ := doc["models"].(object)
	for _, name := range slices.Sorted(maps.Keys(models)) {
		if !slices.Contains(allModels, name) {
			bad = append(bad, "models."+name)
		}
	}
	providers, _ := doc["providers"].(object)
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if name != "mock" {
			bad = append(bad, "providers."+name)
		}
	}
	agents, _ := doc["agents"].(object)
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		if name != "sample" {
			bad = append(bad, "agents."+name)
		}
	}
	return bad
}

func TestChartDefaultsHoldNoDeploymentChoice(t *testing.T) {
	t.Parallel()
	doc := readYAMLObject(t, filepath.Join(chartDir, "values.yaml"))
	assert.Empty(t, valuesViolations(doc))
	assert.ElementsMatch(t, allModels, slices.Collect(maps.Keys(doc["models"].(object))), "the three Claude names")

	cases := []struct {
		name, text string
		want       []string
	}{
		{"a level on Opus", "models:\n  claude-opus-5-6:\n    provider: mock\n    reasoningEffort: high\n", []string{"models.claude-opus-5-6.reasoningEffort"}},
		{"a fourth model", "models:\n  claude-opus-5-6:\n    provider: mock\n  extra:\n    provider: mock\n", []string{"models.extra"}},
		{"a second provider", "providers:\n  mock:\n    type: mock\n  openrouter:\n    type: openrouter\n", []string{"providers.openrouter"}},
		{"a second agent", "agents:\n  sample:\n    harness: kagent\n  review:\n    harness: kagent\n", []string{"agents.review"}},
		{"the defaults as shipped", "models:\n  claude-opus-5-6:\n    provider: mock\nproviders:\n  mock:\n    type: mock\nagents:\n  sample:\n    harness: kagent\n", nil},
	}
	for _, tc := range cases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, tc.want, valuesViolations(parseYAMLObject(t, tc.text)))
		})
	}

	t.Run("the defaults render no level", func(t *testing.T) {
		t.Parallel()
		for name, level := range renderedEfforts(t, renderOK(t)) {
			assert.Empty(t, level, name)
		}
	})
}

// namesExample reports whether a file's text names the examples directory.
func namesExample(text string) bool { return strings.Contains(text, "examples/") }

// TestChartNamesNoExample keeps the chart from reaching for the maintainers' example: nothing under
// charts/drydock may name the examples directory, so installing the chart never picks a deployment up.
func TestChartNamesNoExample(t *testing.T) {
	t.Parallel()
	var files int
	require.NoError(t, filepath.WalkDir(chartDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		data, err := os.ReadFile(path) //nolint:gosec // repo file
		if err != nil {
			return err
		}
		assert.False(t, namesExample(string(data)), "%s names the examples directory", path)
		return nil
	}))
	assert.Greater(t, files, 20, "the walk saw the chart")

	for name, tc := range map[string]struct {
		text string
		want bool
	}{
		"a comment naming the example": {"# see examples/openrouter-deployment.yaml\n", true},
		"a value naming the directory": {"path: ../examples/x.yaml\n", true},
		"prose about an example":       {"# the maintainers' example deployment\n", false},
		"a word that ends in examples": {"# counterexamples are fine\n", false},
	} {
		t.Run("the check on "+name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, namesExample(tc.text))
		})
	}
}

// TestSecurityReviewRebinding covers how a deployment points the shipped persona at its own model: one
// list in a later values file, because Helm replaces a list.
func TestSecurityReviewRebinding(t *testing.T) {
	t.Parallel()
	modelOf := func(docs []rendered) string {
		return str(named(t, docs, "AgentTemplate", "security-review"), "spec", "modelConfig", "name")
	}

	t.Run("the default binding is claude-opus-5-6 at high on every selection", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"defaults", "mock", "anthropic", "bedrock", "openrouter"} {
			docs := parseDocs(t, renderOK(t, append(profileArgs(t, name), personaArgs("security-review")...)...))
			assert.Equal(t, "claude-opus-5-6.high", modelOf(docs), name)
		}
	})

	t.Run("a later file rebinds it to a model the file declares", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(personaArgs("security-review"), "-f", fixture("security-review-rebound"))...))
		assert.Equal(t, reboundModel, modelOf(docs))
		assert.NotNil(t, find(docs, "ModelConfig", reboundModel))
		assert.Equal(t, []any{object{"use": reboundModel}}, readYAMLObject(t, fixture("security-review-rebound"))["agents"].(object)["security-review"].(object)["models"])
		assert.Nil(t, find(docs, "ModelConfig", "claude-opus-5-6.high"), "the replaced list took its level with it")
	})

	t.Run("a later file that states a level gets that level", func(t *testing.T) {
		t.Parallel()
		rebind := valuesFile(t, "agents:\n  security-review:\n    models:\n      - use: claude-sonnet-5-5\n        reasoningEffort: low\n")
		docs := parseDocs(t, renderOK(t, slices.Concat(personaArgs("security-review"), []string{"-f", rebind})...))
		assert.Equal(t, "claude-sonnet-5-5.low", modelOf(docs))
		assert.Nil(t, find(docs, "ModelConfig", "claude-opus-5-6.high"))
	})

	t.Run("a later file rebinds it to a model of the example", func(t *testing.T) {
		t.Parallel()
		model := loadExampleFacts().chat[0]
		rebind := valuesFile(t, "agents:\n  security-review:\n    models:\n      - use: "+model+"\n")
		args := slices.Concat(openrouterArgs(), personaArgs("security-review"), []string{"-f", rebind})
		assert.Equal(t, model, modelOf(parseDocs(t, renderOK(t, args...))))
	})

	t.Run("the rebinding replaces the list and does not add to it", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(personaArgs("security-review"), "-f", fixture("security-review-rebound"))...))
		spec := named(t, docs, "AgentTemplate", "security-review")["spec"].(object)
		assert.Equal(t, object{"name": reboundModel}, spec["modelConfig"])
	})

	t.Run("a model nothing declares is refused", func(t *testing.T) {
		t.Parallel()
		rebind := valuesFile(t, "agents:\n  security-review:\n    models:\n      - use: undeclared-model\n")
		res := helmTemplate(t, slices.Concat(personaArgs("security-review"), []string{"-f", rebind})...)
		assert.NotEqual(t, 0, res.exit, "must be rejected")
		assert.Empty(t, res.stdout, "nothing renders")
		assert.Contains(t, res.stderr, `agents.security-review.models: "undeclared-model" is not declared under models`)
	})

	t.Run("the fixture alone is not a persona", func(t *testing.T) {
		t.Parallel()
		// Without the persona file the rebinding has no prompt and the agent is refused.
		res := helmTemplate(t, "-f", fixture("security-review-rebound"))
		assert.NotEqual(t, 0, res.exit, "an agent with no prompt must be rejected")
		assert.Empty(t, res.stdout)
	})
}

// TestProfileWithoutItsDeploymentIsRefused renders the selections that are incomplete on purpose: the
// openrouter profile holds wiring and no host or model, so it needs a deployment file, and the example holds
// choices and no provider type, so it needs the openrouter profile. Each is refused by the schema and
// renders nothing.
func TestProfileWithoutItsDeploymentIsRefused(t *testing.T) {
	t.Parallel()
	example := exampleDeploymentPath()
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"the openrouter profile alone", []string{"-f", overlay("openrouter")}, "missing properties 'modelIds', 'hosts'"},
		{"the example on the mock profile", []string{"-f", overlay("mock"), "-f", example}, "missing property 'type'"},
		{"the example on the anthropic profile", []string{"-f", overlay("anthropic"), "-f", example}, "missing property 'type'"},
		{"the example on the bedrock profile", []string{"-f", overlay("bedrock"), "-f", fixture("bedrock"), "-f", example}, "missing property 'type'"},
		{"the example alone", []string{"-f", example}, "missing property 'type'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, tt.args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, "/providers/openrouter")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("the complete selection renders", func(t *testing.T) {
		t.Parallel()
		renderOK(t, "-f", overlay("openrouter"), "-f", example)
	})
}

// docs/deployment.md tells users which personas ship and which names are taken. A persona added without it
// leaves a user free to reuse a name that make orchestration admits by default.
func TestDeploymentGuideNamesEveryPersona(t *testing.T) {
	t.Parallel()
	guide, err := os.ReadFile(filepath.Join("..", "docs", "deployment.md"))
	require.NoError(t, err)
	_, table, found := strings.Cut(string(guide), "## Use a shipped persona")
	require.True(t, found, "the guide has its persona section")
	table, _, _ = strings.Cut(table, "\n## ")
	taken, _, _ := strings.Cut(string(guide), "## Use a shipped persona")

	files, err := filepath.Glob(filepath.Join("drydock", "personas", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		name := "`" + strings.TrimSuffix(filepath.Base(file), ".yaml") + "`"
		assert.Contains(t, table, name, "the persona table")
		assert.Contains(t, taken, name, "the names that are taken")
	}
}

// yamlBlock is a YAML block of a document.
var yamlBlock = regexp.MustCompile("(?ms)^```yaml\n(.*?)^```$")

// The first YAML block of the root README is the deployment file that readers copy. It is rendered in the order
// make profile uses: the orchestration values the release carries, the mock profile, then the file.
func TestReadmeExampleRenders(t *testing.T) {
	t.Parallel()
	readme, err := os.ReadFile(filepath.Join(repoDir, "README.md"))
	require.NoError(t, err)
	block := yamlBlock.FindStringSubmatch(string(readme))
	require.NotNil(t, block, "README.md has no yaml block")
	var example object
	require.NoError(t, yaml.Unmarshal([]byte(block[1]), &example))
	agents, _ := at(t, example, "agents").(object)
	require.NotEmpty(t, agents, "the example declares an agent")
	docs := parseDocs(t, renderOK(t, "-f", fixture("orchestration"), "-f", overlay("mock"), "-f", valuesFile(t, block[1])))
	allowed := strings.Split(envOf(t, docs)["DRYDOCK_ALLOWED_AGENTS"], ",")
	var paths []string
	for _, match := range at(t, named(t, docs, "HTTPRoute", "orchestration"), "spec", "rules", 0, "matches").([]any) {
		paths = append(paths, str(match.(object), "method")+" "+str(match.(object), "path", "value"))
	}
	for name, agent := range agents {
		assert.Equal(t, name, at(t, named(t, docs, "Agent", name), "spec", "template", "ref", "name"))
		template := named(t, docs, "AgentTemplate", name)
		assert.Equal(t, at(t, agent, "prompt", "text"), at(t, template, "spec", "systemPrompt"))
		model, _ := at(t, agent, "models", 0, "use").(string)
		level, _ := at(t, agent, "models", 0, "reasoningEffort").(string)
		require.NotEmpty(t, level, "the example states a level")
		config := model + "." + level
		assert.Equal(t, config, at(t, template, "spec", "modelConfig", "name"))
		require.NotNil(t, find(docs, "ModelConfig", config), "the release holds the model %s at %s", model, level)
		assert.Equal(t, level, at(t, named(t, docs, "ModelConfig", config), "spec", "openAI", "reasoningEffort"))
		assert.Contains(t, allowed, name, "the example admits the agent it declares")
		assert.Contains(t, paths, "POST /agents/kagent/"+name)
		assert.Contains(t, paths, "GET /agents/kagent/"+name+"/.well-known/agent-card.json")
	}
}

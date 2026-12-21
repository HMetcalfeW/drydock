//go:build e2e

package e2e

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// The suite keeps no table of the deployment's choices. What it needs to know about the OpenRouter models, their
// levels and hosts, sample's model, the mock's decision model and a persona's own models is read here from the
// files that hold it: examples/openrouter-deployment.yaml, charts/drydock/profiles/mock.yaml and
// charts/drydock/personas/<name>.yaml.

// exampleDeployment is what the suite reads from examples/openrouter-deployment.yaml, the one deployment file
// every run that names openrouter passes (the profile holds only the provider and its Secret).
type exampleDeployment struct {
	path         string            // the file in the repository
	data         []byte            // its bytes, which the fixture copies unchanged to a temp directory
	hosts        []string          // providers.openrouter.hosts
	slugs        map[string]string // drydock model name -> OpenRouter slug, the decision model included
	aliases      []string          // the chat models (every slug but the decision model's), sorted
	decision     string            // orchestration.decisionModel: on OpenRouter too, but api: decisions
	decisionHost string            // the host in front of the decision model's slug, which the routing object must admit
	sample       string            // the model agents.sample.models names
	efforts      map[string]string // model -> reasoningEffort, for the models that carry one (Claude names included)
}

func examplePath(t testing.TB) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "examples", "openrouter-deployment.yaml")
}

func loadExampleDeployment(t testing.TB) exampleDeployment {
	t.Helper()
	v, data := readProfileValues(t, examplePath(t))
	p, ok := v.Providers["openrouter"]
	require.True(t, ok, "the example declares providers.openrouter")
	require.NotEmpty(t, p.Hosts, "the example names the hosts the routing object admits")
	require.NotEmpty(t, p.ModelIDs, "the example gives each OpenRouter model a slug")
	decision := v.Orchestration.DecisionModel
	require.NotEmpty(t, decision, "the example names a decision model")
	require.Equal(t, "decisions", v.Models[decision].API, "the decision model is api: decisions")
	require.Contains(t, p.ModelIDs, decision, "the decision model has a slug")
	host, _, ok := strings.Cut(p.ModelIDs[decision], "/")
	require.True(t, ok, "the decision model's slug is <host>/<model>: %q", p.ModelIDs[decision])
	require.Contains(t, p.Hosts, host, "the routing object must admit the decision model's host")

	ex := exampleDeployment{
		path: examplePath(t), data: data, hosts: p.Hosts, slugs: p.ModelIDs, decision: decision, decisionHost: host,
		efforts: map[string]string{},
	}
	for _, name := range slices.Sorted(maps.Keys(p.ModelIDs)) {
		if name == decision {
			continue
		}
		require.Equal(t, "openrouter", v.Models[name].Provider, "example model %s", name)
		ex.aliases = append(ex.aliases, name)
	}
	for name, m := range v.Models {
		if m.ReasoningEffort != "" {
			ex.efforts[name] = m.ReasoningEffort
		}
	}
	sample := v.Agents["sample"]
	require.NotEmpty(t, sample.Models, "the example moves sample")
	ex.sample = sample.Models[0].Use
	require.Contains(t, ex.aliases, ex.sample, "sample runs on one of the example's chat models")
	return ex
}

// rebindTarget is the OpenRouter chat model the suite rebinds security-review to: never sample's model, so the
// two keep separate counters in the mock, and one that carries a level when the example gives any, so the
// level's hop is checked on that agent too.
func (e exampleDeployment) rebindTarget(t testing.TB) string {
	t.Helper()
	var fallback string
	for _, name := range e.aliases {
		switch {
		case name == e.sample:
		case e.efforts[name] != "":
			return name
		case fallback == "":
			fallback = name
		}
	}
	require.NotEmpty(t, fallback, "the example has a chat model besides sample's")
	return fallback
}

// leavingForMock is what a run of the mock profile no longer declares or renders after a run with the example:
// the chat models, and the decision model unless mock.yaml declares it too (then it stays, pointed at the mock).
func (e exampleDeployment) leavingForMock(t testing.TB) []string {
	t.Helper()
	leaving := slices.Clone(e.aliases)
	if e.decision != mockDecisionModel(t) {
		leaving = append(leaving, e.decision)
	}
	return leaving
}

// mockDecisionModel is the decision model charts/drydock/profiles/mock.yaml serves from the mock.
func mockDecisionModel(t testing.TB) string {
	t.Helper()
	v, _ := readProfileValues(t, overlayPath(t, "mock"))
	decision := v.Orchestration.DecisionModel
	require.NotEmpty(t, decision, "the mock profile names a decision model")
	require.Equal(t, "decisions", v.Models[decision].API, "the mock's decision model is api: decisions")
	require.Equal(t, "mock", v.Models[decision].Provider, "the mock profile serves it from the mock")
	return decision
}

// personaModels are the models charts/drydock/personas/<name>.yaml binds agent <name> to, in order.
func personaModels(t testing.TB, name string) []string {
	t.Helper()
	v, _ := readProfileValues(t, personaPath(t, name))
	agent, ok := v.Agents[name]
	require.True(t, ok, "persona file %s declares agents.%s", name, name)
	var uses []string
	for _, m := range agent.Models {
		uses = append(uses, m.Use)
	}
	require.NotEmpty(t, uses, "persona %s binds a model", name)
	return uses
}

// writeValues writes doc as a 0600 values file in a new temp directory, outside every work tree, and returns its path.
func writeValues(t testing.TB, doc map[string]any) string {
	t.Helper()
	out, err := yaml.Marshal(doc)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(dst, out, 0o600))
	return dst
}

// rebindFile writes a values file that rebinds agent to model, the later file a deployment lists after the
// persona's own (Helm replaces a list), and returns its path.
func rebindFile(t testing.TB, agent, model string) string {
	t.Helper()
	return writeValues(t, map[string]any{"agents": map[string]any{agent: map[string]any{
		"models": []any{map[string]any{"use": model}},
	}}})
}

// TestDeploymentFilesRead checks, with no cluster call, what the loaders above read from the tracked files: the
// example holds the choices the OpenRouter run needs, the mock profile names its decision model, and a persona
// binds only models that every selection serves unless a later file rebinds it.
func TestDeploymentFilesRead(t *testing.T) {
	ex := loadExampleDeployment(t)

	t.Run("the example", func(t *testing.T) {
		assert.NotEmpty(t, ex.aliases)
		assert.NotContains(t, ex.aliases, ex.decision, "the decision model is not a chat model")
		assert.Len(t, ex.slugs, len(ex.aliases)+1, "one slug per chat model and one for the decision model")
		assert.Contains(t, ex.hosts, ex.decisionHost)
		for name, level := range ex.efforts {
			assert.NotEmpty(t, level, "level of %s", name)
		}
	})
	t.Run("the rebind target", func(t *testing.T) {
		target := ex.rebindTarget(t)
		assert.Contains(t, ex.aliases, target)
		assert.NotEqual(t, ex.sample, target, "sample keeps its own counters")
		assert.NotEqual(t, ex.slugs[ex.sample], ex.slugs[target])
	})
	t.Run("the mock profile's decision model", func(t *testing.T) {
		assert.NotEmpty(t, mockDecisionModel(t))
		assert.NotContains(t, ex.leavingForMock(t), mockDecisionModel(t), "a decision model the mock declares stays")
		for _, m := range models {
			assert.NotContains(t, ex.leavingForMock(t), m, "a Claude name never leaves")
		}
	})
	t.Run("a persona's own binding is served by every selection", func(t *testing.T) {
		for _, name := range append(slices.Clone(ciPersonas), securityReviewAgent) {
			assert.Subset(t, models, personaModels(t, name), "persona %s", name)
		}
	})
	t.Run("a rebinding names its model", func(t *testing.T) {
		v, _ := readProfileValues(t, rebindFile(t, securityReviewAgent, ex.rebindTarget(t)))
		require.Contains(t, v.Agents, securityReviewAgent)
		assert.Equal(t, ex.rebindTarget(t), v.Agents[securityReviewAgent].Models[0].Use)
		assert.NotContains(t, personaModels(t, securityReviewAgent), v.Agents[securityReviewAgent].Models[0].Use,
			"the rebinding differs from the persona's own model")
	})
}

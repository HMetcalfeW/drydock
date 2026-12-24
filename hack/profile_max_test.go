package hack_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An agent that sets reasoningEffort max on a model, or lists max in allowedEfforts, makes the chart render a
// second gateway model, "<model>.max", which no models key names. profile.sh must take it for a declared
// model, await it, and go on refusing every other object the values do not declare.

// profileRun runs hack/profile.sh openrouter against a stub Helm and kubectl: the release holds the values
// release, the dry run says the chart's models are a and b on OpenRouter beside these agents, and the cluster
// then holds these AgentgatewayModels.
func profileRun(t *testing.T, release, agents string, installed ...string) (result, []string) {
	t.Helper()
	f := keyringProfile(t, "linux", bothKeys())
	f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' '`+release+`' ;;
  "install drydock "*) printf '%s\n' '{"chart":{"values":{"providers":{"openrouter":{"type":"openrouter"}},"models":{"a":{"provider":"openrouter"},"b":{"provider":"openrouter"}}}},"config":{"agents":`+agents+`}}' ;;
esac
exit 0`)
	var list strings.Builder
	for _, name := range installed {
		list.WriteString(name + `\t\n`)
	}
	const listCase = `*"get agentgatewaymodel -o jsonpath={range"*) printf 'claude-opus-5-6\n' ;;`
	require.Contains(t, kubectlStubBody, listCase)
	// The agents the values declare are on the cluster, prepared and Ready.
	var declared map[string]any
	require.NoError(t, json.Unmarshal([]byte(agents), &declared))
	var names []string
	for name, agent := range declared {
		if agent != nil {
			names = append(names, name)
		}
	}
	state := filepath.Join(f.rec, "agents.state")
	writeFile(t, state, readyAgents(names...), 0o600)
	f.trusted(t, "kubectl", strings.Replace(kubectlStubBody, listCase,
		`*"get agentgatewaymodel -o jsonpath={range"*) printf '`+list.String()+`' ;;
  *"get agents.api.kagent.dev,"*) cat "$REC/agents.state" ;;`, 1))
	res := f.run(t, "profile.sh", []string{"openrouter"})
	return res, f.calls(t)
}

func oneAgent(use, level string) string {
	return `{"deep":{"models":[{"use":"` + use + `","reasoningEffort":"` + level + `"}]}}`
}

func TestProfileScriptUndeclaredModelMaxEffort(t *testing.T) {
	t.Parallel()
	const refusal = "AgentgatewayModels that the values of this run do not declare are installed after the upgrade"
	awaited := func(calls []string, model string) bool {
		for _, c := range calls {
			if strings.Contains(c, "get\tagentgatewaymodel\t"+model+"\t-o\tjsonpath={.status.parents") {
				return true
			}
		}
		return false
	}
	t.Run("the .max object of an agent that allows max is declared and awaited", func(t *testing.T) {
		t.Parallel()
		agents := `{"deep":{"models":[{"use":"b","reasoningEffort":"xhigh","allowedEfforts":["high","max"]}]}}`
		res, calls := profileRun(t, "null", agents, "a", "b", "b.max")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, res.stderr, refusal)
		assert.True(t, awaited(calls, "b.max"), "%s", strings.Join(calls, "\n"))
		assert.False(t, awaited(calls, "a.max"))
	})
	t.Run("the .max object of an agent at max is declared and awaited", func(t *testing.T) {
		t.Parallel()
		res, calls := profileRun(t, "null", oneAgent("b", "max"), "a", "b", "b.max")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, res.stderr, refusal)
		assert.True(t, awaited(calls, "b.max"), "%s", strings.Join(calls, "\n"))
		assert.True(t, awaited(calls, "b"), "the model itself is still awaited")
		assert.False(t, awaited(calls, "a.max"), "only the model an agent uses at max has one")
	})
	for _, tc := range []struct{ name, agents, stray string }{
		{"a .max object while the agent is at a level kagent has", oneAgent("b", "xhigh"), "b.max"},
		{"a .max object while the agent sets no level", `{"deep":{"models":[{"use":"b"}]}}`, "b.max"},
		{"a .max object while the agent allows other levels", `{"deep":{"models":[{"use":"b","allowedEfforts":["high","xhigh"]}]}}`, "b.max"},
		{"a .max object with no agents", `{}`, "b.max"},
		{"a .max object of a model no agent uses at max", oneAgent("b", "max"), "a.max"},
		{"a .max object while the agent at max is nulled", `{"deep":null}`, "b.max"},
		{"another object beside an implied one", oneAgent("b", "max"), "rogue"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			t.Parallel()
			installed := []string{"a", "b", tc.stray}
			if strings.Contains(tc.agents, `"max"`) {
				installed = append(installed, "b.max")
			}
			res, _ := profileRun(t, "null", tc.agents, installed...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, refusal)
			assert.Contains(t, res.stderr, "delete them with: kubectl -n drydock-inference delete agentgatewaymodel "+tc.stray+"\n")
		})
	}
	t.Run("what left since the last apply names models and agents, never a .max object", func(t *testing.T) {
		t.Parallel()
		release := `{"models":{"a":{"provider":"openrouter"},"gone":{"provider":"openrouter"}},"agents":{"old":{"models":[{"use":"gone","reasoningEffort":"max"}]}}}`
		res, _ := profileRun(t, release, `{}`, "a", "b")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "removed since the last apply, which the values of this run no longer declare, models: gone\n")
		assert.Contains(t, res.stderr, "removed since the last apply, which the values of this run no longer declare, agents: old\n")
		assert.NotContains(t, res.stderr, ".max")
	})
	t.Run("an agent at max on a name that is not a plain one ends the run before the upgrade", func(t *testing.T) {
		t.Parallel()
		res, calls := profileRun(t, "null", oneAgent("Not_A_Name", "max"), "a", "b")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "not a plain one")
		for _, c := range calls {
			assert.NotContains(t, c, "upgrade")
		}
	})
}

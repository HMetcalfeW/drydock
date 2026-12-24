package profiles_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The end of a run of hack/profile.sh: it waits for the gateway's filter and every agent the values declare,
// and then says how to call them.

const (
	filterRollout = "kubectl -n kagent rollout status deployment/orchestration-filter --timeout=300s"
	waitPrefix    = "kubectl -n kagent wait --for=condition=Ready "
	agentQuery    = "kubectl -n kagent get agent "

	howToCall   = `profile.sh: call one with hack/task.sh --agent <name> "<task>", or over A2A at the path /agents/kagent/<name>`
	howToAsk    = "profile.sh: in Claude Code, Codex or another MCP client, ask for an agent by name or describe the task; to connect one, see docs/orchestrator.md"
	noneToCall  = "profile.sh: the gateway is installed, and the values of this run declare no agent to call"
	noGateway   = "profile.sh: the orchestration gateway is not installed, so no caller can reach an agent yet; make orchestration installs it on local kind, and docs/orchestrator.md has the steps for another cluster"
	listPrefix  = "profile.sh: agents that callers can reach: "
	upgradedBut = "the release has been upgraded, but "
)

// readyLines is the last line of a run of each selection.
var readyLines = map[string]string{
	"mock":                 "profile mock ready",
	"anthropic":            "profile anthropic ready",
	"bedrock":              "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied",
	"openrouter":           openrouterReady,
	"anthropic,openrouter": anthropicOpenRouterReady,
	"bedrock,openrouter":   bedrockOpenRouterReady,
}

// agentsDryRun is the dry run of the selection whose values set orchestration.enabled to gateway and, over the
// chart's own sample, the agents of agents: a name with false is that agent set to null.
func agentsDryRun(t *testing.T, selection string, gateway bool, agents map[string]bool) string {
	t.Helper()
	var models []string
	if strings.Contains(selection, "openrouter") {
		models = []string{"deepseek-v4-1-flash"}
	}
	var config map[string]any
	require.NoError(t, json.Unmarshal([]byte(selectionConfig(selection, models)), &config))
	declared := map[string]any{}
	for name, on := range agents {
		declared[name] = nil
		if on {
			declared[name] = map[string]any{"harness": "kagent", "models": []any{map[string]any{"use": "claude-opus-5-6"}}}
		}
	}
	config["agents"] = declared
	config["orchestration"] = map[string]any{"enabled": gateway}
	out, err := json.Marshal(config)
	require.NoError(t, err)
	return dryRunOf(string(out))
}

func outputLines(res result) []string {
	return strings.Split(strings.TrimRight(res.output, "\n"), "\n")
}

// three is sample, declared by the chart, and two more, given out of order.
var three = map[string]bool{"zeta": true, "alpha-2": true}

func TestAgentWaitNamesEveryDeclaredAgentAfterTheFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		agents  map[string]bool
		gateway bool
		want    []string // the agents waited for, in order
	}{
		{"the chart's sample alone, no gateway", nil, false, []string{"sample"}},
		{"the chart's sample alone, gateway", nil, true, []string{"sample"}},
		{"three agents sorted, gateway", three, true, []string{"alpha-2", "sample", "zeta"}},
		{"three agents sorted, no gateway", three, false, []string{"alpha-2", "sample", "zeta"}},
		{"sample nulled", map[string]bool{"sample": false, "my-sample": true, "b": true}, true, []string{"b", "my-sample"}},
		{"no agent, gateway", map[string]bool{"sample": false}, true, nil},
		{"no agent, no gateway", map[string]bool{"sample": false}, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, "hack/profile.sh", []string{"STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", tt.gateway, tt.agents)}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			all := s.allCalls(t)

			lastCondition := -1
			for i, c := range all {
				if strings.Contains(c, "get agentgatewaymodel claude") {
					lastCondition = i
				}
			}
			require.GreaterOrEqual(t, lastCondition, 0, "the models are waited for")
			rollout := indexOf(all, filterRollout)
			if tt.gateway {
				assert.Greater(t, rollout, lastCondition, "the filter's rollout is awaited after the models")
			} else {
				assert.Equal(t, -1, rollout, "no filter, no rollout wait")
			}
			if tt.want == nil {
				assert.Equal(t, -1, indexPrefix(all, waitPrefix), "no agent, no wait")
			} else {
				want := waitPrefix
				for _, name := range tt.want {
					want += "agent/" + name + " "
				}
				assert.Equal(t, want+"--timeout=10m", all[len(all)-1], "one wait for every agent, the last call")
				assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), waitPrefix))
				assert.Less(t, rollout, len(all)-1)
			}
			assert.Equal(t, -1, indexPrefix(all, agentQuery), "no agent is asked for on success")

			lines := outputLines(res)
			assert.Equal(t, "profile.sh: profile mock ready", lines[len(lines)-1])
			var said []string
			switch {
			case !tt.gateway:
				said = []string{noGateway}
			case tt.want == nil:
				said = []string{noneToCall}
			default:
				said = []string{listPrefix + strings.Join(tt.want, " "), howToCall, howToAsk}
			}
			require.Greater(t, len(lines), len(said))
			assert.Equal(t, said, lines[len(lines)-1-len(said):len(lines)-1], "what is said comes right before the ready line")
			for _, line := range []string{noGateway, noneToCall, listPrefix, howToCall, howToAsk} {
				if !containsPrefix(said, line) {
					assert.NotContains(t, res.output, line)
				}
			}
		})
	}
}

func containsPrefix(lines []string, prefix string) bool {
	return indexPrefix(lines, prefix) >= 0
}

// The ready line stays the last line and does not change, and what is said before it names no model, host or
// file of the operator's.
func TestAgentWaitSaysHowToCallBeforeEveryReadyLine(t *testing.T) {
	t.Parallel()
	for _, selection := range allSelections {
		for _, gateway := range []bool{true, false} {
			name := selection + " no gateway"
			if gateway {
				name = selection + " gateway"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := runSelection(t, s, selection, "STUB_DRYRUN_JSON="+agentsDryRun(t, selection, gateway, three))
				require.Equal(t, 0, res.exit, res.output)
				lines := outputLines(res)
				assert.Equal(t, "profile.sh: "+readyLines[selection], lines[len(lines)-1])
				said := []string{noGateway}
				if gateway {
					said = []string{listPrefix + "alpha-2 sample zeta", howToCall, howToAsk}
				}
				assert.Equal(t, said, lines[len(lines)-1-len(said):len(lines)-1])
				for _, line := range said {
					for _, secret := range []string{s.root, s.home, sharedDeployment, "claude-", "deepseek", "localhost", "://"} {
						assert.NotContains(t, line, secret)
					}
				}
			})
		}
	}
}

// An agent that does not get Ready ends the run with no ready line, after the release was upgraded, and the run
// says which ones: kubectl wait shares its timeout among the names, so its own lines can name an agent that is
// Ready, and each is asked for.
func TestAgentWaitFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"one of three", []string{"STUB_NOT_READY=zeta"}, "not Ready: zeta; see kubectl -n kagent get agent"},
		{"two of three", []string{"STUB_NOT_READY=sample alpha-2"}, "not Ready: alpha-2 sample; see kubectl -n kagent get agent"},
		{"ready by the time they are asked", nil, "the wait for the agents failed (kubectl's message is above); see kubectl -n kagent get agent"},
		{"they cannot be asked", []string{"STUB_AGENT_QUERY_FAIL=1"}, "not Ready: alpha-2 sample zeta; see kubectl -n kagent get agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env := append([]string{"STUB_WAIT_FAIL=1", "STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", true, three)}, tt.env...)
			res := s.run(t, "hack/profile.sh", env, "mock")
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, upgradedBut)
			assert.Contains(t, res.output, tt.want)
			assert.NotContains(t, res.output, " ready")
			assert.NotContains(t, res.output, howToCall)
			assert.NotContains(t, res.output, listPrefix)
		})
	}
}

func TestAgentWaitFilterRolloutFailure(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	res := s.run(t, "hack/profile.sh", []string{"STUB_FILTER_ROLLOUT_FAIL=1", "STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", true, three)}, "mock")
	assert.Equal(t, 1, res.exit, res.output)
	assert.Contains(t, res.output, upgradedBut+"deployment/orchestration-filter in kagent did not finish rolling out, so no agent was waited for")
	assert.Equal(t, -1, indexPrefix(s.allCalls(t), waitPrefix), "no agent wait after it")
	assert.NotContains(t, res.output, " ready")
	assert.NotContains(t, res.output, howToCall)
}

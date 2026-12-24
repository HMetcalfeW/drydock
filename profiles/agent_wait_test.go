package profiles_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The end of a run of hack/profile.sh: it waits for the gateway's filter and then for every agent the values
// declare to be ready on what the run installed, and says how to call them.

const (
	filterRollout = "kubectl -n kagent rollout status deployment/orchestration-filter --timeout=300s"
	agentPrefix   = "kubectl -n kagent get agents.api.kagent.dev,"
	// agentRead is the whole of the one read of the agents. It names every field the script sees: no prompt, and
	// of a spec only the name of a template's model.
	agentRead = agentPrefix + "agenttemplates.api.kagent.dev,modelconfigs.api.kagent.dev --ignore-not-found --request-timeout=30s -o jsonpath=" +
		`{range .items[*]}{.kind}|{.metadata.name}|{.metadata.uid}|{.metadata.generation}|{.status.observedGeneration}|{.status.desiredRevision}|{.status.latestSuccessfulRevision}|{.status.conditions[?(@.type=="Ready")].status}|{.spec.modelConfig.name}{"\n"}{end}`

	howToCall     = `profile.sh: call one with hack/task.sh --agent <name> "<task>", or over A2A at the path /agents/kagent/<name>`
	howToCallAway = "profile.sh: call one over A2A at the path /agents/kagent/<name>"
	howToAsk      = "profile.sh: in Claude Code, Codex or another MCP client, ask for an agent by name or describe the task; to connect one, see docs/orchestrator.md"
	noneToCall    = "profile.sh: the gateway is installed, and the values of this run declare no agent to call"
	noGateway     = "profile.sh: the orchestration gateway is not installed, so no caller can reach an agent yet; make orchestration installs it on local kind, and docs/orchestrator.md has the steps for another cluster"
	listPrefix    = "profile.sh: agents that callers can reach: "
	upgradedBut   = "the release has been upgraded, but "
	filterFailed  = upgradedBut + "deployment/orchestration-filter in kagent did not finish rolling out, so no agent was waited for"
	rebuildFilter = "; make orchestration rebuilds it"
	readFailed    = "could not read the agents in kagent before the upgrade (kubectl's message is above); nothing was changed"
	noNewRevision = "its definition changed and kagent made no new revision for it"
	waitingFor    = "profile.sh: waiting for these agents, up to "
	notAfter      = "these agents are not Ready on it after "
	seeTheAgents  = "; see kubectl -n kagent get agent"
	stubModel     = "claude-opus-5-6"
	promptCanary  = "PROMPT-CANARY-never-read"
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
			declared[name] = map[string]any{
				"harness": "kagent", "models": []any{map[string]any{"use": stubModel}},
				"prompt": map[string]any{"text": promptCanary},
			}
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

// shortAgentWait rewrites the seconds of the agent wait in the sandbox's copy of the script, the seam the tests of
// a model that is being deleted use. The script assigns them, so no variable of the environment changes them.
func shortAgentWait(t *testing.T, s *sandbox, wait, unchanged, poll int) {
	t.Helper()
	path := filepath.Join(s.root, "hack", "profile.sh")
	data, err := os.ReadFile(path) //nolint:gosec // the sandbox's own file
	require.NoError(t, err)
	text := string(data)
	for _, kv := range []struct {
		name     string
		from, to int
	}{
		{"AGENT_WAIT_SECONDS", 600, wait},
		{"AGENT_UNCHANGED_SECONDS", 60, unchanged},
		{"AGENT_POLL_SECONDS", 5, poll},
	} {
		line := "\n" + kv.name + "=" + strconv.Itoa(kv.from) + "\n"
		require.Contains(t, text, line, "the seam is in the script")
		text = strings.Replace(text, line, "\n"+kv.name+"="+strconv.Itoa(kv.to)+"\n", 1)
	}
	require.NoError(t, os.WriteFile(path, []byte(text), 0o700)) //nolint:gosec // the sandbox's own script
}

// The lines of one answer of the read, one for each object of the stub cluster.

func agentLine(name, uid string, generation, observed int, desired, latest, ready string) string {
	return strings.Join([]string{"Agent", name, uid, strconv.Itoa(generation), strconv.Itoa(observed), desired, latest, ready, ""}, "|")
}

func templateLine(name, uid string, generation int, model string) string {
	return strings.Join([]string{"AgentTemplate", name, uid, strconv.Itoa(generation), "", "", "", "", model}, "|")
}

func modelLine(name, uid string, generation int) string {
	return strings.Join([]string{"ModelConfig", name, uid, strconv.Itoa(generation), "1", "", "", "True", ""}, "|")
}

func answer(lines ...string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// onRevision is the agent name, ready on revision rev, and its template at generation.
func onRevision(name string, generation int, rev string) []string {
	return []string{
		agentLine(name, "uid-a-"+name, 1, 1, rev, rev, "True"),
		templateLine(name, "uid-t-"+name, generation, stubModel),
	}
}

// stubCluster is the answer for the agents given, with the one model of them all.
func stubCluster(agents ...[]string) string {
	lines := []string{modelLine(stubModel, "uid-m", 1)}
	for _, a := range agents {
		lines = append(lines, a...)
	}
	return answer(lines...)
}

// writeStates is what the reads of a run answer: the Nth state to the Nth read, and the last to every later one.
// The first read is the one before the upgrade.
func writeStates(t *testing.T, s *sandbox, states ...string) {
	t.Helper()
	for i, state := range states {
		require.NoError(t, os.WriteFile(filepath.Join(s.stubDir, "state."+strconv.Itoa(i+1)), []byte(state), 0o600))
	}
}

func agentReads(lines []string) int {
	n := 0
	for _, line := range lines {
		if line == agentRead || line == strings.TrimPrefix(agentRead, "kubectl ") {
			n++
		}
	}
	return n
}

// assertNoAgentWait is for a run that ends after the upgrade and before the wait: the one read it made was the one
// before the upgrade.
func assertNoAgentWait(t *testing.T, s *sandbox) {
	t.Helper()
	all := s.allCalls(t)
	upgrade := indexPrefix(all, "helm upgrade ")
	require.GreaterOrEqual(t, upgrade, 0, "the run got to the upgrade")
	assert.Zero(t, agentReads(all[upgrade:]), "no agent is waited for")
	assert.Equal(t, 1, agentReads(all), "the read before the upgrade is the only one")
}

func assertNotReady(t *testing.T, res result) {
	t.Helper()
	assert.Equal(t, 1, res.exit, res.output)
	assert.NotContains(t, res.output, "profile mock ready")
	assert.NotContains(t, res.output, "call one ")
	assert.NotContains(t, res.output, listPrefix)
}

func TestAgentWaitReadsBeforeTheUpgradeAndWaitsAfterTheFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		agents  map[string]bool
		gateway bool
		want    []string // the agents callers can reach, in order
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
				assert.Equal(t, -1, indexPrefix(all, agentPrefix), "no agent, no read and no wait")
			} else {
				require.Equal(t, 2, agentReads(all), "one read before the upgrade and, with nothing changed, one poll")
				first := indexOf(all, agentRead)
				assert.Greater(t, first, indexPrefix(all, "helm-dry-run "))
				assert.Less(t, first, indexPrefix(all, "helm upgrade "), "what the cluster holds is read before the upgrade")
				assert.Equal(t, agentRead, all[len(all)-1], "the poll is the last call")
				assert.Less(t, rollout, len(all)-1)
			}
			assert.NotContains(t, res.output, waitingFor, "ready at the first poll: nothing to say")
			assert.NotContains(t, res.output, promptCanary)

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

// hack/task.sh and make orchestration work on kind only, so another platform is told of neither.
func TestAgentWaitOnAnotherPlatform(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"existing", "disposable"} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env := append(enrolledPlatform(t, s, platform), "STUB_DRYRUN_JSON="+agentsDryRun(t, "mock", true, three))
			res := s.run(t, "hack/profile.sh", env, "mock")
			require.Equal(t, 0, res.exit, res.output)
			lines := outputLines(res)
			require.Greater(t, len(lines), 4)
			assert.Equal(t, []string{listPrefix + "alpha-2 sample zeta", howToCallAway, howToAsk}, lines[len(lines)-4:len(lines)-1])
			assert.NotContains(t, res.output, "hack/task.sh")
		})
		t.Run(platform+", the filter does not roll out", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env := append(enrolledPlatform(t, s, platform), "STUB_FILTER_ROLLOUT_FAIL=1", "STUB_DRYRUN_JSON="+agentsDryRun(t, "mock", true, three))
			res := s.run(t, "hack/profile.sh", env, "mock")
			assertNotReady(t, res)
			assert.Contains(t, res.output, filterFailed)
			assert.NotContains(t, res.output, rebuildFilter)
		})
	}
}

func TestAgentWaitFilterRolloutFailure(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	res := s.run(t, "hack/profile.sh", []string{"STUB_FILTER_ROLLOUT_FAIL=1", "STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", true, three)}, "mock")
	assertNotReady(t, res)
	assert.Contains(t, res.output, filterFailed+rebuildFilter+"\n")
	assertNoAgentWait(t, s)
}

// An edit of a prompt or a model changes the AgentTemplate or the ModelConfig and moves no generation of the
// Agent, so the Ready from before the upgrade still holds: the run waits for the new revision.
func TestAgentWaitOnThisRun(t *testing.T) {
	t.Parallel()
	sample := func(generation int, rev string) string { return stubCluster(onRevision("sample", generation, rev)) }
	// edited is sample with its template at generation 2 and the status given.
	edited := func(desired, latest, ready string) string {
		return stubCluster([]string{
			agentLine("sample", "uid-a-sample", 1, 1, desired, latest, ready),
			templateLine("sample", "uid-t-sample", 2, stubModel),
		})
	}
	// status is sample, unchanged, with the generations and status given.
	status := func(generation, observed int, desired, latest, ready string) string {
		return stubCluster([]string{
			agentLine("sample", "uid-a-sample", generation, observed, desired, latest, ready),
			templateLine("sample", "uid-t-sample", 1, stubModel),
		})
	}
	pair := func(a, b string, first, second int) string {
		return stubCluster(onRevision(a, first, "r1"), onRevision(b, second, "r1"))
	}
	two := map[string]bool{"zeta": true}
	namesakes := map[string]bool{"my-sample": true}
	tests := []struct {
		name      string
		agents    map[string]bool
		states    []string
		wait      int
		unchanged int
		fails     string   // the end of the message of a run that fails
		reads     int      // 0: not counted
		want      []string // in the output
		not       []string // not in it
	}{
		{name: "first install", states: []string{"", sample(1, "r1")}, wait: 60, unchanged: 60, reads: 2, not: []string{waitingFor, noNewRevision}},
		{name: "no change", states: []string{sample(1, "r1")}, wait: 60, unchanged: 60, reads: 2, not: []string{waitingFor, noNewRevision}},
		{
			name:   "a prompt edit: the old revision is Ready for two polls, then the new one",
			states: []string{sample(1, "r1"), sample(2, "r1"), sample(2, "r1"), sample(2, "r2")},
			wait:   60, unchanged: 60, reads: 4,
			want: []string{waitingFor + "60s: sample (still on the earlier version)\n"},
			not:  []string{noNewRevision},
		},
		{
			name:   "a new revision that never prepares",
			states: []string{sample(1, "r1"), edited("r2", "r1", "True")},
			wait:   2, unchanged: 1,
			fails: "2s: sample (not prepared yet)",
			not:   []string{noNewRevision},
		},
		{
			name:   "an edit with no new revision is accepted when its time is up",
			states: []string{sample(1, "r1"), sample(2, "r1")},
			wait:   60, unchanged: 2,
			want: []string{"profile.sh: agent sample: " + noNewRevision + " in 2s, so this run does not wait for one\n", "profile mock ready"},
		},
		{
			name:   "an edit with no new revision is not accepted before its time",
			states: []string{sample(1, "r1"), sample(2, "r1")},
			wait:   2, unchanged: 30,
			fails: "2s: sample (still on the earlier version)",
			not:   []string{noNewRevision},
		},
		{
			name:   "no new revision and not Ready is never accepted",
			states: []string{sample(1, "r1"), edited("r1", "r1", "False")},
			wait:   2, unchanged: 1,
			fails: "2s: sample (still on the earlier version)",
			not:   []string{noNewRevision},
		},
		{
			name: "one of two agents changed", agents: two,
			states: []string{pair("sample", "zeta", 1, 1), pair("sample", "zeta", 1, 2)},
			wait:   1, unchanged: 30,
			fails: "1s: zeta (still on the earlier version)",
			not:   []string{"sample ("},
		},
		{
			name: "the longer of two names that end alike changed", agents: namesakes,
			states: []string{pair("my-sample", "sample", 1, 1), pair("my-sample", "sample", 2, 1)},
			wait:   1, unchanged: 30,
			fails: "1s: my-sample (still on the earlier version)",
			not:   []string{" sample ("},
		},
		{
			name: "the shorter of two names that end alike changed", agents: namesakes,
			states: []string{pair("my-sample", "sample", 1, 1), pair("my-sample", "sample", 1, 2)},
			wait:   1, unchanged: 30,
			fails: "1s: sample (still on the earlier version)",
			not:   []string{"my-sample ("},
		},
		{
			name: "two agents, two reasons", agents: two,
			states: []string{pair("sample", "zeta", 1, 1), stubCluster(onRevision("zeta", 2, "r1"))},
			wait:   1, unchanged: 30,
			fails: "1s: sample (does not exist), zeta (still on the earlier version)",
		},
		{
			name:   "the generation of the agent is not observed",
			states: []string{sample(1, "r1"), status(2, 1, "r1", "r1", "True")},
			wait:   1, unchanged: 30,
			fails: "1s: sample (not prepared yet)",
		},
		{
			name:   "no desired revision",
			states: []string{"", status(1, 1, "", "", "False")},
			wait:   1, unchanged: 30,
			fails: "1s: sample (not prepared yet)",
		},
		{
			name:   "not Ready",
			states: []string{sample(1, "r1"), status(1, 1, "r1", "r1", "False")},
			wait:   1, unchanged: 30,
			fails: "1s: sample (not Ready)",
		},
		{
			name:   "no Ready condition",
			states: []string{sample(1, "r1"), status(1, 1, "r1", "r1", "")},
			wait:   1, unchanged: 30,
			fails: "1s: sample (not Ready)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			shortAgentWait(t, s, tt.wait, tt.unchanged, 1)
			writeStates(t, s, tt.states...)
			res := s.run(t, "hack/profile.sh", []string{"STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", true, tt.agents)}, "mock")
			if tt.fails != "" {
				assertNotReady(t, res)
				assert.Contains(t, res.output, upgradedBut+notAfter+tt.fails+seeTheAgents)
			} else {
				require.Equal(t, 0, res.exit, res.output)
			}
			if tt.reads != 0 {
				assert.Equal(t, tt.reads, agentReads(s.allCalls(t)), res.output)
			}
			for _, want := range tt.want {
				assert.Contains(t, res.output, want)
			}
			for _, not := range tt.not {
				assert.NotContains(t, res.output, not)
			}
		})
	}
}

// What counts as a changed definition: the agent's template or that one's model is new, has another uid or
// generation, or is another one. Such an agent is not good on the revision it had.
func TestAgentWaitWhatCountsAsAnEdit(t *testing.T) {
	t.Parallel()
	agent := agentLine("sample", "uid-a", 1, 1, "r1", "r1", "True")
	template := templateLine("sample", "uid-t", 1, stubModel)
	model := modelLine(stubModel, "uid-m", 1)
	before := answer(agent, template, model)
	tests := []struct {
		name   string
		before string
		after  string
		edit   bool
	}{
		{"nothing", before, before, false},
		{"the template's generation", before, answer(agent, templateLine("sample", "uid-t", 2, stubModel), model), true},
		{"the template's uid", before, answer(agent, templateLine("sample", "uid-t2", 1, stubModel), model), true},
		{"the template is new", answer(agent, model), before, true},
		{"the model's generation", before, answer(agent, template, modelLine(stubModel, "uid-m", 2)), true},
		{"the model's uid", before, answer(agent, template, modelLine(stubModel, "uid-m2", 1)), true},
		{"the model is new", answer(agent, template), before, true},
		{"another model", before, answer(agent, templateLine("sample", "uid-t", 1, "other"), model, modelLine("other", "uid-m", 1)), true},
		{"a model the agent does not use", before, answer(agent, template, model, modelLine("other", "uid-o", 7)), false},
		{"the agent is new", answer(model), before, false},
		{
			"the agent was made again", before,
			answer(agentLine("sample", "uid-a2", 1, 1, "r1", "r1", "True"), templateLine("sample", "uid-t", 2, stubModel), model), false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			shortAgentWait(t, s, 1, 30, 1)
			writeStates(t, s, tt.before, tt.after)
			res := s.run(t, "hack/profile.sh", nil, "mock")
			if tt.edit {
				assertNotReady(t, res)
				assert.Contains(t, res.output, "sample (still on the earlier version)"+seeTheAgents)
				return
			}
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, 2, agentReads(s.allCalls(t)), res.output)
		})
	}
}

func TestAgentWaitReadBeforeTheUpgrade(t *testing.T) {
	t.Parallel()
	t.Run("a failure ends the run with nothing changed", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, "hack/profile.sh", []string{"STUB_STATE_FAIL=1", "STUB_STATE_ERROR=Error from server (Forbidden): agents is forbidden"}, "mock")
		assertNotReady(t, res)
		assert.Contains(t, res.output, "Error from server (Forbidden): agents is forbidden\n")
		assert.Contains(t, res.output, readFailed)
		assert.Empty(t, s.helmCalls(t), "no upgrade")
		joined := strings.Join(s.calls(t), "\n")
		assert.NotContains(t, joined, "apply --server-side")
		assert.NotContains(t, joined, "create secret")
	})
	t.Run("a kind that the cluster does not have yet is an empty answer", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, "hack/profile.sh", []string{"STUB_STATE_FAIL=1", `STUB_STATE_ERROR=error: the server doesn't have a resource type "agenttemplates"`}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, res.output, "resource type")
		assert.Equal(t, 2, agentReads(s.allCalls(t)))
	})
}

func TestAgentWaitPollFailures(t *testing.T) {
	t.Parallel()
	t.Run("a failed poll is tried again", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortAgentWait(t, s, 60, 60, 0)
		res := s.run(t, "hack/profile.sh", []string{"STUB_STATE_FAIL=2 3"}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, 4, agentReads(s.allCalls(t)))
		assert.Contains(t, res.output, "profile mock ready")
	})
	t.Run("polls that never succeed end the run", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortAgentWait(t, s, 1, 60, 1)
		res := s.run(t, "hack/profile.sh", []string{"STUB_STATE_FAIL_FROM=2"}, "mock")
		assertNotReady(t, res)
		assert.Contains(t, res.output, "Unable to connect to the server\n")
		assert.Contains(t, res.output, upgradedBut+"the agents could not be read in 1s"+seeTheAgents)
	})
	t.Run("the last answer names the agents when later polls fail", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortAgentWait(t, s, 2, 60, 1)
		writeStates(t, s, stubCluster(onRevision("sample", 1, "r1")), stubCluster(onRevision("sample", 2, "r1")))
		res := s.run(t, "hack/profile.sh", []string{"STUB_STATE_FAIL_FROM=3"}, "mock")
		assertNotReady(t, res)
		assert.Contains(t, res.output, notAfter+"2s: sample (still on the earlier version)"+seeTheAgents)
	})
}

// A run whose agents do not get ready ends with no ready line, after the release was upgraded, and names them.
func TestAgentWaitFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"one of three", []string{"STUB_NOT_READY=zeta"}, "1s: zeta (not Ready)"},
		{"two of three", []string{"STUB_NOT_READY=sample alpha-2"}, "1s: alpha-2 (not Ready), sample (not Ready)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			shortAgentWait(t, s, 1, 60, 1)
			env := append([]string{"STUB_DRYRUN_JSON=" + agentsDryRun(t, "mock", true, three)}, tt.env...)
			res := s.run(t, "hack/profile.sh", env, "mock")
			assertNotReady(t, res)
			assert.Contains(t, res.output, upgradedBut+notAfter+tt.want+seeTheAgents)
			assert.NotContains(t, res.output, promptCanary)
			for _, call := range s.calls(t) {
				if strings.HasPrefix(call, "-n kagent get ") {
					assert.Equal(t, strings.TrimPrefix(agentRead, "kubectl "), call, "the agents are read by their fields only")
				}
			}
		})
	}
}

// The seconds are assignments of the script: a caller's environment cannot shorten or stretch the wait.
func TestAgentWaitSecondsAreNotTheCallers(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	shortAgentWait(t, s, 1, 30, 1)
	writeStates(t, s, stubCluster(onRevision("sample", 1, "r1")), stubCluster(onRevision("sample", 2, "r1")))
	res := s.run(t, "hack/profile.sh", []string{"AGENT_UNCHANGED_SECONDS=0", "AGENT_WAIT_SECONDS=600"}, "mock")
	assertNotReady(t, res)
	assert.Contains(t, res.output, notAfter+"1s: sample (still on the earlier version)")
	assert.NotContains(t, res.output, noNewRevision)
}

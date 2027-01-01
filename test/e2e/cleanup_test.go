//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// Cleanup of per-request Agents and sessions on a real cluster: the filter's sweep removes an Agent that never
// became Ready and nothing else, a task outlives the Agent it runs on (which is why the sweep may delete an
// Agent without asking whether a task is active), and kagent holds the session lifetime the receipt relies on.
// Expiry of a session is not waited for here (a day): the controller's configuration is the check.
const (
	// sweepPoll is how often the test looks at the Agent while it waits.
	sweepPoll = 10 * time.Second
	// maxReadyBudget is the longest the Agent that becomes Ready has, however long the grace is.
	maxReadyBudget = 5 * time.Minute
	// controllerConfig is the ConfigMap the kagent controller reads as --config=/etc/kagent/controller.yaml.
	controllerConfig = "configmap/kagent-controller"
	// sessionIdleTTL is install/values/kagent.yaml's config.sessions.idleTtl: 25 hours, an hour past the
	// 24 hours a receipt's message ID is valid (internal/orchestration/retention_test.go pins the relation).
	sessionIdleTTL = 25 * time.Hour
)

// sweepTiming is the ages the sweep test holds the filter to.
type sweepTiming struct {
	// grace is the age under which the sweep removes no Agent for not being Ready.
	grace time.Duration
	// stillThere is the age at which the not-Ready Agent must still exist: a minute under the grace.
	stillThere time.Duration
	// deadline is the age by which the sweep has removed it: the grace plus a pass (one minute) and slack.
	deadline time.Duration
	// ready is how long the Agent that becomes Ready has, at least a minute under the grace: an Agent that is
	// not Ready at the grace is one the sweep may take.
	ready time.Duration
}

// sweepTimingOf derives the test's ages from the filter's DRYDOCK_RUN_START_MINUTES. Its grace is one minute
// more (sweepRules in internal/orchestration/limits.go). A value under 2 is an error: the ready budget would
// be a minute at most, too short for an Agent to become Ready reliably.
func sweepTimingOf(runStartMinutes string) (sweepTiming, error) {
	minutes, err := strconv.Atoi(runStartMinutes)
	if err != nil {
		return sweepTiming{}, fmt.Errorf("DRYDOCK_RUN_START_MINUTES: %w", err)
	}
	if minutes < 2 {
		return sweepTiming{}, fmt.Errorf("DRYDOCK_RUN_START_MINUTES is %d: this test needs 2 or more, "+
			"or the Agent that must become Ready has too little time", minutes)
	}
	grace := time.Duration(minutes+1) * time.Minute
	return sweepTiming{
		grace:      grace,
		stillThere: grace - time.Minute,
		deadline:   grace + 2*time.Minute,
		ready:      min(maxReadyBudget, grace-time.Minute),
	}, nil
}

// runAgentState is what the tests read of an Agent object.
type runAgentState struct {
	UID      string
	Created  time.Time
	Ready    bool
	Deleting bool
}

// getRunAgent reads an Agent in kagent; the bool is false when it does not exist.
func getRunAgent(t testing.TB, name string) (runAgentState, bool) {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "--ignore-not-found", "-o", "json", "agent.api.kagent.dev/"+name)
	require.Equal(t, 0, res.code, "reading %s: %s", name, res.combined())
	if strings.TrimSpace(res.stdout) == "" {
		return runAgentState{}, false
	}
	var obj struct {
		Metadata struct {
			UID               string     `json:"uid"`
			CreationTimestamp time.Time  `json:"creationTimestamp"`
			DeletionTimestamp *time.Time `json:"deletionTimestamp"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &obj))
	state := runAgentState{UID: obj.Metadata.UID, Created: obj.Metadata.CreationTimestamp, Deleting: obj.Metadata.DeletionTimestamp != nil}
	for _, c := range obj.Status.Conditions {
		state.Ready = state.Ready || c.Type == "Ready" && c.Status == "True"
	}
	require.NotEmpty(t, state.UID)
	require.False(t, state.Created.IsZero())
	return state, true
}

// createWorkspaceRunAgent creates the thin Agent for ws, as the per-request creator (the one identity the
// admission policy lets name a dd-run- Agent), and deletes it when the test ends. No model call is made: the
// Agent exists to be Ready or not, and the filter's own create path is covered by the gateway tests.
func createWorkspaceRunAgent(t *testing.T, ws *workspaceArg) string {
	t.Helper()
	name := perRequestName(t)
	t.Cleanup(func() { deleteRunAgent(t, name) })
	res := kubectlAs(t, perRequestCreator, agentManifest(t, name, nil, thinWorkspaceSpec(workspaceAgent, ws)), "create", "-f", "-")
	require.Equal(t, 0, res.code, res.combined())
	return name
}

// sweepRemovals returns the filter's log lines that report the removal of the named Agent.
func sweepRemovals(t testing.TB, name string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(kubectl(t, "-n", nsKagent, "logs", "deploy/orchestration-filter", "--tail=-1"), "\n") {
		if strings.Contains(line, "orchestration sweep removed a per-request agent") && strings.Contains(line, "agent="+name) {
			out = append(out, line)
		}
	}
	return out
}

// removalAge reads the age of the Agent from a line of sweepRemovals.
func removalAge(line string) (time.Duration, error) {
	for _, field := range strings.Fields(line) {
		if value, ok := strings.CutPrefix(field, "age="); ok {
			return time.ParseDuration(value)
		}
	}
	return 0, fmt.Errorf("no age in the removal line %q", line)
}

// TestPerRequestSweepRemovesAFailedAgent is the one proof on a real cluster that the filter's sweep lists and
// deletes with its own identity. Nobody calls the filter and nobody deletes anything: an Agent that cannot
// become Ready (a well-formed commit that GitHub does not serve, so its checkout never succeeds) is gone soon
// after the grace of the deployed filter, while an Agent of the same age that is Ready and the release's own
// agent `sample` stay. The grace is one minute more than orchestration.runStartMinutes: 6 minutes by default,
// 3 in CI's sweep shard. The test waits it out, so CI runs it in that shard.
func TestPerRequestSweepRemovesAFailedAgent(t *testing.T) {
	requireWorkspaceFixture(t)
	t.Parallel()
	timing, err := sweepTimingOf(jsonPath(t, nsKagent, "deployment/orchestration-filter",
		`{.spec.template.spec.containers[0].env[?(@.name=='DRYDOCK_RUN_START_MINUTES')].value}`))
	require.NoError(t, err, "the grace of the deployed filter")
	const sample = "agent.api.kagent.dev/sample"
	sampleUID := jsonPath(t, nsKagent, sample, "{.metadata.uid}")
	require.NotEmpty(t, sampleUID, "the release's agent sample must exist")

	// The Ready Agent is created first, so it is never younger than the failing one: whenever a pass removes
	// the failing Agent, the Ready one is at least as old and the pass has judged it too.
	healthy := createWorkspaceRunAgent(t, pinnedWorkspace())
	failing := createWorkspaceRunAgent(t, workspaceOf(workspaceRepo, perRequestSHA))
	created, ok := getRunAgent(t, failing)
	require.True(t, ok)
	healthyUID := ""
	eventually(t, timing.ready, sweepPoll, healthy+" is Ready", func() (bool, string) {
		state, ok := getRunAgent(t, healthy)
		healthyUID = state.UID
		return ok && state.Ready, fmt.Sprintf("exists=%t ready=%t", ok, state.Ready)
	})
	assert.False(t, created.Ready, "a commit GitHub does not serve cannot be checked out")

	// The failing Agent is watched until the sweep removes it. lastSeen is the age at the last look that
	// found it, so the test shows it was there a minute under the grace and was not taken early.
	var lastSeen, removedAt time.Duration
	for {
		state, ok := getRunAgent(t, failing)
		age := time.Since(created.Created)
		if !ok {
			removedAt = age
			break
		}
		lastSeen = age
		assert.False(t, state.Ready, "the failing Agent must never become Ready")
		require.Less(t, age, timing.deadline, "the sweep did not remove %s within %s of its creation", failing, timing.deadline)
		time.Sleep(sweepPoll)
	}
	t.Logf("SWEEP: the never-Ready Agent was last seen at age %s and gone at age %s", lastSeen.Round(time.Second), removedAt.Round(time.Second))
	assert.GreaterOrEqual(t, lastSeen, timing.stillThere,
		"the Agent must exist a minute under the grace of %s: the sweep never takes one younger than its grace", timing.grace)
	assert.GreaterOrEqual(t, removedAt, timing.stillThere)
	assert.Less(t, removedAt, timing.deadline)

	lines := sweepRemovals(t, failing)
	require.Len(t, lines, 1, "the filter's log must report the removal of %s once", failing)
	assert.Contains(t, lines[0], "rule=not_ready", "the Agent went by the not-ready rule")
	// The test looks only every sweepPoll and its clock is not the filter's, so its own ages leave a minute of
	// margin. The age the filter logs needs none: it is the one the sweep compared with its grace, rounded to the
	// second.
	sweptAt, err := removalAge(lines[0])
	require.NoError(t, err)
	assert.GreaterOrEqual(t, sweptAt, timing.grace, "the sweep took the Agent before its grace: %s", lines[0])
	assert.Empty(t, sweepRemovals(t, healthy), "the sweep must not report the Ready Agent")

	state, ok := getRunAgent(t, healthy)
	require.True(t, ok, "the Ready Agent must still exist")
	assert.Equal(t, healthyUID, state.UID)
	assert.True(t, state.Ready, "the Ready Agent must still be Ready")
	assert.False(t, state.Deleting)
	assert.GreaterOrEqual(t, time.Since(state.Created), removedAt, "the Ready Agent was at least as old as the one the pass removed")
	assert.Equal(t, sampleUID, jsonPath(t, nsKagent, sample, "{.metadata.uid}"), "the release's agent sample is the object it was: the sweep never touches one")
}

func TestSweepTimingOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		minutes string
		want    sweepTiming
		fail    string
	}{
		{"the shortest, CI's sweep shard", "2", sweepTiming{3 * time.Minute, 2 * time.Minute, 5 * time.Minute, 2 * time.Minute}, ""},
		{"three minutes", "3", sweepTiming{4 * time.Minute, 3 * time.Minute, 6 * time.Minute, 3 * time.Minute}, ""},
		{"the default", "5", sweepTiming{6 * time.Minute, 5 * time.Minute, 8 * time.Minute, 5 * time.Minute}, ""},
		{"the longest", "30", sweepTiming{31 * time.Minute, 30 * time.Minute, 33 * time.Minute, 5 * time.Minute}, ""},
		{"no ready budget", "1", sweepTiming{}, "needs 2 or more"},
		{"zero", "0", sweepTiming{}, "needs 2 or more"},
		{"negative", "-5", sweepTiming{}, "needs 2 or more"},
		{"missing", "", sweepTiming{}, "invalid syntax"},
		{"not a number", "five", sweepTiming{}, "invalid syntax"},
		{"a duration", "5m", sweepTiming{}, "invalid syntax"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := sweepTimingOf(tc.minutes)
			if tc.fail != "" {
				assert.ErrorContains(t, err, tc.fail)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRemovalAge(t *testing.T) {
	t.Parallel()
	const line = "2026/12/26 14:00:00 INFO orchestration sweep removed a per-request agent func=pass agent=dd-run-a rule=not_ready"
	age, err := removalAge(line + " age=4m1s")
	require.NoError(t, err)
	assert.Equal(t, 4*time.Minute+time.Second, age)
	for name, bad := range map[string]string{"no age": line, "not a duration": line + " age=241", "empty": line + " age="} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := removalAge(bad)
			assert.Error(t, err)
		})
	}
}

// TestPerRequestTaskOutlivesItsAgent proves what lets the sweep delete an Agent without asking whether a task
// is running: a turn in flight when its Agent is deleted finishes, and its result stays readable. The mock
// holds the model call for 9 seconds; the test deletes the Agent, as the filter's identity, once the mock has
// counted the call, and expects the task to complete with exactly that one model call.
func TestPerRequestTaskOutlivesItsAgent(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	message := delayFault(9) + " - the Agent is deleted while this runs"
	before := settledStats(t)

	receipt := c.prepare(ctx, message, pinnedWorkspace())
	takeRunAgent(t, receipt.RunAgent)
	task, _ := c.invoke(ctx, invokeArgs(receipt, message, pinnedWorkspace()))
	// The mock counts a request before it sleeps, so the count moving shows the turn is in flight.
	eventually(t, time.Minute, 200*time.Millisecond, "the delayed model call is in flight", func() (bool, string) {
		cur := readStats(t)
		return cur.ChatCompletions > before.ChatCompletions, fmt.Sprintf("%d chat completions", cur.ChatCompletions)
	})

	res := kubectlAs(t, perRequestCreator, "", "-n", nsKagent, "delete", "--wait=false", "agent.api.kagent.dev/"+receipt.RunAgent)
	require.Equal(t, 0, res.code, res.combined())
	working := decodeSuccess[struct {
		State string `json:"state"`
	}](t, c.call(ctx, "get_task", map[string]any{"session_id": task.SessionID, "task_id": task.TaskID}))
	require.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, working.State,
		"the Agent must be deleted while the task is still running, or the test proves nothing")
	eventually(t, 3*time.Minute, 3*time.Second, receipt.RunAgent+" is gone", func() (bool, string) { return agentGone(t, receipt.RunAgent) })

	assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, workspaceModel), "the task completes with the mock's answer")
	tasks := decodeSuccess[struct {
		Tasks []struct {
			TaskID string `json:"task_id"`
		} `json:"tasks"`
	}](t, c.call(ctx, "list_tasks", map[string]any{"session_id": task.SessionID}))
	require.Len(t, tasks.Tasks, 1)
	assert.Equal(t, task.TaskID, tasks.Tasks[0].TaskID, "the result stays readable after the Agent is gone")
	assert.Equal(t, 1, modelCalls(before, settledStats(t)), "one message is one model call: deleting the Agent resent nothing")
	assert.NotContains(t, runAgentNames(t), receipt.RunAgent, "reading the result does not recreate the Agent")
}

// yamlDuration reads the duration at path in a YAML document. A missing key, a value that is not a string
// duration and a duration of zero or less (kagent's 0s means a session never expires) are all errors.
func yamlDuration(doc []byte, path ...string) (time.Duration, error) {
	var node any
	if err := yaml.Unmarshal(doc, &node); err != nil {
		return 0, fmt.Errorf("not YAML: %w", err)
	}
	for _, key := range path {
		m, ok := node.(map[string]any)
		if !ok {
			return 0, fmt.Errorf("%s: not a mapping", strings.Join(path, "."))
		}
		if node, ok = m[key]; !ok {
			return 0, fmt.Errorf("%s: missing", strings.Join(path, "."))
		}
	}
	text, ok := node.(string)
	if !ok {
		return 0, fmt.Errorf("%s: not a string duration", strings.Join(path, "."))
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", strings.Join(path, "."), err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: %s is not a lifetime", strings.Join(path, "."), text)
	}
	return d, nil
}

func TestYAMLDuration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		doc  string
		path []string
		want time.Duration
		fail bool
	}{
		{"a top-level key", "sessions:\n  idleTtl: 90000s\n", []string{"sessions", "idleTtl"}, 25 * time.Hour, false},
		{"a nested key", "config:\n  sessions:\n    idleTtl: 25h\n", []string{"config", "sessions", "idleTtl"}, 25 * time.Hour, false},
		{"a missing key", "sessions:\n  shareMaxTtl: 0s\n", []string{"sessions", "idleTtl"}, 0, true},
		{"a missing section", "server: {}\n", []string{"sessions", "idleTtl"}, 0, true},
		{"never expires", "sessions:\n  idleTtl: 0s\n", []string{"sessions", "idleTtl"}, 0, true},
		{"a negative lifetime", "sessions:\n  idleTtl: -1h\n", []string{"sessions", "idleTtl"}, 0, true},
		{"a number, not a duration", "sessions:\n  idleTtl: 90000\n", []string{"sessions", "idleTtl"}, 0, true},
		{"not a duration", "sessions:\n  idleTtl: a day\n", []string{"sessions", "idleTtl"}, 0, true},
		{"a section that is not a mapping", "sessions: 25h\n", []string{"sessions", "idleTtl"}, 0, true},
		{"not YAML", "sessions: [\n", []string{"sessions", "idleTtl"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := yamlDuration([]byte(tc.doc), tc.path...)
			if tc.fail {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestSessionIdleTTLIsInstalled checks that the kagent controller runs with the session lifetime the repo
// sets: the chart consumed the key, and kagent's own sweep of idle sessions (every minute) therefore removes a
// session and its results 25 hours after its last task event. Expiry itself is not waited for.
func TestSessionIdleTTLIsInstalled(t *testing.T) {
	failDiag(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "install", "values", "kagent.yaml"))
	require.NoError(t, err)
	want, err := yamlDuration(raw, "config", "sessions", "idleTtl")
	require.NoError(t, err)
	require.Equal(t, sessionIdleTTL, want, "install/values/kagent.yaml sets another lifetime than the one the tests and docs state")

	conf := jsonPath(t, nsKagent, controllerConfig, `{.data.controller\.yaml}`)
	require.NotEmpty(t, conf, "the controller's configuration (%s) has no controller.yaml", controllerConfig)
	got, err := yamlDuration([]byte(conf), "sessions", "idleTtl")
	require.NoError(t, err, "the controller's configuration holds no session lifetime: kagent would use its own default of 7 days")
	assert.Equal(t, want, got, "the controller runs with the lifetime install/values/kagent.yaml sets")
	assert.Greater(t, got, 24*time.Hour+5*time.Minute, "longer than a receipt's message ID plus its clock skew")
}

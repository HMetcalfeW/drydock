package orchestration

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const notOfferedRefusal = "this session's agent is no longer offered by the gateway; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"

// followUps makes the three calls that continue session sess-run. It prepares a receipt, runs change, then
// calls prepare_invoke again, the asynchronous send with the first receipt and the synchronous send.
func (e *wsEnv) followUps(change func()) (names []string, results []*mcp.CallToolResult) {
	e.t.Helper()
	s := e.session(testTokenA)
	args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
	first := e.call(s, "prepare_invoke", args)
	require.False(e.t, first.IsError, "%+v", first)
	messageID := decodeStructured[prepareInvokeOutput](e.t, first).MessageID
	change()

	names = []string{"prepare", "asynchronous send", "synchronous send"}
	results = []*mcp.CallToolResult{
		e.call(s, "prepare_invoke", args),
		e.call(s, "invoke_agent", map[string]any{"session_id": "sess-run", "message": "and the tests?", "message_id": messageID, "return_immediately": true}),
		e.call(s, "invoke_agent", args),
	}
	return names, results
}

func (e *wsEnv) reachedSynchronousInvoke() bool {
	e.ctrl.reads.mu.Lock()
	defer e.ctrl.reads.mu.Unlock()
	return slices.Contains(e.ctrl.reads.toolNames, "invoke_agent")
}

// putRun replaces the Agent of session sess-run.
func (e *wsEnv) putRun(template, url, secret string) {
	e.kube.put(testRunName, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true,
		spec: thinSpec(template, url, testRepoCommit, secret)})
}

// A session on a per-request Agent takes another message only while the gateway offers the agent it runs.
func TestContinuationOfferedAgents(t *testing.T) {
	t.Parallel()
	leaves := func(name string) func(*wsEnv) { return func(e *wsEnv) { delete(e.edge.agents, name) } }
	for _, tc := range []struct {
		name     string
		template string
		change   func(*wsEnv)
		sends    bool
	}{
		{"the agent is offered", "sample", func(*wsEnv) {}, true},
		{"the agent is no longer offered", "sample", leaves("sample"), false},
		{"another agent is no longer offered", "sample", leaves("review"), true},
		{"the agent is offered and no longer takes a repository", "sample", func(e *wsEnv) { delete(e.edge.workspaceAgents, "sample") }, true},
		{"a run at a chosen effort", "sample.xhigh", func(*wsEnv) {}, true},
		{"a run at a chosen effort of an agent that is no longer offered", "sample.xhigh", leaves("sample"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.seedRunSession(false)
			e.putRun(tc.template, testRepoURL, "")

			names, results := e.followUps(func() { tc.change(e) })

			_, paths := e.sent()
			assert.Equal(t, tc.sends, e.reachedSynchronousInvoke(), "the synchronous send reaches the controller")
			assert.Zero(t, e.writes())
			if tc.sends {
				for i, res := range results[:2] {
					assert.False(t, res.IsError, "%s: %+v", names[i], res)
				}
				assert.Equal(t, []string{agentPathPrefix + testRunName}, paths)
				return
			}
			for i, res := range results {
				assertFailure(t, res, "permission_denied")
				assert.Equal(t, notOfferedRefusal, resultText(t, res), names[i])
			}
			assert.Empty(t, paths)
			assert.Zero(t, e.ctrl.sends.sendCount.Load())
		})
	}
}

// The refusals a session had before come first, whether or not its agent is offered.
func TestContinuationEarlierRefusalsComeFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		url    string
		secret string
		change func(*wsEnv)
		want   *workspaceFailure
	}{
		{"the Agent is gone", testRepoURL, "", func(e *wsEnv) { e.kube.drop(testRunName) }, failGone},
		{"the private repository is delisted", testPrivateURL, testRefName, func(e *wsEnv) { e.edge.runs.private = nil }, failDelisted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, privateRepositories)
			e.seedRunSession(false)
			e.putRun("sample", tc.url, tc.secret)

			names, results := e.followUps(func() {
				tc.change(e)
				delete(e.edge.agents, "sample")
			})

			for i, res := range results {
				assertFailure(t, res, tc.want.Code)
				assert.Equal(t, tc.want.Text, resultText(t, res), names[i])
			}
			assert.False(t, e.reachedSynchronousInvoke())
			assert.Zero(t, e.ctrl.sends.sendCount.Load())
			assert.Zero(t, e.writes())
		})
	}
}

// A run Agent that holds more than the gateway writes takes no more messages, with a reason of its own although
// its agent is offered. Its session is still read.
func TestContinuationChangedRunAgent(t *testing.T) {
	t.Parallel()
	const refusal = "this session's per-request agent was changed after the gateway made it; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity; tell the operator"
	logger, logs := captureLogger()
	e := newWSEnv(t, func(c *Config) { c.Logger = logger })
	e.seedRunSession(true)
	e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
		items: []map[string]any{findUserItem(0, "m-1", "task-run", "sess-run", wsMessage), findAgentItem(1, "a")}})

	names, results := e.followUps(func() {
		e.kube.put(testRunName, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true,
			spec: withUnknownKey(t, thinSpec("sample", testRepoURL, testRepoCommit, ""))})
	})

	for i, res := range results {
		assertFailure(t, res, "internal")
		assert.Equal(t, refusal, resultText(t, res), names[i])
	}
	_, paths := e.sent()
	assert.Empty(t, paths)
	assert.False(t, e.reachedSynchronousInvoke())
	line := logLine{Level: "ERROR", Func: "continuationGone", Op: "agent_present", Class: classConflict}
	assertLines(t, logs, line, line, line)

	s := e.session(testTokenA)
	listed := e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize})
	assert.False(t, listed.IsError, "%+v", listed)
	got := e.call(s, "get_task", map[string]any{"session_id": "sess-run", "task_id": "task-run", "max_bytes": maxMCPResult})
	assert.False(t, got.IsError, "%+v", got)
	e.assertNothingSentOrWritten()
}

func TestOffered(t *testing.T) {
	t.Parallel()
	agents := map[string]bool{"sample": true}
	for _, tc := range []struct {
		name     string
		template string
		agents   map[string]bool
		want     bool
	}{
		{"the agent's own template", "sample", agents, true},
		{"a template at an effort level", "sample.high", agents, true},
		{"a suffix with a capital and a digit", "sample.High1", agents, false},
		{"a suffix with a dash", "sample.x-y", agents, false},
		{"an empty suffix", "sample.", agents, false},
		{"no name", "", agents, false},
		{"a leading dot", ".high", agents, false},
		{"an unknown agent", "review", agents, false},
		{"an unknown agent at an effort level", "review.high", agents, false},
		{"no agents", "sample.high", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, offered(tc.template, tc.agents))
		})
	}
}

// A run whose agent is no longer offered is still read by its IDs.
func TestContinuationRefusedRunStaysReadable(t *testing.T) {
	t.Parallel()
	t.Run("by its IDs", refusedRunReadByID)
	t.Run("listed and stopped", refusedRunListedAndStopped)
}

// list_sessions with the agent's name is refused, so list_runs is how the session is found; cancel_task stops
// its task.
func refusedRunListedAndStopped(t *testing.T) {
	t.Parallel()
	e := newCancelEnv(t)
	run := e.addAgent("sample", testRepoURL, testRepoCommit)
	e.run("sess-run", "kagent/"+run, working)
	delete(e.edge.agents, "sample")
	s := e.session(testTokenA)

	refused := e.call(s, "prepare_invoke", map[string]any{"session_id": "sess-run", "message": wsMessage})
	assertFailure(t, refused, "permission_denied")
	assert.Equal(t, notOfferedRefusal, resultText(t, refused))
	assertFailure(t, e.call(s, "list_sessions", map[string]any{"agent": agentArg("sample")}), "permission_denied")

	listed := e.listRuns(testTokenA)
	require.False(t, listed.res.IsError, "%+v", listed.res)
	require.Len(t, listed.list.Runs, 1)
	got := listed.list.Runs[0]
	assert.Equal(t, "sess-run", got.SessionID)
	assert.Equal(t, agentRef{agentNamespace, "sample"}, got.Agent)
	assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, got.Workspace)

	stopped, err := e.cancel(testTokenA, "sess-run", "task-sess-run")
	require.NoError(t, err)
	require.False(t, stopped.IsError, "%+v", stopped)
	assert.Equal(t, canceled, decodeStructured[cancelTaskOutput](t, stopped).State)
	e.assertNoSend()
	assert.Zero(t, e.writes())
}

func refusedRunReadByID(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	e.seedRunSession(true)
	s := e.session(testTokenA)
	fresh := e.prepare(s, wsArg())
	res := e.call(s, "prepare_invoke", map[string]any{"session_id": "sess-run", "message": wsMessage})
	require.False(t, res.IsError, "%+v", res)
	followUp := decodeStructured[prepareInvokeOutput](t, res)
	e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
		items: []map[string]any{findUserItem(0, followUp.MessageID, "task-run", "sess-run", wsMessage), findAgentItem(1, "a")}})
	delete(e.edge.agents, "sample")
	findArgs := func(prep prepareInvokeOutput) map[string]any {
		return map[string]any{
			"message_id": prep.MessageID, "agent": agentArg(prep.Agent.Name),
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
		}
	}

	assertFailure(t, e.call(s, "prepare_invoke", map[string]any{"session_id": "sess-run", "message": wsMessage}), "permission_denied")
	listed := e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize})
	assert.False(t, listed.IsError, "%+v", listed)
	got := e.call(s, "get_task", map[string]any{"session_id": "sess-run", "task_id": "task-run", "max_bytes": maxMCPResult})
	assert.False(t, got.IsError, "%+v", got)
	args := findArgs(followUp)
	args["session_id"] = "sess-run"
	found := e.call(s, "find_invocation", args)
	require.False(t, found.IsError, "%+v", found)
	assert.Equal(t, "task-run", decodeStructured[asyncTaskResult](t, found).TaskID)
	// The receipt of a run's first request names the agent itself, which is not offered.
	args = findArgs(fresh)
	args["workspace"] = wsArg()
	assertFailure(t, e.call(s, "find_invocation", args), "permission_denied")
	e.assertNothingSentOrWritten()
}

// The other ways to a follow-up refuse an agent that is not offered too: a session on the agent itself, with no
// per-request Agent, and public A2A, which has no route to it or to a per-request Agent.
func TestContinuationWithoutARunAgent(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	e.ctrl.reads.addSession(findTestSession{id: "sess-run", ownerToken: testTokenA, agent: "kagent/sample", state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339)})
	delete(e.edge.agents, "sample")
	s := e.session(testTokenA)
	args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}

	assertFailure(t, e.call(s, "prepare_invoke", args), "permission_denied")
	assertFailure(t, e.call(s, "invoke_agent", args), "permission_denied")
	messageID, _, _, _, err := mintAsyncMessageID(wsNow, e.edge.publicOrigin, Identity{}, agentRef{agentNamespace, "sample"}, sessionScope("sess-run"), "and the tests?")
	require.NoError(t, err)
	assertFailure(t, e.call(s, "invoke_agent", map[string]any{"session_id": "sess-run", "message": "and the tests?", "message_id": messageID, "return_immediately": true}), "permission_denied")
	const followUp = `{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"m-1","role":"ROLE_USER","contextId":"sess-run","parts":[{"text":"and the tests?"}]}}}`
	for _, agent := range []string{"sample", testRunName} {
		w := request(t, e.edge, http.MethodPost, agentPathPrefix+agent, testTokenA, followUp)
		assert.Equal(t, http.StatusNotFound, w.Code, agent)
	}
	assert.False(t, e.reachedSynchronousInvoke())
	e.assertNothingSentOrWritten()
}

package orchestration

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	notOfferedRefusal = "this session's agent is no longer offered by the gateway; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"
	changedRefusal    = "this session's per-request agent is no longer as the gateway made it for you; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity; tell the operator"
)

// fingerprintA is caller A's fingerprint.
var fingerprintA = principalFingerprint("https://"+testHost, makeTestIdentity(testSubject, testTokenA+"-uid"))

// testOwnRun is the Agent of seedRunSession: caller A's run of sample on testRepoURL at testRepoCommit.
var testOwnRun = ownRunName("sample", testRepoURL)

// ownRunName is the name that the gateway gives caller A's run of template on url at testRepoCommit.
func ownRunName(template, url string) string {
	return runAgentName(fingerprintA, template, url, testRepoCommit, false)
}

// sessionOn moves session sess-run to the Agent name.
func (e *wsEnv) sessionOn(name string) {
	e.ctrl.reads.mu.Lock()
	defer e.ctrl.reads.mu.Unlock()
	e.ctrl.reads.sessions[0].agent = agentNamespace + "/" + name
}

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

// putRun moves session sess-run to caller A's run of template on url and puts that Agent, whose name it
// returns.
func (e *wsEnv) putRun(template, url, secret string) string {
	name := ownRunName(template, url)
	e.sessionOn(name)
	e.putAgent(name, thinSpec(template, url, testRepoCommit, secret, false))
	return name
}

func (e *wsEnv) putAgent(name string, spec any) {
	e.kube.put(name, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true, spec: spec})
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
			run := e.putRun(tc.template, testRepoURL, "")

			names, results := e.followUps(func() { tc.change(e) })

			_, paths := e.sent()
			assert.Equal(t, tc.sends, e.reachedSynchronousInvoke(), "the synchronous send reaches the controller")
			assert.Zero(t, e.writes())
			if tc.sends {
				for i, res := range results[:2] {
					assert.False(t, res.IsError, "%s: %+v", names[i], res)
				}
				assert.Equal(t, []string{agentPathPrefix + run}, paths)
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

// A run Agent takes another message only while it is exactly what the gateway made for this caller: the thin
// shape, under the name that follows from the caller, the template, the repository and the commit. Every case
// runs an offered agent.
func TestContinuationRunAgentAsMade(t *testing.T) {
	t.Parallel()
	public := func() agentSpec { return thinSpec("sample", testRepoURL, testRepoCommit, "", false) }
	private := func() agentSpec { return thinSpec("sample", testPrivateURL, testRepoCommit, testRefName, false) }
	// credential is the private run's spec with its credentialRef written as ref.
	credential := func(ref string) any {
		spec := strings.Replace(mustJSON(t, private()), `{"name":"`+testRefName+`","key":"authorization"}`, ref, 1)
		require.Contains(t, spec, ref)
		return json.RawMessage(spec)
	}
	edit := func(change func(*agentSpec)) any {
		spec := public()
		change(&spec)
		return spec
	}
	for _, tc := range []struct {
		name string
		// url is the repository of the run that the gateway made, and spec what its Agent holds now.
		url  string
		spec any
	}{
		{"another harness", testRepoURL, edit(func(s *agentSpec) { s.HarnessRef.Name = "claude-default" })},
		{"the build harness alone", testRepoURL, edit(func(s *agentSpec) { s.HarnessRef.Name = buildHarness })},
		{"the shape of a build agent's run", testRepoURL, thinSpec("sample", testRepoURL, testRepoCommit, "", true)},
		{"no workspace", testRepoURL, edit(func(s *agentSpec) { s.Workspace = nil })},
		{"no repository", testRepoURL, edit(func(s *agentSpec) { s.Workspace.Repositories = []repoSpec{} })},
		{"two repositories", testRepoURL, edit(func(s *agentSpec) {
			s.Workspace.Repositories = append(s.Workspace.Repositories, s.Workspace.Repositories[0])
		})},
		{"another repository", testRepoURL, thinSpec("sample", "https://github.com/other/repo", testRepoCommit, "", false)},
		{"another commit", testRepoURL, thinSpec("sample", testRepoURL, strings.Repeat("c", 40), "", false)},
		{"the template of another offered agent", testRepoURL, thinSpec("review", testRepoURL, testRepoCommit, "", false)},
		{"another effort level", testRepoURL, thinSpec("sample.xhigh", testRepoURL, testRepoCommit, "", false)},
		{"another credential key", testPrivateURL, credential(`{"name":"` + testRefName + `","key":"other"}`)},
		{"an optional credential", testPrivateURL, credential(`{"name":"` + testRefName + `","key":"authorization","optional":true}`)},
		{"a credential with an empty name", testPrivateURL, credential(`{"name":"","key":"authorization"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, privateRepositories)
			e.seedRunSession(false)
			run := ownRunName("sample", tc.url)
			e.sessionOn(run)
			e.putAgent(run, tc.spec)

			e.assertChanged(run)
		})
	}
	// The spec is the thin shape, under a name that another caller, or nobody, would have been given.
	for _, tc := range []struct{ name, run string }{
		{"the name of another caller's run", runAgentName(testFingerprint, "sample", testRepoURL, testRepoCommit, false)},
		{"a name that follows from nothing", "dd-run-ffffffffffffffffffff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.seedRunSession(false)
			e.sessionOn(tc.run)
			e.putAgent(tc.run, public())

			e.assertChanged(tc.run)
		})
	}
}

// assertChanged expects present, prepare_invoke and both sends to refuse session sess-run, on the Agent run, as
// changed, with nothing sent or written. The asynchronous send has a receipt that names that Agent.
func (e *wsEnv) assertChanged(run string) {
	e.t.Helper()
	got, err := e.edge.runs.present(e.t.Context(), run, fingerprintA, e.edge.agents)
	require.NoError(e.t, err)
	assert.Equal(e.t, failChanged, got, "present")

	const message = "and the tests?"
	messageID, _, _, _, err := mintAsyncMessageID(wsNow, e.edge.publicOrigin, makeTestIdentity(testSubject, testTokenA+"-uid"),
		agentRef{agentNamespace, run}, sessionScope("sess-run"), message)
	require.NoError(e.t, err)
	s := e.session(testTokenA)
	args := map[string]any{"session_id": "sess-run", "message": message}
	for name, res := range map[string]*mcp.CallToolResult{
		"prepare":           e.call(s, "prepare_invoke", args),
		"asynchronous send": e.call(s, "invoke_agent", map[string]any{"session_id": "sess-run", "message": message, "message_id": messageID, "return_immediately": true}),
		"synchronous send":  e.call(s, "invoke_agent", args),
	} {
		assertFailure(e.t, res, "internal")
		assert.Equal(e.t, changedRefusal, resultText(e.t, res), name)
	}
	_, paths := e.sent()
	assert.Empty(e.t, paths)
	assert.False(e.t, e.reachedSynchronousInvoke())
	e.assertNothingSentOrWritten()
}

// A run Agent as the gateway made it for this caller takes another message.
func TestContinuationRunAgentAsMadeSends(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		template string
		url      string
		secret   string
	}{
		{"a public repository", "sample", testRepoURL, ""},
		{"a run at an effort level that is not listed", "sample.xhigh", testRepoURL, ""},
		{"a listed private repository", "sample", testPrivateURL, testRefName},
		{"a run made before its repository was listed", "sample", testPrivateURL, ""},
		{"a folder snapshot", "sample", snapshotURLPrefix + fingerprintA + "/" + testRepoCommit, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, privateRepositories)
			e.seedRunSession(false)
			run := e.putRun(tc.template, tc.url, tc.secret)

			got, err := e.edge.runs.present(t.Context(), run, fingerprintA, e.edge.agents)
			require.NoError(t, err)
			assert.Nil(t, got)

			names, results := e.followUps(func() {})

			for i, res := range results[:2] {
				assert.False(t, res.IsError, "%s: %+v", names[i], res)
			}
			assert.True(t, e.reachedSynchronousInvoke(), "the synchronous send reaches the controller")
			_, paths := e.sent()
			assert.Equal(t, []string{agentPathPrefix + run}, paths)
			assert.Zero(t, e.writes())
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
		change func(e *wsEnv, run string)
		want   *workspaceFailure
	}{
		{"the Agent is gone", testRepoURL, "", func(e *wsEnv, run string) { e.kube.drop(run) }, failGone},
		{"the private repository is delisted", testPrivateURL, testRefName, func(e *wsEnv, _ string) { e.edge.runs.private = nil }, failDelisted},
		{"the Agent was changed and the repository delisted", testPrivateURL, testRefName, func(e *wsEnv, run string) {
			e.putAgent(run, thinSpec("sample", testPrivateURL, strings.Repeat("c", 40), testRefName, false))
			e.edge.runs.private = nil
		}, failChanged},
		{"the Agent was changed", testRepoURL, "", func(e *wsEnv, run string) {
			e.putAgent(run, thinSpec("sample", testRepoURL, strings.Repeat("c", 40), "", false))
		}, failChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, privateRepositories)
			e.seedRunSession(false)
			run := e.putRun("sample", tc.url, tc.secret)

			names, results := e.followUps(func() {
				tc.change(e, run)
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
	logger, logs := captureLogger()
	e := newWSEnv(t, func(c *Config) { c.Logger = logger })
	e.seedRunSession(true)
	e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
		items: []map[string]any{findUserItem(0, "m-1", "task-run", "sess-run", wsMessage), findAgentItem(1, "a")}})

	names, results := e.followUps(func() {
		e.putAgent(testOwnRun, withUnknownKey(t, thinSpec("sample", testRepoURL, testRepoCommit, "", false)))
	})

	for i, res := range results {
		assertFailure(t, res, "internal")
		assert.Equal(t, changedRefusal, resultText(t, res), names[i])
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

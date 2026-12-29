package orchestration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorkspaceAgentRefused covers a declared agent that takes no workspace: it takes none anywhere, and
// everything else about it stays.
func TestWorkspaceAgentRefused(t *testing.T) {
	const refusal = "this agent does not take a workspace"
	declareReview := func(c *Config) {
		c.Definitions["review"] = Definition{Model: "claude-opus-5-6", Provider: "mock"}
	}
	agentArgs := func(prep prepareInvokeOutput) map[string]any {
		args := invokeArgs(prep, wsArg())
		args["agent"] = agentArg(prep.Agent.Name)
		return args
	}
	findArgs := func(prep prepareInvokeOutput) map[string]any {
		return map[string]any{
			"message_id": prep.MessageID, "agent": agentArg(prep.Agent.Name), "workspace": wsArg(),
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
		}
	}
	// receipt is one the caller got while review still took a workspace.
	receipt := func(e *wsEnv) prepareInvokeOutput {
		e.edge.workspaceAgents["review"] = true
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("review"), "message": wsMessage, "workspace": wsArg()})
		require.False(e.t, res.IsError, "%+v", res)
		delete(e.edge.workspaceAgents, "review")
		e.events.mu.Lock()
		e.events.events = nil
		e.events.mu.Unlock()
		return decodeStructured[prepareInvokeOutput](e.t, res)
	}

	t.Run("prepare_invoke refuses the workspace before GitHub or the cluster", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("review"), "message": wsMessage, "workspace": wsArg()})
		assertFailure(t, res, "permission_denied")
		assert.Contains(t, resultText(t, res), refusal)
		assert.Nil(t, res.StructuredContent, "no receipt")
		assert.Zero(t, e.events.count("github"))
		e.assertNothingSentOrWritten()
	})
	t.Run("a plain prepare_invoke still carries the model and provider", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("review"), "message": wsMessage})
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		assert.Equal(t, "claude-opus-5-6", prep.Model)
		assert.Equal(t, "mock", prep.Provider)
	})
	t.Run("invoke_agent refuses the workspace and sends nothing", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		prep := receipt(e)
		res := e.call(e.session(testTokenA), "invoke_agent", agentArgs(prep))
		assertFailure(t, res, "permission_denied")
		assert.Contains(t, resultText(t, res), refusal)
		e.assertNothingSentOrWritten()
	})
	t.Run("find_invocation does not refuse a workspace that no run is found for", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		prep := receipt(e)
		res := e.call(e.session(testTokenA), "find_invocation", findArgs(prep))
		assertFailure(t, res, "outcome_unknown")
		assert.NotContains(t, resultText(t, res), refusal)
		e.assertNothingSentOrWritten()
	})
	t.Run("a run sent before the key was gone and not listed yet is outcome_unknown", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		e.edge.workspaceAgents["review"] = true
		s := e.session(testTokenA)
		res := e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("review"), "message": wsMessage, "workspace": wsArg()})
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		send := e.call(s, "invoke_agent", agentArgs(prep))
		require.False(t, send.IsError, "%+v", send)
		delete(e.edge.workspaceAgents, "review")

		found := e.call(s, "find_invocation", findArgs(prep))
		assertFailure(t, found, "outcome_unknown")
		_, paths := e.sent()
		assert.Len(t, paths, 1, "find_invocation sends nothing")
	})
	t.Run("find_invocation refuses a workspace for an agent that is not declared", func(t *testing.T) {
		e := newWSEnv(t)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		prep.Agent.Name = "review"
		found := e.call(e.session(testTokenA), "find_invocation", findArgs(prep))
		assertFailure(t, found, "permission_denied")
		assert.Contains(t, resultText(t, found), refusal)
	})
	t.Run("find_invocation still reads a run that was started before", func(t *testing.T) {
		e := newWSEnv(t, declareReview)
		prep := receipt(e)
		run := runAgentName(prep.PrincipalFingerprint, "review", testRepoURL, testRepoCommit, false)
		e.ctrl.reads.addSession(findTestSession{
			id: "sess-1", ownerToken: testTokenA, agent: agentNamespace + "/" + run, state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339),
		})
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", wsMessage)}})
		res := e.call(e.session(testTokenA), "find_invocation", findArgs(prep))
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, res).TaskID)
		assert.False(t, e.call(e.session(testTokenA), "get_task", map[string]any{"session_id": "sess-1", "task_id": "task-1", "max_bytes": maxMCPResult}).IsError)
		e.assertNothingSentOrWritten()
	})
}

// TestNoWorkspaceAgents is a filter that was given definitions and no workspace agents, as under a chart that
// does not render the list: no agent takes a workspace, and a session on an earlier run still continues.
func TestNoWorkspaceAgents(t *testing.T) {
	none := func(c *Config) { c.WorkspaceAgents = nil }

	t.Run("no agent takes a workspace", func(t *testing.T) {
		e := newWSEnv(t, none)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
		assertFailure(t, res, "permission_denied")
		e.assertNothingSentOrWritten()
		prep := e.prepare(e.session(testTokenA), nil)
		assert.Equal(t, "claude-sonnet-5-5", prep.Model)
		assert.Equal(t, "mock", prep.Provider)
	})
	t.Run("a session on an earlier run takes a follow-up while its Agent exists", func(t *testing.T) {
		e := newWSEnv(t, none)
		e.seedRunSession(true)
		s := e.session(testTokenA)
		args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
		res := e.call(s, "prepare_invoke", args)
		require.False(t, res.IsError, "%+v", res)
		args["message_id"], args["return_immediately"] = decodeStructured[prepareInvokeOutput](t, res).MessageID, true
		send := e.call(s, "invoke_agent", args)
		require.False(t, send.IsError, "%+v", send)
		_, paths := e.sent()
		assert.Equal(t, []string{agentPathPrefix + testRunName}, paths)
		assert.Zero(t, e.writes())
	})
}

// TestListSessionsRunsOfAnAgentWithoutAWorkspace keeps the earlier runs of an agent listed.
func TestListSessionsRunsOfAnAgentWithoutAWorkspace(t *testing.T) {
	e := newRunsEnv(t, func(c *Config) { c.WorkspaceAgents = nil })
	run := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
	e.addRunSession(testTokenA, run, "session-x", ready)
	assert.Equal(t, []string{"session-x"}, e.list(testTokenA, nil).runIDs(t))
}

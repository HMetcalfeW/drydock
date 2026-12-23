package orchestration

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	working   = "TASK_STATE_WORKING"
	canceled  = "TASK_STATE_CANCELED"
	completed = "TASK_STATE_COMPLETED"
)

type fakeTask struct{ owner, session, state string }

// cancelEnv is a listRunsEnv whose controller also answers GetTask and CancelTask over A2A, for the tasks of its
// sessions. A session added as id has the one task "task-" + id.
type cancelEnv struct {
	*listRunsEnv
	logs  *syncBuffer
	mu    sync.Mutex
	tasks map[string]*fakeTask
}

func newCancelEnv(t *testing.T) *cancelEnv {
	t.Helper()
	logger, logs := captureLogger()
	e := &cancelEnv{
		listRunsEnv: newListRunsEnv(t, func(c *Config) { c.Logger = logger }),
		logs:        logs, tasks: map[string]*fakeTask{},
	}
	e.ctrl.sends.onGetTask = func(w http.ResponseWriter, req rpcRequest, token string) bool {
		var p getTask
		_ = json.Unmarshal(req.Params, &p)
		e.answerTask(w, req, token, p.ID, false)
		return true
	}
	e.ctrl.sends.onCancelTask = func(w http.ResponseWriter, req rpcRequest, token string) bool {
		var p taskID
		_ = json.Unmarshal(req.Params, &p)
		e.answerTask(w, req, token, p.ID, true)
		return true
	}
	return e
}

// answerTask replies as the controller does: a task only to its creator, and a cancel that leaves a task that has
// ended as it was.
func (e *cancelEnv) answerTask(w http.ResponseWriter, req rpcRequest, token, id string, cancel bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	task := e.tasks[id]
	if task == nil || task.owner != token {
		writeRPCError(w, req.ID, -32001, "Task not found "+planted)
		return
	}
	if cancel && slices.Contains([]string{"TASK_STATE_SUBMITTED", working, stateInputRequired}, task.state) {
		task.state = canceled
	}
	writeResult(w, req.ID, taskReply(id, task.session, task.state))
}

// taskReply is an A2A task holding text of the conversation, which no answer or log line may repeat.
func taskReply(id, session, state string) map[string]any {
	text := []any{map[string]any{"text": planted}}
	return map[string]any{
		"id": id, "contextId": session,
		"status":    map[string]any{"state": state, "message": map[string]any{"role": "ROLE_AGENT", "parts": text}},
		"history":   []any{map[string]any{"role": "ROLE_USER", "parts": text}},
		"artifacts": []any{map[string]any{"parts": text}},
	}
}

// run installs a session of caller A's on agent with one task in state.
func (e *cancelEnv) run(session, agent, state string) {
	e.add(testTokenA, session, agent, 0, state)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tasks["task-"+session] = &fakeTask{owner: testTokenA, session: session, state: state}
}

func cancelArgs(session, task string) map[string]any {
	return map[string]any{"session_id": session, "task_id": task}
}

func (e *cancelEnv) cancel(token, session, task string) (*mcp.CallToolResult, error) {
	e.t.Helper()
	return e.session(token).CallTool(e.t.Context(), &mcp.CallToolParams{Name: "cancel_task", Arguments: cancelArgs(session, task)})
}

// tools are the MCP tools the filter called on the controller.
func (e *cancelEnv) tools() []string {
	e.ctrl.reads.mu.Lock()
	defer e.ctrl.reads.mu.Unlock()
	return slices.Clone(e.ctrl.reads.toolNames)
}

// assertNoSend: cancel_task sends no message, over A2A or through the controller's invoke_agent.
func (e *cancelEnv) assertNoSend() {
	e.t.Helper()
	assert.Zero(e.t, e.ctrl.sends.sendCount.Load(), "SendMessage")
	assert.NotContains(e.t, e.ctrl.sends.a2aMethods(), "SendMessage")
	assert.NotContains(e.t, e.tools(), "invoke_agent")
}

func assertNoConversationText(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), planted)
}

func errorText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	return text.Text
}

func TestCancelTask(t *testing.T) {
	for _, tc := range []struct {
		name       string
		perRequest bool
		state      string
		calls      int
		want       string
	}{
		{"an ordinary agent's run", false, working, 1, canceled},
		{"a repository run", true, working, 1, canceled},
		{"a task that is submitted", false, "TASK_STATE_SUBMITTED", 1, canceled},
		{"a task that waits for input", false, stateInputRequired, 1, canceled},
		{"a task that had already completed", false, completed, 1, completed},
		{"a task that had already failed", false, "TASK_STATE_FAILED", 1, "TASK_STATE_FAILED"},
		{"a task that was rejected", false, "TASK_STATE_REJECTED", 1, "TASK_STATE_REJECTED"},
		{"a second call after a cancel", false, working, 2, canceled},
		{"a second call on a repository run", true, working, 2, canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCancelEnv(t)
			agent := "sample"
			if tc.perRequest {
				agent = e.addAgent("sample", testRepoURL, testRepoCommit)
				require.True(t, isRunAgentName(agent))
			}
			e.run("sess-1", "kagent/"+agent, tc.state)
			e.ctrl.sends.reset()
			for range tc.calls {
				res, err := e.cancel(testTokenA, "sess-1", "task-sess-1")
				require.NoError(t, err)
				require.False(t, res.IsError, "%+v", res)
				assert.Equal(t, cancelTaskOutput{SessionID: "sess-1", TaskID: "task-sess-1", State: tc.want},
					decodeStructured[cancelTaskOutput](t, res))
				assertNoConversationText(t, res)
			}
			calls := e.ctrl.sends.a2aCalls
			assert.Equal(t, slices.Repeat([]string{"GetTask", "CancelTask"}, tc.calls), e.ctrl.sends.a2aMethods())
			for _, call := range calls {
				assert.Equal(t, agentPathPrefix+agent, call.path)
				assert.Equal(t, testTokenA, call.token)
				if call.method == "CancelTask" {
					assert.JSONEq(t, `{"id":"task-sess-1"}`, string(call.params))
				}
			}
			e.assertNoSend()
			assert.Empty(t, logged(t, e.logs))
		})
	}
}

func TestCancelTaskRefused(t *testing.T) {
	for _, tc := range []struct {
		name, token, session, task, code string
		tools, a2a                       []string
	}{
		{
			"another caller's task", testTokenB, "sess-1", "task-sess-1", "not_found",
			[]string{"get_session"}, []string{},
		},
		{
			"the right task with another of the caller's sessions", testTokenA, "sess-2", "task-sess-1", "not_found",
			[]string{"get_session"}, []string{"GetTask"},
		},
		{
			"a task that does not exist", testTokenA, "sess-1", "task-none", "not_found",
			[]string{"get_session"}, []string{"GetTask"},
		},
		{
			"a session that does not exist", testTokenA, "sess-none", "task-sess-1", "not_found",
			[]string{"get_session"}, []string{},
		},
		{
			"an agent that is not admitted", testTokenA, "sess-out", "task-sess-out", "permission_denied",
			[]string{"get_session"}, []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCancelEnv(t)
			e.run("sess-1", "kagent/sample", working)
			e.run("sess-2", "kagent/sample", working)
			e.run("sess-out", "kagent/private", working)
			res, err := e.cancel(tc.token, tc.session, tc.task)
			require.NoError(t, err)
			assertFailure(t, res, tc.code)
			assertNoConversationText(t, res)
			assert.Equal(t, tc.tools, e.tools())
			assert.Equal(t, tc.a2a, e.ctrl.sends.a2aMethods())
			assert.NotContains(t, e.ctrl.sends.a2aMethods(), "CancelTask")
			for id, task := range e.tasks {
				assert.Equal(t, working, task.state, id)
			}
			e.assertNoSend()
			assert.Empty(t, logged(t, e.logs))
		})
	}
}

// TestCancelTaskRead: the cancel is sent only after a read that says the task is this session's. A read that the
// controller fails is not a refusal: the run may be there and spending.
func TestCancelTaskRead(t *testing.T) {
	rpcCode := func(code int) func(http.ResponseWriter, rpcRequest) {
		return func(w http.ResponseWriter, req rpcRequest) { writeRPCError(w, req.ID, code, planted) }
	}
	status := func(code int) func(http.ResponseWriter, rpcRequest) {
		return func(w http.ResponseWriter, _ rpcRequest) { http.Error(w, planted, code) }
	}
	for _, tc := range []struct {
		name, code string // no code: the backend failure that says nothing was sent
		reply      func(w http.ResponseWriter, req rpcRequest)
	}{
		{"refused", "not_found", rpcCode(-31403)},
		{"an unknown task", "not_found", rpcCode(-32001)},
		{"status 401", "not_found", status(http.StatusUnauthorized)},
		{"status 403", "not_found", status(http.StatusForbidden)},
		{"status 404", "not_found", status(http.StatusNotFound)},
		{"an internal error", "", rpcCode(-32603)},
		{"status 500", "", status(http.StatusInternalServerError)},
		{"status 503", "", status(http.StatusServiceUnavailable)},
		{"a reply to another call", "", func(w http.ResponseWriter, _ rpcRequest) {
			writeResult(w, json.RawMessage(`"other"`), taskReply("task-sess-1", "sess-1", working))
		}},
		{"about another task", "not_found", func(w http.ResponseWriter, req rpcRequest) {
			writeResult(w, req.ID, taskReply("task-other", "sess-1", working))
		}},
		{"about no context", "not_found", func(w http.ResponseWriter, req rpcRequest) {
			writeResult(w, req.ID, taskReply("task-sess-1", "", working))
		}},
		{"invalid JSON", "", func(w http.ResponseWriter, _ rpcRequest) { _, _ = w.Write([]byte("{" + planted)) }},
		{"oversized", "", func(w http.ResponseWriter, _ rpcRequest) {
			_, _ = w.Write([]byte(strings.Repeat("a", maxReplyBytes+1)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCancelEnv(t)
			e.run("sess-1", "kagent/sample", working)
			e.ctrl.sends.onGetTask = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
				tc.reply(w, req)
				return true
			}
			res, err := e.cancel(testTokenA, "sess-1", "task-sess-1")
			require.NoError(t, err)
			require.True(t, res.IsError, "%+v", res)
			assertNoConversationText(t, res)
			if tc.code == "" {
				assert.Nil(t, res.Meta[kagentErrorCode])
				assert.Equal(t, "orchestration backend unavailable; nothing was sent", errorText(t, res))
			} else {
				assertFailure(t, res, tc.code)
			}
			assert.Equal(t, []string{"GetTask"}, e.ctrl.sends.a2aMethods())
			e.assertNoSend()
			logged(t, e.logs)
		})
	}
}

func TestCancelTaskArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
		code string // no code: the SDK's refusal of arguments that do not fit the schema
	}{
		{"no session ID", cancelArgs("", "task-1"), "invalid_argument"},
		{"no task ID", cancelArgs("sess-1", ""), "invalid_argument"},
		{"a session ID with a slash", cancelArgs("sess/1", "task-1"), "invalid_argument"},
		{"a task ID with a space", cancelArgs("sess-1", "task 1"), "invalid_argument"},
		{"a session ID too long", cancelArgs(strings.Repeat("a", 129), "task-1"), "invalid_argument"},
		{"a task ID too long", cancelArgs("sess-1", strings.Repeat("a", 129)), "invalid_argument"},
		{"session_id missing", map[string]any{"task_id": "task-1"}, ""},
		{"task_id missing", map[string]any{"session_id": "sess-1"}, ""},
		{"an unknown argument", map[string]any{"session_id": "sess-1", "task_id": "task-1", "agent": "sample"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCancelEnv(t)
			res := e.call(e.session(testTokenA), "cancel_task", tc.args)
			assert.True(t, res.IsError)
			if tc.code != "" {
				assertFailure(t, res, tc.code)
			}
			assert.Zero(t, e.ctrl.reads.totalRequests.Load(), "no upstream call")
			assert.Zero(t, e.ctrl.sends.totalRequests.Load(), "no upstream call")
		})
	}
}

func TestCancelTaskNotConfirmed(t *testing.T) {
	reply := func(id, session, state string) fault { return rpcFault("result", taskReply(id, session, state)) }
	sent := func(class string, status int) logLine {
		fn := "a2aRequest"
		if class == classDecode && status == 0 || class == classRejected || class == classRPCError {
			fn = "sendCancel"
		}
		return logLine{Level: "ERROR", Func: fn, Op: "CancelTask", Class: class, Status: status}
	}
	for _, tc := range []struct {
		name  string
		fault fault
		code  string // no code: the backend failure that says the stop is not confirmed
		line  logLine
	}{
		{"a dropped connection", faultTransportError, "", sent(classTransport, 0)},
		{"a timeout", failWith(timeoutError{}), "", sent(classTimeout, 0)},
		{"a reply cut short", faultCutShort, "", sent(classTransport, http.StatusOK)},
		{"status 500", faultStatus, "", sent(classStatus, http.StatusInternalServerError)},
		{"status 404", respondText(http.StatusNotFound, planted), "", sent(classStatus, http.StatusNotFound)},
		{"status 401", respondText(http.StatusUnauthorized, planted), "unauthenticated", sent(classStatus, http.StatusUnauthorized)},
		{"status 403", respondText(http.StatusForbidden, planted), "permission_denied", sent(classStatus, http.StatusForbidden)},
		{"invalid JSON", faultGarbage, "", sent(classDecode, 0)},
		{"an oversized reply", faultOversized, "", sent(classTooLarge, http.StatusOK)},
		{"a reply to another call", respondText(http.StatusOK, `{"jsonrpc":"2.0","id":"other","result":{}}`), "", sent(classDecode, 0)},
		{"an error object", rpcFault("error", map[string]any{"code": -32001, "message": planted}), "", sent(classRPCError, 0)},
		{"a result that is no task", rpcFault("result", map[string]any{"id": 7}), "", sent(classDecode, 0)},
		{"a reply about another task", reply("task-other", "sess-1", canceled), "", sent(classRejected, 0)},
		{"a reply about another context", reply("task-sess-1", "sess-2", canceled), "", sent(classRejected, 0)},
		{"a task still working", reply("task-sess-1", "sess-1", working), "", sent(classRejected, 0)},
		{"a task still waiting", reply("task-sess-1", "sess-1", stateInputRequired), "", sent(classRejected, 0)},
		{"no state", reply("task-sess-1", "sess-1", ""), "", sent(classRejected, 0)},
		{"a state that is not one", reply("task-sess-1", "sess-1", planted), "", sent(classRejected, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCancelEnv(t)
			e.run("sess-1", "kagent/sample", working)
			var mu sync.Mutex
			sends := 0
			e.edge.client = directClient(faultClient(e.ctrl, "CancelTask", func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				sends++
				mu.Unlock()
				return tc.fault(r)
			}))
			res, err := e.cancel(testTokenA, "sess-1", "task-sess-1")
			require.NoError(t, err)
			require.True(t, res.IsError, "%+v", res)
			assert.Nil(t, res.StructuredContent)
			assertNoConversationText(t, res)
			if tc.code == "" {
				assert.Nil(t, res.Meta[kagentErrorCode])
				assert.Equal(t, errStopNotConfirmed.Error(), errorText(t, res))
				for _, said := range []string{"backend unavailable", "not confirmed", "get_task", "call cancel_task again"} {
					assert.Contains(t, errorText(t, res), said)
				}
			} else {
				assertFailure(t, res, tc.code)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, 1, sends, "CancelTask is sent once")
			assert.Equal(t, []string{"GetTask"}, e.ctrl.sends.a2aMethods())
			e.assertNoSend()
			assertLines(t, e.logs, tc.line)
		})
	}
}

func TestCancelTaskNotPublicA2A(t *testing.T) {
	e := newCancelEnv(t)
	run := e.addAgent("sample", testRepoURL, testRepoCommit)
	e.run("sess-1", "kagent/"+run, working)
	e.ctrl.sends.reset()
	w := request(t, e.edge, http.MethodPost, agentPathPrefix+run, testTokenA,
		`{"jsonrpc":"2.0","id":"1","method":"CancelTask","params":{"id":"task-sess-1"}}`)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, e.ctrl.sends.totalRequests.Load(), "no upstream call")
}

func TestCancelTaskMCPTool(t *testing.T) {
	e := newCancelEnv(t)
	listed, err := e.session(testTokenA).ListTools(t.Context(), nil)
	require.NoError(t, err)
	tools := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		tools[tool.Name] = tool
	}
	require.Contains(t, tools, "invoke_agent")
	require.Contains(t, tools, "cancel_task")

	t.Run("invoke_agent claims no hint", func(t *testing.T) {
		assert.Nil(t, tools["invoke_agent"].Annotations)
	})
	t.Run("cancel_task is destructive and idempotent, and claims nothing else", func(t *testing.T) {
		destructive := true
		assert.Equal(t, &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true}, tools["cancel_task"].Annotations)
	})
	t.Run("its description", func(t *testing.T) {
		for _, said := range []string{"Stop", "not returned as an answer", "not started again", "stays billed"} {
			assert.Contains(t, tools["cancel_task"].Description, said)
		}
	})
	t.Run("its schemas are closed", func(t *testing.T) {
		for _, schema := range []struct {
			got        any
			properties []string
		}{
			{tools["cancel_task"].InputSchema, []string{"session_id", "task_id"}},
			{tools["cancel_task"].OutputSchema, []string{"session_id", "task_id", "state"}},
		} {
			var read struct {
				Properties           map[string]any `json:"properties"`
				Required             []string       `json:"required"`
				AdditionalProperties any            `json:"additionalProperties"`
			}
			require.NoError(t, json.Unmarshal([]byte(mustJSON(t, schema.got)), &read))
			assert.ElementsMatch(t, schema.properties, read.Required)
			assert.Len(t, read.Properties, len(schema.properties))
			assert.Equal(t, false, read.AdditionalProperties)
		}
	})
}

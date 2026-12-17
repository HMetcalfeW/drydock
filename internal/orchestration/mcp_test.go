package orchestration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lookupInput struct {
	ID        string `json:"session_id"`
	LastTurns int    `json:"last_turns"`
	MaxBytes  int    `json:"max_bytes"`
}

type sessionMetadata struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
}

type lookupOutput struct {
	Session sessionMetadata `json:"session"`
}

type toolCall struct {
	token string
	name  string
}

func testUpstreamMCP(t *testing.T, calls chan<- toolCall) http.Handler {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "mock-controller", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "get_session"}, func(ctx context.Context, _ *mcp.CallToolRequest, input lookupInput) (*mcp.CallToolResult, any, error) {
		token, _ := ctx.Value(bearerKey{}).(string)
		calls <- toolCall{token, "get_session"}
		assert.Equal(t, 1, input.LastTurns)
		assert.Equal(t, minMCPResult, input.MaxBytes)
		if token == testTokenB && input.ID == "session-a" {
			return toolFailure(errAgentDenied, "not_found"), nil, nil
		}
		ref := "kagent/review"
		switch input.ID {
		case "outside":
			ref = "kagent/private"
		case "null-session":
			return &mcp.CallToolResult{StructuredContent: json.RawMessage("null")}, nil, nil
		case "malformed":
			return nil, lookupOutput{sessionMetadata{ID: "wrong-id", Agent: ref}}, nil
		}
		return nil, lookupOutput{sessionMetadata{input.ID, ref}}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "get_task"}, func(ctx context.Context, _ *mcp.CallToolRequest, input taskInput) (*mcp.CallToolResult, any, error) {
		token, _ := ctx.Value(bearerKey{}).(string)
		calls <- toolCall{token, "get_task"}
		assert.Equal(t, defaultMCPMax, input.MaxBytes)
		if input.TaskID == "null-task" {
			// An explicit "structuredContent": null on the wire, which the pinned client decodes as json.RawMessage("null").
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "task text"}}, StructuredContent: json.RawMessage("null"),
			}, nil, nil
		}
		result := map[string]any{"session_id": input.SessionID, "task_id": input.TaskID}
		if input.TaskID == "failed-task" {
			result["state"] = "TASK_STATE_FAILED"
		}
		return nil, result, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "list_tasks"}, func(ctx context.Context, _ *mcp.CallToolRequest, input taskListInput) (*mcp.CallToolResult, any, error) {
		token, _ := ctx.Value(bearerKey{}).(string)
		calls <- toolCall{token, "list_tasks"}
		assert.Equal(t, defaultMCPMax, input.MaxBytes)
		return nil, map[string]any{"tasks": []string{}}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "invoke_agent"}, func(ctx context.Context, _ *mcp.CallToolRequest, input invokeInput) (*mcp.CallToolResult, any, error) {
		token, _ := ctx.Value(bearerKey{}).(string)
		calls <- toolCall{token, "invoke_agent"}
		if input.Message == "failed model invocation" {
			// go-sdk v1.9.1 drops the typed output of an IsError result (mcp/server.go:466-470),
			// so the failure reference travels in the result's own StructuredContent.
			failed := toolFailure(errBackend, "")
			failed.StructuredContent = map[string]any{
				"session_id": "session-a", "context_id": "session-a", "task_id": "failed-task",
				"state": "TASK_STATE_FAILED", "text": "upstream diagnostic fixture",
			}
			return failed, nil, nil
		}
		if input.Message == "failed null invocation" {
			failed := toolFailure(errBackend, "")
			failed.StructuredContent = json.RawMessage("null")
			return failed, nil, nil
		}
		assert.Equal(t, "review this patch", input.Message)
		return nil, map[string]any{"task_id": "task-1", "session_id": "session-a"}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "list_sessions"}, func(ctx context.Context, _ *mcp.CallToolRequest, input sessionListInput) (*mcp.CallToolResult, any, error) {
		token, _ := ctx.Value(bearerKey{}).(string)
		calls <- toolCall{token, "list_sessions"}
		assert.Equal(t, agentRef{agentNamespace, "review"}, input.Agent)
		assert.Equal(t, 50, input.PageSize)
		return nil, map[string]any{"sessions": []string{}}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mcp", r.URL.Path)
		token := callerToken(r.Header)
		assert.Contains(t, []string{testTokenA, testTokenB}, token)
		wrapped := r.WithContext(context.WithValue(r.Context(), bearerKey{}, token))
		handler.ServeHTTP(w, wrapped)
	})
}

func connectFixture(t *testing.T, edge http.Handler, token string) *mcp.ClientSession {
	t.Helper()
	base := directClient(recordingClient(edge))
	base.Transport = bearerTransport{base: base.Transport, token: token}
	transport := &mcp.StreamableClientTransport{
		Endpoint: "http://edge.fixture.test/mcp", HTTPClient: base, MaxRetries: -1, DisableStandaloneSSE: true,
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1.0"}, nil).Connect(t.Context(), transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestMCPNegotiation(t *testing.T) {
	h := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) { t.Error("unexpected controller request") })
	for _, tc := range []struct {
		name, requested, negotiated string
	}{
		{"current", "", "2026-07-28"},
		{"legacy", "2025-06-18", "2025-06-18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotGETs int
			edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.ServeHTTP(w, r)
				if r.Method == http.MethodGet {
					gotGETs++
					assert.Equal(t, "/mcp", r.URL.Path)
					assert.Equal(t, http.MethodPost, w.Header().Get("Allow"))
					assert.Equal(t, http.StatusMethodNotAllowed, w.(*httptest.ResponseRecorder).Code)
				}
			})
			base := directClient(recordingClient(edge))
			base.Transport = bearerTransport{base: base.Transport, token: testTokenA}
			transport := &mcp.StreamableClientTransport{Endpoint: "http://edge.fixture.test/mcp", HTTPClient: base, MaxRetries: -1}
			client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1.0"}, nil)
			session, err := client.Connect(t.Context(), transport, &mcp.ClientSessionOptions{ProtocolVersion: tc.requested})
			require.NoError(t, err)
			defer func() { _ = session.Close() }()
			negotiated := session.InitializeResult()
			require.NotNil(t, negotiated)
			assert.Equal(t, tc.negotiated, negotiated.ProtocolVersion)
			require.NotNil(t, negotiated.Capabilities.Tools)
			assert.False(t, negotiated.Capabilities.Tools.ListChanged)
			assert.Nil(t, negotiated.Capabilities.Resources)
			assert.Nil(t, negotiated.Capabilities.Prompts)
			tools, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			assert.Len(t, tools.Tools, 5)
			if tc.requested == "" {
				r := fixtureRequest(http.MethodGet, "/mcp", testTokenA, "")
				r.Header.Set("MCP-Protocol-Version", tc.negotiated)
				r.Header.Set("Accept", "text/event-stream")
				edge.ServeHTTP(httptest.NewRecorder(), r)
			}
			assert.Equal(t, 1, gotGETs)
		})
	}
	assert.Equal(t, http.StatusUnauthorized, request(t, h, http.MethodGet, "/mcp", "", "").Code)
}

func TestMCPFailedInvocationCanBeRetrieved(t *testing.T) {
	calls := make(chan toolCall, 8)
	upstream := testUpstreamMCP(t, calls)
	edge := fixtureFilter(t, fixtureReview, upstream.ServeHTTP)
	session := connectFixture(t, edge, testTokenA)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: invokeInput{
		Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "failed model invocation",
	}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.NotContains(t, result.Meta, kagentErrorCode)
	raw, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session_id":"session-a","context_id":"session-a","task_id":"failed-task","state":"TASK_STATE_FAILED"}`, string(raw))
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.JSONEq(t, string(raw), text.Text)

	var task failedInvocation
	require.NoError(t, json.Unmarshal(raw, &task))
	followUp, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "get_task", Arguments: taskInput{SessionID: task.SessionID, TaskID: task.TaskID},
	})
	require.NoError(t, err)
	require.False(t, followUp.IsError)
	assert.Equal(t, map[string]any{"session_id": task.SessionID, "task_id": task.TaskID, "state": task.State}, followUp.StructuredContent)
	checkToolCalls(t, calls, []toolCall{{testTokenA, "invoke_agent"}, {testTokenA, "get_session"}, {testTokenA, "get_task"}})
}

func TestMCPExplicitNullStructuredContentIsAbsent(t *testing.T) {
	calls := make(chan toolCall, 8)
	upstream := testUpstreamMCP(t, calls)
	edge := fixtureFilter(t, fixtureReview, upstream.ServeHTTP)
	session := connectFixture(t, edge, testTokenA)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	for _, tc := range []struct {
		name    string
		tool    string
		args    map[string]any
		isError bool
		calls   []toolCall
	}{
		{"success forwards no structured content", "get_task", map[string]any{"session_id": "session-a", "task_id": "null-task"}, false,
			[]toolCall{{testTokenA, "get_session"}, {testTokenA, "get_task"}}},
		{"session lookup is refused", "get_task", map[string]any{"session_id": "null-session", "task_id": "task-1"}, true,
			[]toolCall{{testTokenA, "get_session"}}},
		{"failed invocation falls back to the generic error", "invoke_agent", map[string]any{"agent": review, "message": "failed null invocation"}, true,
			[]toolCall{{testTokenA, "invoke_agent"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			require.NoError(t, err)
			assert.Equal(t, tc.isError, result.IsError)
			assert.Nil(t, result.StructuredContent, "an explicit null must not reach the caller")
			assert.NotContains(t, result.Meta, kagentErrorCode)
			require.Len(t, result.Content, 1)
			text, ok := result.Content[0].(*mcp.TextContent)
			require.True(t, ok)
			if tc.isError {
				assert.Equal(t, errBackend.Error(), text.Text)
			} else {
				assert.Equal(t, "task text", text.Text)
			}
			checkToolCalls(t, calls, tc.calls)
		})
	}
}

func TestStructuredContent(t *testing.T) {
	object := map[string]any{"session_id": "session-a"}
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"nil", nil, nil},
		{"null", json.RawMessage("null"), nil},
		{"null with whitespace", json.RawMessage(" \n\tnull\r "), nil},
		{"empty raw", json.RawMessage(nil), nil},
		{"raw object", json.RawMessage(`{"a":1}`), json.RawMessage(`{"a":1}`)},
		{"raw string null", json.RawMessage(`"null"`), json.RawMessage(`"null"`)},
		{"decoded object", object, object},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, structuredContent(tc.in))
		})
	}
}

func TestMCPFailedInvocationValidation(t *testing.T) {
	for _, tc := range []struct {
		name, state, contextID, taskID, requestedSession string
		meta                                             mcp.Meta
		keepTask                                         bool
	}{
		{name: "rejected", state: "TASK_STATE_REJECTED", contextID: "session-a", taskID: "task-1", keepTask: true},
		{name: "auth required", state: "TASK_STATE_AUTH_REQUIRED", contextID: "session-a", taskID: "task-1", requestedSession: "session-a", keepTask: true},
		{name: "unexpected state", state: "TASK_STATE_COMPLETED", contextID: "session-a", taskID: "task-1"},
		{name: "invalid task ID", state: "TASK_STATE_FAILED", contextID: "session-a", taskID: "bad/task"},
		{name: "mismatched context", state: "TASK_STATE_FAILED", contextID: "session-b", taskID: "task-1"},
		{name: "mismatched requested session", state: "TASK_STATE_FAILED", contextID: "session-a", taskID: "task-1", requestedSession: "session-b"},
		{name: "service error", state: "TASK_STATE_FAILED", contextID: "session-a", taskID: "task-1", meta: mcp.Meta{kagentErrorCode: "not_found"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &mcp.CallToolResult{IsError: true, Meta: tc.meta, StructuredContent: failedInvocation{
				SessionID: "session-a", ContextID: tc.contextID, TaskID: tc.taskID, State: tc.state,
			}, Content: []mcp.Content{&mcp.TextContent{Text: "upstream diagnostic fixture"}}}
			got := safeInvokeError(upstream, tc.requestedSession)
			assert.True(t, got.IsError)
			assert.Equal(t, tc.meta, got.Meta)
			if tc.keepTask {
				assert.NotNil(t, got.StructuredContent)
			} else {
				assert.Nil(t, got.StructuredContent)
			}
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "upstream diagnostic fixture")
		})
	}
}

func TestMCPStrictToolsAndOwnerContext(t *testing.T) {
	calls := make(chan toolCall, 32)
	upstream := testUpstreamMCP(t, calls)
	edge := fixtureFilter(t, fixtureReview, upstream.ServeHTTP)
	a := connectFixture(t, edge, testTokenA)
	b := connectFixture(t, edge, testTokenB)

	tools, err := a.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var toolNames []string
	for _, tool := range tools.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	assert.ElementsMatch(t, []string{"list_agents", "invoke_agent", "get_task", "list_sessions", "list_tasks"}, toolNames)

	type args = map[string]any
	review := args{"namespace": "kagent", "name": "review"}
	for _, tc := range []struct {
		name    string
		session *mcp.ClientSession
		tool    string
		args    args
		calls   []toolCall
		code    string
	}{
		{"scoped discovery", a, "list_agents", nil, nil, ""},
		{"invoke selected agent", a, "invoke_agent", args{"agent": review, "message": "review this patch"}, []toolCall{{testTokenA, "invoke_agent"}}, ""},
		{"continue owned session", a, "invoke_agent", args{"session_id": "session-a", "message": "review this patch"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "invoke_agent"}}, ""},
		{"A reads own task", a, "get_task", args{"session_id": "session-a", "task_id": "task-1"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "get_task"}}, ""},
		{"B reads own task", b, "get_task", args{"session_id": "session-b", "task_id": "task-2"}, []toolCall{{testTokenB, "get_session"}, {testTokenB, "get_task"}}, ""},
		{"B cannot read A's task", b, "get_task", args{"session_id": "session-a", "task_id": "task-1"}, []toolCall{{testTokenB, "get_session"}}, "not_found"},
		{"A cannot read unadmitted agent's task", a, "get_task", args{"session_id": "outside", "task_id": "task-1"}, []toolCall{{testTokenA, "get_session"}}, "permission_denied"},
		{"A cannot invoke outside scope", a, "invoke_agent", args{"agent": args{"namespace": "kagent", "name": "private"}, "message": "review"}, nil, "permission_denied"},
		{"A lists only an allowed agent's owned sessions", a, "list_sessions", args{"agent": review}, []toolCall{{testTokenA, "list_sessions"}}, ""},
		{"A lists owned tasks", a, "list_tasks", args{"session_id": "session-a"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "list_tasks"}}, ""},
		{"B cannot list A's tasks", b, "list_tasks", args{"session_id": "session-a"}, []toolCall{{testTokenB, "get_session"}}, "not_found"},
		{"A cannot request a large transcript", a, "get_task", args{"session_id": "session-a", "task_id": "task-1", "max_bytes": 4 << 20}, nil, "invalid_argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			require.NoError(t, err)
			require.NotNil(t, result)
			if tc.code == "" {
				require.False(t, result.IsError, "%+v", result)
				assert.NotNil(t, result.StructuredContent)
			} else {
				assert.True(t, result.IsError)
				assert.Equal(t, tc.code, result.Meta[kagentErrorCode])
			}
			checkToolCalls(t, calls, tc.calls)
		})
	}

	_, err = a.CallTool(t.Context(), &mcp.CallToolParams{Name: "delete_session", Arguments: args{"session_id": "session-a"}})
	require.Error(t, err)
	result, err := a.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_sessions", Arguments: args{"agent": review, "all_creators": true}})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	result, err = a.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_task", Arguments: args{"session_id": "malformed", "task_id": "task-1"}})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.NotContains(t, result.Meta, kagentErrorCode)
	checkToolCalls(t, calls, []toolCall{{testTokenA, "get_session"}})
}

func checkToolCalls(t *testing.T, calls <-chan toolCall, want []toolCall) {
	t.Helper()
	var got []toolCall
	for {
		select {
		case call := <-calls:
			got = append(got, call)
		default:
			assert.Equal(t, want, got)
			return
		}
	}
}

func TestMCPDeniesExtraProtocolMethodsAndBatch(t *testing.T) {
	h := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) { t.Error("unexpected controller request") })
	for _, tc := range []struct {
		body string
		code string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, "-32601"},
		{`{"jsonrpc":"2.0","id":1,"method":"tasks/get","params":{"taskId":"task-1"}}`, "-32601"},
		{`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen"}`, "-32601"},
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "-32600"},
	} {
		w := request(t, h, http.MethodPost, "/mcp", testTokenA, tc.body)
		assert.Contains(t, w.Body.String(), `"code":`+tc.code)
	}
}

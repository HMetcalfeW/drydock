package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
			assert.Len(t, tools.Tools, 9)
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
	var (
		toolNames   []string
		prepareTool *mcp.Tool
		invokeTool  *mcp.Tool
		findTool    *mcp.Tool
		expiry      = map[string]string{}
	)
	for _, tool := range tools.Tools {
		expiry[tool.Name] = tool.Description
		toolNames = append(toolNames, tool.Name)
		switch tool.Name {
		case "prepare_invoke":
			prepareTool = tool
		case "invoke_agent":
			invokeTool = tool
		case "find_invocation":
			findTool = tool
		}
	}
	assert.ElementsMatch(t, []string{"list_agents", "prepare_invoke", "invoke_agent", "find_invocation", "get_task", "list_sessions", "list_tasks", "list_runs", "cancel_task"}, toolNames)
	for _, name := range []string{"get_task", "list_tasks"} {
		assert.Contains(t, expiry[name], "A session and its results expire about a day after its last activity.", name)
	}
	require.NotNil(t, prepareTool)
	require.NotNil(t, prepareTool.Annotations)
	assert.True(t, prepareTool.Annotations.ReadOnlyHint)
	assert.False(t, prepareTool.Annotations.IdempotentHint)
	assert.NotNil(t, prepareTool.OutputSchema)
	require.NotNil(t, findTool)
	require.NotNil(t, findTool.Annotations)
	assert.True(t, findTool.Annotations.ReadOnlyHint)
	assert.True(t, findTool.Annotations.IdempotentHint)
	assert.NotNil(t, findTool.OutputSchema)
	require.NotNil(t, invokeTool)
	assert.Contains(t, invokeTool.Description, "return_immediately=true")
	assert.Contains(t, invokeTool.Description, "prepare_invoke")
	assert.Contains(t, invokeTool.Description, "find_invocation")
	invokeSchemaRaw, err := json.Marshal(invokeTool.InputSchema)
	require.NoError(t, err)
	assert.Contains(t, string(invokeSchemaRaw), "return_immediately")
	assert.Contains(t, string(invokeSchemaRaw), "prepare_invoke")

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

func connectFixtureVersion(t *testing.T, edge http.Handler, token, protocolVersion string) *mcp.ClientSession {
	t.Helper()
	base := directClient(recordingClient(edge))
	base.Transport = bearerTransport{base: base.Transport, token: token}
	transport := &mcp.StreamableClientTransport{
		Endpoint: "http://edge.fixture.test/mcp", HTTPClient: base, MaxRetries: -1, DisableStandaloneSSE: true,
	}
	var opts *mcp.ClientSessionOptions
	if protocolVersion != "" {
		opts = &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion}
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1.0"}, nil).Connect(t.Context(), transport, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func mcpToolCallRequest(t *testing.T, version, token, tool string, args any) *http.Request {
	t.Helper()
	params := map[string]any{
		"name":      tool,
		"arguments": args,
	}
	if version == "2026-07-28" {
		params["_meta"] = map[string]any{
			mcp.MetaKeyProtocolVersion:    version,
			mcp.MetaKeyClientInfo:         map[string]any{"name": "fixture", "version": "1.0"},
			mcp.MetaKeyClientCapabilities: map[string]any{},
		}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  params,
	})
	require.NoError(t, err)
	r := fixtureRequest(http.MethodPost, "/mcp", token, string(body))
	r.Header.Set("Accept", "application/json, text/event-stream")
	if version != "" {
		r.Header.Set("MCP-Protocol-Version", version)
	}
	if version == "2026-07-28" {
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", tool)
	}
	return r
}

type writeTrackingRecorder struct {
	*httptest.ResponseRecorder
	wrote bool
}

func (r *writeTrackingRecorder) WriteHeader(code int) {
	r.wrote = true
	r.ResponseRecorder.WriteHeader(code)
}

func (r *writeTrackingRecorder) Write(p []byte) (int, error) {
	r.wrote = true
	return r.ResponseRecorder.Write(p)
}

func contextAwareClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Host = r.URL.Host
		w := &writeTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		h.ServeHTTP(w, r)
		if !w.wrote && r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return w.Result(), nil
	})}
}

// testNotDoneContext mirrors go-sdk's notDone wrapper on legacy protocol versions:
// Values are preserved while Done, Err and Deadline are stripped.
type testNotDoneContext struct{ ctx context.Context }

func (c testNotDoneContext) Value(key any) any         { return c.ctx.Value(key) }
func (testNotDoneContext) Done() <-chan struct{}       { return nil }
func (testNotDoneContext) Err() error                  { return nil }
func (testNotDoneContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func TestDeriveCallContext(t *testing.T) {
	t.Run("absent requestContextKey returns input context", func(t *testing.T) {
		base := context.WithValue(t.Context(), bearerKey{}, testTokenA)
		got, cancel := deriveCallContext(base)
		defer cancel()
		assert.Equal(t, base, got)
	})

	t.Run("same request context returns input context", func(t *testing.T) {
		base, stop := context.WithCancel(t.Context())
		defer stop()
		same := sameContext{Context: base}
		got, cancel := deriveCallContext(same)
		defer cancel()
		assert.Equal(t, same, got)
	})

	t.Run("pre-expired reqCtx preserves DeadlineExceeded", func(t *testing.T) {
		reqCtx, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer stop()
		outer := testNotDoneContext{ctx: context.WithValue(reqCtx, requestContextKey{}, reqCtx)}
		got, cancel := deriveCallContext(outer)
		defer cancel()
		assert.ErrorIs(t, got.Err(), context.DeadlineExceeded)
	})

	t.Run("pre-canceled reqCtx preserves Canceled", func(t *testing.T) {
		reqCtx, stop := context.WithCancel(t.Context())
		stop()
		outer := testNotDoneContext{ctx: context.WithValue(reqCtx, requestContextKey{}, reqCtx)}
		got, cancel := deriveCallContext(outer)
		defer cancel()
		assert.ErrorIs(t, got.Err(), context.Canceled)
	})

	t.Run("pre-canceled SDK ctx propagates cause", func(t *testing.T) {
		reqCtx := t.Context()
		errPeer := errors.New("peer cancelled")
		sdkCtx, stop := context.WithCancelCause(context.WithValue(reqCtx, requestContextKey{}, reqCtx))
		stop(errPeer)
		got, cancel := deriveCallContext(sdkCtx)
		defer cancel()
		require.ErrorIs(t, got.Err(), context.Canceled)
		assert.ErrorIs(t, context.Cause(got), errPeer)
	})

	t.Run("pre-canceled SDK ctx with earlier deadline preserves cause", func(t *testing.T) {
		reqCtx, stopReq := context.WithTimeout(t.Context(), time.Minute)
		defer stopReq()
		errPeer := errors.New("early cancel")
		dlCtx, stopDL := context.WithTimeout(context.WithValue(reqCtx, requestContextKey{}, reqCtx), 10*time.Second)
		defer stopDL()
		sdkCtx, stopSDK := context.WithCancelCause(dlCtx)
		stopSDK(errPeer)
		got, cancel := deriveCallContext(sdkCtx)
		defer cancel()
		require.ErrorIs(t, got.Err(), context.Canceled)
		assert.ErrorIs(t, context.Cause(got), errPeer)
	})

	t.Run("pre-canceled SDK ctx with past deadline preserves custom cause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reqCtx, stopReq := context.WithTimeout(t.Context(), time.Minute)
			defer stopReq()
			errPeer := errors.New("canceled before deadline passed")
			dlCtx, stopDL := context.WithTimeout(context.WithValue(reqCtx, requestContextKey{}, reqCtx), 5*time.Second)
			defer stopDL()
			sdkCtx, stopSDK := context.WithCancelCause(dlCtx)
			stopSDK(errPeer)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			got, cancel := deriveCallContext(sdkCtx)
			defer cancel()
			require.ErrorIs(t, got.Err(), context.Canceled)
			assert.ErrorIs(t, context.Cause(got), errPeer)
		})
	})

	t.Run("pre-expired SDK ctx preserves DeadlineExceeded and cause", func(t *testing.T) {
		errSlow := errors.New("custom deadline cause")
		for _, tc := range []struct {
			name      string
			cause     error
			wantCause error
		}{
			{"default cause", nil, context.DeadlineExceeded},
			{"custom cause", errSlow, errSlow},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					reqCtx, stopReq := context.WithTimeout(t.Context(), time.Minute)
					defer stopReq()
					past := time.Now().Add(-time.Second)
					sdkCtx, stopSDK := context.WithDeadlineCause(
						context.WithValue(reqCtx, requestContextKey{}, reqCtx),
						past,
						tc.cause,
					)
					defer stopSDK()
					got, cancel := deriveCallContext(sdkCtx)
					defer cancel()
					require.ErrorIs(t, got.Err(), context.DeadlineExceeded)
					require.ErrorIs(t, context.Cause(got), tc.wantCause)
					gotDeadline, ok := got.Deadline()
					require.True(t, ok)
					assert.Equal(t, past, gotDeadline)
				})
			})
		}
	})

	t.Run("shared-parent reqCtx deadline expiry stays DeadlineExceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for range 50 {
				reqCtx, stopReq := context.WithTimeout(t.Context(), time.Second)
				withKey := context.WithValue(reqCtx, requestContextKey{}, reqCtx)
				sdkCtx, stopSDK := context.WithCancelCause(withKey)
				got, cancel := deriveCallContext(sdkCtx)
				time.Sleep(time.Second)
				synctest.Wait()
				err := got.Err()
				cancel()
				stopSDK(nil)
				stopReq()
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
		})
	})

	t.Run("tighter SDK deadline applies and expires with DeadlineExceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reqCtx, stopReq := context.WithTimeout(t.Context(), time.Minute)
			defer stopReq()
			sdkDeadline := time.Now().Add(5 * time.Second)
			sdkCtx, stopSDK := context.WithDeadline(context.WithValue(reqCtx, requestContextKey{}, reqCtx), sdkDeadline)
			defer stopSDK()
			got, cancel := deriveCallContext(sdkCtx)
			defer cancel()
			gotDeadline, ok := got.Deadline()
			require.True(t, ok)
			assert.Equal(t, sdkDeadline, gotDeadline)
			time.Sleep(5*time.Second - time.Nanosecond)
			synctest.Wait()
			require.NoError(t, got.Err())
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			assert.ErrorIs(t, got.Err(), context.DeadlineExceeded)
		})
	})

	t.Run("SDK deadline applies when reqCtx has no deadline", func(t *testing.T) {
		reqCtx := t.Context()
		sdkDeadline := time.Now().Add(5 * time.Second)
		sdkCtx, stopSDK := context.WithDeadline(context.WithValue(reqCtx, requestContextKey{}, reqCtx), sdkDeadline)
		defer stopSDK()
		got, cancel := deriveCallContext(sdkCtx)
		defer cancel()
		gotDeadline, ok := got.Deadline()
		require.True(t, ok)
		assert.Equal(t, sdkDeadline, gotDeadline)
	})

	t.Run("later SDK deadline keeps tighter reqCtx deadline", func(t *testing.T) {
		reqDeadline := time.Now().Add(5 * time.Second)
		reqCtx, stopReq := context.WithDeadline(t.Context(), reqDeadline)
		defer stopReq()
		sdkCtx, stopSDK := context.WithDeadline(context.WithValue(context.Background(), requestContextKey{}, reqCtx), time.Now().Add(time.Minute))
		defer stopSDK()
		got, cancel := deriveCallContext(sdkCtx)
		defer cancel()
		gotDeadline, ok := got.Deadline()
		require.True(t, ok)
		assert.Equal(t, reqDeadline, gotDeadline)
	})

	t.Run("reqCtx deadline firing while SDK ctx is notDone returns DeadlineExceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reqCtx, stopReq := context.WithTimeout(t.Context(), time.Second)
			defer stopReq()
			outer := testNotDoneContext{ctx: context.WithValue(reqCtx, requestContextKey{}, reqCtx)}
			got, cancel := deriveCallContext(outer)
			defer cancel()
			time.Sleep(time.Second)
			synctest.Wait()
			assert.ErrorIs(t, got.Err(), context.DeadlineExceeded)
		})
	})

	t.Run("late reqCtx cancel cancels derived context", func(t *testing.T) {
		reqCtx, stopReq := context.WithCancel(t.Context())
		outer := testNotDoneContext{ctx: context.WithValue(reqCtx, requestContextKey{}, reqCtx)}
		got, cancel := deriveCallContext(outer)
		defer cancel()
		stopReq()
		select {
		case <-got.Done():
		case <-time.After(time.Second):
			t.Fatal("derived context did not cancel when reqCtx canceled")
		}
		assert.ErrorIs(t, got.Err(), context.Canceled)
	})

	t.Run("late SDK ctx cancel propagates cause", func(t *testing.T) {
		reqCtx := t.Context()
		sdkCtx, stopSDK := context.WithCancelCause(context.WithValue(reqCtx, requestContextKey{}, reqCtx))
		got, cancel := deriveCallContext(sdkCtx)
		defer cancel()
		errPeer := errors.New("late peer cancel")
		stopSDK(errPeer)
		select {
		case <-got.Done():
		case <-time.After(time.Second):
			t.Fatal("derived context did not cancel when SDK ctx canceled")
		}
		require.ErrorIs(t, got.Err(), context.Canceled)
		assert.ErrorIs(t, context.Cause(got), errPeer)
	})

	t.Run("clean cancel releases derived context without affecting reqCtx", func(t *testing.T) {
		reqCtx := t.Context()
		outer := testNotDoneContext{ctx: context.WithValue(reqCtx, requestContextKey{}, reqCtx)}
		got, cancel := deriveCallContext(outer)
		cancel()
		require.ErrorIs(t, got.Err(), context.Canceled)
		assert.NoError(t, reqCtx.Err())
	})
}

type sameContext struct{ context.Context }

func (c sameContext) Value(key any) any {
	if _, ok := key.(requestContextKey); ok {
		return c
	}
	return c.Context.Value(key)
}

func TestMCPResponseWriter(t *testing.T) {
	t.Run("suppresses uncommitted WriteHeader, Write and Flush after cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rec := httptest.NewRecorder()
		rw := &mcpResponseWriter{ResponseWriter: rec, ctx: ctx}
		rw.WriteHeader(http.StatusOK)
		assert.False(t, rw.hasWritten())
		n, err := rw.Write([]byte("suppressed"))
		assert.Zero(t, n)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, rw.hasWritten())
		require.NoError(t, http.NewResponseController(rw).Flush())
		assert.False(t, rw.hasWritten())
		assert.False(t, rec.Flushed)
		assert.Empty(t, rec.Body.String())
	})

	t.Run("commits WriteHeader once with private no-store and ignores subsequent WriteHeader", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := &mcpResponseWriter{ResponseWriter: rec, ctx: t.Context()}
		rw.Header().Set("Cache-Control", "no-cache, no-transform")
		rw.WriteHeader(http.StatusAccepted)
		rw.WriteHeader(http.StatusInternalServerError)
		assert.True(t, rw.hasWritten())
		assert.Equal(t, http.StatusAccepted, rec.Code)
		assert.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
	})

	t.Run("commits 200 with private no-store on first Write and completes already-committed response after cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		rec := httptest.NewRecorder()
		rw := &mcpResponseWriter{ResponseWriter: rec, ctx: ctx}
		rw.Header().Set("Cache-Control", "no-cache, no-transform")
		n, err := rw.Write([]byte("hello"))
		require.NoError(t, err)
		assert.Equal(t, 5, n)
		assert.True(t, rw.hasWritten())
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))

		cancel()
		n, err = rw.Write([]byte(" world"))
		require.NoError(t, err)
		assert.Equal(t, 6, n)
		assert.Equal(t, "hello world", rec.Body.String())
	})

	t.Run("Flush commits 200 with private no-store when active", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := &mcpResponseWriter{ResponseWriter: rec, ctx: t.Context()}
		rw.Header().Set("Cache-Control", "no-cache, no-transform")
		require.NoError(t, http.NewResponseController(rw).Flush())
		assert.True(t, rw.hasWritten())
		assert.True(t, rec.Flushed)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "private, no-store", rec.Result().Header.Get("Cache-Control"))
	})
}

func TestMCPCacheControlPrivateNoStore(t *testing.T) {
	edge := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected controller request")
	})

	for _, version := range []string{"2026-07-28", "2025-06-18"} {
		t.Run("successful tool call/"+version, func(t *testing.T) {
			w := httptest.NewRecorder()
			edge.ServeHTTP(w, mcpToolCallRequest(t, version, testTokenA, "list_agents", map[string]any{}))
			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		})
	}

	t.Run("protocol error missing SEP-2575 meta", func(t *testing.T) {
		r := fixtureRequest(http.MethodPost, "/mcp", testTokenA, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`)
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "tools/call")
		r.Header.Set("Mcp-Name", "list_agents")
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
	})
}

type countingCloser struct {
	io.Reader
	closes   atomic.Int32
	closeErr error
}

func (c *countingCloser) Close() error {
	c.closes.Add(1)
	return c.closeErr
}

func TestBearerTransportAbortsOnCanceledContext(t *testing.T) {
	var calls atomic.Int32
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("should not reach base transport")
	})

	t.Run("canceled request context closes request body", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		reqBody := &countingCloser{Reader: bytes.NewReader([]byte(`{}`))}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://controller.fixture.test/mcp", reqBody)
		require.NoError(t, err)
		resp, err := (bearerTransport{base: base, token: testTokenA}).RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(1), reqBody.closes.Load())
		assert.Zero(t, calls.Load())
	})

	t.Run("canceled parent call context stops detached request and closes request body", func(t *testing.T) {
		callCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		reqBody := &countingCloser{Reader: bytes.NewReader([]byte(`{}`))}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://controller.fixture.test/mcp", reqBody)
		require.NoError(t, err)
		resp, err := (bearerTransport{base: base, token: testTokenA, ctx: callCtx}).RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int32(1), reqBody.closes.Load())
		assert.Zero(t, calls.Load())
	})

	t.Run("mid-flight parent cancel aborts detached in-flight request", func(t *testing.T) {
		callCtx, cancelCall := context.WithCancel(t.Context())
		defer cancelCall()
		// Detached request context mirrors go-sdk streamableClientConn.Close() DELETE.
		detachedCtx, stopDetached := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopDetached()

		entered := make(chan struct{})
		rt := bearerTransport{
			token: testTokenA,
			ctx:   callCtx,
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(entered)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		}
		req, err := http.NewRequestWithContext(detachedCtx, http.MethodDelete, "http://controller.fixture.test/mcp", nil)
		require.NoError(t, err)

		done := make(chan struct{})
		var rtErr error
		start := time.Now()
		go func() {
			defer close(done)
			resp, err := rt.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			rtErr = err
		}()
		t.Cleanup(func() {
			cancelCall()
			stopDetached()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		})

		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("base RoundTrip did not start")
		}
		cancelCall()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("RoundTrip did not abort promptly on mid-flight parent cancel")
		}
		require.ErrorIs(t, rtErr, context.Canceled)
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("mid-flight parent deadline aborts detached request with DeadlineExceeded", func(t *testing.T) {
		callCtx, cancelCall := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancelCall()
		detachedCtx, stopDetached := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopDetached()

		rt := bearerTransport{
			token: testTokenA,
			ctx:   callCtx,
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		}
		req, err := http.NewRequestWithContext(detachedCtx, http.MethodDelete, "http://controller.fixture.test/mcp", nil)
		require.NoError(t, err)
		start := time.Now()
		resp, err := rt.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("normal completion keeps body readable and closes underlying body once", func(t *testing.T) {
		callCtx, cancelCall := context.WithCancel(t.Context())
		defer cancelCall()
		detachedCtx, stopDetached := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopDetached()

		var seenCtx context.Context
		respBody := &countingCloser{Reader: bytes.NewReader([]byte(`{"ok":true}`))}
		rt := bearerTransport{
			token: testTokenA,
			ctx:   callCtx,
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				seenCtx = r.Context()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       respBody,
				}, nil
			}),
		}
		req, err := http.NewRequestWithContext(detachedCtx, http.MethodPost, "http://controller.fixture.test/mcp", nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.NotNil(t, seenCtx)
		require.NoError(t, seenCtx.Err(), "linked context must stay alive until body closes")

		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"ok":true}`, string(data))
		require.NoError(t, resp.Body.Close())
		require.NoError(t, resp.Body.Close(), "second Close must be idempotent")
		assert.Equal(t, int32(1), respBody.closes.Load(), "underlying body must be closed once")
		require.ErrorIs(t, seenCtx.Err(), context.Canceled, "closing body must release linked context")
		assert.NoError(t, callCtx.Err(), "releasing linkage must not cancel caller context")
	})

	t.Run("close error is preserved across repeated Close without re-closing body", func(t *testing.T) {
		callCtx, cancelCall := context.WithCancel(t.Context())
		defer cancelCall()
		detachedCtx, stopDetached := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopDetached()

		errClose := errors.New("underlying close failed")
		var seenCtx context.Context
		respBody := &countingCloser{Reader: bytes.NewReader([]byte(`{}`)), closeErr: errClose}
		rt := bearerTransport{
			token: testTokenA,
			ctx:   callCtx,
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				seenCtx = r.Context()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       respBody,
				}, nil
			}),
		}
		req, err := http.NewRequestWithContext(detachedCtx, http.MethodPost, "http://controller.fixture.test/mcp", nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.ErrorIs(t, resp.Body.Close(), errClose)
		require.ErrorIs(t, resp.Body.Close(), errClose)
		assert.Equal(t, int32(1), respBody.closes.Load())
		assert.ErrorIs(t, seenCtx.Err(), context.Canceled)
	})
}

func TestMCPAuthAndBodyReadContextErrors(t *testing.T) {
	t.Run("context-aware TokenReview maps request timeout and cancel to 504 and 502 while preserving 503", func(t *testing.T) {
		review := func(ctx context.Context, token, audience string) (Identity, error) {
			if ctx.Err() != nil {
				return Identity{}, errors.New("credential verification unavailable")
			}
			return fixtureReview(ctx, token, audience)
		}
		edge := fixtureFilter(t, review, func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected controller request")
		})

		for _, tc := range []struct {
			name     string
			token    string
			makeCtx  func(context.Context) (context.Context, context.CancelFunc)
			wantCode int
			wantBody string
		}{
			{
				name:  "expired during auth",
				token: testTokenA,
				makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(parent, time.Now().Add(-time.Second))
				},
				wantCode: http.StatusGatewayTimeout,
				wantBody: "Gateway Timeout\n",
			},
			{
				name:  "canceled during auth",
				token: testTokenA,
				makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(parent)
					cancel()
					return ctx, cancel
				},
				wantCode: http.StatusBadGateway,
				wantBody: "Bad Gateway\n",
			},
			{
				name:     "independent reviewer unavailability stays 503",
				token:    "unavailable",
				makeCtx:  context.WithCancel,
				wantCode: http.StatusServiceUnavailable,
				wantBody: "Service Unavailable\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := tc.makeCtx(t.Context())
				defer cancel()
				r := mcpToolCallRequest(t, "2026-07-28", tc.token, "list_agents", map[string]any{}).WithContext(ctx)
				w := httptest.NewRecorder()
				edge.ServeHTTP(w, r)
				assert.Equal(t, tc.wantCode, w.Code)
				assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
				assert.Equal(t, tc.wantBody, w.Body.String())
			})
		}
	})

	t.Run("body read errors map request timeout and cancel to 504 and 502 while preserving 400", func(t *testing.T) {
		edge := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected controller request")
		})

		for _, tc := range []struct {
			name     string
			makeReq  func(context.Context) (*http.Request, context.CancelFunc)
			wantCode int
			wantBody string
		}{
			{
				name: "expired during body read",
				makeReq: func(parent context.Context) (*http.Request, context.CancelFunc) {
					ctx, cancel := context.WithDeadline(parent, time.Now().Add(-time.Second))
					r := fixtureRequest(http.MethodPost, "/mcp", testTokenA, "").WithContext(ctx)
					r.Body = io.NopCloser(deadlineReader{ctx: ctx})
					r.ContentLength = -1
					return r, cancel
				},
				wantCode: http.StatusGatewayTimeout,
				wantBody: "Gateway Timeout\n",
			},
			{
				name: "canceled during body read",
				makeReq: func(parent context.Context) (*http.Request, context.CancelFunc) {
					ctx, cancel := context.WithCancel(parent)
					cancel()
					r := fixtureRequest(http.MethodPost, "/mcp", testTokenA, "").WithContext(ctx)
					r.Body = io.NopCloser(deadlineReader{ctx: ctx})
					r.ContentLength = -1
					return r, cancel
				},
				wantCode: http.StatusBadGateway,
				wantBody: "Bad Gateway\n",
			},
			{
				name: "genuine I/O error with live context stays 400",
				makeReq: func(parent context.Context) (*http.Request, context.CancelFunc) {
					ctx, cancel := context.WithCancel(parent)
					r := fixtureRequest(http.MethodPost, "/mcp", testTokenA, "").WithContext(ctx)
					r.Body = io.NopCloser(errReader{err: errors.New("broken pipe")})
					r.ContentLength = -1
					return r, cancel
				},
				wantCode: http.StatusBadRequest,
				wantBody: "Bad Request\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, cancel := tc.makeReq(t.Context())
				defer cancel()
				w := httptest.NewRecorder()
				edge.ServeHTTP(w, r)
				assert.Equal(t, tc.wantCode, w.Code)
				assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
				assert.Equal(t, tc.wantBody, w.Body.String())
			})
		}
	})
}

func TestMCPIdentityPropagationAndFailClosed(t *testing.T) {
	t.Run("verified identity reaches MCP tool handlers on current and legacy protocols", func(t *testing.T) {
		for _, version := range []string{"2026-07-28", "2025-06-18"} {
			t.Run(version, func(t *testing.T) {
				var (
					mu    sync.Mutex
					gotID Identity
					gotOK bool
				)
				h, ok := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
					t.Error("unexpected controller request")
				}).(*filter)
				require.True(t, ok)

				probeServer := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1.0"}, &mcp.ServerOptions{
					Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
				})
				mcp.AddTool(probeServer, &mcp.Tool{Name: "list_agents"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ agentListInput) (*mcp.CallToolResult, *agentListOutput, error) {
					callCtx, cancel := deriveCallContext(ctx)
					defer cancel()
					id, idOK := callerIdentity(callCtx)
					mu.Lock()
					gotID, gotOK = id, idOK
					mu.Unlock()
					return nil, &agentListOutput{Agents: []listedAgent{{Namespace: agentNamespace, Name: "review"}}}, nil
				})
				h.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return probeServer }, &mcp.StreamableHTTPOptions{
					Stateless:                    true,
					JSONResponse:                 true,
					PropagateRequestCancellation: true,
				})

				for _, caller := range []struct {
					token   string
					subject string
				}{
					{testTokenA, testSubject},
					{testTokenB, testOther},
				} {
					t.Run(caller.token, func(t *testing.T) {
						w := httptest.NewRecorder()
						h.ServeHTTP(w, mcpToolCallRequest(t, version, caller.token, "list_agents", map[string]any{}))
						require.Equal(t, http.StatusOK, w.Code)
						mu.Lock()
						id, ok := gotID, gotOK
						mu.Unlock()
						require.True(t, ok)
						assert.True(t, id.Authenticated)
						assert.Equal(t, caller.subject, id.User.Username)
						assert.Equal(t, caller.token+"-uid", id.User.UID)
						assert.Equal(t, []string{Audience}, id.Audiences)
					})
				}
			})
		}
	})

	t.Run("direct tool calls fail closed without verified identity or with canceled reqCtx", func(t *testing.T) {
		var calls atomic.Int32
		h, ok := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
			calls.Add(1)
		}).(*filter)
		require.True(t, ok)

		validID := Identity{Authenticated: true, Audiences: []string{Audience}}
		validID.User.Username = testSubject
		validID.User.UID = testTokenA + "-uid"

		unauthID := validID
		unauthID.Authenticated = false
		canceledReq, stop := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, validID))
		stop()

		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{"missing identity", context.WithValue(t.Context(), bearerKey{}, testTokenA)},
			{"unauthenticated identity", context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, unauthID)},
			{"canceled reqCtx via notDone", testNotDoneContext{ctx: context.WithValue(canceledReq, requestContextKey{}, canceledReq)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := h.listAgents(tc.ctx, nil, agentListInput{})
				require.ErrorIs(t, err, errBackend)

				_, _, err = h.controllerTool(tc.ctx, "invoke_agent", invokeInput{
					Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hello",
				}, "")
				assert.ErrorIs(t, err, errBackend)
			})
		}
		assert.Zero(t, calls.Load())
	})
}

func TestMCPPreExpiredAndCanceledContext(t *testing.T) {
	for _, proto := range []struct {
		name    string
		version string
	}{
		{"2026-07-28", "2026-07-28"},
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"header-absent", ""},
	} {
		for _, tool := range []struct {
			name string
			args map[string]any
		}{
			{"list_agents", map[string]any{}},
			{"invoke_agent", map[string]any{"agent": map[string]any{"namespace": agentNamespace, "name": "review"}, "message": "hello"}},
		} {
			for _, kind := range []struct {
				name     string
				makeCtx  func(context.Context) (context.Context, context.CancelFunc)
				wantCode int
				wantBody string
			}{
				{
					name: "pre-expired",
					makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
						return context.WithDeadline(parent, time.Now().Add(-time.Second))
					},
					wantCode: http.StatusGatewayTimeout,
					wantBody: "Gateway Timeout\n",
				},
				{
					name: "pre-canceled",
					makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
						ctx, cancel := context.WithCancel(parent)
						cancel()
						return ctx, cancel
					},
					wantCode: http.StatusBadGateway,
					wantBody: "Bad Gateway\n",
				},
			} {
				t.Run(proto.name+"/"+tool.name+"/"+kind.name, func(t *testing.T) {
					var calls atomic.Int32
					edge := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
						calls.Add(1)
					})
					ctx, cancel := kind.makeCtx(t.Context())
					defer cancel()
					r := mcpToolCallRequest(t, proto.version, testTokenA, tool.name, tool.args).WithContext(ctx)
					w := httptest.NewRecorder()
					edge.ServeHTTP(w, r)
					assert.Equal(t, kind.wantCode, w.Code)
					assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
					assert.Equal(t, kind.wantBody, w.Body.String())
					assert.Zero(t, calls.Load())
				})
			}
		}
	}
}

func TestMCPInFlightContextPropagation(t *testing.T) {
	type upstreamHooks struct {
		blockConnect  bool
		blockGetSess  bool
		blockTool     string
		legacyUp      bool
		afterInit     func()
		afterGetSess  func()
		entered       chan struct{}
		aborted       chan struct{}
		mu            sync.Mutex
		tools         []string
		cancelNotifys atomic.Int32
	}

	makeUpstream := func(t *testing.T, hooks *upstreamHooks) *http.Client {
		t.Helper()
		calls := make(chan toolCall, 16)
		inner := testUpstreamMCP(t, calls)
		var enteredOnce, abortedOnce sync.Once
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))

			var env struct {
				Method string `json:"method"`
				Params struct {
					Name string `json:"name"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &env)

			if hooks.legacyUp && env.Method == "server/discover" {
				http.NotFound(w, r)
				return
			}
			if env.Method == "notifications/cancelled" {
				hooks.cancelNotifys.Add(1)
				// Stall if a cancelled notification ever escaped bearerTransport.
				select {
				case <-time.After(5 * time.Second):
				case <-r.Context().Done():
				}
				return
			}
			if hooks.blockConnect && (env.Method == "server/discover" || env.Method == "initialize") {
				enteredOnce.Do(func() { close(hooks.entered) })
				<-r.Context().Done()
				abortedOnce.Do(func() { close(hooks.aborted) })
				return
			}
			if env.Method == "tools/call" {
				hooks.mu.Lock()
				hooks.tools = append(hooks.tools, env.Params.Name)
				hooks.mu.Unlock()
				if hooks.blockGetSess && env.Params.Name == "get_session" {
					enteredOnce.Do(func() { close(hooks.entered) })
					<-r.Context().Done()
					abortedOnce.Do(func() { close(hooks.aborted) })
					return
				}
				if hooks.blockTool != "" && env.Params.Name == hooks.blockTool {
					enteredOnce.Do(func() { close(hooks.entered) })
					<-r.Context().Done()
					abortedOnce.Do(func() { close(hooks.aborted) })
					return
				}
			}
			inner.ServeHTTP(w, r)
			if env.Method == "notifications/initialized" && hooks.afterInit != nil {
				hooks.afterInit()
			}
			if env.Method == "tools/call" && env.Params.Name == "get_session" && hooks.afterGetSess != nil {
				hooks.afterGetSess()
			}
		})
		return contextAwareClient(handler)
	}

	reviewArgs := map[string]any{"agent": map[string]any{"namespace": agentNamespace, "name": "review"}, "message": "review this patch"}
	continueArgs := map[string]any{"session_id": "session-a", "message": "review this patch"}
	getTaskArgs := map[string]any{"session_id": "session-a", "task_id": "task-1"}

	type cancelMode struct {
		name     string
		deadline bool
		wantCode int
		wantBody string
	}
	fullModes := []cancelMode{
		{"deadline", true, http.StatusGatewayTimeout, "Gateway Timeout\n"},
		{"cancel", false, http.StatusBadGateway, "Bad Gateway\n"},
	}
	cancelOnlyModes := []cancelMode{
		{"cancel", false, http.StatusBadGateway, "Bad Gateway\n"},
	}

	for _, proto := range []struct {
		name      string
		version   string
		modes     []cancelMode
		preChecks bool
	}{
		{"2026-07-28", "2026-07-28", fullModes, true},
		{"2025-06-18", "2025-06-18", fullModes, true},
		{"2025-03-26", "2025-03-26", cancelOnlyModes, false},
		{"header-absent", "", cancelOnlyModes, false},
	} {
		t.Run(proto.name, func(t *testing.T) {
			t.Parallel()
			version := proto.version
			for _, mode := range proto.modes {
				t.Run("connectMCP/"+mode.name, func(t *testing.T) {
					t.Parallel()
					hooks := &upstreamHooks{
						blockConnect: true,
						entered:      make(chan struct{}),
						aborted:      make(chan struct{}),
					}
					edge, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", makeUpstream(t, hooks))
					require.NoError(t, err)

					var ctx context.Context
					var cancel context.CancelFunc
					if mode.deadline {
						// Expires only once the stage is reached, so a slow machine cannot end it earlier.
						ctx, cancel = newLateDeadlineContext(t)
					} else {
						ctx, cancel = context.WithCancel(t.Context())
					}
					defer cancel()

					req := mcpToolCallRequest(t, version, testTokenA, "invoke_agent", continueArgs).WithContext(ctx)
					w := httptest.NewRecorder()
					done := make(chan struct{})
					start := time.Now()
					go func() {
						defer close(done)
						edge.ServeHTTP(w, req)
					}()
					t.Cleanup(func() {
						cancel()
						select {
						case <-done:
						case <-time.After(3 * time.Second):
						}
					})
					select {
					case <-hooks.entered:
					case <-time.After(3 * time.Second):
						t.Fatal("upstream connect did not start")
					}
					cancel()
					select {
					case <-hooks.aborted:
					case <-time.After(3 * time.Second):
						t.Fatal("upstream connect context did not cancel")
					}
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("ServeHTTP did not return promptly after connect cancellation")
					}
					assert.Less(t, time.Since(start), 3*time.Second)
					assert.Equal(t, mode.wantCode, w.Code)
					assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
					assert.Equal(t, mode.wantBody, w.Body.String())
					hooks.mu.Lock()
					assert.Empty(t, hooks.tools, "no get_session or invoke_agent may run after connect fails")
					hooks.mu.Unlock()
					assert.Zero(t, hooks.cancelNotifys.Load())
				})

				t.Run("checkSession/"+mode.name, func(t *testing.T) {
					t.Parallel()
					hooks := &upstreamHooks{
						blockGetSess: true,
						entered:      make(chan struct{}),
						aborted:      make(chan struct{}),
					}
					edge, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", makeUpstream(t, hooks))
					require.NoError(t, err)

					var ctx context.Context
					var cancel context.CancelFunc
					if mode.deadline {
						// Expires only once the stage is reached, so a slow machine cannot end it earlier.
						ctx, cancel = newLateDeadlineContext(t)
					} else {
						ctx, cancel = context.WithCancel(t.Context())
					}
					defer cancel()

					req := mcpToolCallRequest(t, version, testTokenA, "invoke_agent", continueArgs).WithContext(ctx)
					w := httptest.NewRecorder()
					done := make(chan struct{})
					start := time.Now()
					go func() {
						defer close(done)
						edge.ServeHTTP(w, req)
					}()
					t.Cleanup(func() {
						cancel()
						select {
						case <-done:
						case <-time.After(3 * time.Second):
						}
					})
					select {
					case <-hooks.entered:
					case <-time.After(3 * time.Second):
						t.Fatal("upstream get_session did not start")
					}
					cancel()
					select {
					case <-hooks.aborted:
					case <-time.After(3 * time.Second):
						t.Fatal("upstream get_session context did not cancel")
					}
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("ServeHTTP did not return promptly after checkSession cancellation")
					}
					assert.Less(t, time.Since(start), 3*time.Second)
					assert.Equal(t, mode.wantCode, w.Code)
					assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
					assert.Equal(t, mode.wantBody, w.Body.String())
					hooks.mu.Lock()
					assert.Equal(t, []string{"get_session"}, hooks.tools, "invoke_agent must not dispatch after checkSession cancels")
					hooks.mu.Unlock()
					assert.Zero(t, hooks.cancelNotifys.Load())
				})

				for _, tc := range []struct {
					name      string
					tool      string
					args      map[string]any
					wantTools []string
				}{
					{"invoke_agent", "invoke_agent", reviewArgs, []string{"invoke_agent"}},
					{"get_task", "get_task", getTaskArgs, []string{"get_session", "get_task"}},
				} {
					t.Run("CallTool/"+tc.name+"/"+mode.name, func(t *testing.T) {
						t.Parallel()
						hooks := &upstreamHooks{
							blockTool: tc.tool,
							entered:   make(chan struct{}),
							aborted:   make(chan struct{}),
						}
						edge, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", makeUpstream(t, hooks))
						require.NoError(t, err)

						var ctx context.Context
						var cancel context.CancelFunc
						if mode.deadline {
							// Expires only once the stage is reached, so a slow machine cannot end it earlier.
							ctx, cancel = newLateDeadlineContext(t)
						} else {
							ctx, cancel = context.WithCancel(t.Context())
						}
						defer cancel()

						req := mcpToolCallRequest(t, version, testTokenA, tc.tool, tc.args).WithContext(ctx)
						w := httptest.NewRecorder()
						done := make(chan struct{})
						start := time.Now()
						go func() {
							defer close(done)
							edge.ServeHTTP(w, req)
						}()
						t.Cleanup(func() {
							cancel()
							select {
							case <-done:
							case <-time.After(3 * time.Second):
							}
						})
						select {
						case <-hooks.entered:
						case <-time.After(3 * time.Second):
							t.Fatalf("upstream %s did not start", tc.tool)
						}
						cancel()
						select {
						case <-hooks.aborted:
						case <-time.After(3 * time.Second):
							t.Fatalf("upstream %s context did not cancel", tc.tool)
						}
						select {
						case <-done:
						case <-time.After(3 * time.Second):
							t.Fatalf("ServeHTTP did not return promptly after %s cancellation", tc.tool)
						}
						assert.Less(t, time.Since(start), 3*time.Second, "must not stall for 5s on notifications/cancelled")
						assert.Equal(t, mode.wantCode, w.Code)
						assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
						assert.Equal(t, mode.wantBody, w.Body.String())
						hooks.mu.Lock()
						assert.Equal(t, tc.wantTools, hooks.tools)
						hooks.mu.Unlock()
						assert.Zero(t, hooks.cancelNotifys.Load())
					})
				}
			}

			if !proto.preChecks {
				return
			}

			t.Run("cancel right as checkSession returns prevents invoke_agent dispatch", func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				hooks := &upstreamHooks{
					afterGetSess: cancel,
				}
				edge, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", makeUpstream(t, hooks))
				require.NoError(t, err)

				w := httptest.NewRecorder()
				edge.ServeHTTP(w, mcpToolCallRequest(t, version, testTokenA, "invoke_agent", continueArgs).WithContext(ctx))
				assert.Equal(t, http.StatusBadGateway, w.Code)
				assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
				assert.Equal(t, "Bad Gateway\n", w.Body.String())
				hooks.mu.Lock()
				assert.Equal(t, []string{"get_session"}, hooks.tools, "pre-dispatch guard must block invoke_agent")
				hooks.mu.Unlock()
			})

			for _, tc := range []struct {
				name string
				args map[string]any
			}{
				{"fresh invoke_agent", reviewArgs},
				{"continuation invoke_agent", continueArgs},
			} {
				t.Run("cancel right after connectMCP prevents dispatch/"+tc.name, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					hooks := &upstreamHooks{
						legacyUp:  true,
						afterInit: cancel,
					}
					edge, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", makeUpstream(t, hooks))
					require.NoError(t, err)

					w := httptest.NewRecorder()
					edge.ServeHTTP(w, mcpToolCallRequest(t, version, testTokenA, "invoke_agent", tc.args).WithContext(ctx))
					assert.Equal(t, http.StatusBadGateway, w.Code)
					assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
					assert.Equal(t, "Bad Gateway\n", w.Body.String())
					hooks.mu.Lock()
					assert.Empty(t, hooks.tools, "pre-dispatch guard must block get_session and invoke_agent")
					hooks.mu.Unlock()
				})
			}
		})
	}
}

func TestMCPHealthyDeadlineBothVersions(t *testing.T) {
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	for _, tc := range []struct {
		name      string
		requested string
	}{
		{"2026-07-28", ""},
		{"2025-06-18", "2025-06-18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan toolCall, 16)
			upstream := testUpstreamMCP(t, calls)
			edge := fixtureFilter(t, fixtureReview, upstream.ServeHTTP)
			session := connectFixtureVersion(t, edge, testTokenA, tc.requested)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			for _, call := range []struct {
				tool  string
				args  map[string]any
				calls []toolCall
			}{
				{"list_agents", nil, nil},
				{"invoke_agent", map[string]any{"agent": review, "message": "review this patch"}, []toolCall{{testTokenA, "invoke_agent"}}},
				{"get_task", map[string]any{"session_id": "session-a", "task_id": "task-1"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "get_task"}}},
				{"list_tasks", map[string]any{"session_id": "session-a"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "list_tasks"}}},
				{"list_sessions", map[string]any{"agent": review}, []toolCall{{testTokenA, "list_sessions"}}},
			} {
				t.Run(call.tool, func(t *testing.T) {
					result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.args})
					require.NoError(t, err)
					require.NotNil(t, result)
					assert.False(t, result.IsError)
					assert.NotNil(t, result.StructuredContent)
					checkToolCalls(t, calls, call.calls)
				})
			}

			t.Run("find_invocation", func(t *testing.T) {
				fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
				ctrl := newFindTestController(t)
				findEdge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				findSession := connectFixtureVersion(t, findEdge, testTokenA, tc.requested)

				prepRes, err := findSession.CallTool(ctx, &mcp.CallToolParams{
					Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "deadline check"},
				})
				require.NoError(t, err)
				require.False(t, prepRes.IsError)
				prep := decodeStructured[prepareInvokeOutput](t, prepRes)

				ctrl.addSession(findTestSession{
					id: "sess-healthy-1", ownerToken: testTokenA, agent: "kagent/review",
					state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
				})
				ctrl.addTask(findTestTask{
					sessionID: "sess-healthy-1", taskID: "task-healthy-1", state: "TASK_STATE_WORKING",
					items: []map[string]any{findUserItem(0, prep.MessageID, "task-healthy-1", "sess-healthy-1", "deadline check")},
				})

				result, err := findSession.CallTool(ctx, &mcp.CallToolParams{
					Name: "find_invocation",
					Arguments: map[string]any{
						"message_id":                     prep.MessageID,
						"agent":                          review,
						"expected_principal_fingerprint": prep.PrincipalFingerprint,
						"expected_content_sha256":        prep.ContentSHA256,
					},
				})
				require.NoError(t, err)
				require.NotNil(t, result)
				require.False(t, result.IsError, "%+v", result)
				got := decodeStructured[asyncTaskResult](t, result)
				assert.Equal(t, asyncTaskResult{
					Kind:      "task",
					SessionID: "sess-healthy-1",
					ContextID: "sess-healthy-1",
					TaskID:    "task-healthy-1",
					MessageID: prep.MessageID,
					State:     "TASK_STATE_WORKING",
				}, got)
			})
		})
	}
}

func TestMCPReservesDDMMessageIDNamespace(t *testing.T) {
	calls := make(chan toolCall, 32)
	upstream := testUpstreamMCP(t, calls)
	var upstreamRequests atomic.Int32
	edge := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		upstream.ServeHTTP(w, r)
	})
	session := connectFixture(t, edge, testTokenA)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}

	t.Run("rejects reserved ddm- message_id on fresh and continuation invoke_agent", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"fresh ddm-1", map[string]any{"agent": review, "message": "review this patch", "message_id": "ddm-1"}},
			{"fresh bare prefix", map[string]any{"agent": review, "message": "review this patch", "message_id": "ddm-"}},
			{"fresh ddm-abc_123", map[string]any{"agent": review, "message": "review this patch", "message_id": "ddm-abc_123"}},
			{"continuation with session_id", map[string]any{"session_id": "session-a", "message": "review this patch", "message_id": "ddm-follow"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: tc.args})
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.True(t, result.IsError)
				assert.Equal(t, "invalid_argument", result.Meta[kagentErrorCode])
				checkToolCalls(t, calls, nil)
				assert.Zero(t, upstreamRequests.Load(), "reserved ddm- message_id must send 0 HTTP requests to controller")
			})
		}
	})

	t.Run("allows non-reserved message_id and ddm- session_id and task_id", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			tool  string
			args  map[string]any
			calls []toolCall
		}{
			{"empty message_id", "invoke_agent", map[string]any{"agent": review, "message": "review this patch"}, []toolCall{{testTokenA, "invoke_agent"}}},
			{"message_id ddm", "invoke_agent", map[string]any{"agent": review, "message": "review this patch", "message_id": "ddm"}, []toolCall{{testTokenA, "invoke_agent"}}},
			{"message_id xddm-1", "invoke_agent", map[string]any{"agent": review, "message": "review this patch", "message_id": "xddm-1"}, []toolCall{{testTokenA, "invoke_agent"}}},
			{"message_id msg-ddm-1", "invoke_agent", map[string]any{"agent": review, "message": "review this patch", "message_id": "msg-ddm-1"}, []toolCall{{testTokenA, "invoke_agent"}}},
			{"message_id DDM-1", "invoke_agent", map[string]any{"agent": review, "message": "review this patch", "message_id": "DDM-1"}, []toolCall{{testTokenA, "invoke_agent"}}},
			{"get_task with ddm- session_id and task_id", "get_task", map[string]any{"session_id": "ddm-sess-1", "task_id": "ddm-task-1"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "get_task"}}},
			{"list_tasks with ddm- session_id", "list_tasks", map[string]any{"session_id": "ddm-sess-1"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "list_tasks"}}},
			{"continuation invoke_agent with ddm- session_id and valid message_id", "invoke_agent", map[string]any{"session_id": "ddm-sess-1", "message": "review this patch", "message_id": "msg-1"}, []toolCall{{testTokenA, "get_session"}, {testTokenA, "invoke_agent"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.False(t, result.IsError)
				assert.NotNil(t, result.StructuredContent)
				checkToolCalls(t, calls, tc.calls)
			})
		}
	})
}

func decodeStructured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	require.NotNil(t, res)
	require.NotNil(t, res.StructuredContent)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func makeTestIdentity(username, uid string) Identity {
	var id Identity
	id.Authenticated = true
	id.Audiences = []string{Audience}
	id.User.Username = username
	id.User.UID = uid
	return id
}

func TestAsyncMessageIDBindingAndClock(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 12, 0, 0, 500_000_000, time.UTC)
	origin := "https://reviews.example.test"
	idA := makeTestIdentity(testSubject, testTokenA+"-uid")
	review := agentRef{Namespace: agentNamespace, Name: "review"}
	sample := agentRef{Namespace: agentNamespace, Name: "sample"}
	msg := "review this patch"

	t.Run("currentTime falls back to UTC time.Now when now is nil", func(t *testing.T) {
		f := &filter{}
		before := time.Now().UTC().Add(-time.Second)
		got := f.currentTime()
		after := time.Now().UTC().Add(time.Second)
		assert.Equal(t, time.UTC, got.Location())
		assert.False(t, got.Before(before))
		assert.False(t, got.After(after))
	})

	t.Run("mintAsyncMessageID validates 10-digit epoch and produces unique nonces", func(t *testing.T) {
		id1, fp1, hash1, exp1, err := mintAsyncMessageID(baseTime, origin, idA, review, sessionScope(""), msg)
		require.NoError(t, err)
		id2, fp2, hash2, exp2, err := mintAsyncMessageID(baseTime, origin, idA, review, sessionScope(""), msg)
		require.NoError(t, err)

		assert.NotEqual(t, id1, id2)
		assert.Len(t, id1, 64)
		assert.True(t, resourceID.MatchString(id1))
		assert.Regexp(t, asyncMessageIDRegex, id1)
		assert.Len(t, fp1, 16)
		assert.Equal(t, fp1, fp2)
		assert.Len(t, hash1, 64)
		assert.Equal(t, hash1, hash2)
		assert.Equal(t, time.Unix(baseTime.Unix(), 0).UTC().Add(asyncMessageMaxAge), exp1)
		assert.Equal(t, exp1, exp2)

		_, _, _, _, err = mintAsyncMessageID(time.Unix(minAsyncEpoch-1, 0).UTC(), origin, idA, review, sessionScope(""), msg)
		require.ErrorIs(t, err, errBackend)
		_, _, _, _, err = mintAsyncMessageID(time.Unix(maxAsyncEpoch+1, 0).UTC(), origin, idA, review, sessionScope(""), msg)
		require.ErrorIs(t, err, errBackend)
	})

	t.Run("parseAsyncMessageID enforces regex, age and skew bounds", func(t *testing.T) {
		id, _, _, _, err := mintAsyncMessageID(baseTime, origin, idA, review, sessionScope(""), msg)
		require.NoError(t, err)
		issued := time.Unix(baseTime.Unix(), 0).UTC()

		_, _, _, ok := parseAsyncMessageID(id, issued)
		assert.True(t, ok)
		_, _, _, ok = parseAsyncMessageID(id, issued.Add(asyncMessageMaxAge))
		assert.True(t, ok, "exact 24h age must be accepted")
		_, _, _, ok = parseAsyncMessageID(id, issued.Add(asyncMessageMaxAge+time.Second))
		assert.False(t, ok, "age > 24h must be rejected")
		_, _, _, ok = parseAsyncMessageID(id, issued.Add(-asyncMessageMaxSkew))
		assert.True(t, ok, "exact 5m future skew must be accepted")
		_, _, _, ok = parseAsyncMessageID(id, issued.Add(-asyncMessageMaxSkew-time.Second))
		assert.False(t, ok, "future skew > 5m must be rejected")

		for _, bad := range []string{
			"",
			"msg-1",
			"ddm-",
			"ddm-1766059200-SHORT-0123456789abcdef",
			"ddm-1766059200-00112233445566778899AABBCCDDEEFF-0123456789abcdef",
			"ddm-1766059200-00112233445566778899aabbccddeeff-0123456789ABCDEF",
			"ddm-0999999999-00112233445566778899aabbccddeeff-0123456789abcdef",
		} {
			_, _, _, ok = parseAsyncMessageID(bad, issued)
			assert.False(t, ok, "expected %q to be rejected", bad)
		}
	})

	t.Run("validateAsyncMessageID catches every binding mutation", func(t *testing.T) {
		freshID, _, _, _, err := mintAsyncMessageID(baseTime, origin, idA, review, sessionScope(""), msg)
		require.NoError(t, err)
		contID, _, _, _, err := mintAsyncMessageID(baseTime, origin, idA, review, sessionScope("session-a"), msg)
		require.NoError(t, err)

		assert.True(t, validateAsyncMessageID(freshID, baseTime, origin, idA, review, sessionScope(""), msg))
		assert.True(t, validateAsyncMessageID(contID, baseTime, origin, idA, review, sessionScope("session-a"), msg))

		// Tampered bind16
		tampered := freshID[:len(freshID)-1]
		if freshID[len(freshID)-1] == '0' {
			tampered += "1"
		} else {
			tampered += "0"
		}
		assert.False(t, validateAsyncMessageID(tampered, baseTime, origin, idA, review, sessionScope(""), msg))

		// Whitespace drift in message
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, review, sessionScope(""), msg+" "))
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, review, sessionScope(""), msg+"\n"))
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, review, "", " "+msg))

		// Wrong agent or namespace
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, sample, sessionScope(""), msg))
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, agentRef{Namespace: "other", Name: "review"}, sessionScope(""), msg))

		// Scope mismatches
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, idA, review, sessionScope("session-a"), msg))
		assert.False(t, validateAsyncMessageID(contID, baseTime, origin, idA, review, sessionScope(""), msg))
		assert.False(t, validateAsyncMessageID(contID, baseTime, origin, idA, review, sessionScope("session-b"), msg))

		// Origin, username and UID mismatches
		assert.False(t, validateAsyncMessageID(freshID, baseTime, "https://other.example.test", idA, review, sessionScope(""), msg))
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, makeTestIdentity(testOther, testTokenA+"-uid"), review, sessionScope(""), msg))
		assert.False(t, validateAsyncMessageID(freshID, baseTime, origin, makeTestIdentity(testSubject, "recreated-uid"), review, sessionScope(""), msg))

		// Expired and future-skewed clocks
		assert.False(t, validateAsyncMessageID(freshID, baseTime.Add(asyncMessageMaxAge+time.Second), origin, idA, review, sessionScope(""), msg))
		assert.False(t, validateAsyncMessageID(freshID, baseTime.Add(-asyncMessageMaxSkew-2*time.Second), origin, idA, review, sessionScope(""), msg))
	})
}

type recordedA2ACall struct {
	path   string
	token  string
	method string
	rpcID  string
	params json.RawMessage
}

type asyncTestController struct {
	t             *testing.T
	mcpHandler    http.Handler
	mcpCalls      chan toolCall
	mu            sync.Mutex
	a2aCalls      []recordedA2ACall
	syncInvokeRaw []json.RawMessage
	totalRequests atomic.Int32
	sendCount     atomic.Int32
	onGetSession  func()
	onListTasks   func(w http.ResponseWriter, req rpcRequest, token string) bool
	onGetTask     func(w http.ResponseWriter, req rpcRequest, token string) bool
	onSendMessage func(w http.ResponseWriter, req rpcRequest, token, path string) bool
	onCancelTask  func(w http.ResponseWriter, req rpcRequest, token string) bool
	// stallSend, when set, holds SendMessage on the upstream request and sends no reply.
	stallSend func(r *http.Request)
}

func newAsyncTestController(t *testing.T) *asyncTestController {
	t.Helper()
	calls := make(chan toolCall, 64)
	c := &asyncTestController{
		t:          t,
		mcpHandler: testUpstreamMCP(t, calls),
		mcpCalls:   calls,
	}
	return c
}

func (c *asyncTestController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.totalRequests.Add(1)
	if r.URL.Path == "/mcp" {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var env struct {
			Method string `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &env)
		if env.Method == "tools/call" && env.Params.Name == "invoke_agent" {
			c.mu.Lock()
			c.syncInvokeRaw = append(c.syncInvokeRaw, append(json.RawMessage(nil), env.Params.Arguments...))
			c.mu.Unlock()
		}
		c.mcpHandler.ServeHTTP(w, r)
		if env.Method == "tools/call" && env.Params.Name == "get_session" && c.onGetSession != nil {
			c.onGetSession()
		}
		return
	}
	assert.True(c.t, strings.HasPrefix(r.URL.Path, agentPathPrefix), "unexpected path %q", r.URL.Path)
	assert.Equal(c.t, http.MethodPost, r.Method)
	assert.Equal(c.t, a2aVersion, r.Header.Get("A2A-Version"))
	token := callerToken(r.Header)
	assert.NotEmpty(c.t, token)

	var req rpcRequest
	if !assert.NoError(c.t, json.NewDecoder(r.Body).Decode(&req)) {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	var rpcID string
	assert.NoError(c.t, json.Unmarshal(req.ID, &rpcID))
	assert.True(c.t, strings.HasPrefix(rpcID, "drydock-rpc-"))

	c.mu.Lock()
	c.a2aCalls = append(c.a2aCalls, recordedA2ACall{
		path:   r.URL.Path,
		token:  token,
		method: req.Method,
		rpcID:  rpcID,
		params: append(json.RawMessage(nil), req.Params...),
	})
	c.mu.Unlock()

	switch req.Method {
	case "ListTasks":
		if c.onListTasks != nil && c.onListTasks(w, req, token) {
			return
		}
		var p listTasks
		_ = json.Unmarshal(req.Params, &p)
		if token == testTokenA && p.ContextID == "session-a" {
			writeResult(w, req.ID, map[string]any{"tasks": []taskRef{{ID: "task-a", ContextID: "session-a"}}})
			return
		}
		writeResult(w, req.ID, map[string]any{"tasks": []taskRef{}})
	case "GetTask":
		if c.onGetTask != nil && c.onGetTask(w, req, token) {
			return
		}
		var p getTask
		_ = json.Unmarshal(req.Params, &p)
		if token == testTokenA && p.ID == "task-a" {
			writeResult(w, req.ID, taskRef{ID: "task-a", ContextID: "session-a"})
			return
		}
		writeRPCError(w, req.ID, -32001, "Task not found")
	case "CancelTask":
		if c.onCancelTask != nil && c.onCancelTask(w, req, token) {
			return
		}
		http.Error(w, "unexpected A2A method", http.StatusNotImplemented)
	case "SendMessage":
		c.sendCount.Add(1)
		if c.stallSend != nil {
			c.stallSend(r)
			return
		}
		if c.onSendMessage != nil && c.onSendMessage(w, req, token, r.URL.Path) {
			return
		}
		var p sendMessage
		assert.NoError(c.t, json.Unmarshal(req.Params, &p))
		assert.NotNil(c.t, p.Config)
		if p.Config != nil {
			assert.True(c.t, p.Config.Immediate)
		}
		ctxID := p.Message.ContextID
		if ctxID == "" {
			ctxID = "session-async-1"
		}
		writeResult(w, req.ID, map[string]any{
			"task": map[string]any{
				"id":        "task-async-1",
				"contextId": ctxID,
				"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
			},
		})
	default:
		http.Error(w, "unexpected A2A method", http.StatusNotImplemented)
	}
}

func (c *asyncTestController) a2aMethods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.a2aCalls))
	for _, call := range c.a2aCalls {
		out = append(out, call.method)
	}
	return out
}

func (c *asyncTestController) reset() {
	c.mu.Lock()
	c.a2aCalls = nil
	c.syncInvokeRaw = nil
	c.mu.Unlock()
	c.totalRequests.Store(0)
	c.sendCount.Store(0)
	for {
		select {
		case <-c.mcpCalls:
		default:
			return
		}
	}
}

func newAsyncFilter(t *testing.T, review ReviewFunc, upstream http.Handler, now func() time.Time) *filter {
	t.Helper()
	h, err := New(fixtureConfig(), review, "http://controller.fixture.test", contextAwareClient(upstream))
	require.NoError(t, err)
	f, ok := h.(*filter)
	require.True(t, ok)
	if now != nil {
		f.now = now
	}
	return f
}

func TestMCPPrepareInvoke(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}

	t.Run("fresh prepare_invoke makes 0 upstream requests and returns bound receipt", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		session := connectFixture(t, edge, testTokenA)

		const msg = "review this patch  \n"
		res1, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
		})
		require.NoError(t, err)
		require.False(t, res1.IsError, "%+v", res1)
		out1 := decodeStructured[prepareInvokeOutput](t, res1)

		res2, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
		})
		require.NoError(t, err)
		require.False(t, res2.IsError, "%+v", res2)
		out2 := decodeStructured[prepareInvokeOutput](t, res2)

		assert.Zero(t, ctrl.totalRequests.Load(), "fresh prepare_invoke must send 0 upstream requests")
		assert.NotEqual(t, out1.MessageID, out2.MessageID, "repeat calls must mint unique nonces")
		assert.Regexp(t, asyncMessageIDRegex, out1.MessageID)
		assert.Equal(t, "https://reviews.example.test", out1.Origin)
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		assert.Equal(t, principalFingerprint("https://reviews.example.test", idA), out1.PrincipalFingerprint)
		assert.Equal(t, agentRef{Namespace: agentNamespace, Name: "review"}, out1.Agent)
		assert.Equal(t, "fresh", out1.SessionMode)
		assert.Empty(t, out1.SessionID)
		assert.Equal(t, contentSHA256(msg), out1.ContentSHA256)
		assert.Equal(t, fixedNow.Add(asyncMessageMaxAge).Format(time.RFC3339), out1.ExpiresAt)
		assert.True(t, validateAsyncMessageID(out1.MessageID, fixedNow, out1.Origin, idA, out1.Agent, sessionScope(""), msg))
	})

	t.Run("continuation prepare_invoke resolves canonical agent and denies foreign or unadmitted sessions", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)
		b := connectFixture(t, edge, testTokenB)

		res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		out := decodeStructured[prepareInvokeOutput](t, res)
		assert.Equal(t, "continue", out.SessionMode)
		assert.Equal(t, "session-a", out.SessionID)
		assert.Equal(t, agentRef{Namespace: agentNamespace, Name: "review"}, out.Agent)
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Empty(t, ctrl.a2aMethods())
		checkToolCalls(t, ctrl.mcpCalls, []toolCall{{testTokenA, "get_session"}})

		// Foreign session denied
		ctrl.reset()
		denied, err := b.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		assert.True(t, denied.IsError)
		assert.Equal(t, "not_found", denied.Meta[kagentErrorCode])
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Empty(t, ctrl.a2aMethods())
		checkToolCalls(t, ctrl.mcpCalls, []toolCall{{testTokenB, "get_session"}})

		// Unadmitted agent session denied
		ctrl.reset()
		unadmitted, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "outside", "message": "follow up"},
		})
		require.NoError(t, err)
		assert.True(t, unadmitted.IsError)
		assert.Equal(t, "permission_denied", unadmitted.Meta[kagentErrorCode])
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Empty(t, ctrl.a2aMethods())
		checkToolCalls(t, ctrl.mcpCalls, []toolCall{{testTokenA, "get_session"}})

		// Malformed session reply fails closed
		ctrl.reset()
		malformed, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "malformed", "message": "follow up"},
		})
		require.NoError(t, err)
		assert.True(t, malformed.IsError)
		assert.NotContains(t, malformed.Meta, kagentErrorCode)
		assert.Zero(t, ctrl.sendCount.Load())
		checkToolCalls(t, ctrl.mcpCalls, []toolCall{{testTokenA, "get_session"}})
	})

	t.Run("invalid inputs and unadmitted agents fail with 0 upstream requests", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		session := connectFixture(t, edge, testTokenA)

		for _, tc := range []struct {
			name string
			args map[string]any
			code string
		}{
			{"both agent and session_id", map[string]any{"agent": review, "session_id": "session-a", "message": "hi"}, "invalid_argument"},
			{"neither agent nor session_id", map[string]any{"message": "hi"}, "invalid_argument"},
			{"invalid session_id", map[string]any{"session_id": "bad/id", "message": "hi"}, "invalid_argument"},
			{"empty message", map[string]any{"agent": review, "message": ""}, "invalid_argument"},
			{"whitespace message", map[string]any{"agent": review, "message": " \t\n "}, "invalid_argument"},
			{"unadmitted agent", map[string]any{"agent": map[string]any{"namespace": agentNamespace, "name": "private"}, "message": "hi"}, "permission_denied"},
			{"wrong namespace", map[string]any{"agent": map[string]any{"namespace": "other", "name": "review"}, "message": "hi"}, "permission_denied"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl.reset()
				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare_invoke", Arguments: tc.args})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, tc.code, res.Meta[kagentErrorCode])
				assert.Zero(t, ctrl.totalRequests.Load())
			})
		}

		// Oversize message rejected via direct handler call (above maxText)
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		directCtx := context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, idA)
		res, out, err := edge.prepareInvoke(directCtx, nil, prepareInvokeInput{
			Agent:   &agentRef{Namespace: agentNamespace, Name: "review"},
			Message: strings.Repeat("a", maxText+1),
		})
		require.NoError(t, err)
		assert.Nil(t, out)
		require.NotNil(t, res)
		assert.True(t, res.IsError)
		assert.Equal(t, "invalid_argument", res.Meta[kagentErrorCode])
		assert.Zero(t, ctrl.totalRequests.Load())
	})

	t.Run("missing identity, canceled context and bad clock fail closed", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })

		// Missing identity
		_, _, err := edge.prepareInvoke(context.WithValue(t.Context(), bearerKey{}, testTokenA), nil, prepareInvokeInput{
			Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hello",
		})
		require.ErrorIs(t, err, errBackend)

		// Pre-canceled and pre-expired HTTP contexts
		canceledCtx, cancelNow := context.WithCancel(t.Context())
		cancelNow()
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "prepare_invoke", map[string]any{"agent": review, "message": "hello"}).WithContext(canceledCtx))
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))

		expiredCtx, stopExp := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer stopExp()
		w = httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "prepare_invoke", map[string]any{"agent": review, "message": "hello"}).WithContext(expiredCtx))
		assert.Equal(t, http.StatusGatewayTimeout, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		assert.Zero(t, ctrl.totalRequests.Load())

		// Canceled right as get_session returns
		inFlightCtx, cancelInFlight := context.WithCancel(t.Context())
		defer cancelInFlight()
		ctrl.onGetSession = cancelInFlight
		w = httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "prepare_invoke", map[string]any{"session_id": "session-a", "message": "hello"}).WithContext(inFlightCtx))
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		ctrl.onGetSession = nil

		// Out-of-range clock fails closed
		badClockEdge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return time.Unix(100, 0).UTC() })
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		directCtx := context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, idA)
		_, _, err = badClockEdge.prepareInvoke(directCtx, nil, prepareInvokeInput{
			Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hello",
		})
		require.ErrorIs(t, err, errBackend)
	})
}

func TestMCPAsyncInvokeAgent(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	sample := map[string]any{"namespace": agentNamespace, "name": "sample"}

	t.Run("fresh async invoke_agent succeeds across non-error task states", func(t *testing.T) {
		for _, state := range []string{
			"TASK_STATE_SUBMITTED",
			"TASK_STATE_WORKING",
			"TASK_STATE_COMPLETED",
			"TASK_STATE_INPUT_REQUIRED",
			"TASK_STATE_CANCELED",
			"TASK_STATE_UNSPECIFIED",
		} {
			t.Run(state, func(t *testing.T) {
				ctrl := newAsyncTestController(t)
				ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
					writeResult(w, req.ID, map[string]any{
						"task": map[string]any{
							"id":        "task-fresh-1",
							"contextId": "session-fresh-1",
							"status":    map[string]any{"state": state},
						},
					})
					return true
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				session := connectFixture(t, edge, testTokenA)

				prepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "review this patch"},
				})
				require.NoError(t, err)
				require.False(t, prepRes.IsError)
				prep := decodeStructured[prepareInvokeOutput](t, prepRes)
				assert.Zero(t, ctrl.totalRequests.Load())

				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "invoke_agent",
					Arguments: map[string]any{
						"agent":              review,
						"message":            "review this patch",
						"message_id":         prep.MessageID,
						"return_immediately": true,
					},
				})
				require.NoError(t, err)
				require.False(t, res.IsError, "%+v", res)
				got := decodeStructured[asyncTaskResult](t, res)
				assert.Equal(t, asyncTaskResult{
					Kind:      "task",
					SessionID: "session-fresh-1",
					ContextID: "session-fresh-1",
					TaskID:    "task-fresh-1",
					MessageID: prep.MessageID,
					State:     state,
				}, got)
				assert.Equal(t, int32(1), ctrl.sendCount.Load())
				assert.Equal(t, []string{"SendMessage"}, ctrl.a2aMethods())
				ctrl.mu.Lock()
				require.Len(t, ctrl.a2aCalls, 1)
				sentCall := ctrl.a2aCalls[0]
				ctrl.mu.Unlock()
				assert.Equal(t, "/agents/kagent/review", sentCall.path)
				var sentParams sendMessage
				require.NoError(t, json.Unmarshal(sentCall.params, &sentParams))
				assert.Equal(t, prep.MessageID, sentParams.Message.ID)
				assert.Equal(t, "ROLE_USER", sentParams.Message.Role)
				assert.Empty(t, sentParams.Message.ContextID)
				assert.Equal(t, []textPart{{Text: "review this patch"}}, sentParams.Message.Parts)
				require.NotNil(t, sentParams.Config)
				assert.True(t, sentParams.Config.Immediate)
				checkToolCalls(t, ctrl.mcpCalls, nil)
			})
		}
	})

	t.Run("continuation async invoke_agent verifies session, binding and authorizeSend", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
			writeResult(w, req.ID, map[string]any{
				"task": map[string]any{
					"id":        "task-cont-2",
					"contextId": "session-a",
					"status":    map[string]any{"state": "TASK_STATE_WORKING"},
				},
			})
			return true
		}
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		session := connectFixture(t, edge, testTokenA)

		prepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		require.False(t, prepRes.IsError)
		prep := decodeStructured[prepareInvokeOutput](t, prepRes)
		ctrl.reset()

		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-a",
				"message":            "follow up",
				"message_id":         prep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		got := decodeStructured[asyncTaskResult](t, res)
		assert.Equal(t, asyncTaskResult{
			Kind:      "task",
			SessionID: "session-a",
			ContextID: "session-a",
			TaskID:    "task-cont-2",
			MessageID: prep.MessageID,
			State:     "TASK_STATE_WORKING",
		}, got)
		assert.Equal(t, []string{"ListTasks", "GetTask", "SendMessage"}, ctrl.a2aMethods())
		ctrl.mu.Lock()
		require.Len(t, ctrl.a2aCalls, 3)
		sentCall := ctrl.a2aCalls[2]
		ctrl.mu.Unlock()
		assert.Equal(t, "/agents/kagent/review", sentCall.path)
		var sentParams sendMessage
		require.NoError(t, json.Unmarshal(sentCall.params, &sentParams))
		assert.Equal(t, "session-a", sentParams.Message.ContextID)
		assert.Equal(t, prep.MessageID, sentParams.Message.ID)
		require.NotNil(t, sentParams.Config)
		assert.True(t, sentParams.Config.Immediate)
		checkToolCalls(t, ctrl.mcpCalls, []toolCall{{testTokenA, "get_session"}})
	})

	t.Run("direct result.message reply maps cleanly for fresh and continuation", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
			writeResult(w, req.ID, map[string]any{
				"message": map[string]any{
					"role":      "ROLE_AGENT",
					"contextId": "session-a",
					"parts": []map[string]any{
						{"text": "first line"},
						{"data": map[string]any{"ignored": true}},
						{"text": "second line"},
					},
				},
			})
			return true
		}
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		session := connectFixture(t, edge, testTokenA)

		prepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "direct reply"},
		})
		require.NoError(t, err)
		prep := decodeStructured[prepareInvokeOutput](t, prepRes)

		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"agent":              review,
				"message":            "direct reply",
				"message_id":         prep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		got := decodeStructured[asyncMessageResult](t, res)
		assert.Equal(t, asyncMessageResult{
			Kind:      "message",
			MessageID: prep.MessageID,
			Message:   "first line\nsecond line",
		}, got)

		// Continuation direct result.message with matching contextId == session_id succeeds.
		contPrepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "direct continuation"},
		})
		require.NoError(t, err)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)

		contRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-a",
				"message":            "direct continuation",
				"message_id":         contPrep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		require.False(t, contRes.IsError, "%+v", contRes)
		gotCont := decodeStructured[asyncMessageResult](t, contRes)
		assert.Equal(t, asyncMessageResult{
			Kind:      "message",
			MessageID: contPrep.MessageID,
			Message:   "first line\nsecond line",
		}, gotCont)
	})

	t.Run("receipt expiring during authorizeSend fails pre-dispatch with 0 SendMessage calls", func(t *testing.T) {
		var mu sync.Mutex
		nowVal := fixedNow
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return nowVal
		})
		session := connectFixture(t, edge, testTokenA)

		contPrepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "near expiry"},
		})
		require.NoError(t, err)
		require.False(t, contPrepRes.IsError)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)
		ctrl.reset()

		// Enter at 23h59m59s (fresh), then cross 24h during authorizeSend's GetTask call.
		mu.Lock()
		nowVal = fixedNow.Add(asyncMessageMaxAge - time.Second)
		mu.Unlock()
		ctrl.onGetTask = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
			mu.Lock()
			nowVal = fixedNow.Add(asyncMessageMaxAge + time.Second)
			mu.Unlock()
			writeResult(w, req.ID, taskRef{ID: "task-a", ContextID: "session-a"})
			return true
		}

		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-a",
				"message":            "near expiry",
				"message_id":         contPrep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Equal(t, "invalid_argument", res.Meta[kagentErrorCode])
		assert.Equal(t, []string{"ListTasks", "GetTask"}, ctrl.a2aMethods())
		assert.Zero(t, ctrl.sendCount.Load(), "expired receipt must not dispatch SendMessage")
	})

	t.Run("security and binding denials make 0 SendMessage calls", func(t *testing.T) {
		nowVal := fixedNow
		currentUID := testTokenA + "-uid"
		reviewFn := func(ctx context.Context, token, audience string) (Identity, error) {
			id, err := fixtureReview(ctx, token, audience)
			if err == nil && token == testTokenA {
				id.User.UID = currentUID
			}
			return id, err
		}
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, reviewFn, ctrl, func() time.Time { return nowVal })
		a := connectFixture(t, edge, testTokenA)
		b := connectFixture(t, edge, testTokenB)

		freshPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "review this patch"},
		})
		require.NoError(t, err)
		freshPrep := decodeStructured[prepareInvokeOutput](t, freshPrepRes)

		contPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)

		tampered := freshPrep.MessageID[:len(freshPrep.MessageID)-1]
		if freshPrep.MessageID[len(freshPrep.MessageID)-1] == '0' {
			tampered += "1"
		} else {
			tampered += "0"
		}

		for _, tc := range []struct {
			name        string
			session     *mcp.ClientSession
			args        map[string]any
			setup       func()
			cleanup     func()
			wantCode    string
			wantZeroAll bool
		}{
			{
				name:        "missing message_id",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "non-ddm message_id",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": "msg-1", "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "malformed ddm message_id",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": "ddm-bad", "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "both agent and session_id",
				session:     a,
				args:        map[string]any{"agent": review, "session_id": "session-a", "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "neither agent nor session_id",
				session:     a,
				args:        map[string]any{"message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "whitespace message",
				session:     a,
				args:        map[string]any{"agent": review, "message": "   ", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "unadmitted agent",
				session:     a,
				args:        map[string]any{"agent": map[string]any{"namespace": agentNamespace, "name": "private"}, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "permission_denied",
				wantZeroAll: true,
			},
			{
				name:        "tampered bind16",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": tampered, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "whitespace drift trailing space",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch ", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "whitespace drift trailing newline",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch\n", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "wrong agent",
				session:     a,
				args:        map[string]any{"agent": sample, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:     "fresh ID used on continuation",
				session:  a,
				args:     map[string]any{"session_id": "session-a", "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode: "invalid_argument",
			},
			{
				name:        "continuation ID used as fresh",
				session:     a,
				args:        map[string]any{"agent": review, "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:     "continuation ID used on different session_id",
				session:  a,
				args:     map[string]any{"session_id": "session-b", "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true},
				wantCode: "invalid_argument",
			},
			{
				name:        "changed publicOrigin",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				setup:       func() { edge.publicOrigin = "https://other.example.test" },
				cleanup:     func() { edge.publicOrigin = "https://reviews.example.test" },
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "changed User.Username",
				session:     b,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "changed User.UID (recreated ServiceAccount)",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				setup:       func() { currentUID = "recreated-uid" },
				cleanup:     func() { currentUID = testTokenA + "-uid" },
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "age over 24h",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				setup:       func() { nowVal = fixedNow.Add(asyncMessageMaxAge + time.Second) },
				cleanup:     func() { nowVal = fixedNow },
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:        "future skew over 5m",
				session:     a,
				args:        map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": true},
				setup:       func() { nowVal = fixedNow.Add(-asyncMessageMaxSkew - time.Second) },
				cleanup:     func() { nowVal = fixedNow },
				wantCode:    "invalid_argument",
				wantZeroAll: true,
			},
			{
				name:     "continuation foreign session",
				session:  b,
				args:     map[string]any{"session_id": "session-a", "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true},
				wantCode: "not_found",
			},
			{
				name:     "continuation unadmitted agent session",
				session:  a,
				args:     map[string]any{"session_id": "outside", "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true},
				wantCode: "permission_denied",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl.reset()
				if tc.setup != nil {
					tc.setup()
				}
				if tc.cleanup != nil {
					defer tc.cleanup()
				}
				res, err := tc.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: tc.args})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				assert.Zero(t, ctrl.sendCount.Load(), "SendMessage must not be dispatched")
				assert.Empty(t, ctrl.a2aMethods(), "no A2A calls may run before binding and session checks pass")
				if tc.wantZeroAll {
					assert.Zero(t, ctrl.totalRequests.Load())
				}
			})
		}
	})

	t.Run("continuation ownership checks reject empty or inconsistent contexts with 0 SendMessage", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)

		// Empty (taskless) session: get_session succeeds, ListTasks returns [] -> not_found, 0 SendMessage
		emptyPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-empty", "message": "follow up"},
		})
		require.NoError(t, err)
		require.False(t, emptyPrepRes.IsError)
		emptyPrep := decodeStructured[prepareInvokeOutput](t, emptyPrepRes)
		ctrl.reset()

		res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-empty",
				"message":            "follow up",
				"message_id":         emptyPrep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Equal(t, "not_found", res.Meta[kagentErrorCode])
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Equal(t, []string{"ListTasks"}, ctrl.a2aMethods())

		// Inconsistent context: ListTasks nominates task-a in session-a, GetTask returns wrong contextId
		contPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)
		ctrl.reset()
		ctrl.onGetTask = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
			writeResult(w, req.ID, taskRef{ID: "task-a", ContextID: "session-other"})
			return true
		}

		res, err = a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-a",
				"message":            "follow up",
				"message_id":         contPrep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Equal(t, "not_found", res.Meta[kagentErrorCode])
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Equal(t, []string{"ListTasks", "GetTask"}, ctrl.a2aMethods())

		// Invalid JSON from authorizeSend returns backend error with 0 SendMessage
		ctrl.reset()
		ctrl.onGetTask = func(w http.ResponseWriter, _ rpcRequest, _ string) bool {
			writeJSONBytes(w, []byte("{bad-json"))
			return true
		}
		res, err = a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         "session-a",
				"message":            "follow up",
				"message_id":         contPrep.MessageID,
				"return_immediately": true,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.NotContains(t, res.Meta, kagentErrorCode)
		assert.Zero(t, ctrl.sendCount.Load())
		assert.Equal(t, []string{"ListTasks", "GetTask"}, ctrl.a2aMethods())
	})

	t.Run("direct call fail-closed and pre-dispatch context cancellation block SendMessage", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")

		// Missing identity and missing bearer token
		_, _, err := edge.invokeAgentAsync(context.WithValue(t.Context(), bearerKey{}, testTokenA), invokeInput{
			Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hi", ReturnImmediately: true,
		})
		require.ErrorIs(t, err, errBackend)

		_, _, err = edge.invokeAgentAsync(context.WithValue(t.Context(), identityKey{}, idA), invokeInput{
			Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hi", ReturnImmediately: true,
		})
		require.ErrorIs(t, err, errBackend)

		// Pre-canceled direct context
		canceled, stop := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, idA))
		stop()
		_, _, err = edge.invokeAgentAsync(canceled, invokeInput{
			Agent: &agentRef{Namespace: agentNamespace, Name: "review"}, Message: "hi", ReturnImmediately: true,
		})
		require.ErrorIs(t, err, errBackend)

		// Prepare continuation ID
		session := connectFixture(t, edge, testTokenA)
		contPrepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "session-a", "message": "follow up"},
		})
		require.NoError(t, err)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)

		// Cancel right as get_session returns -> HTTP 502, 0 A2A calls
		ctrl.reset()
		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()
		ctrl.onGetSession = cancel1
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
			"session_id": "session-a", "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true,
		}).WithContext(ctx1))
		ctrl.onGetSession = nil
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		assert.Empty(t, ctrl.a2aMethods())
		assert.Zero(t, ctrl.sendCount.Load())

		// Cancel right as authorizeSend (GetTask) returns -> HTTP 502, 0 SendMessage calls
		ctrl.reset()
		ctx2, cancel2 := context.WithCancel(t.Context())
		defer cancel2()
		ctrl.onGetTask = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
			writeResult(w, req.ID, taskRef{ID: "task-a", ContextID: "session-a"})
			cancel2()
			return true
		}
		w = httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
			"session_id": "session-a", "message": "follow up", "message_id": contPrep.MessageID, "return_immediately": true,
		}).WithContext(ctx2))
		ctrl.onGetTask = nil
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		assert.Equal(t, []string{"ListTasks", "GetTask"}, ctrl.a2aMethods())
		assert.Zero(t, ctrl.sendCount.Load())

		// Deadline expired during SendMessage -> HTTP 504
		ctrl.reset()
		freshPrepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "slow"},
		})
		require.NoError(t, err)
		freshPrep := decodeStructured[prepareInvokeOutput](t, freshPrepRes)
		// The deadline fires from inside the send, and the send waits until the filter's own request has
		// ended, so the reply cannot reach a filter that has not seen the deadline yet.
		ctx3, expire := newLateDeadlineContext(t)
		ctrl.stallSend = func(r *http.Request) {
			expire()
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				assert.Fail(t, "upstream SendMessage context did not cancel")
			}
		}
		w = httptest.NewRecorder()
		edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
			"agent": review, "message": "slow", "message_id": freshPrep.MessageID, "return_immediately": true,
		}).WithContext(ctx3))
		ctrl.stallSend = nil
		assert.Equal(t, http.StatusGatewayTimeout, w.Code)
		assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
	})

	t.Run("sync invoke_agent still rejects prepared ddm- IDs and never forwards return_immediately", func(t *testing.T) {
		ctrl := newAsyncTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		session := connectFixture(t, edge, testTokenA)

		freshPrepRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "review this patch"},
		})
		require.NoError(t, err)
		freshPrep := decodeStructured[prepareInvokeOutput](t, freshPrepRes)

		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"omitted return_immediately with prepared ddm- ID", map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID}},
			{"explicit false return_immediately with prepared ddm- ID", map[string]any{"agent": review, "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": false}},
			{"continuation explicit false with prepared ddm- ID", map[string]any{"session_id": "session-a", "message": "review this patch", "message_id": freshPrep.MessageID, "return_immediately": false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl.reset()
				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: tc.args})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, "invalid_argument", res.Meta[kagentErrorCode])
				assert.Zero(t, ctrl.totalRequests.Load())
			})
		}

		// Sync invoke_agent with explicit return_immediately: false must not forward return_immediately upstream
		ctrl.reset()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"agent":              review,
				"message":            "review this patch",
				"message_id":         "public-msg-1",
				"return_immediately": false,
			},
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		ctrl.mu.Lock()
		require.Len(t, ctrl.syncInvokeRaw, 1)
		rawSent := string(ctrl.syncInvokeRaw[0])
		ctrl.mu.Unlock()
		assert.NotContains(t, rawSent, "return_immediately")
		assert.Contains(t, rawSent, `"message_id":"public-msg-1"`)
	})
}

func TestMCPAsyncSendErrorAndResultMapping(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	const leakedDiag = "secret raw controller diagnostic"

	prepareFresh := func(t *testing.T, session *mcp.ClientSession, msg string) string {
		t.Helper()
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
		})
		require.NoError(t, err)
		require.False(t, res.IsError)
		return decodeStructured[prepareInvokeOutput](t, res).MessageID
	}

	t.Run("JSON-RPC error mapping and diagnostic stripping", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			errObj   map[string]any
			wantCode string
		}{
			{
				name: "-32004 with array KAGENT_SEND_NOT_ACCEPTED",
				errObj: map[string]any{
					"code":    -32004,
					"message": leakedDiag,
					"data":    []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "KAGENT_SEND_NOT_ACCEPTED", "detail": leakedDiag}},
				},
				wantCode: "outcome_unknown",
			},
			{
				name: "-32004 with object KAGENT_SEND_NOT_ACCEPTED",
				errObj: map[string]any{
					"code":    -32004,
					"message": leakedDiag,
					"data":    map[string]any{"reason": "KAGENT_SEND_NOT_ACCEPTED", "detail": leakedDiag},
				},
				wantCode: "outcome_unknown",
			},
			{
				name:     "-32004 without data",
				errObj:   map[string]any{"code": -32004, "message": leakedDiag},
				wantCode: "outcome_unknown",
			},
			{
				name: "other code with KAGENT_SEND_NOT_ACCEPTED reason in array",
				errObj: map[string]any{
					"code":    -32000,
					"message": leakedDiag,
					"data":    []map[string]any{{"reason": "OTHER"}, {"reason": "KAGENT_SEND_NOT_ACCEPTED"}},
				},
				wantCode: "outcome_unknown",
			},
			{
				name: "other code with KAGENT_SEND_NOT_ACCEPTED reason in object",
				errObj: map[string]any{
					"code":    -32000,
					"message": leakedDiag,
					"data":    map[string]any{"reason": "KAGENT_SEND_NOT_ACCEPTED"},
				},
				wantCode: "outcome_unknown",
			},
			{
				name: "-32001 with array KAGENT_SEND_NOT_ACCEPTED prefers outcome_unknown over not_found",
				errObj: map[string]any{
					"code":    -32001,
					"message": leakedDiag,
					"data":    []map[string]any{{"reason": "KAGENT_SEND_NOT_ACCEPTED"}},
				},
				wantCode: "outcome_unknown",
			},
			{
				name: "-32602 with object KAGENT_SEND_NOT_ACCEPTED prefers outcome_unknown over invalid_argument",
				errObj: map[string]any{
					"code":    -32602,
					"message": leakedDiag,
					"data":    map[string]any{"reason": "KAGENT_SEND_NOT_ACCEPTED"},
				},
				wantCode: "outcome_unknown",
			},
			{
				name:     "-32001 task not found",
				errObj:   map[string]any{"code": -32001, "message": leakedDiag},
				wantCode: "not_found",
			},
			{
				name: "TASK_NOT_FOUND reason in array",
				errObj: map[string]any{
					"code":    -32000,
					"message": leakedDiag,
					"data":    []map[string]any{{"reason": "TASK_NOT_FOUND"}},
				},
				wantCode: "not_found",
			},
			{
				name: "TASK_NOT_FOUND reason in object",
				errObj: map[string]any{
					"code":    -32000,
					"message": leakedDiag,
					"data":    map[string]any{"reason": "TASK_NOT_FOUND"},
				},
				wantCode: "not_found",
			},
			{
				name:     "-32602 invalid params",
				errObj:   map[string]any{"code": -32602, "message": leakedDiag},
				wantCode: "invalid_argument",
			},
			{
				name:     "-32603 internal error",
				errObj:   map[string]any{"code": -32603, "message": leakedDiag, "data": "null"},
				wantCode: "outcome_unknown",
			},
			{
				name:     "unknown code with scalar data",
				errObj:   map[string]any{"code": -32099, "message": leakedDiag, "data": leakedDiag},
				wantCode: "outcome_unknown",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := newAsyncTestController(t)
				ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
					writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": tc.errObj})
					return true
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				session := connectFixture(t, edge, testTokenA)
				msgID := prepareFresh(t, session, "test error mapping")

				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "invoke_agent",
					Arguments: map[string]any{
						"agent": review, "message": "test error mapping", "message_id": msgID, "return_immediately": true,
					},
				})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				raw, err := json.Marshal(res)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), leakedDiag)
			})
		}

		// Malformed rpcErr object direct check
		got := mapA2ASendError(jsontext.Value(`{"message":"missing code"}`))
		assert.True(t, got.IsError)
		assert.Equal(t, "outcome_unknown", got.Meta[kagentErrorCode])
	})

	t.Run("non-200 HTTP statuses map cleanly without leaking bodies", func(t *testing.T) {
		for _, tc := range []struct {
			status   int
			wantCode string
		}{
			{http.StatusBadRequest, "invalid_argument"},
			{http.StatusUnauthorized, "unauthenticated"},
			{http.StatusForbidden, "permission_denied"},
			{http.StatusNotFound, "not_found"},
			{http.StatusRequestTimeout, "outcome_unknown"},
			{http.StatusTooManyRequests, "outcome_unknown"},
			{http.StatusInternalServerError, "outcome_unknown"},
			{http.StatusBadGateway, "outcome_unknown"},
			{http.StatusServiceUnavailable, "outcome_unknown"},
			{http.StatusGatewayTimeout, "outcome_unknown"},
			{http.StatusFound, "outcome_unknown"},
		} {
			t.Run(http.StatusText(tc.status), func(t *testing.T) {
				ctrl := newAsyncTestController(t)
				ctrl.onSendMessage = func(w http.ResponseWriter, _ rpcRequest, _, _ string) bool {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(leakedDiag))
					return true
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				session := connectFixture(t, edge, testTokenA)
				msgID := prepareFresh(t, session, "status check")

				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "invoke_agent",
					Arguments: map[string]any{
						"agent": review, "message": "status check", "message_id": msgID, "return_immediately": true,
					},
				})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				raw, err := json.Marshal(res)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), leakedDiag)
			})
		}
	})

	t.Run("uncorrelated reply, invalid JSON, transport error and post-200 body error", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"uncorrelated ID", `{"jsonrpc":"2.0","id":"wrong-id","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_SUBMITTED"}}}}`},
			{"invalid JSON", `{not-json`},
			{"empty body", ``},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := newAsyncTestController(t)
				ctrl.onSendMessage = func(w http.ResponseWriter, _ rpcRequest, _, _ string) bool {
					writeJSONBytes(w, []byte(tc.body))
					return true
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				session := connectFixture(t, edge, testTokenA)
				msgID := prepareFresh(t, session, "correlate check")

				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "invoke_agent",
					Arguments: map[string]any{
						"agent": review, "message": "correlate check", "message_id": msgID, "return_immediately": true,
					},
				})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
			})
		}

		// Transport error with live context -> outcome_unknown
		t.Run("transport error with live context", func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("connection reset by peer")
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			f := h.(*filter)
			f.now = func() time.Time { return fixedNow }
			session := connectFixture(t, f, testTokenA)
			msgID := prepareFresh(t, session, "transport fail")

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent": review, "message": "transport fail", "message_id": msgID, "return_immediately": true,
				},
			})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
		})

		// Post-200 body read error with live context -> outcome_unknown
		t.Run("post-200 body read error with live context", func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(errReader{err: errors.New("unexpected EOF")}),
				}, nil
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			f := h.(*filter)
			f.now = func() time.Time { return fixedNow }
			session := connectFixture(t, f, testTokenA)
			msgID := prepareFresh(t, session, "body fail")

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent": review, "message": "body fail", "message_id": msgID, "return_immediately": true,
				},
			})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
		})

		// Post-200 body read error with expired context -> HTTP 504 Gateway Timeout
		t.Run("post-200 body read error with expired context", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(blockingDeadlineReader{ctx: r.Context()}),
				}, nil
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			f := h.(*filter)
			f.now = func() time.Time { return fixedNow }
			session := connectFixture(t, f, testTokenA)
			msgID := prepareFresh(t, session, "body timeout")

			w := httptest.NewRecorder()
			f.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
				"agent": review, "message": "body timeout", "message_id": msgID, "return_immediately": true,
			}).WithContext(ctx))
			assert.Equal(t, http.StatusGatewayTimeout, w.Code)
			assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
		})
	})

	t.Run("failed terminal task states return IsError without error-code and strip diagnostics", func(t *testing.T) {
		for _, state := range []string{"TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_AUTH_REQUIRED"} {
			t.Run(state, func(t *testing.T) {
				ctrl := newAsyncTestController(t)
				ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
					writeResult(w, req.ID, map[string]any{
						"task": map[string]any{
							"id":        "task-fail-1",
							"contextId": "session-fail-1",
							"status": map[string]any{
								"state": state,
								"message": map[string]any{
									"role":  "ROLE_AGENT",
									"parts": []map[string]any{{"text": leakedDiag}},
								},
							},
						},
					})
					return true
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				session := connectFixture(t, edge, testTokenA)
				msgID := prepareFresh(t, session, "fail check")

				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "invoke_agent",
					Arguments: map[string]any{
						"agent": review, "message": "fail check", "message_id": msgID, "return_immediately": true,
					},
				})
				require.NoError(t, err)
				require.True(t, res.IsError)
				assert.NotContains(t, res.Meta, kagentErrorCode)
				raw, err := json.Marshal(res.StructuredContent)
				require.NoError(t, err)
				assert.JSONEq(t, `{"kind":"task","session_id":"session-fail-1","context_id":"session-fail-1","task_id":"task-fail-1","message_id":"`+msgID+`","state":"`+state+`"}`, string(raw))
				require.Len(t, res.Content, 1)
				text, ok := res.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				assert.JSONEq(t, string(raw), text.Text)
				full, err := json.Marshal(res)
				require.NoError(t, err)
				assert.NotContains(t, string(full), leakedDiag)
			})
		}
	})

	t.Run("invalid result payloads map to outcome_unknown", func(t *testing.T) {
		const msgID = "ddm-1766059200-00112233445566778899aabbccddeeff-0123456789abcdef"
		for _, tc := range []struct {
			name      string
			sessionID string
			result    string
		}{
			{"neither task nor message", "", `{}`},
			{"both task and message", "", `{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_SUBMITTED"}},"message":{"role":"ROLE_AGENT","parts":[{"text":"hi"}]}}`},
			{"continuation task contextId mismatch", "session-a", `{"task":{"id":"t1","contextId":"session-b","status":{"state":"TASK_STATE_SUBMITTED"}}}`},
			{"missing task state", "", `{"task":{"id":"t1","contextId":"c1","status":{}}}`},
			{"invalid task state", "", `{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_BOGUS"}}}`},
			{"invalid task id", "", `{"task":{"id":"bad/id","contextId":"c1","status":{"state":"TASK_STATE_SUBMITTED"}}}`},
			{"invalid task contextId", "", `{"task":{"id":"t1","contextId":"bad/ctx","status":{"state":"TASK_STATE_SUBMITTED"}}}`},
			{"direct message wrong role", "", `{"message":{"role":"ROLE_USER","parts":[{"text":"hi"}]}}`},
			{"direct message empty text parts", "", `{"message":{"role":"ROLE_AGENT","parts":[{"text":""},{"data":{}}]}}`},
			{"direct message whitespace-only text parts", "", `{"message":{"role":"ROLE_AGENT","parts":[{"text":"   \n\t"}]}}`},
			{"direct message mixed valid and empty text part", "", `{"message":{"role":"ROLE_AGENT","parts":[{"text":"first"},{"text":""}]}}`},
			{"direct message mixed valid and whitespace text part", "", `{"message":{"role":"ROLE_AGENT","parts":[{"text":"first"},{"text":"   \t\n"}]}}`},
			{"direct message no parts", "", `{"message":{"role":"ROLE_AGENT","parts":[]}}`},
			{"direct message invalid contextId", "", `{"message":{"role":"ROLE_AGENT","contextId":"bad/ctx","parts":[{"text":"hi"}]}}`},
			{"continuation direct message omitted contextId", "session-a", `{"message":{"role":"ROLE_AGENT","parts":[{"text":"hi"}]}}`},
			{"continuation direct message null contextId", "session-a", `{"message":{"role":"ROLE_AGENT","contextId":null,"parts":[{"text":"hi"}]}}`},
			{"continuation direct message empty contextId", "session-a", `{"message":{"role":"ROLE_AGENT","contextId":"","parts":[{"text":"hi"}]}}`},
			{"continuation direct message contextId mismatch", "session-a", `{"message":{"role":"ROLE_AGENT","contextId":"session-b","parts":[{"text":"hi"}]}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := mapA2ASendResult(jsontext.Value(tc.result), tc.sessionID, msgID)
				assert.True(t, got.IsError)
				assert.Equal(t, "outcome_unknown", got.Meta[kagentErrorCode])
			})
		}
	})
}

type blockingDeadlineReader struct{ ctx context.Context }

func (r blockingDeadlineReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

// lateDeadlineContext is a request context whose deadline fires only when the test calls the
// returned expire function, so a test can end the context with context.DeadlineExceeded at an
// exact point (inside an upstream hook) instead of racing a wall-clock timer against a slow
// machine. Until then it behaves like its parent; when the parent ends first, it ends with the
// parent's error.
type lateDeadlineContext struct {
	context.Context
	once sync.Once
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func newLateDeadlineContext(t *testing.T) (context.Context, func()) {
	t.Helper()
	parent := t.Context()
	c := &lateDeadlineContext{Context: parent, done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	t.Cleanup(func() { stop() })
	return c, func() { c.end(context.DeadlineExceeded) }
}

func (c *lateDeadlineContext) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *lateDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *lateDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func TestLateDeadlineContext(t *testing.T) {
	t.Run("stays live until expired, then reports DeadlineExceeded", func(t *testing.T) {
		ctx, expire := newLateDeadlineContext(t)
		require.NoError(t, ctx.Err())
		select {
		case <-ctx.Done():
			t.Fatal("context ended before expire was called")
		default:
		}
		expire()
		expire()
		<-ctx.Done()
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		_, hasDeadline := ctx.Deadline()
		assert.False(t, hasDeadline)
	})

	t.Run("derived contexts see DeadlineExceeded, not Canceled", func(t *testing.T) {
		ctx, expire := newLateDeadlineContext(t)
		child, stop := context.WithCancel(context.WithValue(ctx, requestContextKey{}, "v"))
		defer stop()
		expire()
		<-child.Done()
		require.ErrorIs(t, child.Err(), context.DeadlineExceeded)
		require.ErrorIs(t, context.Cause(child), context.DeadlineExceeded)
		assert.Equal(t, "v", child.Value(requestContextKey{}))
	})
}

func TestMCPAsyncPayloadSizeBoundary(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	ctrl := newAsyncTestController(t)
	edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })

	// Size message so the full encoded async invoke_agent HTTP JSON body lands right under maxRequestBytes (256 KiB).
	sampleInvokeReq := mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
		"agent":              review,
		"message":            "",
		"message_id":         "ddm-1766059200-00112233445566778899aabbccddeeff-0123456789abcdef",
		"return_immediately": true,
	})
	overhead := int(sampleInvokeReq.ContentLength)
	nearLimitMsg := strings.Repeat("x", maxRequestBytes-overhead)

	// 1. Near-256-KiB encoded body succeeds for prepare_invoke
	prepReq := mcpToolCallRequest(t, "2026-07-28", testTokenA, "prepare_invoke", map[string]any{
		"agent": review, "message": nearLimitMsg,
	})
	require.LessOrEqual(t, prepReq.ContentLength, int64(maxRequestBytes))
	w := httptest.NewRecorder()
	edge.ServeHTTP(w, prepReq)
	require.Equal(t, http.StatusOK, w.Code)
	var prepRPC struct {
		Result struct {
			IsError           bool                `json:"isError"`
			StructuredContent prepareInvokeOutput `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &prepRPC))
	require.False(t, prepRPC.Result.IsError)
	require.Regexp(t, asyncMessageIDRegex, prepRPC.Result.StructuredContent.MessageID)

	// 2. Exact 256 KiB encoded body succeeds for async invoke_agent
	invokeReq := mcpToolCallRequest(t, "2026-07-28", testTokenA, "invoke_agent", map[string]any{
		"agent":              review,
		"message":            nearLimitMsg,
		"message_id":         prepRPC.Result.StructuredContent.MessageID,
		"return_immediately": true,
	})
	require.Equal(t, int64(maxRequestBytes), invokeReq.ContentLength)
	w = httptest.NewRecorder()
	edge.ServeHTTP(w, invokeReq)
	require.Equal(t, http.StatusOK, w.Code)
	var invRPC struct {
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent asyncTaskResult `json:"structuredContent"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &invRPC))
	require.False(t, invRPC.Result.IsError)
	assert.Equal(t, "task", invRPC.Result.StructuredContent.Kind)
	assert.Equal(t, prepRPC.Result.StructuredContent.MessageID, invRPC.Result.StructuredContent.MessageID)
	assert.Equal(t, int32(1), ctrl.sendCount.Load())

	// 3. > 256 KiB encoded body returns HTTP 413 with 0 upstream calls for both tools
	ctrl.reset()
	oversizeMsg := strings.Repeat("x", maxRequestBytes)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"prepare_invoke", map[string]any{"agent": review, "message": oversizeMsg}},
		{"invoke_agent", map[string]any{
			"agent": review, "message": oversizeMsg,
			"message_id": prepRPC.Result.StructuredContent.MessageID, "return_immediately": true,
		}},
	} {
		t.Run("oversize/"+tc.tool, func(t *testing.T) {
			req := mcpToolCallRequest(t, "2026-07-28", testTokenA, tc.tool, tc.args)
			require.Greater(t, req.ContentLength, int64(maxRequestBytes))
			rec := httptest.NewRecorder()
			edge.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			assert.Zero(t, ctrl.totalRequests.Load())
		})
	}
}

func TestResolveSessionAgentHardening(t *testing.T) {
	inputReqResult, err := json.Marshal(&mcp.CallToolResult{
		Content:           []mcp.Content{},
		StructuredContent: map[string]any{"session": map[string]string{"id": "session-a", "agent": "kagent/review"}},
		InputRequests:     mcp.InputRequestMap{"req-1": &mcp.ElicitParams{Message: "confirm"}},
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		rawResult string
		wantErr   bool
		wantCode  string
	}{
		{
			name:      "valid get_session passes",
			rawResult: `{"content":[],"structuredContent":{"session":{"id":"session-a","agent":"kagent/review"}}}`,
			wantErr:   false,
		},
		{
			name:      "rejects non-nil InputRequests",
			rawResult: string(inputReqResult),
			wantErr:   true,
		},
		{
			name:      "rejects case-mismatched top-level session key",
			rawResult: `{"content":[],"structuredContent":{"Session":{"id":"session-a","agent":"kagent/review"}}}`,
			wantErr:   true,
		},
		{
			name:      "rejects case-mismatched nested id and agent keys",
			rawResult: `{"content":[],"structuredContent":{"session":{"ID":"session-a","Agent":"kagent/review"}}}`,
			wantErr:   true,
		},
		{
			name:      "case-variant Agent key cannot override unadmitted agent",
			rawResult: `{"content":[],"structuredContent":{"session":{"id":"session-a","agent":"kagent/private","Agent":"kagent/review"}}}`,
			wantErr:   true,
			wantCode:  "permission_denied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req rpcRequest
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				switch req.Method {
				case "server/discover":
					writeResult(w, req.ID, map[string]any{
						"supportedVersions": []string{"2026-07-28"},
						"capabilities":      map[string]any{"tools": map[string]any{}},
					})
				case "initialize":
					writeResult(w, req.ID, map[string]any{
						"protocolVersion": "2026-07-28",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "mock-controller", "version": "1.0"},
					})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					writeJSONBytes(w, []byte(`{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":`+tc.rawResult+`}`))
				default:
					writeRPCError(w, req.ID, -32601, "Method not found")
				}
			})
			edge := newAsyncFilter(t, fixtureReview, upstream, func() time.Time {
				return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			})
			session := connectFixture(t, edge, testTokenA)

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name:      "prepare_invoke",
				Arguments: map[string]any{"session_id": "session-a", "message": "check hardening"},
			})
			require.NoError(t, err)
			if !tc.wantErr {
				require.False(t, res.IsError, "%+v", res)
				out := decodeStructured[prepareInvokeOutput](t, res)
				assert.Equal(t, agentRef{Namespace: agentNamespace, Name: "review"}, out.Agent)
				return
			}
			assert.True(t, res.IsError)
			if tc.wantCode != "" {
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				return
			}
			assert.NotContains(t, res.Meta, kagentErrorCode)
			require.Len(t, res.Content, 1)
			text, ok := res.Content[0].(*mcp.TextContent)
			require.True(t, ok)
			assert.Equal(t, errBackend.Error(), text.Text)
		})
	}

	t.Run("parseSessionAgentResult rejects duplicate JSON keys in raw structuredContent", func(t *testing.T) {
		edge := newAsyncFilter(t, fixtureReview, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected upstream request")
		}), nil)
		_, failed := edge.parseSessionAgentResult(&mcp.CallToolResult{
			StructuredContent: json.RawMessage(`{"session":{"id":"session-a","id":"session-a","agent":"kagent/review"}}`),
		}, "session-a")
		require.NotNil(t, failed)
		assert.True(t, failed.IsError)
		assert.NotContains(t, failed.Meta, kagentErrorCode)
		require.Len(t, failed.Content, 1)
		text, ok := failed.Content[0].(*mcp.TextContent)
		require.True(t, ok)
		assert.Equal(t, errBackend.Error(), text.Text)
	})
}

type findTestSession struct {
	id         string
	ownerToken string
	agent      string
	state      string
	createdAt  string
}

type findTestTask struct {
	sessionID string
	taskID    string
	state     string
	items     []map[string]any
}

type findTestController struct {
	t *testing.T

	mu               sync.Mutex
	sessions         []findTestSession
	tasks            map[string][]findTestTask
	sessionPageSize  int
	taskPageSize     int
	timelinePageSize int

	initCalls         atomic.Int32
	totalRequests     atomic.Int32
	listSessionsCalls atomic.Int32
	listTasksSessions []string
	toolNames         []string

	onInit         func(w http.ResponseWriter, r *http.Request, req rpcRequest) bool
	onInitialized  func()
	onGetSession   func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, rawArgs json.RawMessage) bool
	onListSessions func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, rawArgs json.RawMessage) bool
	onListTasks    func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, rawArgs json.RawMessage) bool
	onGetTask      func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, rawArgs json.RawMessage) bool
}

func newFindTestController(t *testing.T) *findTestController {
	t.Helper()
	return &findTestController{
		t:     t,
		tasks: make(map[string][]findTestTask),
	}
}

func (c *findTestController) addSession(s findTestSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessions = append(c.sessions, s)
}

func (c *findTestController) addTask(task findTestTask) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks[task.sessionID] = append(c.tasks[task.sessionID], task)
}

func (c *findTestController) resetCounters() {
	c.mu.Lock()
	c.listTasksSessions = nil
	c.toolNames = nil
	c.mu.Unlock()
	c.initCalls.Store(0)
	c.totalRequests.Store(0)
	c.listSessionsCalls.Store(0)
}

func (c *findTestController) scannedSessions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.listTasksSessions)
}

func findUserItem(index int, messageID, taskID, contextID, text string) map[string]any {
	msg := map[string]any{
		"messageId": messageID,
		"role":      "ROLE_USER",
		"parts":     []map[string]any{{"text": text}},
	}
	if taskID != "" {
		msg["taskId"] = taskID
	}
	if contextID != "" {
		msg["contextId"] = contextID
	}
	return map[string]any{"index": index, "message": msg}
}

func findAgentItem(index int, text string) map[string]any {
	return map[string]any{
		"index": index,
		"message": map[string]any{
			"messageId": "agent-msg-" + strconv.Itoa(index),
			"role":      "ROLE_AGENT",
			"parts":     []map[string]any{{"text": text}},
		},
	}
}

func findArtifactItem(index int, text string) map[string]any {
	return map[string]any{
		"index": index,
		"artifact": map[string]any{
			"parts": []map[string]any{{"text": text}},
		},
	}
}

func (c *findTestController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.totalRequests.Add(1)
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	token := callerToken(r.Header)
	var req rpcRequest
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "server/discover":
		writeRPCError(w, req.ID, -32601, "Method not found")
	case "initialize":
		c.initCalls.Add(1)
		if c.onInit != nil && c.onInit(w, r, req) {
			return
		}
		writeResult(w, req.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "kagent-find-stub", "version": "v1.0.1"},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		if c.onInitialized != nil {
			c.onInitialized()
		}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil {
			writeRPCError(w, req.ID, -32602, "Invalid params")
			return
		}
		c.mu.Lock()
		c.toolNames = append(c.toolNames, params.Name)
		c.mu.Unlock()
		switch params.Name {
		case "get_session":
			if c.onGetSession != nil && c.onGetSession(w, r, req, token, params.Arguments) {
				return
			}
			c.handleGetSession(w, req.ID, token, params.Arguments)
		case "list_sessions":
			c.listSessionsCalls.Add(1)
			if c.onListSessions != nil && c.onListSessions(w, r, req, token, params.Arguments) {
				return
			}
			c.handleListSessions(w, req.ID, token, params.Arguments)
		case "list_tasks":
			if c.onListTasks != nil && c.onListTasks(w, r, req, token, params.Arguments) {
				return
			}
			c.handleListTasks(w, req.ID, token, params.Arguments)
		case "get_task":
			if c.onGetTask != nil && c.onGetTask(w, r, req, token, params.Arguments) {
				return
			}
			c.handleGetTask(w, req.ID, token, params.Arguments)
		default:
			writeRPCError(w, req.ID, -32601, "Method not found")
		}
	default:
		writeRPCError(w, req.ID, -32601, "Method not found")
	}
}

func (c *findTestController) handleGetSession(w http.ResponseWriter, id json.RawMessage, token string, rawArgs json.RawMessage) {
	var args lookupInput
	require.NoError(c.t, json.Unmarshal(rawArgs, &args))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sessions {
		if s.id == args.ID && s.ownerToken == token {
			writeResult(w, id, map[string]any{
				"content":           []any{},
				"structuredContent": map[string]any{"session": map[string]string{"id": s.id, "agent": s.agent}},
			})
			return
		}
	}
	writeResult(w, id, map[string]any{
		"isError": true,
		"_meta":   map[string]string{kagentErrorCode: "not_found"},
		"content": []any{map[string]string{"type": "text", "text": "Session not found"}},
	})
}

func (c *findTestController) handleListSessions(w http.ResponseWriter, id json.RawMessage, token string, rawArgs json.RawMessage) {
	var args sessionListInput
	require.NoError(c.t, json.Unmarshal(rawArgs, &args))
	assert.True(c.t, args.AllStates, "find_invocation must pass all_states=true")
	assert.Equal(c.t, findSessionsPageSize, args.PageSize)
	wantAgent := canonicalAgentName(args.Agent)

	c.mu.Lock()
	var matching []findTestSession
	for _, s := range c.sessions {
		if s.ownerToken == token && (s.agent == wantAgent || s.agent == "") {
			matching = append(matching, s)
		}
	}
	slices.SortFunc(matching, func(a, b findTestSession) int {
		return strings.Compare(a.id, b.id)
	})
	limit := args.PageSize
	if c.sessionPageSize > 0 {
		limit = c.sessionPageSize
	}
	c.mu.Unlock()

	offset := 0
	if args.PageToken != "" {
		n, err := strconv.Atoi(args.PageToken)
		require.NoError(c.t, err)
		offset = n
	}
	end := min(offset+limit, len(matching))
	next := ""
	if end < len(matching) {
		next = strconv.Itoa(end)
	}
	out := make([]map[string]any, 0, end-offset)
	for _, s := range matching[offset:end] {
		out = append(out, map[string]any{
			"id":         s.id,
			"agent":      s.agent,
			"state":      s.state,
			"created_at": s.createdAt,
		})
	}
	writeResult(w, id, map[string]any{
		"content": []any{},
		"structuredContent": map[string]any{
			"sessions":        out,
			"next_page_token": next,
		},
	})
}

func (c *findTestController) handleListTasks(w http.ResponseWriter, id json.RawMessage, token string, rawArgs json.RawMessage) {
	var args taskListInput
	require.NoError(c.t, json.Unmarshal(rawArgs, &args))
	assert.Equal(c.t, findTasksPageSize, args.PageSize)
	assert.Equal(c.t, findTasksMaxBytes, args.MaxBytes)

	c.mu.Lock()
	c.listTasksSessions = append(c.listTasksSessions, args.SessionID)
	owned := false
	for _, s := range c.sessions {
		if s.id == args.SessionID && s.ownerToken == token {
			owned = true
			break
		}
	}
	tasks := slices.Clone(c.tasks[args.SessionID])
	limit := args.PageSize
	if c.taskPageSize > 0 {
		limit = c.taskPageSize
	}
	c.mu.Unlock()

	if !owned {
		writeResult(w, id, map[string]any{
			"isError": true,
			"_meta":   map[string]string{kagentErrorCode: "not_found"},
			"content": []any{map[string]string{"type": "text", "text": "session or task not found"}},
		})
		return
	}
	offset := 0
	if args.PageToken != "" {
		n, err := strconv.Atoi(args.PageToken)
		require.NoError(c.t, err)
		offset = n
	}
	end := min(offset+limit, len(tasks))
	next := ""
	if end < len(tasks) {
		next = strconv.Itoa(end)
	}
	out := make([]map[string]any, 0, end-offset)
	for _, task := range tasks[offset:end] {
		out = append(out, map[string]any{"task_id": task.taskID, "state": task.state})
	}
	writeResult(w, id, map[string]any{
		"content": []any{},
		"structuredContent": map[string]any{
			"session_id":      args.SessionID,
			"total_size":      len(tasks),
			"next_page_token": next,
			"tasks":           out,
		},
	})
}

func (c *findTestController) handleGetTask(w http.ResponseWriter, id json.RawMessage, token string, rawArgs json.RawMessage) {
	var args taskInput
	require.NoError(c.t, json.Unmarshal(rawArgs, &args))
	assert.Equal(c.t, maxMCPResult, args.MaxBytes)

	c.mu.Lock()
	owned := false
	for _, s := range c.sessions {
		if s.id == args.SessionID && s.ownerToken == token {
			owned = true
			break
		}
	}
	var found *findTestTask
	if owned {
		for i := range c.tasks[args.SessionID] {
			if c.tasks[args.SessionID][i].taskID == args.TaskID {
				tCopy := c.tasks[args.SessionID][i]
				found = &tCopy
				break
			}
		}
	}
	limit := c.timelinePageSize
	c.mu.Unlock()

	if found == nil {
		writeResult(w, id, map[string]any{
			"isError": true,
			"_meta":   map[string]string{kagentErrorCode: "not_found"},
			"content": []any{map[string]string{"type": "text", "text": "session or task not found"}},
		})
		return
	}
	total := len(found.items)
	from := args.FromItem
	end := total
	if limit > 0 && from+limit < end {
		end = from + limit
	}
	nextItem := 0
	truncated := false
	if end < total {
		nextItem = end
		truncated = true
	}
	writeResult(w, id, map[string]any{
		"content": []any{},
		"structuredContent": map[string]any{
			"session_id":  found.sessionID,
			"task_id":     found.taskID,
			"state":       found.state,
			"total_items": total,
			"from_item":   from,
			"next_item":   nextItem,
			"truncated":   truncated,
			"items":       found.items[from:end],
		},
	})
}

func TestMCPFindInvocation(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	sample := map[string]any{"namespace": agentNamespace, "name": "sample"}

	findArgsFromPrep := func(prep prepareInvokeOutput) map[string]any {
		args := map[string]any{
			"message_id":                     prep.MessageID,
			"agent":                          map[string]any{"namespace": prep.Agent.Namespace, "name": prep.Agent.Name},
			"expected_principal_fingerprint": prep.PrincipalFingerprint,
			"expected_content_sha256":        prep.ContentSHA256,
		}
		if prep.SessionID != "" {
			args["session_id"] = prep.SessionID
		}
		return args
	}

	t.Run("zero-value filter cap helpers return documented defaults", func(t *testing.T) {
		f := &filter{}
		assert.Equal(t, defaultFindMaxSessionPages, f.maxFindSessionPages())
		assert.Equal(t, defaultFindMaxSessions, f.maxFindSessions())
		assert.Equal(t, defaultFindMaxTaskPages, f.maxFindTaskPages())
		assert.Equal(t, defaultFindMaxTimelinePages, f.maxFindTimelinePages())
		assert.False(t, decodeStructuredToolResult(nil, &mcpSessionListOutput{}))
		assert.False(t, decodeStructuredToolResult(&mcp.CallToolResult{StructuredContent: make(chan int)}, &mcpSessionListOutput{}))
	})

	t.Run("fresh recovery across UUID-sorted paginated sessions, tasks, timelines and non-READY session", func(t *testing.T) {
		ctrl := newFindTestController(t)
		ctrl.sessionPageSize = 2
		ctrl.taskPageSize = 1
		ctrl.timelinePageSize = 1
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)

		const msg = "recover me from stopped session"
		prepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
		})
		require.NoError(t, err)
		require.False(t, prepRes.IsError)
		prep := decodeStructured[prepareInvokeOutput](t, prepRes)

		// Old session (< issuedAt - 5m) must be skipped without scanning list_tasks.
		ctrl.addSession(findTestSession{
			id: "00000001-old", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Add(-asyncMessageMaxSkew - time.Second).Format(time.RFC3339),
		})
		// Boundary session (== issuedAt - 5m) is included and scanned.
		ctrl.addSession(findTestSession{
			id: "11111111-boundary", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Add(-asyncMessageMaxSkew).Format(time.RFC3339),
		})
		ctrl.addTask(findTestTask{
			sessionID: "11111111-boundary", taskID: "task-other-1", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, "msg-other", "task-other-1", "11111111-boundary", "other prompt")},
		})
		// Non-READY session containing the target invocation across multi-page tasks and timeline.
		ctrl.addSession(findTestSession{
			id: "55555555-stopped", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_STOPPED", createdAt: fixedNow.Add(time.Second).Format(time.RFC3339Nano),
		})
		ctrl.addTask(findTestTask{
			sessionID: "55555555-stopped", taskID: "task-first", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, "msg-first", "task-first", "55555555-stopped", "first turn")},
		})
		ctrl.addTask(findTestTask{
			sessionID: "55555555-stopped", taskID: "task-target", state: "TASK_STATE_WORKING",
			items: []map[string]any{
				findAgentItem(0, "preamble"),
				findUserItem(1, prep.MessageID, "task-target", "55555555-stopped", msg),
				findArtifactItem(2, "partial artifact"),
			},
		})
		// Session with empty created_at is still scanned (proving we scan every candidate to prove uniqueness).
		ctrl.addSession(findTestSession{
			id: "ffffffff-no-created", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: "",
		})

		ctrl.resetCounters()
		res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "find_invocation", Arguments: findArgsFromPrep(prep),
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		got := decodeStructured[asyncTaskResult](t, res)
		assert.Equal(t, asyncTaskResult{
			Kind:      "task",
			SessionID: "55555555-stopped",
			ContextID: "55555555-stopped",
			TaskID:    "task-target",
			MessageID: prep.MessageID,
			State:     "TASK_STATE_WORKING",
		}, got)
		assert.Equal(t, int32(1), ctrl.initCalls.Load(), "must reuse one upstream MCP session")
		assert.Equal(t, int32(2), ctrl.listSessionsCalls.Load(), "4 sessions at page size 2 spans 2 pages")
		scanned := ctrl.scannedSessions()
		assert.NotContains(t, scanned, "00000001-old", "old session must be skipped")
		assert.Contains(t, scanned, "11111111-boundary")
		assert.Contains(t, scanned, "55555555-stopped")
		assert.Contains(t, scanned, "ffffffff-no-created", "must scan remaining sessions after match to prove uniqueness")
	})

	t.Run("fresh recovery skips foreign-agent sessions, deduplicates repeated IDs, handles growing timeline and terminal failed states", func(t *testing.T) {
		for _, terminalState := range []string{"TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_AUTH_REQUIRED"} {
			t.Run(terminalState, func(t *testing.T) {
				ctrl := newFindTestController(t)
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				a := connectFixture(t, edge, testTokenA)

				const msg = "terminal lookup"
				prepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
				})
				require.NoError(t, err)
				prep := decodeStructured[prepareInvokeOutput](t, prepRes)

				// Return duplicate session across 2 pages plus a foreign-agent session to verify skip & dedup.
				ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
					var args sessionListInput
					require.NoError(t, json.Unmarshal(rawArgs, &args))
					if args.PageToken == "" {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"sessions": []map[string]any{
									{"id": "sess-other-agent", "agent": "kagent/sample", "created_at": fixedNow.Format(time.RFC3339)},
									{"id": "sess-term", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)},
								},
								"next_page_token": "p2",
							},
						})
						return true
					}
					writeResult(w, req.ID, map[string]any{
						"content": []any{},
						"structuredContent": map[string]any{
							"sessions": []map[string]any{
								{"id": "sess-term", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)},
							},
							"next_page_token": "",
						},
					})
					return true
				}
				// Return duplicate task_id across 2 pages of list_tasks.
				ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
					var args taskListInput
					require.NoError(t, json.Unmarshal(rawArgs, &args))
					assert.Equal(t, "sess-term", args.SessionID, "foreign-agent session must not be scanned")
					if args.PageToken == "" {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-term",
								"total_size":      1,
								"next_page_token": "t2",
								"tasks":           []map[string]any{{"task_id": "task-term"}},
							},
						})
						return true
					}
					writeResult(w, req.ID, map[string]any{
						"content": []any{},
						"structuredContent": map[string]any{
							"session_id":      "sess-term",
							"total_size":      1,
							"next_page_token": "",
							"tasks":           []map[string]any{{"task_id": "task-term"}},
						},
					})
					return true
				}
				// Multi-page get_task whose total_items grows and state transitions to terminal on page 2.
				ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
					var args taskInput
					require.NoError(t, json.Unmarshal(rawArgs, &args))
					if args.FromItem == 0 {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":  "sess-term",
								"task_id":     "task-term",
								"state":       "TASK_STATE_WORKING",
								"total_items": 2,
								"from_item":   0,
								"next_item":   1,
								"truncated":   true,
								"items":       []map[string]any{findUserItem(0, prep.MessageID, "", "", msg)},
							},
						})
						return true
					}
					writeResult(w, req.ID, map[string]any{
						"content": []any{},
						"structuredContent": map[string]any{
							"session_id":  "sess-term",
							"task_id":     "task-term",
							"state":       terminalState,
							"total_items": 3,
							"from_item":   1,
							"next_item":   0,
							"truncated":   false,
							"items": []map[string]any{
								findAgentItem(1, "working"),
								findArtifactItem(2, "done"),
							},
						},
					})
					return true
				}

				res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "find_invocation", Arguments: findArgsFromPrep(prep),
				})
				require.NoError(t, err)
				require.False(t, res.IsError, "find_invocation is read-only and must return IsError=false for %s", terminalState)
				got := decodeStructured[asyncTaskResult](t, res)
				assert.Equal(t, asyncTaskResult{
					Kind:      "task",
					SessionID: "sess-term",
					ContextID: "sess-term",
					TaskID:    "task-term",
					MessageID: prep.MessageID,
					State:     terminalState,
				}, got)
			})
		}
	})

	t.Run("continuation recovery scans only target session across multiple turns without calling list_sessions", func(t *testing.T) {
		ctrl := newFindTestController(t)
		ctrl.taskPageSize = 1
		ctrl.addSession(findTestSession{
			id: "sess-cont", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Add(-2 * time.Hour).Format(time.RFC3339),
		})
		ctrl.addSession(findTestSession{
			id: "sess-unrelated", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
		})
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)

		const msg = "continuation turn 2"
		prepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "sess-cont", "message": msg},
		})
		require.NoError(t, err)
		require.False(t, prepRes.IsError)
		prep := decodeStructured[prepareInvokeOutput](t, prepRes)

		ctrl.addTask(findTestTask{
			sessionID: "sess-cont", taskID: "task-turn-1", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, "msg-turn-1", "task-turn-1", "sess-cont", "turn 1")},
		})
		ctrl.addTask(findTestTask{
			sessionID: "sess-cont", taskID: "task-turn-2", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{
				findUserItem(0, prep.MessageID, "task-turn-2", "sess-cont", msg),
				findArtifactItem(1, "ok"),
			},
		})
		ctrl.resetCounters()

		res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "find_invocation", Arguments: findArgsFromPrep(prep),
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		got := decodeStructured[asyncTaskResult](t, res)
		assert.Equal(t, asyncTaskResult{
			Kind:      "task",
			SessionID: "sess-cont",
			ContextID: "sess-cont",
			TaskID:    "task-turn-2",
			MessageID: prep.MessageID,
			State:     "TASK_STATE_COMPLETED",
		}, got)
		assert.Equal(t, int32(1), ctrl.initCalls.Load())
		assert.Zero(t, ctrl.listSessionsCalls.Load(), "continuation lookup must not call list_sessions")
		assert.Equal(t, []string{"sess-cont", "sess-cont"}, ctrl.scannedSessions())
	})

	t.Run("list_tasks with truncated and clipped summaries still recovers cleanly via get_task", func(t *testing.T) {
		ctrl := newFindTestController(t)
		ctrl.addSession(findTestSession{
			id: "sess-clipped", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
		})
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)

		const msg = "clipped preview prompt"
		prepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": msg},
		})
		require.NoError(t, err)
		require.False(t, prepRes.IsError)
		prep := decodeStructured[prepareInvokeOutput](t, prepRes)

		ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
			writeResult(w, req.ID, map[string]any{
				"content": []any{},
				"structuredContent": map[string]any{
					"session_id":      "sess-clipped",
					"total_size":      1,
					"next_page_token": "",
					"truncated":       true,
					"tasks": []map[string]any{{
						"task_id": "task-clipped-1",
						"state":   "TASK_STATE_COMPLETED",
						"user":    "clipped...",
						"clipped": true,
					}},
				},
			})
			return true
		}
		ctrl.addTask(findTestTask{
			sessionID: "sess-clipped", taskID: "task-clipped-1", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{
				findUserItem(0, prep.MessageID, "task-clipped-1", "sess-clipped", msg),
				findArtifactItem(1, "full reply"),
			},
		})

		res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "find_invocation", Arguments: findArgsFromPrep(prep),
		})
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res)
		got := decodeStructured[asyncTaskResult](t, res)
		assert.Equal(t, asyncTaskResult{
			Kind:      "task",
			SessionID: "sess-clipped",
			ContextID: "sess-clipped",
			TaskID:    "task-clipped-1",
			MessageID: prep.MessageID,
			State:     "TASK_STATE_COMPLETED",
		}, got)
	})

	t.Run("static validation, clock, principal, origin and binding mismatches make 0 upstream calls", func(t *testing.T) {
		nowVal := fixedNow
		currentUID := testTokenA + "-uid"
		reviewFn := func(ctx context.Context, token, audience string) (Identity, error) {
			id, err := fixtureReview(ctx, token, audience)
			if err == nil && token == testTokenA {
				id.User.UID = currentUID
			}
			return id, err
		}
		ctrl := newFindTestController(t)
		ctrl.addSession(findTestSession{
			id: "sess-a", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
		})
		edge := newAsyncFilter(t, reviewFn, ctrl, func() time.Time { return nowVal })
		a := connectFixture(t, edge, testTokenA)
		b := connectFixture(t, edge, testTokenB)

		freshPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "fresh msg"},
		})
		require.NoError(t, err)
		freshPrep := decodeStructured[prepareInvokeOutput](t, freshPrepRes)

		contPrepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "prepare_invoke", Arguments: map[string]any{"session_id": "sess-a", "message": "cont msg"},
		})
		require.NoError(t, err)
		contPrep := decodeStructured[prepareInvokeOutput](t, contPrepRes)

		flipLastHex := func(s string) string {
			if s[len(s)-1] == '0' {
				return s[:len(s)-1] + "1"
			}
			return s[:len(s)-1] + "0"
		}

		for _, tc := range []struct {
			name     string
			session  *mcp.ClientSession
			mutate   func(args map[string]any)
			useCont  bool
			setup    func()
			cleanup  func()
			wantCode string
		}{
			{
				name:    "unadmitted agent",
				session: a,
				mutate: func(args map[string]any) {
					args["agent"] = map[string]any{"namespace": agentNamespace, "name": "private"}
				},
				wantCode: "permission_denied",
			},
			{
				name:     "wrong namespace",
				session:  a,
				mutate:   func(args map[string]any) { args["agent"] = map[string]any{"namespace": "other", "name": "review"} },
				wantCode: "permission_denied",
			},
			{
				name:     "malformed message_id",
				session:  a,
				mutate:   func(args map[string]any) { args["message_id"] = "msg-not-ddm" },
				wantCode: "invalid_argument",
			},
			{
				name:     "malformed session_id",
				session:  a,
				mutate:   func(args map[string]any) { args["session_id"] = "bad/session" },
				wantCode: "invalid_argument",
			},
			{
				name:     "malformed expected_principal_fingerprint",
				session:  a,
				mutate:   func(args map[string]any) { args["expected_principal_fingerprint"] = "NOTHEX16" },
				wantCode: "invalid_argument",
			},
			{
				name:     "uppercase expected_content_sha256",
				session:  a,
				mutate:   func(args map[string]any) { args["expected_content_sha256"] = strings.ToUpper(freshPrep.ContentSHA256) },
				wantCode: "invalid_argument",
			},
			{
				name:     "expired over 24h",
				session:  a,
				setup:    func() { nowVal = fixedNow.Add(asyncMessageMaxAge + time.Second) },
				cleanup:  func() { nowVal = fixedNow },
				wantCode: "outcome_unknown",
			},
			{
				name:     "future skewed over 5m",
				session:  a,
				setup:    func() { nowVal = fixedNow.Add(-asyncMessageMaxSkew - time.Second) },
				cleanup:  func() { nowVal = fixedNow },
				wantCode: "outcome_unknown",
			},
			{
				name:     "changed publicOrigin",
				session:  a,
				setup:    func() { edge.publicOrigin = "https://other.example.test" },
				cleanup:  func() { edge.publicOrigin = "https://reviews.example.test" },
				wantCode: "outcome_unknown",
			},
			{
				name:     "changed username (foreign caller with owner receipt)",
				session:  b,
				wantCode: "outcome_unknown",
			},
			{
				name:     "recreated SA UID",
				session:  a,
				setup:    func() { currentUID = "recreated-uid" },
				cleanup:  func() { currentUID = testTokenA + "-uid" },
				wantCode: "outcome_unknown",
			},
			{
				name:     "scope substitution omitting session_id on continuation",
				session:  a,
				useCont:  true,
				mutate:   func(args map[string]any) { delete(args, "session_id") },
				wantCode: "outcome_unknown",
			},
			{
				name:     "scope substitution adding session_id on fresh",
				session:  a,
				mutate:   func(args map[string]any) { args["session_id"] = "sess-a" },
				wantCode: "outcome_unknown",
			},
			{
				name:     "scope substitution changing session_id",
				session:  a,
				useCont:  true,
				mutate:   func(args map[string]any) { args["session_id"] = "sess-other" },
				wantCode: "outcome_unknown",
			},
			{
				name:     "wrong agent",
				session:  a,
				mutate:   func(args map[string]any) { args["agent"] = sample },
				wantCode: "outcome_unknown",
			},
			{
				name:     "tampered expected_content_sha256",
				session:  a,
				mutate:   func(args map[string]any) { args["expected_content_sha256"] = flipLastHex(freshPrep.ContentSHA256) },
				wantCode: "outcome_unknown",
			},
			{
				name:     "tampered bind16",
				session:  a,
				mutate:   func(args map[string]any) { args["message_id"] = flipLastHex(freshPrep.MessageID) },
				wantCode: "outcome_unknown",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl.resetCounters()
				if tc.setup != nil {
					tc.setup()
				}
				if tc.cleanup != nil {
					defer tc.cleanup()
				}
				base := freshPrep
				if tc.useCont {
					base = contPrep
				}
				args := findArgsFromPrep(base)
				if tc.mutate != nil {
					tc.mutate(args)
				}
				res, err := tc.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "find_invocation", Arguments: args})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				assert.Zero(t, ctrl.totalRequests.Load(), "must make 0 upstream calls")
			})
		}
	})

	t.Run("foreign continuation session and agent mismatch return outcome_unknown", func(t *testing.T) {
		ctrl := newFindTestController(t)
		ctrl.addSession(findTestSession{
			id: "sess-a", ownerToken: testTokenA, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
		})
		ctrl.addSession(findTestSession{
			id: "sess-sample", ownerToken: testTokenA, agent: "kagent/sample",
			state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339),
		})
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		a := connectFixture(t, edge, testTokenA)
		b := connectFixture(t, edge, testTokenB)

		// Caller B crafts a self-consistent binding for Caller A's session_id -> get_session returns not_found -> outcome_unknown.
		idB := makeTestIdentity(testOther, testTokenB+"-uid")
		bMsgID, bFP, bHash, _, err := mintAsyncMessageID(fixedNow, edge.publicOrigin, idB, agentRef{agentNamespace, "review"}, sessionScope("sess-a"), "probe")
		require.NoError(t, err)
		res, err := b.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "find_invocation",
			Arguments: map[string]any{
				"message_id":                     bMsgID,
				"agent":                          review,
				"session_id":                     "sess-a",
				"expected_principal_fingerprint": bFP,
				"expected_content_sha256":        bHash,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])

		// Caller A claims agent=review for a session that actually belongs to kagent/sample -> outcome_unknown.
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		aMsgID, aFP, aHash, _, err := mintAsyncMessageID(fixedNow, edge.publicOrigin, idA, agentRef{agentNamespace, "review"}, sessionScope("sess-sample"), "probe")
		require.NoError(t, err)
		res, err = a.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "find_invocation",
			Arguments: map[string]any{
				"message_id":                     aMsgID,
				"agent":                          review,
				"session_id":                     "sess-sample",
				"expected_principal_fingerprint": aFP,
				"expected_content_sha256":        aHash,
			},
		})
		require.NoError(t, err)
		assert.True(t, res.IsError)
		assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
	})

	t.Run("zero matches, duplicate matches, omitted_bytes, content/part/metadata tamper and upstream errors fail closed to outcome_unknown", func(t *testing.T) {
		const msg = "exact user prompt"
		type caseSetup func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput)

		for _, tc := range []struct {
			name    string
			useCont bool
			setup   caseSetup
		}{
			{
				name:  "zero matches fresh",
				setup: func(*findTestController, *filter, prepareInvokeOutput) {},
			},
			{
				name:    "zero matches continuation",
				useCont: true,
				setup:   func(*findTestController, *filter, prepareInvokeOutput) {},
			},
			{
				name: "duplicate match within same task",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{
							findUserItem(0, prep.MessageID, "task-1", "sess-1", msg),
							findUserItem(1, prep.MessageID, "task-1", "sess-1", msg),
						},
					})
				},
			},
			{
				name: "duplicate match across two tasks in same session",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-2", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-2", "sess-1", msg)},
					})
				},
			},
			{
				name: "duplicate match across two sessions",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addSession(findTestSession{id: "sess-2", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.addTask(findTestTask{
						sessionID: "sess-2", taskID: "task-2", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-2", "sess-2", msg)},
					})
				},
			},
			{
				name: "omitted_bytes > 0 in task timeline",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{
							findUserItem(0, prep.MessageID, "task-1", "sess-1", msg),
							{"index": 1, "omitted_bytes": 512},
						},
					})
				},
			},
			{
				name: "digest mismatch on matching message_id",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg+" ")},
					})
				},
			},
			{
				name: "mismatched message taskId",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-other", "sess-1", msg)},
					})
				},
			},
			{
				name: "mismatched message contextId",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-other", msg)},
					})
				},
			},
			{
				name: "multi-part user message",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg}, {"text": "extra"}},
							},
						}},
					})
				},
			},
			{
				name: "non-text data part on user message",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg, "data": map[string]any{"k": "v"}}},
							},
						}},
					})
				},
			},
			{
				name: "non-text raw part on user message",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg, "raw": "AQID"}},
							},
						}},
					})
				},
			},
			{
				name: "non-text url part on user message",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg, "url": "https://example.invalid/x"}},
							},
						}},
					})
				},
			},
			{
				name: "null raw field on user message part",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg, "raw": nil}},
							},
						}},
					})
				},
			},
			{
				name: "null url field on user message part",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{{
							"index": 0,
							"message": map[string]any{
								"messageId": prep.MessageID,
								"role":      "ROLE_USER",
								"parts":     []map[string]any{{"text": msg, "url": nil}},
							},
						}},
					})
				},
			},
			{
				name: "empty timeline item with neither message nor artifact",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{
							findUserItem(0, prep.MessageID, "task-1", "sess-1", msg),
							{"index": 1},
						},
					})
				},
			},
			{
				name: "dual message and artifact timeline item",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					dual := findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)
					dual["artifact"] = map[string]any{"parts": []map[string]any{{"text": "unexpected"}}}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{dual},
					})
				},
			},
			{
				name: "list_tasks exceeds maxTaskPages*findTasksPageSize cap",
				setup: func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput) {
					edge.findMaxTaskPages = 1
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						tasks := make([]map[string]any, 0, findTasksPageSize+1)
						for i := range findTasksPageSize + 1 {
							tasks = append(tasks, map[string]any{"task_id": "task-" + strconv.Itoa(i)})
						}
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      len(tasks),
								"next_page_token": "",
								"tasks":           tasks,
							},
						})
						return true
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-0", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-0", "sess-1", msg)},
					})
				},
			},
			{
				name: "list_tasks dropped page total_size mismatch",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      2,
								"next_page_token": "",
								"tasks":           []map[string]any{{"task_id": "task-1"}},
							},
						})
						return true
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "list_tasks negative total_size",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      -1,
								"next_page_token": "",
								"tasks":           []map[string]any{},
							},
						})
						return true
					}
				},
			},
			{
				name: "list_tasks contradictory total_size zero with one matching task",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      0,
								"next_page_token": "",
								"tasks":           []map[string]any{{"task_id": "task-1"}},
							},
						})
						return true
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "list_tasks decreasing total_size across pages",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args taskListInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.PageToken == "" {
							writeResult(w, req.ID, map[string]any{
								"content": []any{},
								"structuredContent": map[string]any{
									"session_id":      "sess-1",
									"total_size":      2,
									"next_page_token": "p2",
									"tasks":           []map[string]any{{"task_id": "task-1"}},
								},
							})
							return true
						}
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      1,
								"next_page_token": "",
								"tasks":           []map[string]any{},
							},
						})
						return true
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "subsequent list_sessions page omits sessions field",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args sessionListInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.PageToken == "" {
							writeResult(w, req.ID, map[string]any{
								"content": []any{},
								"structuredContent": map[string]any{
									"sessions":        []map[string]any{{"id": "sess-1", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)}},
									"next_page_token": "p2",
								},
							})
							return true
						}
						writeResult(w, req.ID, map[string]any{
							"content":           []any{},
							"structuredContent": map[string]any{},
						})
						return true
					}
				},
			},
			{
				name: "subsequent list_sessions page returns null sessions",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args sessionListInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.PageToken == "" {
							writeResult(w, req.ID, map[string]any{
								"content": []any{},
								"structuredContent": map[string]any{
									"sessions":        []map[string]any{{"id": "sess-1", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)}},
									"next_page_token": "p2",
								},
							})
							return true
						}
						writeResult(w, req.ID, map[string]any{
							"content":           []any{},
							"structuredContent": map[string]any{"sessions": nil},
						})
						return true
					}
				},
			},
			{
				name: "second session list_tasks omits tasks and total_size after earlier match",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addSession(findTestSession{id: "sess-2", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args taskListInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.SessionID == "sess-2" {
							writeResult(w, req.ID, map[string]any{
								"content":           []any{},
								"structuredContent": map[string]any{"session_id": "sess-2"},
							})
							return true
						}
						return false
					}
				},
			},
			{
				name: "second session list_tasks omits tasks with total_size present after earlier match",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addSession(findTestSession{id: "sess-2", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args taskListInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.SessionID == "sess-2" {
							writeResult(w, req.ID, map[string]any{
								"content":           []any{},
								"structuredContent": map[string]any{"session_id": "sess-2", "total_size": 0},
							})
							return true
						}
						return false
					}
				},
			},
			{
				name: "second task get_task omits total_items and from_item after earlier match",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-2", state: "TASK_STATE_COMPLETED",
					})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args taskInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.TaskID == "task-2" {
							writeResult(w, req.ID, map[string]any{
								"content": []any{},
								"structuredContent": map[string]any{
									"session_id": "sess-1",
									"task_id":    "task-2",
									"state":      "TASK_STATE_COMPLETED",
								},
							})
							return true
						}
						return false
					}
				},
			},
			{
				name: "timeline item omits index at index 0",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					noIndexItem := findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)
					delete(noIndexItem, "index")
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{noIndexItem},
					})
				},
			},
			{
				name: "session page cap truncation",
				setup: func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput) {
					edge.findMaxSessionPages = 2
					ctrl.sessionPageSize = 1
					for i := 1; i <= 3; i++ {
						sid := "sess-" + strconv.Itoa(i)
						ctrl.addSession(findTestSession{id: sid, ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "maxFindSessions exceeded",
				setup: func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput) {
					edge.findMaxSessions = 2
					for i := 1; i <= 3; i++ {
						sid := "sess-" + strconv.Itoa(i)
						ctrl.addSession(findTestSession{id: sid, ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					}
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "duplicate list_sessions next_page_token loop",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"sessions":        []map[string]any{{"id": "sess-1", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)}},
								"next_page_token": "loop-tok",
							},
						})
						return true
					}
				},
			},
			{
				name: "invalid session ID in list_sessions",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "bad/session", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
				},
			},
			{
				name: "missing agent in list_sessions",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-no-agent", ownerToken: testTokenA, agent: "", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
				},
			},
			{
				name: "invalid created_at in list_sessions",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-bad-ts", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: "not-a-timestamp"})
				},
			},
			{
				name: "list_sessions tool error",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"isError": true,
							"_meta":   map[string]string{kagentErrorCode: "internal"},
							"content": []any{map[string]string{"type": "text", "text": "raw controller failure"}},
						})
						return true
					}
				},
			},
			{
				name: "list_sessions transport error",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.onListSessions = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
						http.Error(w, "upstream down", http.StatusBadGateway)
						return true
					}
				},
			},
			{
				name: "task page cap truncation",
				setup: func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput) {
					edge.findMaxTaskPages = 1
					ctrl.taskPageSize = 1
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED", items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)}})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-2", state: "TASK_STATE_COMPLETED", items: []map[string]any{findUserItem(0, "other", "task-2", "sess-1", "other")}})
				},
			},
			{
				name: "duplicate list_tasks next_page_token loop",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id":      "sess-1",
								"total_size":      1,
								"next_page_token": "dup-tok",
								"tasks":           []map[string]any{{"task_id": "task-1"}},
							},
						})
						return true
					}
				},
			},
			{
				name: "list_tasks mismatched session_id",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id": "sess-wrong",
								"total_size": 0,
								"tasks":      []map[string]any{},
							},
						})
						return true
					}
				},
			},
			{
				name: "list_tasks invalid task_id",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "bad/task", state: "TASK_STATE_COMPLETED"})
				},
			},
			{
				name: "list_tasks transport error",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
						http.Error(w, "upstream down", http.StatusBadGateway)
						return true
					}
				},
			},
			{
				name: "timeline page cap truncation",
				setup: func(ctrl *findTestController, edge *filter, prep prepareInvokeOutput) {
					edge.findMaxTimelinePages = 1
					ctrl.timelinePageSize = 1
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{
							findUserItem(0, prep.MessageID, "task-1", "sess-1", msg),
							findArtifactItem(1, "reply"),
						},
					})
				},
			},
			{
				name: "get_task invalid state",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_BOGUS",
						items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "get_task shrinking total_items across pages",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING"})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, rawArgs json.RawMessage) bool {
						var args taskInput
						require.NoError(t, json.Unmarshal(rawArgs, &args))
						if args.FromItem == 0 {
							writeResult(w, req.ID, map[string]any{
								"content": []any{},
								"structuredContent": map[string]any{
									"session_id": "sess-1", "task_id": "task-1", "state": "TASK_STATE_WORKING",
									"total_items": 3, "from_item": 0, "next_item": 1, "truncated": true,
									"items": []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
								},
							})
							return true
						}
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id": "sess-1", "task_id": "task-1", "state": "TASK_STATE_COMPLETED",
								"total_items": 2, "from_item": 1, "next_item": 0, "truncated": false,
								"items": []map[string]any{findArtifactItem(1, "done")},
							},
						})
						return true
					}
				},
			},
			{
				name: "get_task non-sequential item index",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{
						sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED",
						items: []map[string]any{findUserItem(2, prep.MessageID, "task-1", "sess-1", msg)},
					})
				},
			},
			{
				name: "get_task truncated true with next_item zero",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED"})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id": "sess-1", "task_id": "task-1", "state": "TASK_STATE_COMPLETED",
								"total_items": 1, "from_item": 0, "next_item": 0, "truncated": true,
								"items": []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
							},
						})
						return true
					}
				},
			},
			{
				name: "get_task invalid next_item cursor without truncated",
				setup: func(ctrl *findTestController, _ *filter, prep prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED"})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"content": []any{},
							"structuredContent": map[string]any{
								"session_id": "sess-1", "task_id": "task-1", "state": "TASK_STATE_COMPLETED",
								"total_items": 2, "from_item": 0, "next_item": 1, "truncated": false,
								"items": []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", msg)},
							},
						})
						return true
					}
				},
			},
			{
				name: "get_task null structuredContent",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED"})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{"content": []any{}, "structuredContent": nil})
						return true
					}
				},
			},
			{
				name: "get_task transport error",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
					ctrl.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_COMPLETED"})
					ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
						http.Error(w, "upstream down", http.StatusBadGateway)
						return true
					}
				},
			},
			{
				name: "connectMCP failure with live context",
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.onInit = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest) bool {
						http.Error(w, "init unavailable", http.StatusBadGateway)
						return true
					}
				},
			},
			{
				name:    "continuation scan failure returns outcome_unknown",
				useCont: true,
				setup: func(ctrl *findTestController, _ *filter, _ prepareInvokeOutput) {
					ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
						writeResult(w, req.ID, map[string]any{
							"isError": true,
							"_meta":   map[string]string{kagentErrorCode: "internal"},
							"content": []any{map[string]string{"type": "text", "text": "raw controller failure"}},
						})
						return true
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := newFindTestController(t)
				if tc.useCont {
					ctrl.addSession(findTestSession{id: "sess-cont", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
				}
				edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
				a := connectFixture(t, edge, testTokenA)

				prepArgs := map[string]any{"agent": review, "message": msg}
				if tc.useCont {
					prepArgs = map[string]any{"session_id": "sess-cont", "message": msg}
				}
				prepRes, err := a.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare_invoke", Arguments: prepArgs})
				require.NoError(t, err)
				require.False(t, prepRes.IsError)
				prep := decodeStructured[prepareInvokeOutput](t, prepRes)

				tc.setup(ctrl, edge, prep)

				res, err := a.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "find_invocation", Arguments: findArgsFromPrep(prep),
				})
				require.NoError(t, err)
				assert.True(t, res.IsError)
				assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
				raw, err := json.Marshal(res)
				require.NoError(t, err)
				assert.NotContains(t, string(raw), "raw controller failure")
			})
		}
	})

	t.Run("direct call fail-closed and mid-scan context cancellation/deadline return 502 and 504 on both versions", func(t *testing.T) {
		ctrl := newFindTestController(t)
		edge := newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow })
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		validInput := findInvocationInput{
			MessageID:                    "ddm-1766059200-00112233445566778899aabbccddeeff-0123456789abcdef",
			Agent:                        agentRef{Namespace: agentNamespace, Name: "review"},
			ExpectedPrincipalFingerprint: principalFingerprint(edge.publicOrigin, idA),
			ExpectedContentSHA256:        contentSHA256("hi"),
		}

		// Missing identity, missing bearer, and pre-canceled direct call return errBackend.
		_, _, err := edge.findInvocation(context.WithValue(t.Context(), bearerKey{}, testTokenA), nil, validInput)
		require.ErrorIs(t, err, errBackend)
		_, _, err = edge.findInvocation(context.WithValue(t.Context(), identityKey{}, idA), nil, validInput)
		require.ErrorIs(t, err, errBackend)
		canceledDirect, stopDirect := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, idA))
		stopDirect()
		_, _, err = edge.findInvocation(canceledDirect, nil, validInput)
		require.ErrorIs(t, err, errBackend)

		for _, version := range []string{"2026-07-28", "2025-06-18"} {
			for _, stage := range []struct {
				name       string
				useCont    bool
				cancelOnly bool
			}{
				{"connectMCP", false, false},
				{"after_connectMCP_fresh", false, true},
				{"after_connectMCP_cont", true, true},
				{"get_session", true, false},
				{"list_sessions", false, false},
				{"list_tasks", false, false},
				{"get_task", false, false},
				{"cont_list_tasks", true, false},
				{"after_list_sessions_before_scan", false, true},
			} {
				for _, mode := range []struct {
					name     string
					deadline bool
					wantCode int
					wantBody string
				}{
					{"cancel", false, http.StatusBadGateway, "Bad Gateway\n"},
					{"deadline", true, http.StatusGatewayTimeout, "Gateway Timeout\n"},
				} {
					if stage.cancelOnly && mode.deadline {
						continue
					}
					t.Run(version+"/"+stage.name+"/"+mode.name, func(t *testing.T) {
						c := newFindTestController(t)
						c.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: fixedNow.Format(time.RFC3339)})
						c.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING", items: []map[string]any{findUserItem(0, "other", "task-1", "sess-1", "other")}})
						f := newAsyncFilter(t, fixtureReview, c, func() time.Time { return fixedNow })

						sessID := ""
						if stage.useCont {
							sessID = "sess-1"
						}
						msgID, fp, hash, _, err := mintAsyncMessageID(fixedNow, f.publicOrigin, idA, agentRef{agentNamespace, "review"}, sessionScope(sessID), "ctx check")
						require.NoError(t, err)
						args := map[string]any{
							"message_id":                     msgID,
							"agent":                          review,
							"expected_principal_fingerprint": fp,
							"expected_content_sha256":        hash,
						}
						if sessID != "" {
							args["session_id"] = sessID
						}

						var (
							ctx         context.Context
							cancel      context.CancelFunc
							hookEntered atomic.Bool
						)
						if mode.deadline {
							// The deadline fires from inside the hook, never on a timer, so a slow machine
							// cannot expire it before the selected stage is reached.
							ctx, cancel = newLateDeadlineContext(t)
						} else {
							ctx, cancel = context.WithCancel(t.Context())
						}
						defer cancel()

						abortHook := func(r *http.Request) {
							hookEntered.Store(true)
							cancel()
							<-r.Context().Done()
						}
						switch stage.name {
						case "connectMCP":
							c.onInit = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest) bool {
								abortHook(r)
								return true
							}
						case "after_connectMCP_fresh", "after_connectMCP_cont":
							c.onInitialized = func() {
								hookEntered.Store(true)
								cancel()
							}
						case "get_session":
							c.onGetSession = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
								abortHook(r)
								return true
							}
						case "list_sessions":
							c.onListSessions = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
								abortHook(r)
								return true
							}
						case "list_tasks", "cont_list_tasks":
							c.onListTasks = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
								abortHook(r)
								return true
							}
						case "get_task":
							c.onGetTask = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, _ string, _ json.RawMessage) bool {
								abortHook(r)
								return true
							}
						case "after_list_sessions_before_scan":
							c.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
								hookEntered.Store(true)
								writeResult(w, req.ID, map[string]any{
									"content": []any{},
									"structuredContent": map[string]any{
										"sessions": []map[string]any{{"id": "sess-1", "agent": "kagent/review", "created_at": fixedNow.Format(time.RFC3339)}},
									},
								})
								cancel()
								return true
							}
						}

						w := httptest.NewRecorder()
						f.ServeHTTP(w, mcpToolCallRequest(t, version, testTokenA, "find_invocation", args).WithContext(ctx))
						require.True(t, hookEntered.Load(), "selected upstream stage hook must execute")
						assert.Equal(t, mode.wantCode, w.Code)
						assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
						assert.Equal(t, mode.wantBody, w.Body.String())
						if stage.name == "after_connectMCP_fresh" || stage.name == "after_connectMCP_cont" {
							c.mu.Lock()
							assert.Empty(t, c.toolNames, "must not call get_session or list_sessions when canceled right after connectMCP")
							c.mu.Unlock()
						}
					})
				}
			}
		}
	})

	t.Run("async invoke_agent continuation cancellation and deadline during ownership checks block SendMessage", func(t *testing.T) {
		idA := makeTestIdentity(testSubject, testTokenA+"-uid")
		for _, version := range []string{"2026-07-28", "2025-06-18"} {
			for _, stage := range []string{"get_session", "authorizeSend_ListTasks"} {
				for _, mode := range []struct {
					name     string
					deadline bool
					wantCode int
					wantBody string
				}{
					{"cancel", false, http.StatusBadGateway, "Bad Gateway\n"},
					{"deadline", true, http.StatusGatewayTimeout, "Gateway Timeout\n"},
				} {
					t.Run(version+"/"+stage+"/"+mode.name, func(t *testing.T) {
						var (
							ctx         context.Context
							cancel      context.CancelFunc
							hookEntered atomic.Bool
						)
						if mode.deadline {
							// The deadline fires from inside the hook, never on a timer, so a slow machine
							// cannot expire it before the selected stage is reached.
							ctx, cancel = newLateDeadlineContext(t)
						} else {
							ctx, cancel = context.WithCancel(t.Context())
						}
						defer cancel()

						ctrl := newAsyncTestController(t)
						upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if stage == "get_session" && r.URL.Path == "/mcp" {
								raw, err := io.ReadAll(r.Body)
								if err != nil {
									return
								}
								r.Body = io.NopCloser(bytes.NewReader(raw))
								var env struct {
									Method string `json:"method"`
									Params struct {
										Name string `json:"name"`
									} `json:"params"`
								}
								_ = json.Unmarshal(raw, &env)
								if env.Method == "tools/call" && env.Params.Name == "get_session" {
									hookEntered.Store(true)
									cancel()
									<-r.Context().Done()
									return
								}
							}
							if stage == "authorizeSend_ListTasks" && r.URL.Path != "/mcp" {
								raw, err := io.ReadAll(r.Body)
								if err != nil {
									return
								}
								r.Body = io.NopCloser(bytes.NewReader(raw))
								var req rpcRequest
								_ = json.Unmarshal(raw, &req)
								if req.Method == "ListTasks" {
									hookEntered.Store(true)
									cancel()
									<-r.Context().Done()
									return
								}
							}
							ctrl.ServeHTTP(w, r)
						})

						f := newAsyncFilter(t, fixtureReview, upstream, func() time.Time { return fixedNow })
						msgID, _, _, _, err := mintAsyncMessageID(fixedNow, f.publicOrigin, idA, agentRef{agentNamespace, "review"}, sessionScope("session-a"), "follow up")
						require.NoError(t, err)

						w := httptest.NewRecorder()
						f.ServeHTTP(w, mcpToolCallRequest(t, version, testTokenA, "invoke_agent", map[string]any{
							"session_id":         "session-a",
							"message":            "follow up",
							"message_id":         msgID,
							"return_immediately": true,
						}).WithContext(ctx))

						require.True(t, hookEntered.Load(), "selected ownership-check hook must execute")
						assert.Equal(t, mode.wantCode, w.Code)
						assert.Equal(t, "private, no-store", w.Result().Header.Get("Cache-Control"))
						assert.Equal(t, mode.wantBody, w.Body.String())
						assert.Zero(t, ctrl.sendCount.Load(), "SendMessage must not dispatch after ownership-check abort")
					})
				}
			}
		}
	})
}

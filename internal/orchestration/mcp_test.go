package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
					return nil, &agentListOutput{Agents: []agentRef{{Namespace: agentNamespace, Name: "review"}}}, nil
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
						ctx, cancel = context.WithTimeout(t.Context(), time.Second)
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
					if !mode.deadline {
						cancel()
					}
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
						ctx, cancel = context.WithTimeout(t.Context(), time.Second)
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
					if !mode.deadline {
						cancel()
					}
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
							ctx, cancel = context.WithTimeout(t.Context(), time.Second)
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
						if !mode.deadline {
							cancel()
						}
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

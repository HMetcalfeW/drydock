package orchestration

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capacityUpstream is a controller MCP whose invoke_agent returns a chosen result and counts every call, so a
// test can prove that a refusal never leads to a second send.
type capacityUpstream struct {
	handler     http.Handler
	invokeCalls atomic.Int32
}

func newCapacityUpstream(t *testing.T, result func() *mcp.CallToolResult) *capacityUpstream {
	t.Helper()
	u := &capacityUpstream{}
	server := mcp.NewServer(&mcp.Implementation{Name: "capacity-controller", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "get_session"}, func(_ context.Context, _ *mcp.CallToolRequest, input lookupInput) (*mcp.CallToolResult, any, error) {
		return nil, lookupOutput{sessionMetadata{input.ID, "kagent/review"}}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "invoke_agent"}, func(_ context.Context, _ *mcp.CallToolRequest, _ invokeInput) (*mcp.CallToolResult, any, error) {
		u.invokeCalls.Add(1)
		return result(), nil, nil
	})
	u.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	return u
}

func (u *capacityUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.handler.ServeHTTP(w, r)
}

func textFailure(text, code string) *mcp.CallToolResult {
	res := &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	if code != "" {
		res.Meta = mcp.Meta{kagentErrorCode: code}
	}
	return res
}

func TestSyncInvokeNotAccepted(t *testing.T) {
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	const wantWithID = "input was not accepted by this call (for example, the worker pool is full); an earlier send " +
		"under the same message_id may still be running, and this path cannot reconcile it: check list_sessions, " +
		"list_tasks and get_task by hand. Retry only with the same message_id and message bytes, after a person " +
		"approves, and never with a new message_id"
	const wantNoID = "input was not accepted by this call (for example, the worker pool is full); this call carried no " +
		"message_id, so there is no ID to repeat: any retry is a new, separately billed run that a person decides on"

	call := func(t *testing.T, result func() *mcp.CallToolResult, args map[string]any) (*mcp.CallToolResult, *capacityUpstream) {
		t.Helper()
		upstream := newCapacityUpstream(t, result)
		session := connectFixture(t, newAsyncFilter(t, fixtureReview, upstream, nil), testTokenA)
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: args})
		require.NoError(t, err)
		return res, upstream
	}
	fresh := map[string]any{"agent": review, "message": "review this patch", "message_id": "client-msg-1"}
	freshNoID := map[string]any{"agent": review, "message": "review this patch"}
	continued := map[string]any{"session_id": "session-a", "message": "and again", "message_id": "client-msg-2"}
	continuedNoID := map[string]any{"session_id": "session-a", "message": "and again"}

	t.Run("the controller's refusal maps to not_accepted on every sync form", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			args        map[string]any
			text        string
			wantMessage string
		}{
			{"fresh session with a message_id", fresh, notAcceptedText, wantWithID},
			{"fresh session without a message_id", freshNoID, notAcceptedText, wantNoID},
			{"continued session with a message_id", continued, notAcceptedText, wantWithID},
			{"continued session without a message_id", continuedNoID, notAcceptedText, wantNoID},
			{"surrounding whitespace", fresh, "  " + notAcceptedText + "\n", wantWithID},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, upstream := call(t, func() *mcp.CallToolResult { return textFailure(tc.text, "") }, tc.args)
				assert.True(t, res.IsError)
				assert.Equal(t, "not_accepted", res.Meta[kagentErrorCode])
				require.Len(t, res.Content, 1)
				text, ok := res.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				assert.Equal(t, tc.wantMessage, text.Text)
				assert.NotContains(t, text.Text, "orchestration backend unavailable")
				assert.Equal(t, int32(1), upstream.invokeCalls.Load(), "a refusal must never trigger a second send")
			})
		}
	})

	t.Run("any other failure keeps its earlier mapping", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			result   func() *mcp.CallToolResult
			wantCode any
			wantText string
		}{
			{
				name:     "uncoded failure with other text",
				result:   func() *mcp.CallToolResult { return textFailure("session store is down", "") },
				wantCode: nil,
				wantText: "orchestration backend unavailable",
			},
			{
				name:     "the refusal text with extra words",
				result:   func() *mcp.CallToolResult { return textFailure(notAcceptedText+" (internal detail)", "") },
				wantCode: nil,
				wantText: "orchestration backend unavailable",
			},
			{
				name: "the refusal text beside a second block",
				result: func() *mcp.CallToolResult {
					res := textFailure(notAcceptedText, "")
					res.Content = append(res.Content, &mcp.TextContent{Text: "more"})
					return res
				},
				wantCode: nil,
				wantText: "orchestration backend unavailable",
			},
			{
				name:     "a coded resource_exhausted keeps its own code",
				result:   func() *mcp.CallToolResult { return textFailure(notAcceptedText, "resource_exhausted") },
				wantCode: "resource_exhausted",
				wantText: "controller rejected the request",
			},
			{
				name:     "a coded unavailable keeps its own code",
				result:   func() *mcp.CallToolResult { return textFailure("down", "unavailable") },
				wantCode: "unavailable",
				wantText: "controller rejected the request",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, upstream := call(t, tc.result, fresh)
				assert.True(t, res.IsError)
				assert.NotEqual(t, "not_accepted", res.Meta[kagentErrorCode])
				assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
				require.Len(t, res.Content, 1)
				text, ok := res.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				assert.Equal(t, tc.wantText, text.Text)
				assert.Equal(t, int32(1), upstream.invokeCalls.Load())
			})
		}
	})

	t.Run("an explicit null structured result still maps to not_accepted", func(t *testing.T) {
		res, upstream := call(t, func() *mcp.CallToolResult {
			refused := textFailure(notAcceptedText, "")
			refused.StructuredContent = json.RawMessage("null")
			return refused
		}, fresh)
		assert.True(t, res.IsError)
		assert.Equal(t, "not_accepted", res.Meta[kagentErrorCode])
		assert.Equal(t, int32(1), upstream.invokeCalls.Load())
	})

	t.Run("a success is untouched", func(t *testing.T) {
		res, upstream := call(t, func() *mcp.CallToolResult {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: notAcceptedText}}}
		}, fresh)
		assert.False(t, res.IsError)
		assert.Nil(t, res.Meta[kagentErrorCode])
		assert.Equal(t, int32(1), upstream.invokeCalls.Load())
	})

	t.Run("a failed task whose text equals the refusal keeps its references", func(t *testing.T) {
		res, _ := call(t, func() *mcp.CallToolResult {
			failed := textFailure(notAcceptedText, "")
			failed.StructuredContent = map[string]any{
				"session_id": "session-a", "context_id": "session-a", "task_id": "task-1", "state": "TASK_STATE_FAILED",
			}
			return failed
		}, fresh)
		assert.True(t, res.IsError)
		assert.Nil(t, res.Meta[kagentErrorCode])
		assert.Equal(t, "task-1", decodeStructured[failedInvocation](t, res).TaskID)
	})
}

// The return_immediately path keeps outcome_unknown for the controller's "not accepted" JSON-RPC error: kagent
// answers a repeat of a message ID whose first send is still being set up with the same error, so the filter
// cannot tell a refusal from an earlier send that may be running. The caller holds a receipt and reconciles with
// find_invocation. These tests pin that no refusal leads to a second SendMessage.
func TestAsyncNotAcceptedSendsOnce(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	review := map[string]any{"namespace": agentNamespace, "name": "review"}
	notAccepted := map[string]any{
		"code": -32004, "message": notAcceptedText,
		"data": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "KAGENT_SEND_NOT_ACCEPTED"}},
	}

	for _, tc := range []struct {
		name     string
		errObj   map[string]any
		wantCode string
	}{
		{"the capacity refusal", notAccepted, "outcome_unknown"},
		{"an internal error", map[string]any{"code": -32603, "message": "boom"}, "outcome_unknown"},
		{"a missing task", map[string]any{"code": -32001, "message": "Task not found"}, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := newAsyncTestController(t)
			ctrl.onSendMessage = func(w http.ResponseWriter, req rpcRequest, _, _ string) bool {
				writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": tc.errObj})
				return true
			}
			session := connectFixture(t, newAsyncFilter(t, fixtureReview, ctrl, func() time.Time { return fixedNow }), testTokenA)
			prep, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "prepare_invoke", Arguments: map[string]any{"agent": review, "message": "review this patch"},
			})
			require.NoError(t, err)
			msgID := decodeStructured[prepareInvokeOutput](t, prep).MessageID

			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent": review, "message": "review this patch", "message_id": msgID, "return_immediately": true,
				},
			})
			require.NoError(t, err)
			assert.True(t, res.IsError)
			assert.Equal(t, tc.wantCode, res.Meta[kagentErrorCode])
			raw, err := json.Marshal(res)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), notAcceptedText)
			assert.Equal(t, int32(1), ctrl.sendCount.Load(), "a refusal must never trigger a second send")
			assert.Equal(t, []string{"SendMessage"}, ctrl.a2aMethods())
		})
	}
}

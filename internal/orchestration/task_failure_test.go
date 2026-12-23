package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	refused429 = `llm error response (code STREAM_ERROR): "OpenAI API error: 429 Too Many Requests"`
	refused503 = `llm error response (code STREAM_ERROR): "OpenAI API error: 503 Service Unavailable"`
)

// failedTask is a get_task page of a failed task: a user message, then last.
func failedTask(last map[string]any) map[string]any {
	return map[string]any{
		"session_id": "session-a", "task_id": "task-a", "state": "TASK_STATE_FAILED", "total_items": 2, "from_item": 0,
		"items": []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "review this"), last},
	}
}

func TestTaskFailureOf(t *testing.T) {
	t.Parallel()
	agentParts := func(parts ...map[string]any) map[string]any {
		return map[string]any{"index": 1, "message": map[string]any{"role": "ROLE_AGENT", "parts": parts}}
	}
	with := func(key string, value any) map[string]any {
		task := failedTask(findAgentItem(1, refused429))
		if value == nil {
			delete(task, key)
		} else {
			task[key] = value
		}
		return task
	}
	for _, tc := range []struct {
		name string
		task map[string]any
		want string
	}{
		{"429", failedTask(findAgentItem(1, refused429)), failRateLimited},
		{"503", failedTask(findAgentItem(1, refused503)), failProviderUnavailable},
		{"another ADK code", failedTask(findAgentItem(1, `llm error response (code API_ERROR): "OpenAI API error: 429 Too Many Requests"`)), failRateLimited},
		{"completed", with("state", "TASK_STATE_COMPLETED"), ""},
		{"canceled", with("state", "TASK_STATE_CANCELED"), ""},
		{"no total_items", with("total_items", nil), ""},
		{"empty page", with("items", []map[string]any{}), ""},
		{"page ends before the last item", with("total_items", 3), ""},
		{"the refusal is not the last item", with("items", []map[string]any{findAgentItem(0, refused429), findAgentItem(1, "done")}), ""},
		{"no index", failedTask(map[string]any{"message": map[string]any{"role": "ROLE_AGENT", "parts": []map[string]any{{"text": refused429}}}}), ""},
		{"an artifact", failedTask(findArtifactItem(1, refused429)), ""},
		{"an omitted item", failedTask(map[string]any{"index": 1, "omitted_bytes": 9000}), ""},
		{"a user message", failedTask(findUserItem(1, "m-2", "task-a", "session-a", refused429)), ""},
		{"no parts", failedTask(agentParts()), ""},
		{"two text parts", failedTask(agentParts(map[string]any{"text": refused429}, map[string]any{"text": refused429})), ""},
		{"a data part", failedTask(agentParts(map[string]any{"data": map[string]any{"text": refused429}})), ""},
		{"text and data", failedTask(agentParts(map[string]any{"text": refused429, "data": 1})), ""},
		{"text and url", failedTask(agentParts(map[string]any{"text": refused429, "url": "u"})), ""},
		{"text and raw", failedTask(agentParts(map[string]any{"text": refused429, "raw": "cg=="})), ""},
		{"text after the quote", failedTask(findAgentItem(1, refused429+" please retry")), ""},
		{"trailing newline", failedTask(findAgentItem(1, refused429+"\n")), ""},
		{"text before", failedTask(findAgentItem(1, "note: "+refused429)), ""},
		{"a 500", failedTask(findAgentItem(1, `llm error response (code STREAM_ERROR): "OpenAI API error: 500 Internal Server Error"`)), ""},
		{"a lowercase code", failedTask(findAgentItem(1, `llm error response (code stream_error): "OpenAI API error: 429 Too Many Requests"`)), ""},
		{"an error inside a stream", failedTask(findAgentItem(1, `llm error response (code STREAM_ERROR): "received error while streaming: rate limit"`)), ""},
		{"only the inner text", failedTask(findAgentItem(1, "OpenAI API error: 429 Too Many Requests")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var task mcpTaskTimelineOutput
			require.True(t, decodeStructuredToolResult(&mcp.CallToolResult{StructuredContent: tc.task}, &task))
			assert.Equal(t, tc.want, taskFailureOf(task))
		})
	}
}

func TestLabelTaskFailureLeavesAnUnreadableResult(t *testing.T) {
	t.Parallel()
	unreadable := failedTask(findAgentItem(1, refused429))
	unreadable["next_item"] = "not a number"
	for _, tc := range []struct {
		name   string
		result *mcp.CallToolResult
	}{
		{"does not decode", &mcp.CallToolResult{StructuredContent: unreadable}},
		{"no structured content", &mcp.CallToolResult{}},
		{"a tool error", &mcp.CallToolResult{IsError: true, StructuredContent: failedTask(findAgentItem(1, refused429))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := *tc.result
			labelTaskFailure(tc.result)
			assert.Equal(t, before, *tc.result)
		})
	}
	t.Run("nil", func(t *testing.T) {
		t.Parallel()
		assert.NotPanics(t, func() { labelTaskFailure(nil) })
	})
	t.Run("existing meta is kept", func(t *testing.T) {
		t.Parallel()
		result := &mcp.CallToolResult{Meta: mcp.Meta{"other": "x"}, StructuredContent: failedTask(findAgentItem(1, refused503))}
		labelTaskFailure(result)
		assert.Equal(t, mcp.Meta{"other": "x", taskFailureMeta: failProviderUnavailable}, result.Meta)
	})
}

func TestGetTaskLabelsARefusedModelCall(t *testing.T) {
	t.Parallel()
	const controllerText = "the controller's own text,  unchanged"
	for _, tc := range []struct {
		name string
		last string
		code string
	}{
		{"429", refused429, failRateLimited},
		{"503", refused503, failProviderUnavailable},
		{"another failure", "llm error response (code STREAM_ERROR): \"connection reset\"", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := failedTask(findAgentItem(1, tc.last))
			ctrl := newFindTestController(t)
			ctrl.addSession(findTestSession{id: "session-a", ownerToken: testTokenA, agent: "kagent/review"})
			reply := func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
				writeResult(w, req.ID, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": controllerText}}, "structuredContent": page,
				})
				return true
			}
			ctrl.onGetTask, ctrl.onListTasks = reply, reply
			session := connectFixture(t, fixtureFilter(t, fixtureReview, ctrl.ServeHTTP), testTokenA)
			want, err := json.Marshal(page)
			require.NoError(t, err)

			for _, call := range []struct {
				tool string
				args map[string]any
				code string
			}{
				{"get_task", map[string]any{"session_id": "session-a", "task_id": "task-a"}, tc.code},
				{"list_tasks", map[string]any{"session_id": "session-a"}, ""},
			} {
				result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: call.tool, Arguments: call.args})
				require.NoError(t, err)
				assert.False(t, result.IsError, "the read succeeded")
				got, err := json.Marshal(result.StructuredContent)
				require.NoError(t, err)
				assert.JSONEq(t, string(want), string(got), "the structured content is the controller's")
				require.NotEmpty(t, result.Content)
				assert.Equal(t, &mcp.TextContent{Text: controllerText}, result.Content[0])
				if call.code == "" {
					assert.Len(t, result.Content, 1, call.tool)
					assert.NotContains(t, result.Meta, taskFailureMeta, call.tool)
					continue
				}
				assert.Equal(t, call.code, result.Meta[taskFailureMeta])
				require.Len(t, result.Content, 2)
				assert.Equal(t, &mcp.TextContent{Text: taskFailureText[call.code]}, result.Content[1])
				assert.Contains(t, taskFailureText[call.code], call.code+": ")
				assert.Contains(t, taskFailureText[call.code], "nothing was sent again")
			}
		})
	}
}

func TestGetTaskFromItemPastTheEnd(t *testing.T) {
	t.Parallel()
	text := func(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }
	exact := fmt.Sprintf("from_item %d is past the task's %d items", 48, 42)
	for _, tc := range []struct {
		name  string
		reply map[string]any
		code  any
		want  string
	}{
		{
			"past the end", map[string]any{"isError": true, "content": text(exact)},
			"invalid_argument", "from_item 48 is past the task's last item: the task has 42 items, numbered 0 to 41",
		},
		{
			"past the end of no items",
			map[string]any{"isError": true, "content": text("from_item 48 is past the task's 0 items")},
			"invalid_argument", "from_item 48 is past the task's last item: the task has no items",
		},
		{
			"a count that is no number",
			map[string]any{"isError": true, "content": text("from_item 48 is past the task's many items")},
			nil, errBackend.Error(),
		},
		{
			"a count too large",
			map[string]any{"isError": true, "content": text("from_item 48 is past the task's 99999999999999999999 items")},
			nil, errBackend.Error(),
		},
		{"another from_item", map[string]any{"isError": true, "content": text("from_item 47 is past the task's 42 items")}, nil, errBackend.Error()},
		{"more text", map[string]any{"isError": true, "content": text(exact + " and more")}, nil, errBackend.Error()},
		{"two blocks", map[string]any{"isError": true, "content": append(text(exact), text(exact)...)}, nil, errBackend.Error()},
		{"not text", map[string]any{"isError": true, "content": []any{map[string]any{"type": "image", "data": "", "mimeType": "image/png"}}}, nil, errBackend.Error()},
		{
			"with an error code",
			map[string]any{"isError": true, "content": text(exact), "_meta": map[string]any{kagentErrorCode: "internal"}},
			"internal", "controller rejected the request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := newFindTestController(t)
			ctrl.addSession(findTestSession{id: "session-a", ownerToken: testTokenA, agent: "kagent/review"})
			ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
				writeResult(w, req.ID, tc.reply)
				return true
			}
			session := connectFixture(t, fixtureFilter(t, fixtureReview, ctrl.ServeHTTP), testTokenA)
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name: "get_task", Arguments: map[string]any{"session_id": "session-a", "task_id": "task-a", "from_item": 48},
			})
			require.NoError(t, err)
			assert.True(t, result.IsError)
			assert.Equal(t, tc.code, result.Meta[kagentErrorCode])
			require.Len(t, result.Content, 1)
			assert.Equal(t, &mcp.TextContent{Text: tc.want}, result.Content[0])
		})
	}
}

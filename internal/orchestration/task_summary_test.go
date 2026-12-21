package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// summaryFake is a controller with one session of testTokenA, whose get_session answers its newest turn as
// kagent does, and whose get_task pages the task's items.
type summaryFake struct {
	ctrl *findTestController
	// reply is the structured content of get_session; items are the task's timeline.
	reply map[string]any
	items []map[string]any
	// override answers instead, on the nth call of that tool from 1, when it holds one.
	override map[string]map[string]any

	mu    sync.Mutex
	seen  map[string]int
	calls []string
}

func sessionTurnReply(turns ...map[string]any) map[string]any {
	return map[string]any{
		"session": map[string]any{
			"id": "session-a", "agent": "kagent/review", "name": planted,
			"failure": map[string]any{"message": planted},
		},
		"total_turns": 2, "omitted_turns": 1, "truncated": true, "hint": planted, "turns": turns,
	}
}

// summaryTurn is a turn of task-a with two tool calls, changed by the pairs in with; a nil value removes a key.
func summaryTurn(state string, with map[string]any) map[string]any {
	turn := map[string]any{
		"task_id": "task-a", "state": state, "timestamp": "2026-12-21T18:41:07Z", "user": planted,
		"artifacts": 3,
		"tool_calls": []map[string]any{
			{"index": 0, "id": "call-1", "name": planted},
			{"index": 1, "name": planted, "pending": true},
		},
	}
	maps.Copy(turn, with)
	maps.DeleteFunc(turn, func(_ string, v any) bool { return v == nil })
	return turn
}

func newSummaryFake(t *testing.T, turns ...map[string]any) *summaryFake {
	t.Helper()
	f := &summaryFake{
		ctrl: newFindTestController(t), reply: sessionTurnReply(turns...),
		override: map[string]map[string]any{}, seen: map[string]int{},
	}
	f.ctrl.addSession(findTestSession{id: "session-a", ownerToken: testTokenA, agent: "kagent/review"})
	f.ctrl.onGetSession = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, token string, args json.RawMessage) bool {
		result := f.record("get_session", args)
		if result == nil {
			// The controller scopes a session to the caller's own token.
			if token != testTokenA {
				return false
			}
			result = map[string]any{"content": []any{}, "structuredContent": budgeted(t, f.reply, args)}
		}
		writeResult(w, req.ID, result)
		return true
	}
	f.ctrl.onGetTask = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, args json.RawMessage) bool {
		result := f.record("get_task", args)
		if result == nil {
			var input taskInput
			require.NoError(t, json.Unmarshal(args, &input))
			result = map[string]any{"content": []any{}, "structuredContent": map[string]any{
				"session_id": "session-a", "task_id": "task-a", "state": "TASK_STATE_FAILED",
				"total_items": len(f.items), "from_item": input.FromItem, "items": f.items[input.FromItem:],
			}}
		}
		writeResult(w, req.ID, result)
		return true
	}
	return f
}

// budgeted is what kagent's get_session does with a newest turn over its limit, reduced to what a summary
// reads: the request's text counts against the limit, and the tool calls are dropped.
func budgeted(t *testing.T, reply map[string]any, args json.RawMessage) map[string]any {
	t.Helper()
	var input turnsInput
	require.NoError(t, json.Unmarshal(args, &input))
	turns, _ := reply["turns"].([]map[string]any)
	if len(turns) != 1 {
		return reply
	}
	whole, err := json.Marshal(turns[0])
	require.NoError(t, err)
	if len(whole) <= input.MaxBytes {
		return reply
	}
	turn := maps.Clone(turns[0])
	delete(turn, "tool_calls")
	turn["clipped"] = true
	out := maps.Clone(reply)
	out["turns"] = []map[string]any{turn}
	return out
}

func (f *summaryFake) record(tool string, args json.RawMessage) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen[tool]++
	f.calls = append(f.calls, tool+" "+string(args))
	return f.override[tool+" "+strconv.Itoa(f.seen[tool])]
}

func (f *summaryFake) upstream() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func getTaskWith(t *testing.T, session *mcp.ClientSession, extra map[string]any) *mcp.CallToolResult {
	t.Helper()
	args := map[string]any{"session_id": "session-a", "task_id": "task-a"}
	maps.Copy(args, extra)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_task", Arguments: args})
	require.NoError(t, err)
	return result
}

var summaryArgs = map[string]any{"summary": true}

// assertSummary requires the exact answer: one JSON object, as structured content and as the first text block.
func assertSummary(t *testing.T, result *mcp.CallToolResult, want string) {
	t.Helper()
	require.False(t, result.IsError, "%v", result.Content)
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Equal(t, want, text.Text)
	structured, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	assert.JSONEq(t, want, string(structured))
}

func assertToolFailure(t *testing.T, result *mcp.CallToolResult, code any, message string) {
	t.Helper()
	assert.True(t, result.IsError)
	assert.Equal(t, code, result.Meta[kagentErrorCode])
	assert.NotContains(t, result.Meta, taskFailureMeta)
	assert.Nil(t, result.StructuredContent)
	require.Len(t, result.Content, 1)
	assert.Equal(t, &mcp.TextContent{Text: message}, result.Content[0])
}

const (
	summaryHead   = `{"session_id":"session-a","task_id":"task-a",`
	summaryStamp  = `"timestamp":"2026-12-21T18:41:07Z",`
	resolveCall   = `get_session {"last_turns":1,"max_bytes":4096,"session_id":"session-a"}`
	summaryCall   = `get_session {"session_id":"session-a","last_turns":1,"max_bytes":2097152}`
	firstPageCall = `get_task {"session_id":"session-a","task_id":"task-a","max_bytes":4096}`
)

func TestGetTaskSummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		turn map[string]any
		want string
	}{
		{
			"running",
			summaryTurn("TASK_STATE_WORKING", map[string]any{"reply": "I will read the handlers first."}),
			summaryHead + `"state":"TASK_STATE_WORKING",` + summaryStamp + `"tool_calls":2,"artifacts":3}`,
		},
		{
			"submitted, with nothing yet",
			summaryTurn("TASK_STATE_SUBMITTED", map[string]any{"reply": "queued", "tool_calls": nil, "artifacts": nil, "timestamp": nil}),
			summaryHead + `"state":"TASK_STATE_SUBMITTED","tool_calls":0,"artifacts":0}`,
		},
		{
			"completed, several texts",
			summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": "Here is the report.\n{\"findings\":[]}\nsecond artifact"}),
			summaryHead + `"state":"TASK_STATE_COMPLETED",` + summaryStamp +
				`"tool_calls":2,"artifacts":3,"reply":"Here is the report.\n{\"findings\":[]}\nsecond artifact"}`,
		},
		{
			"input required",
			summaryTurn("TASK_STATE_INPUT_REQUIRED", map[string]any{"reply": "Which branch?"}),
			summaryHead + `"state":"TASK_STATE_INPUT_REQUIRED",` + summaryStamp + `"tool_calls":2,"artifacts":3,"reply":"Which branch?"}`,
		},
		{
			"canceled, without a reply",
			summaryTurn("TASK_STATE_CANCELED", nil),
			summaryHead + `"state":"TASK_STATE_CANCELED",` + summaryStamp + `"tool_calls":2,"artifacts":3}`,
		},
		{
			"clipped, the stubs dropped",
			summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": "# Audit …[900 bytes clipped]", "clipped": true, "tool_calls": nil}),
			summaryHead + `"state":"TASK_STATE_COMPLETED",` + summaryStamp +
				`"artifacts":3,"reply":"# Audit …[900 bytes clipped]","clipped":true}`,
		},
		{
			"clipped, the stubs kept",
			summaryTurn("TASK_STATE_WORKING", map[string]any{"clipped": true}),
			summaryHead + `"state":"TASK_STATE_WORKING",` + summaryStamp + `"tool_calls":2,"artifacts":3,"clipped":true}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, tc.turn)
			session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
			result := getTaskWith(t, session, summaryArgs)
			assertSummary(t, result, tc.want)
			assert.Len(t, result.Content, 1)
			assert.NotContains(t, result.Meta, taskFailureMeta)
			whole, err := json.Marshal(result)
			require.NoError(t, err)
			assert.NotContains(t, string(whole), planted, "only the summary's own fields are answered")
			require.Len(t, f.upstream(), 2)
			assert.JSONEq(t, strings.TrimPrefix(resolveCall, "get_session "), strings.TrimPrefix(f.upstream()[0], "get_session "))
			assert.Equal(t, summaryCall, f.upstream()[1])
		})
	}
}

// The controller is asked for the same whatever the caller's max_bytes, which bounds the filter's own answer.
func TestGetTaskSummaryMaxBytes(t *testing.T) {
	t.Parallel()
	for _, extra := range []map[string]any{
		{"from_item": 0}, {"max_bytes": 4096}, {"max_bytes": 8192}, {"max_bytes": 1 << 20},
	} {
		f := newSummaryFake(t, summaryTurn("TASK_STATE_COMPLETED", nil))
		session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
		extra["summary"] = true
		require.False(t, getTaskWith(t, session, extra).IsError)
		require.Len(t, f.upstream(), 2)
		assert.Equal(t, summaryCall, f.upstream()[1], "%v", extra)
	}
}

func TestGetTaskSummaryOfALongRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state string
		want  string
	}{
		{"TASK_STATE_WORKING", `"tool_calls":2,"artifacts":3}`},
		{"TASK_STATE_COMPLETED", `"tool_calls":2,"artifacts":3,"reply":"short"}`},
	} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, summaryTurn(tc.state, map[string]any{
				"user": strings.Repeat("d", 200<<10), "reply": "short",
			}))
			session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
			for _, extra := range []map[string]any{summaryArgs, {"summary": true, "max_bytes": 4096}} {
				assertSummary(t, getTaskWith(t, session, extra),
					summaryHead+`"state":"`+tc.state+`",`+summaryStamp+tc.want)
			}
		})
	}
}

// answeredSummary is the summary a result holds, with the size of its JSON.
func answeredSummary(t *testing.T, result *mcp.CallToolResult) (taskSummary, int) {
	t.Helper()
	require.False(t, result.IsError, "%v", result.Content)
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	var summary taskSummary
	require.NoError(t, json.Unmarshal([]byte(text.Text), &summary))
	structured, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	assert.JSONEq(t, text.Text, string(structured))
	return summary, len(text.Text)
}

// assertCut requires a summary within maxBytes that holds as long a start of whole as fits, in whole runes,
// and one marker that counts every byte cut, already among them.
func assertCut(t *testing.T, result *mcp.CallToolResult, whole string, already, maxBytes int) {
	t.Helper()
	summary, size := answeredSummary(t, result)
	assert.LessOrEqual(t, size, maxBytes)
	assert.True(t, summary.Clipped)
	require.NotNil(t, summary.ToolCalls)
	assert.Equal(t, 2, *summary.ToolCalls)

	at := strings.LastIndex(summary.Reply, "…[")
	require.GreaterOrEqual(t, at, 0, "no marker")
	kept, marker := summary.Reply[:at], summary.Reply[at:]
	require.True(t, strings.HasPrefix(whole, kept), "the reply is not a start of the whole one")
	require.Less(t, len(kept), len(whole))
	assert.NotContains(t, kept, "bytes clipped]", "a second marker")
	assert.Equal(t, fmt.Sprintf("…[%d bytes clipped]", already+len(whole)-len(kept)), marker)

	_, next := utf8.DecodeRuneInString(whole[len(kept):])
	summary.Reply = whole[:len(kept)+next] + fmt.Sprintf("…[%d bytes clipped]", already+len(whole)-len(kept)-next)
	longer, err := json.Marshal(summary)
	require.NoError(t, err)
	assert.Greater(t, len(longer), maxBytes, "one more rune fits")
}

// completedSession is a caller of a session whose task completed with reply.
func completedSession(t *testing.T, reply string, clipped bool) *mcp.ClientSession {
	t.Helper()
	f := newSummaryFake(t, summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": reply, "clipped": clipped}))
	return connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
}

func TestGetTaskSummaryAtTheLimit(t *testing.T) {
	t.Parallel()
	head := summaryHead + `"state":"TASK_STATE_COMPLETED",` + summaryStamp + `"tool_calls":2,"artifacts":3,"reply":"`
	for _, maxBytes := range []int{4096, 8192} {
		for _, over := range []int{-1, 0, 1} {
			t.Run(fmt.Sprintf("%d%+d", maxBytes, over), func(t *testing.T) {
				t.Parallel()
				reply := strings.Repeat("a", maxBytes+over-len(head)-len(`"}`))
				session := completedSession(t, reply, false)
				result := getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": maxBytes})
				if over <= 0 {
					assertSummary(t, result, head+reply+`"}`)
					return
				}
				assertCut(t, result, reply, 0, maxBytes)
				_, size := answeredSummary(t, result)
				assert.Equal(t, maxBytes, size)
			})
		}
	}
}

func TestGetTaskSummaryCutsTheReply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, unit string
	}{
		{"two bytes a rune", "é"},
		{"three", "漢"},
		{"four", "🙂"},
		{"an escaped angle bracket", "<"},
		{"a quote", `"`},
		{"a newline", "\n"},
		{"a control character", "\x01"},
		{"a line separator", "\u2028"},
		{"all of them", "a<é\"漢\n\x01🙂&\\"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The shifts move the cut across the unit.
			for shift := range 7 {
				reply := strings.Repeat("s", shift) + strings.Repeat(tc.unit, 5000)
				session := completedSession(t, reply, false)
				assertCut(t, getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": 4096}), reply, 0, 4096)
			}
		})
	}

	t.Run("the default limit", func(t *testing.T) {
		t.Parallel()
		reply := strings.Repeat("finding <\"x\">\n", 40_000)
		session := completedSession(t, reply, false)
		assertCut(t, getTaskWith(t, session, summaryArgs), reply, 0, defaultMCPMax)
	})
}

func TestGetTaskSummaryOfAReplyTheControllerCut(t *testing.T) {
	t.Parallel()
	const controllers = "…[900 bytes clipped]"
	head := summaryHead + `"state":"TASK_STATE_COMPLETED",` + summaryStamp + `"tool_calls":2,"artifacts":3,"reply":"`
	fits := 4096 - len(head) - len(`","clipped":true}`) - len(controllers)
	for _, tc := range []struct {
		name string
		kept int
	}{
		{"by far too long", 8000},
		{"a few bytes over, the cut inside the marker", fits + 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			whole := strings.Repeat("a", tc.kept)
			session := completedSession(t, whole+controllers, true)
			assertCut(t, getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": 4096}), whole, 900, 4096)
		})
	}

	t.Run("within the limit, as the controller marked it", func(t *testing.T) {
		t.Parallel()
		reply := strings.Repeat("a", fits) + controllers
		session := completedSession(t, reply, true)
		assertSummary(t, getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": 4096}),
			head+reply+`","clipped":true}`)
	})

	t.Run("a count no controller can have written is the agent's own text", func(t *testing.T) {
		t.Parallel()
		whole := strings.Repeat("a", 8000) + "…[9223372036854775807 bytes clipped]"
		session := completedSession(t, whole, true)
		assertCut(t, getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": 4096}), whole, 0, 4096)
	})

	t.Run("a marker the agent wrote is its own text", func(t *testing.T) {
		t.Parallel()
		whole := strings.Repeat("a", 8000) + controllers
		session := completedSession(t, whole, false)
		result := getTaskWith(t, session, map[string]any{"summary": true, "max_bytes": 4096})
		assertCut(t, result, whole, 0, 4096)
	})
}

func TestGetTaskSummaryLabelsAFailedTask(t *testing.T) {
	t.Parallel()
	const other = `llm error response (code STREAM_ERROR): "connection reset"`
	for _, tc := range []struct {
		name  string
		items []map[string]any
		code  string
		reads []string
	}{
		{"429", []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "go"), findAgentItem(1, refused429)}, failRateLimited, []string{
			firstPageCall, `get_task {"session_id":"session-a","task_id":"task-a","from_item":1,"max_bytes":4096}`,
		}},
		{"503", []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "go"), findAgentItem(1, refused503)}, failProviderUnavailable, []string{
			firstPageCall, `get_task {"session_id":"session-a","task_id":"task-a","from_item":1,"max_bytes":4096}`,
		}},
		{"another failure", []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "go"), findAgentItem(1, other)}, "", []string{
			firstPageCall, `get_task {"session_id":"session-a","task_id":"task-a","from_item":1,"max_bytes":4096}`,
		}},
		{"one item", []map[string]any{findAgentItem(0, refused429)}, failRateLimited, []string{firstPageCall, firstPageCall}},
		{"no items", []map[string]any{}, "", []string{firstPageCall}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reply := refused429
			if tc.code == "" {
				reply = other
			}
			f := newSummaryFake(t, summaryTurn("TASK_STATE_FAILED", map[string]any{"reply": reply}))
			f.items = tc.items
			session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
			result := getTaskWith(t, session, summaryArgs)

			encoded, err := json.Marshal(reply)
			require.NoError(t, err)
			assertSummary(t, result, summaryHead+`"state":"TASK_STATE_FAILED",`+summaryStamp+
				`"tool_calls":2,"artifacts":3,"reply":`+string(encoded)+`}`)
			if tc.code == "" {
				assert.Len(t, result.Content, 1)
				assert.NotContains(t, result.Meta, taskFailureMeta)
			} else {
				assert.Equal(t, tc.code, result.Meta[taskFailureMeta])
				require.Len(t, result.Content, 2)
				assert.Equal(t, &mcp.TextContent{Text: taskFailureText[tc.code]}, result.Content[1])
			}
			var reads []string
			for _, call := range f.upstream() {
				if strings.HasPrefix(call, "get_task ") {
					reads = append(reads, call)
				}
			}
			assert.Equal(t, tc.reads, reads)
		})
	}
}

func TestGetTaskSummaryOfAFailedTaskFailsWithItsReads(t *testing.T) {
	t.Parallel()
	coded := func(code string) map[string]any {
		return map[string]any{
			"isError": true, "content": []any{map[string]any{"type": "text", "text": planted}},
			"_meta": map[string]any{kagentErrorCode: code},
		}
	}
	structured := func(v any) map[string]any { return map[string]any{"content": []any{}, "structuredContent": v} }
	noTotal := structured(map[string]any{"session_id": "session-a", "task_id": "task-a", "state": "TASK_STATE_FAILED"})
	total := func(n int) map[string]any {
		return structured(map[string]any{
			"session_id": "session-a", "task_id": "task-a", "state": "TASK_STATE_FAILED",
			"total_items": n, "from_item": 1, "items": []map[string]any{findAgentItem(1, "still going")},
		})
	}
	for _, tc := range []struct {
		name    string
		call    string
		reply   map[string]any
		code    any
		message string
		class   string
	}{
		{"the first read is refused", "get_task 1", coded("not_found"), "not_found", "session or task not found", ""},
		{"the second read is refused", "get_task 2", coded("internal"), "internal", "controller rejected the request", classToolError},
		{"the second read fails", "get_task 2", map[string]any{"isError": true}, nil, errBackend.Error(), classToolError},
		{"the first read states no total", "get_task 1", noTotal, nil, errBackend.Error(), classDecode},
		{"the second read states no total", "get_task 2", noTotal, nil, errBackend.Error(), classDecode},
		{"the second read is not an object", "get_task 2", structured("text"), nil, errBackend.Error(), classDecode},
		{"the second read states more items", "get_task 2", total(3), nil, errBackend.Error(), classRejected},
		{"the second read states fewer items", "get_task 2", total(1), nil, errBackend.Error(), classRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, summaryTurn("TASK_STATE_FAILED", map[string]any{"reply": refused429}))
			f.items = []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "go"), findAgentItem(1, refused429)}
			f.override[tc.call] = tc.reply
			edge := newAsyncFilter(t, fixtureReview, f.ctrl, nil)
			logger, logs := captureLogger()
			edge.logger = logger
			session := connectFixture(t, edge, testTokenA)

			assertToolFailure(t, getTaskWith(t, session, summaryArgs), tc.code, tc.message)
			if tc.class == "" {
				assert.Empty(t, logged(t, logs))
				return
			}
			lines := logged(t, logs)
			require.Len(t, lines, 1)
			assert.Equal(t, "get_task", lines[0].Op)
			assert.Equal(t, tc.class, lines[0].Class)
		})
	}
}

func TestGetTaskSummaryRefuses(t *testing.T) {
	t.Parallel()
	structured := func(v any) map[string]any { return map[string]any{"content": []any{}, "structuredContent": v} }
	done := summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": "done"})
	withSession := func(id string) map[string]any {
		reply := sessionTurnReply(done)
		reply["session"] = map[string]any{"id": id, "agent": "kagent/review"}
		return reply
	}

	for _, tc := range []struct {
		name string
		// reply answers the summary's own get_session, the second one.
		reply   map[string]any
		code    any
		message string
		class   string
	}{
		{
			"an older task", structured(sessionTurnReply(summaryTurn("TASK_STATE_COMPLETED", map[string]any{"task_id": "task-b"}))),
			"invalid_argument", errNotLatestTask.Error(), "",
		},
		{"no turn", structured(sessionTurnReply()), "not_found", "session or task not found", ""},
		{"two turns", structured(sessionTurnReply(done, done)), nil, errBackend.Error(), classRejected},
		{"another session", structured(withSession("session-b")), nil, errBackend.Error(), classRejected},
		{"an unknown state", structured(sessionTurnReply(summaryTurn("TASK_STATE_PAUSED", nil))), nil, errBackend.Error(), classRejected},
		{"no state", structured(sessionTurnReply(summaryTurn("", nil))), nil, errBackend.Error(), classRejected},
		{"no structured content", map[string]any{"content": []any{}}, nil, errBackend.Error(), classDecode},
		{"a count that is no number", structured(sessionTurnReply(summaryTurn("TASK_STATE_COMPLETED", map[string]any{"artifacts": "3"}))), nil, errBackend.Error(), classDecode},
		{
			"a coded error",
			map[string]any{
				"isError": true, "content": []any{map[string]any{"type": "text", "text": planted}},
				"_meta": map[string]any{kagentErrorCode: "unavailable"},
			},
			"unavailable", "controller rejected the request", classToolError,
		},
		{
			"an uncoded error",
			map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": planted}}},
			nil, errBackend.Error(), classToolError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, done)
			f.override["get_session 2"] = tc.reply
			edge := newAsyncFilter(t, fixtureReview, f.ctrl, nil)
			logger, logs := captureLogger()
			edge.logger = logger
			session := connectFixture(t, edge, testTokenA)

			assertToolFailure(t, getTaskWith(t, session, summaryArgs), tc.code, tc.message)
			assert.Len(t, f.upstream(), 2, "no other read")
			if tc.class == "" {
				assert.Empty(t, logged(t, logs))
				return
			}
			lines := logged(t, logs)
			require.Len(t, lines, 1)
			assert.Equal(t, "get_session", lines[0].Op)
			assert.Equal(t, tc.class, lines[0].Class)
		})
	}

	t.Run("from_item", func(t *testing.T) {
		t.Parallel()
		f := newSummaryFake(t, done)
		session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
		assertToolFailure(t, getTaskWith(t, session, map[string]any{"summary": true, "from_item": 1}),
			"invalid_argument", errMCPParams.Error())
		assert.Zero(t, f.ctrl.totalRequests.Load())
	})
}

// Another caller and an agent outside the admitted scope are refused before the summary is read.
func TestGetTaskSummaryOwnership(t *testing.T) {
	t.Parallel()
	done := summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": "caller A's answer"})

	t.Run("another caller", func(t *testing.T) {
		t.Parallel()
		f := newSummaryFake(t, done)
		edge := fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP)
		require.False(t, getTaskWith(t, connectFixture(t, edge, testTokenA), summaryArgs).IsError, "the owner reads it")

		b := connectFixture(t, edge, testTokenB)
		summary := getTaskWith(t, b, summaryArgs)
		assertToolFailure(t, summary, "not_found", "session or task not found")
		assert.Equal(t, getTaskWith(t, b, nil), summary, "the same answer as without summary")
		whole, err := json.Marshal(summary)
		require.NoError(t, err)
		assert.NotContains(t, string(whole), "caller A")
	})

	t.Run("an agent outside the admitted scope", func(t *testing.T) {
		t.Parallel()
		f := newSummaryFake(t, done)
		f.reply["session"] = map[string]any{"id": "session-a", "agent": "kagent/private"}
		session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
		assertToolFailure(t, getTaskWith(t, session, summaryArgs), "permission_denied", errAgentDenied.Error())
		assert.Len(t, f.upstream(), 1, "the turn is not read")
	})
}

func TestGetTaskWithoutSummaryIsUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"absent", nil},
		{"false", map[string]any{"summary": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, summaryTurn("TASK_STATE_FAILED", nil))
			f.items = []map[string]any{findUserItem(0, "m-1", "task-a", "session-a", "go"), findAgentItem(1, refused429)}
			session := connectFixture(t, fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP), testTokenA)
			result := getTaskWith(t, session, tc.extra)
			require.False(t, result.IsError)
			page, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			assert.Contains(t, string(page), `"items":`)
			assert.Equal(t, failRateLimited, result.Meta[taskFailureMeta])
			require.Len(t, result.Content, 1, "the fake's page has no text block, so only the label's sentence")
			require.Len(t, f.upstream(), 2)
			assert.Equal(t, `get_task {"session_id":"session-a","task_id":"task-a","max_bytes":131072}`, f.upstream()[1])
		})
	}
}

func TestGetTaskSummaryCancelled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		hook string
	}{
		{"as the turn is read", "get_session"},
		{"as the label is read", "get_task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, summaryTurn("TASK_STATE_FAILED", map[string]any{"reply": refused429}))
			f.items = []map[string]any{findAgentItem(0, refused429)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.hook == "get_task" {
				answer := f.ctrl.onGetTask
				f.ctrl.onGetTask = func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, args json.RawMessage) bool {
					cancel()
					return answer(w, r, req, token, args)
				}
			} else {
				answer := f.ctrl.onGetSession
				reads := 0
				f.ctrl.onGetSession = func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, args json.RawMessage) bool {
					if reads++; reads == 2 {
						cancel()
					}
					return answer(w, r, req, token, args)
				}
			}
			edge := fixtureFilter(t, fixtureReview, f.ctrl.ServeHTTP)
			w := httptest.NewRecorder()
			edge.ServeHTTP(w, mcpToolCallRequest(t, "2026-07-28", testTokenA, "get_task", map[string]any{
				"session_id": "session-a", "task_id": "task-a", "summary": true,
			}).WithContext(ctx))
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.NotContains(t, w.Body.String(), "TASK_STATE_FAILED")
		})
	}
}

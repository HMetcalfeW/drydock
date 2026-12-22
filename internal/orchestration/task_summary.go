package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var errNotLatestTask = errors.New("summary reads the session's latest task; read an older task with list_tasks, " +
	"or with get_task without summary")

// summaryReadBytes is what a summary asks the controller for, whatever the caller's max_bytes. The controller
// budgets the request's text together with the reply and the tool calls, so a long request would cost the
// summary its count, or cut a reply that fits. Not the controller's 4 MiB: an answer carries its text twice, and
// this stays under maxReplyBytes.
const summaryReadBytes = 2 << 20

// clipMarker is what the controller ends a text it has cut with. A longer number is not one it can have written.
var clipMarker = regexp.MustCompile(`…\[([0-9]{1,9}) bytes clipped\]$`)

// turnsInput is what the controller's get_session takes to answer the newest turns of a session.
type turnsInput struct {
	SessionID string `json:"session_id"`
	LastTurns int    `json:"last_turns"`
	MaxBytes  int    `json:"max_bytes"`
}

// sessionTurns is what a summary takes from get_session. The user's text, the session's own fields and the hint
// are left behind.
type sessionTurns struct {
	Session struct {
		ID string `json:"id"`
	} `json:"session"`
	Turns []sessionTurn `json:"turns"`
}

type sessionTurn struct {
	TaskID    string     `json:"task_id"`
	State     string     `json:"state"`
	Timestamp string     `json:"timestamp"`
	Reply     string     `json:"reply"`
	ToolCalls []struct{} `json:"tool_calls"`
	Artifacts int        `json:"artifacts"`
	Clipped   bool       `json:"clipped"`
}

type taskSummary struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
	Timestamp string `json:"timestamp,omitempty"`
	ToolCalls *int   `json:"tool_calls,omitempty"`
	Artifacts int    `json:"artifacts"`
	Reply     string `json:"reply,omitempty"`
	Clipped   bool   `json:"clipped,omitempty"`
}

func newTaskSummary(sessionID string, turn sessionTurn) taskSummary {
	summary := taskSummary{
		SessionID: sessionID, TaskID: turn.TaskID, State: turn.State, Timestamp: turn.Timestamp,
		Artifacts: turn.Artifacts, Clipped: turn.Clipped,
	}
	// The controller drops the stubs of a turn it clips, and then the count is not known.
	if calls := len(turn.ToolCalls); calls > 0 || !turn.Clipped {
		summary.ToolCalls = &calls
	}
	// A task that has not finished has no answer, and what it has written so far has no size a poll can rely on.
	if turn.State != "TASK_STATE_SUBMITTED" && turn.State != "TASK_STATE_WORKING" {
		summary.Reply = turn.Reply
	}
	return summary
}

// encodeSummary encodes a summary in at most maxBytes of JSON, cutting its reply alone.
func encodeSummary(summary taskSummary, maxBytes int) []byte {
	// Strings, numbers and a bool always encode.
	data, _ := json.Marshal(summary)
	if len(data) <= maxBytes {
		return data
	}
	reply, already := summary.Reply, 0
	// The controller's marker comes off, so that one marker counts everything cut.
	if marker := clipMarker.FindStringSubmatch(reply); summary.Clipped && marker != nil {
		reply = strings.TrimSuffix(reply, marker[0])
		already, _ = strconv.Atoi(marker[1])
	}
	summary.Clipped = true
	// cut encodes the summary with the first n bytes of the reply, less any part of a rune.
	cut := func(n int) []byte {
		for n > 0 && n < len(reply) && !utf8.RuneStart(reply[n]) {
			n--
		}
		summary.Reply = reply[:n] + fmt.Sprintf("…[%d bytes clipped]", already+len(reply)-n)
		data, _ := json.Marshal(summary)
		return data
	}
	// No text is shorter encoded, so no more than maxBytes of the reply can fit.
	return cut(sort.Search(min(len(reply), maxBytes), func(n int) bool { return len(cut(n+1)) > maxBytes }))
}

// summarizeTask answers get_task with summary: the session's newest turn, which must be the task asked for.
func (h *filter) summarizeTask(ctx context.Context, input taskInput) (*mcp.CallToolResult, any, error) {
	result, _, err := h.controllerTool(ctx, "get_session",
		turnsInput{SessionID: input.SessionID, LastTurns: 1, MaxBytes: summaryReadBytes}, input.SessionID)
	if err != nil || result.IsError {
		return result, nil, err
	}
	var read sessionTurns
	if !decodeStructuredToolResult(result, &read) {
		h.logFailure(ctx, "summarizeTask", "get_session", classDecode, 0)
		return nil, nil, errBackend
	}
	if read.Session.ID != input.SessionID || len(read.Turns) > 1 {
		h.logFailure(ctx, "summarizeTask", "get_session", classRejected, 0)
		return nil, nil, errBackend
	}
	if len(read.Turns) == 0 {
		return toolFailure(errNoSessionOrTask, "not_found"), nil, nil
	}
	turn := read.Turns[0]
	if turn.TaskID != input.TaskID {
		return toolFailure(errNotLatestTask, "invalid_argument"), nil, nil
	}
	if turn.State == "" || !validState(turn.State) {
		h.logFailure(ctx, "summarizeTask", "get_session", classRejected, 0)
		return nil, nil, errBackend
	}
	data := encodeSummary(newTaskSummary(input.SessionID, turn), input.MaxBytes)
	summary := &mcp.CallToolResult{
		StructuredContent: json.RawMessage(data),
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
	}
	if turn.State == "TASK_STATE_FAILED" {
		code, failed, err := h.lastItemFailure(ctx, input)
		if failed != nil || err != nil {
			return failed, nil, err
		}
		if code != "" {
			addTaskFailure(summary, code)
		}
	}
	return summary, nil, nil
}

// lastItemFailure labels a failed task from its last timeline item, which a summary does not hold. A read that
// fails answers as that read, so that no summary lacks a label it should carry.
func (h *filter) lastItemFailure(ctx context.Context, input taskInput) (string, *mcp.CallToolResult, error) {
	page := taskInput{SessionID: input.SessionID, TaskID: input.TaskID, MaxBytes: minMCPResult}
	// The first page is read for the number of items alone.
	first, failed, err := h.timelinePage(ctx, page)
	if failed != nil || err != nil || *first.TotalItems < 1 {
		return "", failed, err
	}
	page.FromItem = *first.TotalItems - 1
	last, failed, err := h.timelinePage(ctx, page)
	if failed != nil || err != nil {
		return "", failed, err
	}
	// The page read was not the last one if the number of items changed, and its label could be missed.
	if *last.TotalItems != *first.TotalItems {
		h.logFailure(ctx, "lastItemFailure", "get_task", classRejected, 0)
		return "", nil, errBackend
	}
	return taskFailureOf(last), nil, nil
}

// timelinePage is one get_task page that states the task's number of items.
func (h *filter) timelinePage(ctx context.Context, page taskInput) (mcpTaskTimelineOutput, *mcp.CallToolResult, error) {
	var task mcpTaskTimelineOutput
	result, _, err := h.controllerTool(ctx, "get_task", page, page.SessionID)
	if err != nil || result.IsError {
		return task, result, err
	}
	if !decodeStructuredToolResult(result, &task) || task.TotalItems == nil {
		h.logFailure(ctx, "timelinePage", "get_task", classDecode, 0)
		return task, nil, errBackend
	}
	return task, nil, nil
}

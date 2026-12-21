package orchestration

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var errNotLatestTask = errors.New("summary reads the session's latest task; read an older task with list_tasks, " +
	"or with get_task without summary")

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

// summarizeTask answers get_task with summary: the session's newest turn, which must be the task asked for.
func (h *filter) summarizeTask(ctx context.Context, input taskInput) (*mcp.CallToolResult, any, error) {
	result, _, err := h.controllerTool(ctx, "get_session",
		turnsInput{SessionID: input.SessionID, LastTurns: 1, MaxBytes: input.MaxBytes}, input.SessionID)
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
	// Strings, numbers and a bool always encode.
	data, _ := json.Marshal(newTaskSummary(input.SessionID, turn))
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

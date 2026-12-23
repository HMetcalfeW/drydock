package orchestration

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const cancelTaskDescription = "Stop one running task in your session. Work done so far is not returned as an " +
	"answer, and a stopped run is not started again. A confirmed stop prevents further model calls; what was used " +
	"stays billed, maybe the interrupted call too. A task that has already ended stays as it is, and state says " +
	"how it ended. If the stop is not confirmed, read get_task; if the task has not ended, you may call again."

// errStopNotSent answers a cancel_task whose read of the session or of the task reached no verdict, so CancelTask
// was not sent.
var errStopNotSent = errors.New(errBackend.Error() + "; nothing was sent")

// errStopNotConfirmed answers a cancel that was sent and got no reply saying how the task ended.
var errStopNotConfirmed = errors.New(errBackend.Error() +
	": the stop is not confirmed. Read get_task; if the task has not ended, you may call cancel_task again")

type cancelTaskInput struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
}

type cancelTaskOutput struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
}

func (h *filter) cancelTask(ctx context.Context, _ *mcp.CallToolRequest, input cancelTaskInput) (*mcp.CallToolResult, *cancelTaskOutput, error) {
	state, failed, err := h.cancelOwnedTask(ctx, input.SessionID, input.TaskID)
	if failed != nil || err != nil {
		return failed, nil, err
	}
	return nil, &cancelTaskOutput{SessionID: input.SessionID, TaskID: input.TaskID, State: state}, nil
}

// cancelOwnedTask stops a task of the caller's session and returns the state in which it ended. CancelTask takes
// only a task ID, so the read that ties the task to the session comes first: without it a wrong session_id would
// stop another run of the same caller's.
func (h *filter) cancelOwnedTask(ctx context.Context, sessionID, taskID string) (state string, failed *mcp.CallToolResult, err error) {
	if !resourceID.MatchString(sessionID) || !resourceID.MatchString(taskID) {
		return "", toolFailure(errMCPParams, "invalid_argument"), nil
	}
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return "", nil, errBackend
	}
	if _, ok := callerIdentity(callCtx); !ok {
		return "", nil, errBackend
	}
	token, _ := callCtx.Value(bearerKey{}).(string)
	if token == "" {
		return "", nil, errBackend
	}
	ref, failed, err := h.lookupSessionAgent(callCtx, sessionID)
	switch {
	case err != nil || failed != nil && !isSessionRefusal(failed):
		return "", nil, errStopNotSent
	case failed != nil:
		return "", failed, nil
	}
	task, ok, err := h.readTaskOrFailure(callCtx, token, ref.Name, taskID)
	var unread *callError
	if errors.As(err, &unread) {
		h.logFailure(callCtx, "cancelOwnedTask", "GetTask", unread.class, 0)
	}
	if callCtx.Err() != nil || err != nil {
		return "", nil, errStopNotSent
	}
	if !ok || task.ContextID != sessionID {
		return "", toolFailure(errNoSessionOrTask, "not_found"), nil
	}
	state, failed = h.sendCancel(callCtx, token, ref.Name, task)
	return state, failed, nil
}

// isSessionRefusal reports that a failed session lookup is an answer about the caller, its session or the ID, as
// isRefusal does for the read of a task. Any other failure is the backend's.
func isSessionRefusal(failed *mcp.CallToolResult) bool {
	switch failed.Meta[kagentErrorCode] {
	case "not_found", "permission_denied", "unauthenticated", "invalid_argument":
		return true
	}
	return false
}

// sendCancel makes the one CancelTask call for a task that the caller was shown to own. It is never sent again.
func (h *filter) sendCancel(ctx context.Context, token, agent string, task taskRef) (string, *mcp.CallToolResult) {
	params, paramsErr := json.Marshal(taskID{ID: task.ID})
	controllerID := newControllerRPCID()
	rpcID, idErr := jsonv2.Marshal(controllerID)
	body, bodyErr := json.Marshal(rpcRequest{Version: "2.0", ID: rpcID, Method: "CancelTask", Params: params})
	if errors.Join(paramsErr, idErr, bodyErr) != nil {
		return "", toolFailure(errBackend, "")
	}
	reply, status, err := h.a2aRequest(ctx, "CancelTask", http.MethodPost, agentPathPrefix+agent, token, body)
	switch {
	case err != nil:
		return "", toolFailure(errStopNotConfirmed, "")
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "", mapA2ASendHTTPStatus(status)
	case status != http.StatusOK:
		return "", toolFailure(errStopNotConfirmed, "")
	}
	state, class := endedState(reply, controllerID, task)
	if class != "" {
		h.logFailure(ctx, "sendCancel", "CancelTask", class, 0)
		return "", toolFailure(errStopNotConfirmed, "")
	}
	return state, nil
}

// endedState is the state in which a reply to CancelTask says the task ended, or else the class of the failure:
// a reply that does not read, an error, or one that is about another task or a task that has not ended.
func endedState(reply []byte, controllerID string, task taskRef) (state, class string) {
	result, rpcErr, ok := correlateRPCReply(reply, controllerID)
	switch {
	case !ok:
		return "", classDecode
	case len(rpcErr) != 0:
		return "", classRPCError
	}
	var ended a2aSendTask
	if jsonv2.Unmarshal(result, &ended) != nil {
		return "", classDecode
	}
	terminal := []string{"TASK_STATE_CANCELED", "TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_REJECTED"}
	if ended.ID != task.ID || ended.ContextID != task.ContextID || !slices.Contains(terminal, ended.Status.State) {
		return "", classRejected
	}
	return ended.Status.State, ""
}

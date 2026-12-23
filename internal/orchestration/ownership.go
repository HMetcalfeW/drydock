package orchestration

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
)

// errReadFailed is a read that gave no result because the controller failed, not because it refused the caller.
// Only cancel_task tells the two apart; asRefusal makes them one for everyone else.
var errReadFailed = errors.New("controller read failed")

func asRefusal(err error) error {
	if errors.Is(err, errReadFailed) {
		return nil
	}
	return err
}

type taskRef struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
}

// authorizeSend lets a SendMessage that names a task or context through only when the same caller can
// read that task, so ownership never rests on the controller's handling of a continuation alone.
// A message with neither id starts new work and needs no proof. A denial is not distinguishable from
// an unknown task, so existence is not disclosed. The error is set only when the controller is
// unreachable, which is not a verdict.
func (h *filter) authorizeSend(ctx context.Context, token, agent string, message userMessage) (bool, error) {
	switch {
	case message.TaskID != "":
		ref, ok, err := h.readTask(ctx, token, agent, message.TaskID)
		return ok && (message.ContextID == "" || ref.ContextID == message.ContextID), err
	case message.ContextID != "":
		return h.ownsContext(ctx, token, agent, message.ContextID)
	default:
		return true, nil
	}
}

// ownsContext accepts a context only as that of a task the caller can read. A listing scoped to the
// context nominates a task, and a read by task ID, the controller's creator-scoped lookup, confirms it.
// A context with no task cannot be proven and is refused.
func (h *filter) ownsContext(ctx context.Context, token, agent, contextID string) (bool, error) {
	zero := 0
	result, ok, err := h.ownershipCall(ctx, token, agent, "ListTasks", listTasks{ContextID: contextID, PageSize: 1, HistoryLength: &zero})
	if err != nil || !ok {
		return false, err
	}
	var page struct {
		Tasks []taskRef `json:"tasks"`
	}
	if jsonv2.Unmarshal(result, &page) != nil || len(page.Tasks) == 0 ||
		!resourceID.MatchString(page.Tasks[0].ID) || page.Tasks[0].ContextID != contextID {
		return false, nil
	}
	ref, ok, err := h.readTask(ctx, token, agent, page.Tasks[0].ID)
	return ok && ref.ContextID == contextID, err
}

func (h *filter) readTask(ctx context.Context, token, agent, id string) (taskRef, bool, error) {
	ref, ok, err := h.readTaskOrFailure(ctx, token, agent, id)
	return ref, ok, asRefusal(err)
}

// readTaskOrFailure is readTask with errReadFailed where the controller failed the read. A 200 reply that does not
// show the task in a context is a failed read too: a callError, which holds the class for cancel_task's log line.
func (h *filter) readTaskOrFailure(ctx context.Context, token, agent, id string) (taskRef, bool, error) {
	if !resourceID.MatchString(id) {
		return taskRef{}, false, nil
	}
	zero := 0
	result, ok, err := h.ownershipReply(ctx, token, agent, "GetTask", getTask{taskID: taskID{ID: id}, HistoryLength: &zero})
	if err != nil || !ok {
		return taskRef{}, false, err
	}
	var ref taskRef
	switch {
	case jsonv2.Unmarshal(result, &ref) != nil:
		return taskRef{}, false, &callError{err: errReadFailed, class: classDecode}
	case ref.ID != id || ref.ContextID == "":
		return taskRef{}, false, &callError{err: errReadFailed, class: classRejected}
	}
	return ref, true, nil
}

// ownershipCall makes a read-only A2A call as the caller. An error object, a non-200 status, or a
// valid JSON reply that does not correlate to this call reads as a refusal (ok=false, err=nil).
// Invalid JSON (including duplicate keys), an oversized reply, or a transport failure returns
// errBackend (HTTP 502) because no ownership verdict was reached.
func (h *filter) ownershipCall(ctx context.Context, token, agent, method string, params any) (json.RawMessage, bool, error) {
	result, ok, err := h.ownershipReply(ctx, token, agent, method, params)
	return result, ok, asRefusal(err)
}

// ownershipReply is ownershipCall with errReadFailed where no result is the controller's failure: an error
// object that isRefusal does not take, a reply to another call, or a status other than 401, 403 and 404.
func (h *filter) ownershipReply(ctx context.Context, token, agent, method string, params any) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, false, errBackend
	}
	controllerID := newControllerRPCID()
	controllerIDRaw, err := jsonv2.Marshal(controllerID)
	if err != nil {
		return nil, false, errBackend
	}
	body, err := json.Marshal(rpcRequest{Version: "2.0", ID: controllerIDRaw, Method: method, Params: raw})
	if err != nil {
		return nil, false, errBackend
	}
	reply, status, err := h.a2aRequest(ctx, method, http.MethodPost, agentPathPrefix+agent, token, body)
	if err != nil {
		return nil, false, errBackend
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return nil, false, nil
	default:
		return nil, false, errReadFailed
	}
	if !jsontext.Value(reply).IsValid() {
		h.logFailure(ctx, "ownershipCall", method, classDecode, 0)
		return nil, false, errBackend
	}
	result, rpcErr, ok := correlateRPCReply(reply, controllerID)
	switch {
	case !ok:
		h.logFailure(ctx, "ownershipCall", method, classDecode, 0)
		return nil, false, errReadFailed
	case len(rpcErr) != 0 && !isRefusal(rpcErr):
		h.logFailure(ctx, "ownershipCall", method, classRPCError, 0)
		return nil, false, errReadFailed
	case len(rpcErr) != 0 || len(result) == 0:
		return nil, false, nil
	}
	return result, true, nil
}

// isRefusal reports that the controller's error object says the caller may not have the task: not found
// (-32001), not this caller's or agent's (-31403), or an ID it does not take (-32600, -32602). Any other code is
// a failure of the controller, which every caller but cancel_task still reads as not found.
func isRefusal(rpcErr jsontext.Value) bool {
	var object rpcErrorObject
	if jsonv2.Unmarshal(rpcErr, &object) != nil || object.Code == nil {
		return false
	}
	switch *object.Code {
	case -32001, -31403, -32600, -32602:
		return true
	}
	return false
}

// refuseForeignSend answers a SendMessage that continues work the caller cannot prove it owns and
// reports whether it did. Anything but a proven continuation stays off the controller.
func (h *filter) refuseForeignSend(w http.ResponseWriter, r *http.Request, token, agent string, id json.RawMessage, params any) bool {
	send, isSend := params.(sendMessage)
	if !isSend {
		return false
	}
	owned, err := h.authorizeSend(r.Context(), token, agent, send.Message)
	switch {
	case err != nil:
		h.writeA2A(w, r, 0, err)
	case !owned:
		writeRPCError(w, id, -32001, "Task not found")
	default:
		return false
	}
	return true
}

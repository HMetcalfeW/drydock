package orchestration

import (
	"context"
	"encoding/json"
	"net/http"
)

// ownershipCheckID labels the filter's own lookups; a caller never sees the reply.
const ownershipCheckID = `"drydock-ownership-check"`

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
	if json.Unmarshal(result, &page) != nil || len(page.Tasks) == 0 || page.Tasks[0].ContextID != contextID {
		return false, nil
	}
	ref, ok, err := h.readTask(ctx, token, agent, page.Tasks[0].ID)
	return ok && ref.ContextID == contextID, err
}

func (h *filter) readTask(ctx context.Context, token, agent, id string) (taskRef, bool, error) {
	zero := 0
	result, ok, err := h.ownershipCall(ctx, token, agent, "GetTask", getTask{taskID: taskID{ID: id}, HistoryLength: &zero})
	if err != nil || !ok {
		return taskRef{}, false, err
	}
	var ref taskRef
	if json.Unmarshal(result, &ref) != nil || ref.ID != id || ref.ContextID == "" {
		return taskRef{}, false, nil
	}
	return ref, true, nil
}

// ownershipCall makes a read-only A2A call as the caller. ok is false for any reply but a result, so
// an error object, a non-200 status and a malformed body all read as a refusal.
func (h *filter) ownershipCall(ctx context.Context, token, agent, method string, params any) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, false, errBackend
	}
	body, err := json.Marshal(rpcRequest{Version: "2.0", ID: json.RawMessage(ownershipCheckID), Method: method, Params: raw})
	if err != nil {
		return nil, false, errBackend
	}
	reply, status, err := h.a2aRequest(ctx, http.MethodPost, agentPathPrefix+agent, token, body)
	if err != nil || status != http.StatusOK {
		return nil, false, err
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(reply, &envelope) != nil || len(envelope.Error) != 0 || len(envelope.Result) == 0 {
		return nil, false, nil
	}
	return envelope.Result, true, nil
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
		h.writeA2A(w, r, nil, 0, err)
	case !owned:
		writeRPCError(w, id, -32001, "Task not found")
	default:
		return false
	}
	return true
}

package mockllm

import (
	"net/http"
	"strconv"
)

// messagesPath is Anthropic's own Messages route. A gateway model that passes Messages through (provider Custom,
// format Messages) calls it, as it calls Anthropic. It asks for no credential.
const messagesPath = "/v1/messages"

// messagesRoute is where the two Messages routes differ once the caller is known. The rest is serveMessages.
type messagesRoute struct {
	// allow says whether the caller may use the model, and when it may not, answers the request.
	allow func(model string, stream bool) bool
	// record counts an accepted request in the route's own counters.
	record func(req *anthropicRequest, chat *chatRequest)
	// faultTypes are the errors a fault can answer with, and fail writes one. An error inside a stream is
	// Anthropic's on both routes.
	faultTypes map[int]string
	fail       func(status int, errType, message string)
}

// handleMessages is Anthropic's own route, with every error in Anthropic's shape.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	body, status, err := readBody(w, r)
	if err != nil {
		writeAnthropicError(w, status, err.Error())
		return
	}
	s.serveMessages(w, r, body, messagesRoute{
		allow: func(string, bool) bool { return true },
		record: func(req *anthropicRequest, chat *chatRequest) {
			s.stats.recordMessages(req.Model, r.Header.Get(viaHeader) == viaValue, req.Stream)
			s.recordTools(chat)
		},
		faultTypes: anthropicFaultTypes,
		fail: func(status int, errType, message string) {
			writeJSON(w, status, anthropicError(errType, message))
		},
	})
}

// serveMessages answers a Messages request: a script's next step or the marker, streamed or not, after any fault.
func (s *Server) serveMessages(w http.ResponseWriter, r *http.Request, body []byte, route messagesRoute) {
	invalid := func(message string) { writeAnthropicError(w, http.StatusBadRequest, message) }
	req, err := decodeMessages(body)
	if err != nil {
		invalid(err.Error())
		return
	}
	if !route.allow(req.Model, req.Stream) {
		return
	}
	chat := bedrockChat(body, req.Model, req.Stream)
	answer, script, err := bedrockTurn(chat)
	if err != nil {
		invalid(err.Error())
		return
	}
	route.record(req, chat)
	s.stats.recordAPIKeys(req.Model, r.Header)
	// decodeMessages has refused a body without a limit above 0.
	s.stats.recordMaxTokens(req.Model, *req.MaxTokens)

	// As on Anthropic, no two replies share an id: Claude Code joins assistant messages that do into one.
	id := messageID + "_" + strconv.FormatUint(s.replies.Add(1), 10)

	faults := faultRoute{
		answerTypes: route.faultTypes,
		streamTypes: anthropicFaultTypes,
		refuse:      invalid,
		fail:        route.fail,
	}
	if req.Stream {
		faults.breakOff = func(errType, message string) {
			// The answer up to its first delta.
			s.writeMessagesEvents(w, messagesEvents(id, req.Model, answer)[:4])
			if errType == "" {
				panic(http.ErrAbortHandler)
			}
			s.writeMessagesEvents(w, []streamEvent{{"error", anthropicError(errType, message)}})
		}
	}
	if applyFault(w, r, chat.markerMessage(script), faults) {
		return
	}
	if req.Stream {
		s.writeMessagesEvents(w, messagesEvents(id, req.Model, answer))
		return
	}
	block, stop := map[string]any{"type": "text", "text": answer.content}, "end_turn"
	if answer.call != nil {
		block, stop = messagesToolUse(answer, answer.call.Args), "tool_use"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       []map[string]any{block},
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage":         bedrockMockUsage,
	})
}

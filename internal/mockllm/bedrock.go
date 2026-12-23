package mockllm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	bedrockMessagesPath = "/anthropic/v1/messages"
	messageID           = "msg_drydock_mock"
	overloadedError     = "overloaded_error"
)

// The error types of injected faults on the Bedrock routes. AWS documents its own exceptions for both APIs, and
// 529 for the Messages API alone, in Anthropic's shape. Inside a stream each API has its own errors: Anthropic's
// for Messages, and for Converse the exceptions of AWS's ConverseStream.
var (
	awsFaultTypes = map[int]string{
		http.StatusTooManyRequests:     "ThrottlingException",
		http.StatusInternalServerError: "InternalServerException",
		http.StatusServiceUnavailable:  "ServiceUnavailableException",
	}
	messagesFaultTypes = map[int]string{
		http.StatusTooManyRequests:     awsFaultTypes[http.StatusTooManyRequests],
		http.StatusInternalServerError: awsFaultTypes[http.StatusInternalServerError],
		http.StatusServiceUnavailable:  awsFaultTypes[http.StatusServiceUnavailable],
		statusOverloaded:               overloadedError,
	}
	messagesStreamFaultTypes = map[int]string{
		http.StatusTooManyRequests:     "rate_limit_error",
		http.StatusInternalServerError: "api_error",
		statusOverloaded:               overloadedError,
	}
	converseStreamFaultTypes = map[int]string{
		http.StatusTooManyRequests:     "throttlingException",
		http.StatusInternalServerError: "internalServerException",
		http.StatusServiceUnavailable:  "serviceUnavailableException",
	}
)

type bedrockRequest struct {
	Model     string            `json:"model"`
	Messages  []json.RawMessage `json:"messages"`
	Tools     []json.RawMessage `json:"tools"`
	MaxTokens *int              `json:"max_tokens"`
	Stream    bool              `json:"stream"`
	// Thinking and OutputConfig are kept raw: a value of another type must not fail the request.
	Thinking     json.RawMessage `json:"thinking"`
	OutputConfig json.RawMessage `json:"output_config"`
}

type bedrockUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

var bedrockMockUsage = bedrockUsage{InputTokens: 10, OutputTokens: 8}

func sha256Hex(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// signedCall is a request to a Bedrock route whose credential and signature hold.
type signedCall struct {
	body      []byte
	scope     sigV4Scope
	session   sessionClaims
	tokenHash string
}

// readSigned reads a request and checks its credential and signature. When ok is false it has answered: a bad
// credential in AWS's error shape, and a body it cannot read through badBody, in the route's own.
func (s *Server) readSigned(w http.ResponseWriter, r *http.Request, badBody func(status int, message string)) (call signedCall, ok bool) {
	auth, refusal := readAuthorization(r)
	if refusal != nil {
		s.refuseBedrock(w, refusal)
		return signedCall{}, false
	}
	body, status, err := readBody(w, r)
	if err != nil {
		badBody(status, err.Error())
		return signedCall{}, false
	}
	session, refusal := verifySigV4(r, body, auth, time.Now())
	if refusal != nil {
		s.refuseBedrock(w, refusal)
		return signedCall{}, false
	}
	return signedCall{body: body, scope: auth.scope, session: session, tokenHash: sha256Hex(r.Header.Get(sessionHeader))}, true
}

func (s *Server) refuseBedrock(w http.ResponseWriter, e *awsError) {
	s.stats.recordBedrockRejected(e.errType)
	writeAWSError(w, e)
}

// allowModel answers the request and returns false when the call's session may not invoke the model.
func (s *Server) allowModel(w http.ResponseWriter, call signedCall, model string, stream bool) bool {
	if call.session.allows(model) {
		return true
	}
	action := "bedrock:InvokeModel"
	if stream {
		action = "bedrock:InvokeModelWithResponseStream"
	}
	// AWS names the caller and the model by ARN, which no text in this repository does.
	s.refuseBedrock(w, forbidden("AccessDeniedException", "User is not authorized to perform: "+action+" on resource: "+
		clampLabel(model)+" because no identity-based policy allows the "+action+" action"))
	return false
}

// record is what the mock keeps of an accepted call: the credential scope and hashes, and how the request asks
// the model to think (the thinking type, the output_config effort and whether a token budget came with it).
// Anything absent or of another type counts as not sent, because the gateway writes these fields and the mock
// does not police their types.
func (c signedCall) record(rawThinking, rawOutput json.RawMessage) bedrockLast {
	// A value that is not an object leaves its map nil, which reads as empty.
	var thinking, output map[string]json.RawMessage
	_ = json.Unmarshal(rawThinking, &thinking)
	_ = json.Unmarshal(rawOutput, &output)
	_, budget := thinking["budget_tokens"]
	return bedrockLast{
		Region:             c.scope.Region,
		Service:            c.scope.Service,
		AccessKeySHA256:    sha256Hex(c.scope.AccessKeyID),
		SessionTokenSHA256: c.tokenHash,
		Thinking:           clampLabel(decodeField[string](thinking, "type")),
		Effort:             clampLabel(decodeField[string](output, "effort")),
		BudgetTokens:       budget,
	}
}

// bedrockTurn is what the model says to a request on either Bedrock route: a script's next step, or the marker.
// script is nil when the request holds no script.
func bedrockTurn(chat *chatRequest) (answer scriptTurn, script *scriptTurn, err error) {
	script, err = nextScriptTurn(chat)
	if err != nil {
		return scriptTurn{}, nil, err
	}
	if script == nil {
		return scriptTurn{content: replyMarker + chat.Model}, nil, nil
	}
	return *script, script, nil
}

// handleBedrockMessages refuses a bad credential in AWS's error shape and a bad request in Anthropic's. AWS does
// not document which shape this route uses for either.
func (s *Server) handleBedrockMessages(w http.ResponseWriter, r *http.Request) {
	invalid := func(status int, message string) { writeAnthropicError(w, status, message) }
	call, ok := s.readSigned(w, r, invalid)
	if !ok {
		return
	}
	req, err := decodeBedrock(call.body)
	if err != nil {
		invalid(http.StatusBadRequest, err.Error())
		return
	}
	if !s.allowModel(w, call, req.Model, req.Stream) {
		return
	}
	chat := bedrockChat(call.body, req.Model, req.Stream)
	answer, script, err := bedrockTurn(chat)
	if err != nil {
		invalid(http.StatusBadRequest, err.Error())
		return
	}
	s.stats.recordBedrockMessages(req.Model, req.Stream, call.record(req.Thinking, req.OutputConfig))
	// decodeBedrock has refused a body without a limit above 0.
	s.stats.recordMaxTokens(req.Model, *req.MaxTokens)

	faults := faultRoute{
		answerTypes: messagesFaultTypes,
		streamTypes: messagesStreamFaultTypes,
		refuse:      func(message string) { invalid(http.StatusBadRequest, message) },
		fail: func(status int, errType, message string) {
			if errType == overloadedError {
				writeJSON(w, status, anthropicError(errType, message))
				return
			}
			writeAWSError(w, &awsError{status: status, errType: errType, message: message})
		},
	}
	if req.Stream {
		faults.breakOff = func(errType, message string) {
			// The answer up to its first delta.
			s.writeMessagesEvents(w, messagesEvents(req.Model, answer)[:4])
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
		s.writeMessagesEvents(w, messagesEvents(req.Model, answer))
		return
	}
	block, stop := map[string]any{"type": "text", "text": answer.content}, "end_turn"
	if answer.call != nil {
		block, stop = messagesToolUse(answer, answer.call.Args), "tool_use"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            messageID,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       []map[string]any{block},
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage":         bedrockMockUsage,
	})
}

func messagesToolUse(answer scriptTurn, input json.RawMessage) map[string]any {
	return map[string]any{"type": "tool_use", "id": answer.callID, "name": answer.call.Call, "input": input}
}

func decodeBedrock(body []byte) (*bedrockRequest, error) {
	var req bedrockRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("request body is not valid JSON for a messages request")
	}
	switch {
	case len(req.Messages) == 0:
		return nil, errors.New("messages: at least one message is required")
	case req.MaxTokens == nil:
		return nil, errors.New("max_tokens: Field required")
	case *req.MaxTokens < 1:
		return nil, errors.New("max_tokens: Input should be greater than or equal to 1")
	}
	if err := checkToolPairs(req.Messages); err != nil {
		return nil, err
	}
	return &req, nil
}

type streamEvent struct {
	name string
	data map[string]any
}

// messagesEvents are Anthropic's Messages stream events in their documented order.
func messagesEvents(model string, answer scriptTurn) []streamEvent {
	block, stop := map[string]any{"type": "text", "text": ""}, "end_turn"
	deltaType, member := "text_delta", "text"
	if answer.call != nil {
		block, stop = messagesToolUse(answer, json.RawMessage("{}")), "tool_use"
		deltaType, member = "input_json_delta", "partial_json"
	}
	events := []streamEvent{
		{"message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": messageID, "type": "message", "role": "assistant", "model": model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": bedrockUsage{InputTokens: bedrockMockUsage.InputTokens},
		}}},
		{"content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": block}},
		{"ping", map[string]any{"type": "ping"}},
	}
	for _, part := range answer.parts() {
		events = append(events, streamEvent{"content_block_delta", map[string]any{"type": "content_block_delta",
			"index": 0, "delta": map[string]any{"type": deltaType, member: part}}})
	}
	return append(events,
		streamEvent{"content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}},
		streamEvent{"message_delta", map[string]any{"type": "message_delta",
			"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": bedrockMockUsage.OutputTokens}}},
		streamEvent{"message_stop", map[string]any{"type": "message_stop"}})
}

// writeMessagesEvents sends events as server-sent events, after the headers when it is the first to write.
func (s *Server) writeMessagesEvents(w http.ResponseWriter, events []streamEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		data, err := json.Marshal(ev.data)
		if err != nil {
			s.logger.Error("marshal stream event", "func", "writeMessagesEvents", "error", err)
			return
		}
		writeNamedSSE(w, flusher, ev.name, data)
	}
}

func writeNamedSSE(w io.Writer, flusher http.Flusher, name string, data []byte) {
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	if flusher != nil {
		flusher.Flush()
	}
}

func anthropicError(errType, message string) map[string]any {
	return map[string]any{"type": "error", "error": map[string]any{"type": errType, "message": message}}
}

func writeAnthropicError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, anthropicError("invalid_request_error", message))
}

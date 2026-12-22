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
)

type bedrockRequest struct {
	Model     string            `json:"model"`
	Messages  []json.RawMessage `json:"messages"`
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

// handleBedrockMessages refuses a bad credential in AWS's error shape and a bad request in Anthropic's. AWS does
// not document which shape this route uses for either.
func (s *Server) handleBedrockMessages(w http.ResponseWriter, r *http.Request) {
	refuse := func(e *awsError) {
		s.stats.recordBedrockRejected(e.errType)
		writeAWSError(w, e)
	}
	auth, refusal := readAuthorization(r)
	if refusal != nil {
		refuse(refusal)
		return
	}
	body, status, err := readBody(w, r)
	if err != nil {
		writeAnthropicError(w, status, err.Error())
		return
	}
	session, refusal := verifySigV4(r, body, auth, time.Now())
	if refusal != nil {
		refuse(refusal)
		return
	}
	req, err := decodeBedrock(body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !session.allows(req.Model) {
		action := "bedrock:InvokeModel"
		if req.Stream {
			action = "bedrock:InvokeModelWithResponseStream"
		}
		// AWS names the caller and the model by ARN, which no text in this repository does.
		refuse(forbidden("AccessDeniedException", "User is not authorized to perform: "+action+" on resource: "+
			clampLabel(req.Model)+" because no identity-based policy allows the "+action+" action"))
		return
	}
	last := thinkingRecord(req)
	last.Region = auth.scope.Region
	last.Service = auth.scope.Service
	last.AccessKeySHA256 = sha256Hex(auth.scope.AccessKeyID)
	last.SessionTokenSHA256 = sha256Hex(r.Header.Get(sessionHeader))
	s.stats.recordBedrock(req.Model, req.Stream, last)

	text := "DRYDOCK-MOCK-OK model=" + req.Model
	if req.Stream {
		s.streamBedrock(w, req.Model, text)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            messageID,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       []map[string]any{{"type": "text", "text": text}},
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage":         bedrockMockUsage,
	})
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
	return &req, nil
}

// thinkingRecord is what the mock keeps of how a request asks the model to think: the thinking type, the
// output_config effort and whether a token budget came with it. Anything absent or of another type counts as
// not sent, because the gateway writes these fields and the mock does not police them.
func thinkingRecord(req *bedrockRequest) bedrockLast {
	// A value that is not an object leaves its map nil, which reads as empty.
	var thinking, output map[string]json.RawMessage
	_ = json.Unmarshal(req.Thinking, &thinking)
	_ = json.Unmarshal(req.OutputConfig, &output)
	_, budget := thinking["budget_tokens"]
	return bedrockLast{
		Thinking:     clampLabel(decodeField[string](thinking, "type")),
		Effort:       clampLabel(decodeField[string](output, "effort")),
		BudgetTokens: budget,
	}
}

// streamBedrock writes Anthropic's Messages SSE events in their documented order.
func (s *Server) streamBedrock(w http.ResponseWriter, model, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	events := []struct {
		name string
		data map[string]any
	}{
		{"message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": messageID, "type": "message", "role": "assistant", "model": model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": bedrockUsage{InputTokens: bedrockMockUsage.InputTokens},
		}}},
		{"content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""}}},
		{"ping", map[string]any{"type": "ping"}},
		{"content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text}}},
		{"content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}},
		{"message_delta", map[string]any{"type": "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": bedrockMockUsage.OutputTokens}}},
		{"message_stop", map[string]any{"type": "message_stop"}},
	}
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		data, err := json.Marshal(ev.data)
		if err != nil {
			s.logger.Error("marshal stream event", "func", "streamBedrock", "error", err)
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

func writeAnthropicError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "invalid_request_error", "message": message},
	})
}

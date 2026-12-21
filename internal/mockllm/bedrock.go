package mockllm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const (
	bedrockMessagesPath = "/anthropic/v1/messages"
	sessionHeader       = "X-Amz-Security-Token"
	messageID           = "msg_drydock_mock"
)

// The mock checks the SigV4 shape only: it has no secret, so it cannot verify
// the signature.
var sigV4Auth = regexp.MustCompile(
	`^AWS4-HMAC-SHA256 Credential=([^/,\s]+)/(\d{8})/([a-z0-9-]+)/([a-z0-9-]+)/aws4_request,\s*` +
		`SignedHeaders=([a-z0-9_;-]+),\s*Signature=([0-9a-f]{64})$`)

type sigV4Scope struct {
	Region      string
	Service     string
	AccessKeyID string
}

type bedrockRequest struct {
	Model    string            `json:"model"`
	Messages []json.RawMessage `json:"messages"`
	Stream   bool              `json:"stream"`
	// Thinking and OutputConfig are kept raw: a value of another type must not fail the request.
	Thinking     json.RawMessage `json:"thinking"`
	OutputConfig json.RawMessage `json:"output_config"`
}

type bedrockUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

var bedrockMockUsage = bedrockUsage{InputTokens: 10, OutputTokens: 8}

func parseSigV4(header string) (sigV4Scope, error) {
	if strings.TrimSpace(header) == "" {
		return sigV4Scope{}, errors.New("missing")
	}
	m := sigV4Auth.FindStringSubmatch(header)
	if m == nil {
		return sigV4Scope{}, errors.New("malformed")
	}
	return sigV4Scope{AccessKeyID: m[1], Region: m[3], Service: m[4]}, nil
}

func sha256Hex(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleBedrockMessages(w http.ResponseWriter, r *http.Request) {
	scope, err := parseSigV4(r.Header.Get("Authorization"))
	if err != nil {
		s.stats.recordBedrockRejected()
		writeAWSError(w, err.Error())
		return
	}
	req, status, err := decodeBedrock(w, r)
	if err != nil {
		writeAnthropicError(w, status, err.Error())
		return
	}
	last := thinkingRecord(req)
	last.Region = scope.Region
	last.Service = scope.Service
	last.AccessKeySHA256 = sha256Hex(scope.AccessKeyID)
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

func decodeBedrock(w http.ResponseWriter, r *http.Request) (*bedrockRequest, int, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds %d bytes", maxBodyBytes)
		}
		return nil, http.StatusBadRequest, errors.New("could not read request body")
	}
	var req bedrockRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, http.StatusBadRequest, errors.New("request body is not valid JSON for a messages request")
	}
	if len(req.Messages) == 0 {
		return nil, http.StatusBadRequest, errors.New("messages: at least one message is required")
	}
	return &req, 0, nil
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

// writeAWSError mimics the 403 AWS sends for an unusable Authorization header.
func writeAWSError(w http.ResponseWriter, problem string) {
	errType, message := "MissingAuthenticationToken", "Missing Authentication Token"
	if problem == "malformed" {
		errType, message = "IncompleteSignature",
			"Authorization header requires 'Credential', 'SignedHeaders' and 'Signature' parameters in the AWS4-HMAC-SHA256 form"
	}
	w.Header().Set("X-Amzn-ErrorType", errType)
	w.Header().Set("X-Amzn-RequestId", "00000000-0000-4000-8000-000000000000")
	writeJSON(w, http.StatusForbidden, map[string]any{"message": message})
}

func writeAnthropicError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "invalid_request_error", "message": message},
	})
}

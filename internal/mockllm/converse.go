package mockllm

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/url"
	"strings"
)

const (
	conversePrefix = "/model/"
	// conversePadding fills the "p" field Bedrock puts in stream events, which a client must ignore.
	conversePadding = "abcdefghijkl"
	// eventStringHeader is the event stream encoding's type byte for a string header value.
	eventStringHeader = 7
)

type converseRequest struct {
	Messages        []converseMessage `json:"messages"`
	InferenceConfig struct {
		MaxTokens   *int     `json:"maxTokens"`
		Temperature *float64 `json:"temperature"`
		TopP        *float64 `json:"topP"`
	} `json:"inferenceConfig"`
	// AdditionalFields holds the model's own parameters, which Converse passes on without reading them.
	AdditionalFields json.RawMessage `json:"additionalModelRequestFields"`
}

type converseMessage struct {
	Role    string                       `json:"role"`
	Content []map[string]json.RawMessage `json:"content"`
}

type converseUsage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
	TotalTokens  int `json:"totalTokens"`
}

// contentMembers are the members of AWS's ContentBlock union.
var contentMembers = map[string]bool{
	"audio": true, "cachePoint": true, "citationsContent": true, "document": true, "guardContent": true,
	"image": true, "reasoningContent": true, "searchResult": true, "text": true, "toolAddition": true,
	"toolRemoval": true, "toolResult": true, "toolUse": true, "video": true,
}

var converseMockUsage = converseUsage{InputTokens: 10, OutputTokens: 8, TotalTokens: 18}

// parseConversePath reads /model/{modelId}/converse and /model/{modelId}/converse-stream from the path as it was
// sent: an ID that holds a slash arrives with the slash escaped, which the decoded path no longer shows.
func parseConversePath(escaped string) (model string, stream, ok bool) {
	rest, found := strings.CutPrefix(escaped, conversePrefix)
	if !found {
		return "", false, false
	}
	segment, operation, _ := strings.Cut(rest, "/")
	model, err := url.PathUnescape(segment)
	if err != nil || model == "" {
		return "", false, false
	}
	switch operation {
	case "converse":
		return model, false, true
	case "converse-stream":
		return model, true, true
	}
	return "", false, false
}

// handleConverse serves Converse, and ConverseStream when stream is set. The model is in the path, not in the
// body. Every refusal has AWS's error shape.
func (s *Server) handleConverse(w http.ResponseWriter, r *http.Request, model string, stream bool) {
	invalid := func(status int, message string) {
		writeAWSError(w, &awsError{status: status, errType: "ValidationException", message: message})
	}
	call, ok := s.readSigned(w, r, invalid)
	if !ok {
		return
	}
	req, err := decodeConverse(call.body)
	if err != nil {
		invalid(http.StatusBadRequest, err.Error())
		return
	}
	if !s.allowModel(w, call, model, stream) {
		return
	}
	var additional map[string]json.RawMessage
	_ = json.Unmarshal(req.AdditionalFields, &additional)
	s.stats.recordConverse(model, stream, call.record(additional["thinking"], additional["output_config"]))

	if stream {
		s.streamConverse(w, replyMarker, model)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"output": map[string]any{"message": map[string]any{
			"role": "assistant", "content": []map[string]any{{"text": replyMarker + model}},
		}},
		"stopReason": "end_turn",
		"usage":      converseMockUsage,
		"metrics":    map[string]any{"latencyMs": 1},
	})
}

// decodeConverse applies the rules AWS documents for the fields the gateway writes, and one of the mock's own: at
// least one message, so that a request which lost its messages on the way cannot pass. The wording is the mock's.
func decodeConverse(body []byte) (*converseRequest, error) {
	var req converseRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("request body is not valid JSON for a Converse request")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("messages: at least one message is required")
	}
	for i, m := range req.Messages {
		if err := m.check(); err != nil {
			return nil, fmt.Errorf("messages.%d.%w", i, err)
		}
	}
	cfg := req.InferenceConfig
	if cfg.MaxTokens != nil && *cfg.MaxTokens < 1 {
		return nil, errors.New("inferenceConfig.maxTokens: must be at least 1")
	}
	if v := cfg.Temperature; v != nil && (*v < 0 || *v > 1) {
		return nil, errors.New("inferenceConfig.temperature: must be between 0 and 1")
	}
	if v := cfg.TopP; v != nil && (*v < 0 || *v > 1) {
		return nil, errors.New("inferenceConfig.topP: must be between 0 and 1")
	}
	if budget, ok := req.thinkingBudget(); ok && cfg.MaxTokens != nil && budget >= *cfg.MaxTokens {
		return nil, fmt.Errorf("thinking.budget_tokens: %d must be less than maxTokens, %d", budget, *cfg.MaxTokens)
	}
	return &req, nil
}

func (m converseMessage) check() error {
	switch m.Role {
	case "user", "assistant", "system":
	default:
		return errors.New("role: must be user, assistant or system")
	}
	if m.Content == nil {
		return errors.New("content: required")
	}
	for i, block := range m.Content {
		if err := checkContentBlock(block); err != nil {
			return fmt.Errorf("content.%d: %w", i, err)
		}
	}
	return nil
}

// checkContentBlock wants exactly one member with a documented name, and a string for text. It does not look
// inside the other members.
func checkContentBlock(block map[string]json.RawMessage) error {
	members, name := 0, ""
	for key, value := range block {
		// Null counts as absent, as it does in AWS's JSON protocol.
		if !bytes.Equal(value, []byte("null")) {
			members++
			name = key
		}
	}
	switch {
	case members != 1:
		return fmt.Errorf("a content block must have exactly one member, not %d", members)
	case !contentMembers[name]:
		return fmt.Errorf("%q is not a member of a content block", name)
	case name == "text" && !bytes.HasPrefix(block[name], []byte(`"`)):
		return errors.New("text must be a string")
	}
	return nil
}

// thinkingBudget returns the Claude thinking budget. A Claude model can sit behind an ID that does not say so (an
// application inference profile), so the rule applies to every model that is sent one.
func (r *converseRequest) thinkingBudget() (int, bool) {
	var fields struct {
		Thinking struct {
			BudgetTokens *int `json:"budget_tokens"`
		} `json:"thinking"`
	}
	if json.Unmarshal(r.AdditionalFields, &fields) != nil || fields.Thinking.BudgetTokens == nil {
		return 0, false
	}
	return *fields.Thinking.BudgetTokens, true
}

type converseEvent struct {
	name string
	data map[string]any
}

// streamConverse writes ConverseStream's events in Bedrock's order, with one delta for each text. Bedrock sends
// no contentBlockStart for a text block.
func (s *Server) streamConverse(w http.ResponseWriter, texts ...string) {
	events := []converseEvent{{"messageStart", map[string]any{"role": "assistant"}}}
	for _, text := range texts {
		events = append(events, converseEvent{"contentBlockDelta",
			map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": text}}})
	}
	events = append(events,
		converseEvent{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
		converseEvent{"messageStop", map[string]any{"stopReason": "end_turn"}},
		converseEvent{"metadata", map[string]any{"usage": converseMockUsage, "metrics": map[string]any{"latencyMs": 1}}})

	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		ev.data["p"] = conversePadding
		payload, err := json.Marshal(ev.data)
		if err != nil {
			s.logger.Error("marshal stream event", "func", "streamConverse", "error", err)
			return
		}
		_, _ = w.Write(eventFrame([][2]string{
			{":event-type", ev.name}, {":content-type", "application/json"}, {":message-type", "event"},
		}, payload))
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// eventFrame encodes one message of the application/vnd.amazon.eventstream format: the total and header lengths
// with a CRC32 of both, the headers, the payload, and a CRC32 of everything before it. The mock's own names and
// payloads are far below the format's limits, so no length here can overflow.
func eventFrame(headers [][2]string, payload []byte) []byte {
	var encoded []byte
	for _, h := range headers {
		name, value := h[0], h[1]
		encoded = append(encoded, byte(len(name))) //nolint:gosec // see above
		encoded = append(encoded, name...)
		encoded = append(encoded, eventStringHeader)
		encoded = binary.BigEndian.AppendUint16(encoded, uint16(len(value))) //nolint:gosec // see above
		encoded = append(encoded, value...)
	}
	const preludeAndCRCs = 16
	total := preludeAndCRCs + len(encoded) + len(payload)
	frame := binary.BigEndian.AppendUint32(nil, uint32(total))         //nolint:gosec // see above
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(encoded))) //nolint:gosec // see above
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	frame = append(frame, encoded...)
	frame = append(frame, payload...)
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}

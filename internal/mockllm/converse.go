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
	"regexp"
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
	ToolConfig *struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	} `json:"toolConfig"`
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

// The patterns AWS documents for a tool's name and a tool call's ID.
var (
	converseToolName  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	converseToolUseID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,64}$`)
)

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
	chat := bedrockChat(call.body, model, stream)
	answer, script, err := bedrockTurn(chat)
	if err != nil {
		invalid(http.StatusBadRequest, err.Error())
		return
	}
	var additional map[string]json.RawMessage
	_ = json.Unmarshal(req.AdditionalFields, &additional)
	s.stats.recordConverse(model, stream, call.record(additional["thinking"], additional["output_config"]))
	s.stats.recordAPIKeys(model, r.Header)
	limit := 0
	if stated := req.InferenceConfig.MaxTokens; stated != nil {
		limit = *stated
	}
	s.stats.recordMaxTokens(model, limit)

	faults := faultRoute{
		answerTypes: awsFaultTypes,
		streamTypes: converseStreamFaultTypes,
		refuse:      func(message string) { invalid(http.StatusBadRequest, message) },
		fail: func(status int, errType, message string) {
			writeAWSError(w, &awsError{status: status, errType: errType, message: message})
		},
	}
	if stream {
		faults.breakOff = func(errType, message string) {
			// The answer up to its first delta.
			s.writeConverseEvents(w, converseEvents(answer)[:2])
			if errType == "" {
				panic(http.ErrAbortHandler)
			}
			s.writeConverseFrame(w, "exception", errType, map[string]any{"message": message})
		}
	}
	if applyFault(w, r, chat.markerMessage(script), faults) {
		return
	}
	if stream {
		s.writeConverseEvents(w, converseEvents(answer))
		return
	}
	block, stop := map[string]any{"text": answer.content}, "end_turn"
	if answer.call != nil {
		block, stop = map[string]any{"toolUse": map[string]any{
			"toolUseId": answer.callID, "name": answer.call.Call, "input": answer.call.Args,
		}}, "tool_use"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"output":     map[string]any{"message": map[string]any{"role": "assistant", "content": []map[string]any{block}}},
		"stopReason": stop,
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
	if err := req.checkTools(); err != nil {
		return nil, fmt.Errorf("toolConfig.tools%w", err)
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

// unionMember returns the one member a union holds.
func unionMember(union map[string]json.RawMessage) (string, error) {
	members, name := 0, ""
	for key, value := range union {
		// Null counts as absent, as it does in AWS's JSON protocol.
		if !bytes.Equal(value, []byte("null")) {
			members++
			name = key
		}
	}
	if members != 1 {
		return "", fmt.Errorf("must have exactly one member, not %d", members)
	}
	return name, nil
}

// checkContentBlock wants exactly one member with a documented name, a string for text, and the documented form
// of a tool call and a tool result. It does not look inside the other members.
func checkContentBlock(block map[string]json.RawMessage) error {
	name, err := unionMember(block)
	if err != nil {
		return fmt.Errorf("a content block %w", err)
	}
	switch {
	case !contentMembers[name]:
		return fmt.Errorf("%q is not a member of a content block", name)
	case name == "text" && !bytes.HasPrefix(block[name], []byte(`"`)):
		return errors.New("text must be a string")
	case name == "toolUse" || name == "toolResult":
		return checkToolBlock(name, block[name])
	}
	return nil
}

func checkToolBlock(member string, raw json.RawMessage) error {
	var tool struct {
		ToolUseID string            `json:"toolUseId"`
		Name      string            `json:"name"`
		Input     *json.RawMessage  `json:"input"`
		Content   []json.RawMessage `json:"content"`
		Status    *string           `json:"status"`
	}
	if json.Unmarshal(raw, &tool) != nil {
		return fmt.Errorf("%s: a member has the wrong type", member)
	}
	switch {
	case !converseToolUseID.MatchString(tool.ToolUseID):
		return fmt.Errorf("%s.toolUseId: must match %s", member, converseToolUseID)
	case member == "toolUse" && !converseToolName.MatchString(tool.Name):
		return fmt.Errorf("toolUse.name: must match %s", converseToolName)
	case member == "toolUse" && tool.Input == nil:
		return errors.New("toolUse.input: required")
	case member == "toolResult" && tool.Content == nil:
		return errors.New("toolResult.content: required")
	case tool.Status != nil && *tool.Status != "success" && *tool.Status != "error":
		return errors.New("toolResult.status: must be success or error")
	}
	return nil
}

func (r *converseRequest) checkTools() error {
	if r.ToolConfig == nil {
		return nil
	}
	if len(r.ToolConfig.Tools) == 0 {
		return errors.New(": at least one tool is required")
	}
	for i, tool := range r.ToolConfig.Tools {
		member, err := unionMember(tool)
		if err != nil {
			return fmt.Errorf(".%d: a tool %w", i, err)
		}
		if member != "toolSpec" {
			continue
		}
		var spec struct {
			Name        string           `json:"name"`
			Description *string          `json:"description"`
			InputSchema *json.RawMessage `json:"inputSchema"`
		}
		switch {
		case json.Unmarshal(tool[member], &spec) != nil:
			return fmt.Errorf(".%d.toolSpec: a member has the wrong type", i)
		case !converseToolName.MatchString(spec.Name):
			return fmt.Errorf(".%d.toolSpec.name: must match %s", i, converseToolName)
		case spec.Description != nil && *spec.Description == "":
			return fmt.Errorf(".%d.toolSpec.description: must not be empty", i)
		case spec.InputSchema == nil:
			return fmt.Errorf(".%d.toolSpec.inputSchema: required", i)
		}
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

// converseEvents are ConverseStream's events in Bedrock's order. Bedrock sends no contentBlockStart for a text
// block, and sends one for a tool call.
func converseEvents(answer scriptTurn) []streamEvent {
	events := []streamEvent{{"messageStart", map[string]any{"role": "assistant"}}}
	stop := "end_turn"
	if answer.call != nil {
		stop = "tool_use"
		events = append(events, streamEvent{"contentBlockStart", map[string]any{"contentBlockIndex": 0,
			"start": map[string]any{"toolUse": map[string]any{"toolUseId": answer.callID, "name": answer.call.Call}}}})
	}
	for _, part := range answer.parts() {
		delta := map[string]any{"text": part}
		if answer.call != nil {
			delta = map[string]any{"toolUse": map[string]any{"input": part}}
		}
		events = append(events, streamEvent{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": delta}})
	}
	return append(events,
		streamEvent{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
		streamEvent{"messageStop", map[string]any{"stopReason": stop}},
		streamEvent{"metadata", map[string]any{"usage": converseMockUsage, "metrics": map[string]any{"latencyMs": 1}}})
}

func (s *Server) writeConverseEvents(w http.ResponseWriter, events []streamEvent) {
	for _, ev := range events {
		ev.data["p"] = conversePadding
		s.writeConverseFrame(w, "event", ev.name, ev.data)
	}
}

// writeConverseFrame sends one message of the stream. Its kind, event or exception, also names the header that
// says which.
func (s *Server) writeConverseFrame(w http.ResponseWriter, kind, name string, data map[string]any) {
	payload, err := json.Marshal(data)
	if err != nil {
		s.logger.Error("marshal stream event", "func", "writeConverseFrame", "error", err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	_, _ = w.Write(eventFrame([][2]string{
		{":" + kind + "-type", name}, {":content-type", "application/json"}, {":message-type", kind},
	}, payload))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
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

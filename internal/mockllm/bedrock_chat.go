package mockllm

import (
	"encoding/json"
	"errors"
	"fmt"
)

// bedrockChat writes a Messages or Converse request as a chat request, so that scripts and fault markers have one
// reader. Only the wrappers around the values are the mock's: each value keeps the request's own bytes, which a
// script's probes count.
func bedrockChat(body []byte, model string, stream bool) *chatRequest {
	var in struct {
		System   json.RawMessage   `json:"system"`
		Messages []json.RawMessage `json:"messages"`
		// Tools is the Messages form and ToolConfig the Converse one. Both name a tool in "name".
		Tools      []json.RawMessage `json:"tools"`
		ToolConfig struct {
			Tools []struct {
				ToolSpec json.RawMessage `json:"toolSpec"`
			} `json:"tools"`
		} `json:"toolConfig"`
	}
	// The route has already refused a body it cannot read; what is left unread here is no script's business.
	_ = json.Unmarshal(body, &in)
	for _, tool := range in.ToolConfig.Tools {
		in.Tools = append(in.Tools, tool.ToolSpec)
	}

	chat := &chatRequest{Model: model, Stream: stream, body: body}
	if len(in.System) > 0 {
		chat.Messages = append(chat.Messages, wrapMessage(roleSystem, in.System))
	}
	for _, raw := range in.Messages {
		chat.Messages = append(chat.Messages, chatMessages(raw)...)
	}
	if len(in.Tools) > 0 {
		tools := []byte("[")
		for i, tool := range in.Tools {
			if i > 0 {
				tools = append(tools, ',')
			}
			// A Converse tool with no toolSpec is written as null.
			tools = fmt.Appendf(tools, `{"function":%s}`, tool)
		}
		tools = append(tools, ']')
		chat.Tools = tools
	}
	return chat
}

func wrapMessage(role string, content json.RawMessage) json.RawMessage {
	return fmt.Appendf(nil, `{"role":%q,"content":%s}`, role, content)
}

// chatMessages splits a user message into one message for each text and tool result. Both formats send a tool
// result as user content, and the gateway joins consecutive user messages for Converse. A tool result gets role
// tool, from which no script or marker is read: it holds what an agent's tools read. A block of another kind is
// left out, so a probe finds it as o. A message of such blocks alone stays, empty: it is still the last one.
func chatMessages(raw json.RawMessage) []json.RawMessage {
	m := readMessage(raw)
	var blocks []json.RawMessage
	if m.Role != roleUser || json.Unmarshal(m.Content, &blocks) != nil {
		return []json.RawMessage{raw}
	}
	var messages []json.RawMessage
	for _, block := range blocks {
		var b struct {
			Type       string           `json:"type"`
			Text       json.RawMessage  `json:"text"`
			ToolResult *json.RawMessage `json:"toolResult"`
		}
		_ = json.Unmarshal(block, &b)
		switch {
		case b.Type == "tool_result" || b.ToolResult != nil:
			messages = append(messages, wrapMessage(roleTool, block))
		case len(b.Text) > 0:
			messages = append(messages, wrapMessage(roleUser, fmt.Appendf(nil, `[{"type":"text","text":%s}]`, b.Text)))
		}
	}
	if messages == nil {
		return []json.RawMessage{wrapMessage(roleUser, json.RawMessage("[]"))}
	}
	return messages
}

// checkToolPairs applies a rule Anthropic documents for the Messages API: the user turn after a tool call starts
// with the result of every call, and a result answers a call of the turn before it. Consecutive user messages are
// one turn.
func checkToolPairs(messages []json.RawMessage) error {
	unanswered := errors.New("tool_use ids were found without tool_result blocks immediately after")
	open := map[string]bool{}
	previous := ""
	for i, raw := range messages {
		m := readMessage(raw)
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
		}
		isText := json.Unmarshal(m.Content, &blocks) != nil
		if len(open) > 0 && (m.Role == roleUser && isText || m.Role == roleAssistant && previous == roleUser) {
			return fmt.Errorf("messages.%d: %w", i, unanswered)
		}
		for _, b := range blocks {
			switch {
			case b.Type == "tool_use":
				open[b.ID] = true
			case b.Type == "tool_result" && !open[b.ToolUseID]:
				return fmt.Errorf("messages.%d: a tool_result answers no tool_use of the turn before it", i)
			case b.Type == "tool_result":
				delete(open, b.ToolUseID)
			case m.Role == roleUser && len(open) > 0:
				return fmt.Errorf("messages.%d: %w", i, unanswered)
			}
		}
		previous = m.Role
	}
	if len(open) > 0 {
		return fmt.Errorf("messages.%d: %w", len(messages)-1, unanswered)
	}
	return nil
}

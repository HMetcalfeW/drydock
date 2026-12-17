package gatewayreview

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
)

func TestHiddenSession(t *testing.T) {
	notFound := mcp.Meta{"kagent.dev/error-code": "not_found"}
	text := func(s string) []mcp.Content { return []mcp.Content{&mcp.TextContent{Text: s}} }
	for _, tc := range []struct {
		name   string
		result *mcp.CallToolResult
		want   bool
	}{
		{"filter message", &mcp.CallToolResult{Meta: notFound, Content: text("session or task not found")}, true},
		{"controller message", &mcp.CallToolResult{Meta: notFound, Content: text("Session not found")}, true},
		{"explicit null structured content", &mcp.CallToolResult{
			Meta: notFound, Content: text("session or task not found"), StructuredContent: json.RawMessage("null"),
		}, true},
		{"structured content present", &mcp.CallToolResult{
			Meta: notFound, Content: text("session or task not found"), StructuredContent: map[string]any{"task_id": "task-1"},
		}, false},
		{"other error code", &mcp.CallToolResult{
			Meta: mcp.Meta{"kagent.dev/error-code": "permission_denied"}, Content: text("session or task not found"),
		}, false},
		{"other message", &mcp.CallToolResult{Meta: notFound, Content: text("upstream diagnostic fixture")}, false},
		{"no content", &mcp.CallToolResult{Meta: notFound}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, hiddenSession(tc.result))
		})
	}
}

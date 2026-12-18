package gatewayreview

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type taskTimeline struct {
	TaskID    string `json:"task_id"`
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Total     int    `json:"total_items"`
	From      int    `json:"from_item"`
	Next      int    `json:"next_item"`
	Truncated bool   `json:"truncated"`
	Items     []struct {
		Index    int       `json:"index"`
		Omitted  int       `json:"omitted_bytes"`
		Message  *message  `json:"message"`
		Artifact *artifact `json:"artifact"`
	} `json:"items"`
}

func (g gateway) verifyMCPGet(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.origin+mcpRoute, nil)
	if err != nil {
		return errors.New("could not build MCP GET request")
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := g.http.Do(req)
	if err != nil {
		return errors.New("MCP GET did not reach the gateway")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		return errors.New("MCP GET did not return HTTP 405")
	}
	return nil
}

func (g gateway) connectMCP(ctx context.Context) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-gateway-review", Version: "0"}, &mcp.ClientOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	transport := &mcp.StreamableClientTransport{
		Endpoint:             g.origin + mcpRoute,
		HTTPClient:           g.http,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         maxReply,
	}
	return client.Connect(ctx, transport, nil)
}

func (g gateway) readMCP(ctx context.Context, ref taskRef) (reviewTask, error) {
	session, err := g.connectMCP(ctx)
	if err != nil {
		return reviewTask{}, errors.New("MCP gateway initialization failed")
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_task",
		Arguments: map[string]any{
			"session_id": ref.ContextID,
			"task_id":    ref.ID,
			"max_bytes":  128 << 10,
		},
	})
	if err != nil || result == nil || result.InputRequests != nil {
		return reviewTask{}, errors.New("MCP get_task request failed")
	}
	if result.IsError {
		if hiddenSession(result) {
			return reviewTask{}, errTaskHidden
		}
		return reviewTask{}, errors.New("unexpected MCP get_task tool error")
	}
	return decodeTimeline(result.StructuredContent, ref)
}

func hiddenSession(result *mcp.CallToolResult) bool {
	if result.Meta["kagent.dev/error-code"] != "not_found" || !absentStructured(result.StructuredContent) || len(result.Content) != 1 {
		return false
	}
	content, ok := result.Content[0].(*mcp.TextContent)
	return ok && (content.Text == "Session not found" || content.Text == "session or task not found")
}

// absentStructured reports a missing structured result: nil, or an explicit JSON null, which go-sdk decodes as
// json.RawMessage("null").
func absentStructured(v any) bool {
	raw, ok := v.(json.RawMessage)
	return v == nil || ok && (len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")))
}

func decodeTimeline(content any, ref taskRef) (reviewTask, error) {
	data, err := json.Marshal(content)
	if err != nil {
		return reviewTask{}, errors.New("could not decode MCP structured content")
	}
	var reply taskTimeline
	if json.Unmarshal(data, &reply) != nil || reply.TaskID != ref.ID || reply.SessionID != ref.ContextID {
		return reviewTask{}, errors.New("MCP returned a different or invalid task or context")
	}
	if reply.From != 0 || reply.Truncated || reply.Next != 0 || reply.Total != len(reply.Items) {
		return reviewTask{}, errors.New("MCP task timeline is incomplete")
	}
	t := reviewTask{taskRef: ref}
	t.Status.State = reply.State
	for i, item := range reply.Items {
		if item.Index != i || item.Omitted != 0 || (item.Artifact == nil) == (item.Message == nil) {
			return reviewTask{}, errors.New("MCP task timeline contains an invalid item")
		}
		if item.Artifact != nil {
			t.Artifacts = append(t.Artifacts, *item.Artifact)
		} else {
			t.History = append(t.History, *item.Message)
		}
	}
	return t, nil
}

type sessionSummary struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Operation string `json:"operation"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type sessionListPage struct {
	Sessions      []sessionSummary `json:"sessions"`
	NextPageToken string           `json:"next_page_token"`
}

type mcpTurn struct {
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
	Timestamp string `json:"timestamp"`
	User      string `json:"user"`
	Reply     string `json:"reply"`
	Artifacts int    `json:"artifacts"`
	Clipped   bool   `json:"clipped"`
}

type mcpTaskListPage struct {
	SessionID     string    `json:"session_id"`
	TotalSize     int       `json:"total_size"`
	NextPageToken string    `json:"next_page_token"`
	Truncated     bool      `json:"truncated"`
	Hint          string    `json:"hint"`
	Tasks         []mcpTurn `json:"tasks"`
	rawBytes      int
}

func (g gateway) callMCPTool(ctx context.Context, name string, args map[string]any, out any) (int, error) {
	session, err := g.connectMCP(ctx)
	if err != nil {
		return 0, errors.New("MCP gateway initialization failed")
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || result == nil || result.InputRequests != nil {
		return 0, fmt.Errorf("MCP %s request failed", name)
	}
	if result.IsError {
		if hiddenSession(result) {
			return 0, errTaskHidden
		}
		return 0, fmt.Errorf("unexpected MCP %s tool error", name)
	}
	if absentStructured(result.StructuredContent) {
		return 0, fmt.Errorf("MCP %s omitted structured content", name)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil || jsonv2.Unmarshal(data, out) != nil {
		return 0, fmt.Errorf("could not decode MCP %s structured content", name)
	}
	return len(data), nil
}

func (g gateway) listMCPSessions(ctx context.Context, agentName string, pageSize int, pageToken string, allStates bool) (sessionListPage, error) {
	args := map[string]any{
		"agent":      map[string]string{"namespace": "kagent", "name": agentName},
		"all_states": allStates,
	}
	if pageSize > 0 {
		args["page_size"] = pageSize
	}
	if pageToken != "" {
		args["page_token"] = pageToken
	}
	var page sessionListPage
	if _, err := g.callMCPTool(ctx, "list_sessions", args, &page); err != nil {
		return sessionListPage{}, err
	}
	return page, nil
}

func (g gateway) listMCPTasks(ctx context.Context, sessionID string, pageSize int, pageToken string, maxBytes int) (mcpTaskListPage, error) {
	if sessionID == "" || strings.TrimSpace(sessionID) != sessionID {
		return mcpTaskListPage{}, errors.New("invalid MCP list_tasks session_id")
	}
	args := map[string]any{"session_id": sessionID}
	if pageSize > 0 {
		args["page_size"] = pageSize
	}
	if pageToken != "" {
		args["page_token"] = pageToken
	}
	if maxBytes > 0 {
		args["max_bytes"] = maxBytes
	}
	var page mcpTaskListPage
	rawBytes, err := g.callMCPTool(ctx, "list_tasks", args, &page)
	if err != nil {
		return mcpTaskListPage{}, err
	}
	if page.SessionID != sessionID || page.TotalSize < 0 || len(page.Tasks) > page.TotalSize {
		return mcpTaskListPage{}, errors.New("MCP list_tasks returned a different or invalid session")
	}
	page.rawBytes = rawBytes
	return page, nil
}

func (g gateway) readMCPTaskPage(ctx context.Context, ref taskRef, fromItem, maxBytes int) (taskTimeline, error) {
	if !ref.valid() || fromItem < 0 || maxBytes < 0 {
		return taskTimeline{}, errors.New("invalid MCP get_task request parameters")
	}
	args := map[string]any{
		"session_id": ref.ContextID,
		"task_id":    ref.ID,
	}
	if fromItem > 0 {
		args["from_item"] = fromItem
	}
	if maxBytes > 0 {
		args["max_bytes"] = maxBytes
	}
	var reply taskTimeline
	if _, err := g.callMCPTool(ctx, "get_task", args, &reply); err != nil {
		return taskTimeline{}, err
	}
	if err := validateTaskTimeline(reply, ref, fromItem); err != nil {
		return taskTimeline{}, err
	}
	return reply, nil
}

func validateTaskTimeline(reply taskTimeline, ref taskRef, fromItem int) error {
	if reply.TaskID != ref.ID || reply.SessionID != ref.ContextID {
		return errors.New("MCP returned a different or invalid task or context")
	}
	if reply.From != fromItem || reply.Total < 0 || reply.From+len(reply.Items) > reply.Total {
		return errors.New("MCP task timeline returned invalid item bounds")
	}
	if reply.Next < 0 || reply.Next > reply.Total || (reply.Next > 0 && reply.Next <= fromItem) {
		return errors.New("MCP task timeline returned an invalid next_item cursor")
	}
	hasOmitted := false
	for i, item := range reply.Items {
		if item.Index != fromItem+i {
			return errors.New("MCP task timeline returned non-sequential item indices")
		}
		omitted := item.Omitted > 0 && item.Message == nil && item.Artifact == nil
		present := item.Omitted == 0 && (item.Message != nil) != (item.Artifact != nil)
		if !omitted && !present {
			return errors.New("MCP task timeline contains an invalid item")
		}
		if omitted {
			hasOmitted = true
		}
	}
	if reply.Next > 0 {
		if reply.Next != fromItem+len(reply.Items) || reply.Next >= reply.Total || !reply.Truncated {
			return errors.New("MCP task timeline returned an invalid next_item cursor")
		}
	} else if fromItem+len(reply.Items) != reply.Total {
		return errors.New("MCP task timeline omitted trailing items without next_item")
	}
	if hasOmitted && !reply.Truncated {
		return errors.New("MCP task timeline omitted item bytes without setting truncated")
	}
	return nil
}

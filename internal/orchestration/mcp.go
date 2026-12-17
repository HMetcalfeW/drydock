package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxMCPResult  = 1 << 20
	minMCPResult  = 4 << 10
	defaultMCPMax = 128 << 10
)

type bearerKey struct{}

type agentRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type agentListInput struct {
	Namespace string `json:"namespace,omitempty"`
}

type agentListOutput struct {
	Agents []agentRef `json:"agents"`
}

type invokeInput struct {
	SessionID string    `json:"session_id,omitempty"`
	Agent     *agentRef `json:"agent,omitempty"`
	Message   string    `json:"message"`
	MessageID string    `json:"message_id,omitempty"`
}

type sessionListInput struct {
	Agent     agentRef `json:"agent"`
	PageSize  int      `json:"page_size,omitempty"`
	PageToken string   `json:"page_token,omitempty"`
	AllStates bool     `json:"all_states,omitempty"`
}

type taskListInput struct {
	SessionID string `json:"session_id"`
	PageSize  int    `json:"page_size,omitempty"`
	PageToken string `json:"page_token,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}

type taskInput struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	FromItem  int    `json:"from_item,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}

func (h *filter) mcpHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "drydock-orchestration", Version: "1.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}
	mcp.AddTool(server, &mcp.Tool{Name: "list_agents", Description: "List agents admitted at this endpoint.", Annotations: readOnly}, h.listAgents)
	mcp.AddTool(server, &mcp.Tool{Name: "invoke_agent", Description: "Send text to an admitted agent or continue your session."}, h.invokeAgent)
	mcp.AddTool(server, &mcp.Tool{Name: "list_sessions", Description: "List your sessions for a selected agent.", Annotations: readOnly}, h.listSessions)
	mcp.AddTool(server, &mcp.Tool{Name: "list_tasks", Description: "List tasks in your session.", Annotations: readOnly}, h.listTasks)
	mcp.AddTool(server, &mcp.Tool{Name: "get_task", Description: "Read one task in your session.", Annotations: readOnly}, h.getTask)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
}

func (h *filter) serveMCP(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeStatus(w, http.StatusMethodNotAllowed)
		return
	}
	body, ok := readRequest(w, r)
	if !ok {
		return
	}
	request, ok := parseRPC(body)
	if !ok || len(request.ID) != 0 && !validRPCID(request.ID) {
		writeRPCError(w, nil, -32600, "Invalid Request")
		return
	}
	switch request.Method {
	case "server/discover", "initialize", "notifications/initialized", "ping", "tools/list", "tools/call":
		replayed := r.WithContext(context.WithValue(r.Context(), bearerKey{}, token))
		replayed.Body = io.NopCloser(bytes.NewReader(body))
		replayed.ContentLength = int64(len(body))
		h.mcp.ServeHTTP(w, replayed)
	default:
		writeRPCError(w, request.ID, -32601, "Method not found")
	}
}

func (h *filter) allowed(ref agentRef) bool {
	return ref.Namespace == agentNamespace && h.agents[ref.Name]
}

func (h *filter) listAgents(_ context.Context, _ *mcp.CallToolRequest, input agentListInput) (*mcp.CallToolResult, *agentListOutput, error) {
	if input.Namespace != "" && input.Namespace != agentNamespace {
		return nil, nil, errAgentDenied
	}
	out := &agentListOutput{Agents: make([]agentRef, 0, len(h.agents))}
	names := make([]string, 0, len(h.agents))
	for name := range h.agents {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		out.Agents = append(out.Agents, agentRef{Namespace: agentNamespace, Name: name})
	}
	return nil, out, nil
}

func (h *filter) invokeAgent(ctx context.Context, _ *mcp.CallToolRequest, input invokeInput) (*mcp.CallToolResult, any, error) {
	if (input.SessionID == "") == (input.Agent == nil) || !optionalID(input.SessionID) || !optionalID(input.MessageID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText {
		return invalidArguments()
	}
	if input.Agent != nil && !h.allowed(*input.Agent) {
		return toolFailure(errAgentDenied, "permission_denied"), nil, nil
	}
	return h.controllerTool(ctx, "invoke_agent", input, input.SessionID)
}

func (h *filter) listSessions(ctx context.Context, _ *mcp.CallToolRequest, input sessionListInput) (*mcp.CallToolResult, any, error) {
	if !h.allowed(input.Agent) {
		return toolFailure(errAgentDenied, "permission_denied"), nil, nil
	}
	if !validPage(input.PageSize, input.PageToken) {
		return invalidArguments()
	}
	if input.PageSize == 0 {
		input.PageSize = 50
	}
	return h.controllerTool(ctx, "list_sessions", input, "")
}

func (h *filter) listTasks(ctx context.Context, _ *mcp.CallToolRequest, input taskListInput) (*mcp.CallToolResult, any, error) {
	if !resourceID.MatchString(input.SessionID) || !validPage(input.PageSize, input.PageToken) || !validMaxBytes(input.MaxBytes) {
		return invalidArguments()
	}
	input.MaxBytes = boundResult(input.MaxBytes)
	return h.controllerTool(ctx, "list_tasks", input, input.SessionID)
}

func (h *filter) getTask(ctx context.Context, _ *mcp.CallToolRequest, input taskInput) (*mcp.CallToolResult, any, error) {
	if !resourceID.MatchString(input.SessionID) || !resourceID.MatchString(input.TaskID) ||
		input.FromItem < 0 || input.FromItem > 100_000 || !validMaxBytes(input.MaxBytes) {
		return invalidArguments()
	}
	input.MaxBytes = boundResult(input.MaxBytes)
	return h.controllerTool(ctx, "get_task", input, input.SessionID)
}

func validPage(size int, token string) bool { return size >= 0 && size <= 100 && len(token) <= 1024 }

func validMaxBytes(n int) bool { return n == 0 || n >= minMCPResult && n <= maxMCPResult }

func boundResult(n int) int {
	if n == 0 {
		return defaultMCPMax
	}
	return n
}

func invalidArguments() (*mcp.CallToolResult, any, error) {
	return toolFailure(errMCPParams, "invalid_argument"), nil, nil
}

func (h *filter) controllerTool(ctx context.Context, name string, input any, sessionID string) (*mcp.CallToolResult, any, error) {
	session, err := h.connectMCP(ctx)
	if err != nil {
		return nil, nil, errBackend
	}
	defer func() { _ = session.Close() }()
	if sessionID != "" {
		if failed := h.checkSession(ctx, session, sessionID); failed != nil {
			return failed, nil, nil
		}
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil || result == nil || result.InputRequests != nil {
		return nil, nil, errBackend
	}
	if result.IsError {
		if name == "invoke_agent" {
			return safeInvokeError(result, sessionID), nil, nil
		}
		return safeToolError(result), nil, nil
	}
	// Keep the pinned tool's structured result and text representation.
	return &mcp.CallToolResult{Content: result.Content, StructuredContent: structuredContent(result.StructuredContent)}, nil, nil
}

func (h *filter) checkSession(ctx context.Context, mcpSession *mcp.ClientSession, id string) *mcp.CallToolResult {
	result, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_session", Arguments: map[string]any{"session_id": id, "last_turns": 1, "max_bytes": minMCPResult},
	})
	if err != nil || result == nil {
		return toolFailure(errBackend, "")
	}
	if result.IsError {
		return safeToolError(result)
	}
	var output struct {
		Session struct {
			ID    string `json:"id"`
			Agent string `json:"agent"`
		} `json:"session"`
	}
	structured := structuredContent(result.StructuredContent)
	if structured == nil {
		return toolFailure(errBackend, "")
	}
	raw, err := json.Marshal(structured)
	if err != nil || json.Unmarshal(raw, &output) != nil || output.Session.ID != id {
		return toolFailure(errBackend, "")
	}
	namespace, name, _ := strings.Cut(output.Session.Agent, "/")
	if !h.allowed(agentRef{Namespace: namespace, Name: name}) {
		return toolFailure(errAgentDenied, "permission_denied")
	}
	return nil
}

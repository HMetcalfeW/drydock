package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const kagentErrorCode = "kagent.dev/error-code"

var (
	errAgentDenied = errors.New("agent is outside the admitted scope")
	errMCPParams   = errors.New("invalid tool arguments")
)

func (h *filter) connectMCP(ctx context.Context) (*mcp.ClientSession, error) {
	token, _ := ctx.Value(bearerKey{}).(string)
	if token == "" {
		return nil, errBackend
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             h.origin.JoinPath("mcp").String(),
		MaxRetries:           -1,
		MaxEventSize:         maxReplyBytes,
		DisableStandaloneSSE: true,
		HTTPClient: &http.Client{
			Transport:     bearerTransport{base: h.client.Transport, token: token},
			CheckRedirect: h.client.CheckRedirect,
			Timeout:       h.client.Timeout,
		},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-orchestration", Version: "1.0"}, nil)
	return client.Connect(ctx, transport, nil)
}

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t bearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	r := request.Clone(request.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := t.base.RoundTrip(r)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxReplyBytes)
	}
	return resp, err
}

type failedInvocation struct {
	SessionID string `json:"session_id"`
	ContextID string `json:"context_id"`
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
}

func safeInvokeError(result *mcp.CallToolResult, sessionID string) *mcp.CallToolResult {
	if _, hasCode := result.Meta[kagentErrorCode]; hasCode {
		return safeToolError(result)
	}
	structured := structuredContent(result.StructuredContent)
	if structured == nil {
		return safeToolError(result)
	}
	raw, err := json.Marshal(structured)
	var task failedInvocation
	if err != nil || json.Unmarshal(raw, &task) != nil || !resourceID.MatchString(task.SessionID) ||
		!resourceID.MatchString(task.TaskID) || task.ContextID != task.SessionID || (sessionID != "" && task.SessionID != sessionID) {
		return safeToolError(result)
	}
	switch task.State {
	case "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_AUTH_REQUIRED":
		// Keep the references needed for follow-up while stripping raw failure details.
		data, err := json.Marshal(task)
		if err != nil {
			return safeToolError(result)
		}
		return &mcp.CallToolResult{
			IsError: true, StructuredContent: json.RawMessage(data),
			Content: []mcp.Content{&mcp.TextContent{Text: string(data)}},
		}
	default:
		return safeToolError(result)
	}
}

// structuredContent returns the controller's structured result, or nil when it is absent. go-sdk decodes an
// explicit "structuredContent": null as json.RawMessage("null"), which carries no result either.
func structuredContent(v any) any {
	if raw, ok := v.(json.RawMessage); ok && (len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))) {
		return nil
	}
	return v
}

func safeToolError(result *mcp.CallToolResult) *mcp.CallToolResult {
	// Retain the pinned kagent error codes without emitting raw controller messages.
	code, _ := result.Meta[kagentErrorCode].(string)
	switch code {
	case "not_found":
		return toolFailure(errors.New("session or task not found"), code)
	case "permission_denied":
		return toolFailure(errors.New("operation forbidden"), code)
	case "invalid_argument", "unauthenticated", "already_exists", "failed_precondition", "resource_exhausted", "aborted", "unavailable", "internal":
		return toolFailure(errors.New("controller rejected the request"), code)
	default:
		return toolFailure(errBackend, "")
	}
}

func toolFailure(err error, code string) *mcp.CallToolResult {
	result := &mcp.CallToolResult{}
	result.SetError(err)
	if code != "" {
		result.Meta = mcp.Meta{kagentErrorCode: code}
	}
	return result
}

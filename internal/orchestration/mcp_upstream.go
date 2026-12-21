package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	kagentErrorCode = "kagent.dev/error-code"
	notAcceptedCode = "not_accepted"
)

// notAcceptedText is what the controller's MCP invoke_agent returns, with no error code, when Substrate
// refuses a send for capacity (the router parks it for about 60 seconds first) or kagent answers a repeat of a
// message ID whose first send is still being set up. The refused input never reaches the model.
const notAcceptedText = "input was not accepted; retry after the session becomes available"

var (
	errAgentDenied     = errors.New("agent is outside the admitted scope")
	errMCPParams       = errors.New("invalid tool arguments")
	errNoSessionOrTask = errors.New("session or task not found")
)

// pastEndText is what the controller's get_task answers, with no error code, to a from_item past the last item.
var pastEndText = regexp.MustCompile(`^from_item ([0-9]+) is past the task's ([0-9]+) items$`)

// pastLastItem is the refusal to give when get_task failed only because of the caller's from_item, else nil. It
// matches the whole text of a lone text block that repeats the number sent, so any other failure keeps the
// catch-all mapping. Only the item count is taken from that text, and as a number.
func pastLastItem(result *mcp.CallToolResult, input any) error {
	sent, ok := input.(taskInput)
	if !ok || result.Meta[kagentErrorCode] != nil || len(result.Content) != 1 {
		return nil
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return nil
	}
	match := pastEndText.FindStringSubmatch(text.Text)
	if match == nil || match[1] != strconv.Itoa(sent.FromItem) {
		return nil
	}
	items, err := strconv.Atoi(match[2])
	switch {
	case err != nil:
		return nil
	case items == 0:
		return fmt.Errorf("from_item %d is past the task's last item: the task has no items", sent.FromItem)
	}
	return fmt.Errorf("from_item %d is past the task's last item: the task has %d items, numbered 0 to %d",
		sent.FromItem, items, items-1)
}

func (h *filter) connectMCP(ctx context.Context) (*controllerSession, error) {
	token, _ := ctx.Value(bearerKey{}).(string)
	if token == "" {
		return nil, errBackend
	}
	seen := &exchange{}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             h.origin.JoinPath("mcp").String(),
		MaxRetries:           -1,
		MaxEventSize:         maxReplyBytes,
		DisableStandaloneSSE: true,
		HTTPClient: &http.Client{
			Transport:     bearerTransport{base: h.client.Transport, token: token, ctx: ctx, seen: seen},
			CheckRedirect: h.client.CheckRedirect,
			Timeout:       h.client.Timeout,
		},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-orchestration", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		class, status := seen.cause(err)
		h.logFailure(ctx, "connectMCP", "initialize", class, status)
		return nil, err
	}
	return &controllerSession{ClientSession: session, filter: h, seen: seen}, nil
}

type bearerTransport struct {
	base  http.RoundTripper
	token string
	ctx   context.Context
	// seen, when set, is told what failed.
	seen *exchange
}

func (t bearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, err
	}
	if t.ctx != nil {
		// Aborting detached cleanup requests (such as session.Close() DELETE) once the caller's
		// request context is done keeps the filter request bounded; the controller reaps idle sessions.
		if err := t.ctx.Err(); err != nil {
			if request.Body != nil {
				_ = request.Body.Close()
			}
			return nil, err
		}
	}
	reqCtx := request.Context()
	var release context.CancelFunc
	if t.ctx != nil && t.ctx != reqCtx {
		reqCtx, release = bindContext(reqCtx, t.ctx)
	}
	r := request.Clone(reqCtx)
	r.Header.Set("Authorization", "Bearer "+t.token)
	// A connect is several requests. Each POST starts afresh, so an earlier one's reply is not taken for this
	// one's, and the closing DELETE is not part of the call.
	seen := t.seen
	switch r.Method {
	case http.MethodPost:
		seen.note("", 0)
	case http.MethodDelete:
		seen = nil
	}
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		seen.note(transportClass(err), 0)
		if release != nil {
			release()
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		if release != nil {
			release()
		}
		return resp, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		seen.note(classStatus, resp.StatusCode)
	}
	body := resp.Body
	if release != nil {
		body = &cancelOnCloseBody{ReadCloser: body, cancel: release}
	}
	resp.Body = http.MaxBytesReader(nil, body, maxReplyBytes)
	if seen != nil {
		resp.Body = &notingBody{ReadCloser: resp.Body, seen: seen, status: resp.StatusCode}
	}
	return resp, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	once   sync.Once
	cancel context.CancelFunc
	err    error
}

func (b *cancelOnCloseBody) Close() error {
	b.once.Do(func() {
		defer b.cancel()
		b.err = b.ReadCloser.Close()
	})
	return b.err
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
	if structured == nil && isNotAccepted(result) {
		return notAcceptedFailure(true)
	}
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

// isNotAccepted reports whether the controller refused the send with its fixed "not accepted" text and nothing
// else. It matches the whole text of a lone text block, so any other failure keeps the catch-all mapping. The
// caller checks that the result carries no structured content, so a failed task keeps its references.
func isNotAccepted(result *mcp.CallToolResult) bool {
	if len(result.Content) != 1 {
		return false
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	return ok && strings.TrimSpace(text.Text) == notAcceptedText
}

const (
	notAcceptedWithIDMessage = "input was not accepted by this call (for example, the worker pool is full); an earlier send " +
		"under the same message_id may still be running, and this path cannot reconcile it: check list_sessions, " +
		"list_tasks and get_task by hand. Retry only with the same message_id and message bytes, after a person " +
		"approves, and never with a new message_id"
	notAcceptedNoIDMessage = "input was not accepted by this call (for example, the worker pool is full); this call carried no " +
		"message_id, so there is no ID to repeat: any retry is a new, separately billed run that a person decides on"
)

// notAcceptedFailure tells the caller this send was refused, so it is not an outage. The filter never retries. With
// a message_id the caller may repeat the same ID and bytes once a person approves, which kagent deduplicates;
// without one a retry can only be a new run.
func notAcceptedFailure(hadMessageID bool) *mcp.CallToolResult {
	if hadMessageID {
		return toolFailure(errors.New(notAcceptedWithIDMessage), notAcceptedCode)
	}
	return toolFailure(errors.New(notAcceptedNoIDMessage), notAcceptedCode)
}

func safeToolError(result *mcp.CallToolResult) *mcp.CallToolResult {
	// Retain the pinned kagent error codes without emitting raw controller messages.
	code, _ := result.Meta[kagentErrorCode].(string)
	switch code {
	case "not_found":
		return toolFailure(errNoSessionOrTask, code)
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

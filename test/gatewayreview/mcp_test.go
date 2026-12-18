package gatewayreview

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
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

type prepareReceipt struct {
	MessageID            string `json:"message_id"`
	Origin               string `json:"origin"`
	PrincipalFingerprint string `json:"principal_fingerprint"`
	Agent                struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"agent"`
	SessionMode   string `json:"session_mode"`
	SessionID     string `json:"session_id"`
	ContentSHA256 string `json:"content_sha256"`
	ExpiresAt     string `json:"expires_at"`
}

type asyncTaskReply struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	ContextID string `json:"context_id"`
	TaskID    string `json:"task_id"`
	MessageID string `json:"message_id"`
	State     string `json:"state"`
}

func findInvocationArgs(prep prepareReceipt) map[string]any {
	args := map[string]any{
		"message_id":                     prep.MessageID,
		"agent":                          map[string]string{"namespace": prep.Agent.Namespace, "name": prep.Agent.Name},
		"expected_principal_fingerprint": prep.PrincipalFingerprint,
		"expected_content_sha256":        prep.ContentSHA256,
	}
	if prep.SessionID != "" {
		args["session_id"] = prep.SessionID
	}
	return args
}

func (g gateway) callMCPToolRaw(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	session, err := g.connectMCP(ctx)
	if err != nil {
		return nil, errors.New("MCP gateway initialization failed")
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || result == nil || result.InputRequests != nil {
		return nil, fmt.Errorf("MCP %s request failed", name)
	}
	return result, nil
}

func requireMCPToolErrorCode(ctx context.Context, g gateway, tool string, args map[string]any, wantCode string) error {
	result, err := g.callMCPToolRaw(ctx, tool, args)
	if err != nil {
		return err
	}
	if !result.IsError {
		return fmt.Errorf("expected MCP %s tool error %q, got success", tool, wantCode)
	}
	gotCode, _ := result.Meta["kagent.dev/error-code"].(string)
	if gotCode != wantCode {
		return fmt.Errorf("expected MCP %s error code %q, got %q", tool, wantCode, gotCode)
	}
	return nil
}

var (
	errDroppedAck          = errors.New("dropped accepted async invoke_agent reply")
	errAsyncOutcomeUnknown = errors.New("async invoke_agent returned outcome_unknown")
)

func allowlistedValue(v string, allowed ...string) string {
	if v == "" || slices.Contains(allowed, v) {
		return v
	}
	return "(unexpected)"
}

type droppedAckTransport struct {
	base    http.RoundTripper
	dropped atomic.Int32
	mu      sync.Mutex
	lastErr error
}

func (t *droppedAckTransport) setErr(err error) {
	t.mu.Lock()
	t.lastErr = err
	t.mu.Unlock()
}

func (t *droppedAckTransport) getErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastErr
}

func (t *droppedAckTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.Body == nil {
		return t.base.RoundTrip(r)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReply+1))
	_ = r.Body.Close()
	if err != nil || len(body) > maxReply {
		return nil, errors.New("could not read bounded MCP request body")
	}
	var rpc struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &rpc)
	dropReply := rpc.Method == "tools/call" && rpc.Params.Name == "invoke_agent"

	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(body))
	r2.ContentLength = int64(len(body))

	resp, err := t.base.RoundTrip(r2)
	if err != nil {
		if dropReply {
			t.setErr(errors.New("upstream gateway request failed"))
		}
		return nil, err
	}
	if !dropReply {
		return resp, nil
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	_ = resp.Body.Close()
	if readErr != nil || len(respBody) > maxReply {
		t.setErr(errors.New("upstream gateway body read failed"))
		return nil, errors.New("upstream gateway body read failed")
	}
	var reply struct {
		Result struct {
			IsError           bool           `json:"isError"`
			Meta              map[string]any `json:"_meta"`
			StructuredContent struct {
				Kind string `json:"kind"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	decodeErr := json.Unmarshal(respBody, &reply)
	rawCode, _ := reply.Result.Meta["kagent.dev/error-code"].(string)
	code := allowlistedValue(rawCode,
		"outcome_unknown", "not_found", "invalid_argument", "permission_denied", "unauthenticated",
		"already_exists", "failed_precondition", "resource_exhausted", "aborted", "unavailable", "internal",
	)
	kind := allowlistedValue(reply.Result.StructuredContent.Kind, "task", "message")
	if resp.StatusCode == http.StatusOK && decodeErr == nil && !reply.Result.IsError && reply.Result.StructuredContent.Kind == "task" {
		t.dropped.Add(1)
		return nil, errDroppedAck
	}
	if resp.StatusCode == http.StatusOK && decodeErr == nil && reply.Result.IsError && rawCode == "outcome_unknown" {
		t.setErr(fmt.Errorf("%w (status=%d isError=%t error_code=%q kind=%q)",
			errAsyncOutcomeUnknown, resp.StatusCode, reply.Result.IsError, code, kind))
	} else {
		t.setErr(fmt.Errorf("expected accepted async task 200 before drop, got status=%d isError=%t error_code=%q kind=%q",
			resp.StatusCode, reply.Result.IsError, code, kind))
	}
	resp.Body = io.NopCloser(bytes.NewReader(respBody))
	resp.ContentLength = int64(len(respBody))
	return resp, nil
}

type droppedAckClient struct {
	origin    string
	http      *http.Client
	transport *droppedAckTransport
}

func newDroppedAckClient(target gateway) *droppedAckClient {
	dt := &droppedAckTransport{base: target.http.Transport}
	return &droppedAckClient{
		origin: target.origin,
		http: &http.Client{
			Transport:     dt,
			Timeout:       target.http.Timeout,
			CheckRedirect: target.http.CheckRedirect,
		},
		transport: dt,
	}
}

func (c *droppedAckClient) invokeExpectDrop(ctx context.Context, args map[string]any) error {
	c.transport.setErr(nil)
	before := c.transport.dropped.Load()
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-gateway-review-dropped-ack", Version: "0"}, &mcp.ClientOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	transport := &mcp.StreamableClientTransport{
		Endpoint:             c.origin + mcpRoute,
		HTTPClient:           c.http,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         maxReply,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return errors.New("dropped-ack MCP initialization failed")
	}
	defer func() { _ = session.Close() }()
	_, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: "invoke_agent", Arguments: args})
	if c.transport.dropped.Load() != before+1 {
		if err := c.transport.getErr(); err != nil {
			return err
		}
		return errors.New("dropped-ack transport did not intercept an accepted invoke_agent reply")
	}
	if !errors.Is(callErr, errDroppedAck) {
		return errors.New("dropped-ack transport did not surface the dropped-ack error to the client")
	}
	return nil
}

func TestAsyncMCPThroughFilter(t *testing.T) {
	const ownerSubject = "system:serviceaccount:kagent:review-owner"
	const otherSubject = "system:serviceaccount:kagent:review-other"

	controller := &fixture{t: t, output: mockReply, controller: true}
	filter, err := orchestration.New(orchestration.Config{
		Hostname:   "localhost",
		PublicPort: 18443,
		Audience:   orchestration.Audience,
		Subjects:   []string{ownerSubject, otherSubject},
		Agents:     []string{"review", "sample"},
	}, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
		assert.Equal(t, orchestration.Audience, aud)
		var identity orchestration.Identity
		switch bearer {
		case fixtureOwner:
			identity.User.Username, identity.User.UID = ownerSubject, "a"
		case fixtureOther:
			identity.User.Username, identity.User.UID = otherSubject, "b"
		default:
			return identity, nil
		}
		identity.Authenticated, identity.Audiences = true, []string{aud}
		return identity, nil
	}, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
	require.NoError(t, err)

	edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
		response := httptest.NewRecorder()
		response.Header().Set(edgeHeader, "agentgateway")
		filter.ServeHTTP(response, req)
		return response.Result(), nil
	})

	ownerGW := gateway{origin: fixtureURL, http: gatewayClient(edge, fixtureURL, fixtureOwner, fixtureRun)}
	otherGW := gateway{origin: fixtureURL, http: gatewayClient(edge, fixtureURL, fixtureOther, fixtureRun)}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var freshPrep prepareReceipt
	_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
		"agent":   map[string]string{"namespace": "kagent", "name": "review"},
		"message": prompt,
	}, &freshPrep)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(freshPrep.MessageID, "ddm-"))
	assert.Equal(t, fixtureURL, freshPrep.Origin)
	assert.Equal(t, "kagent", freshPrep.Agent.Namespace)
	assert.Equal(t, "review", freshPrep.Agent.Name)
	assert.Equal(t, "fresh", freshPrep.SessionMode)
	assert.Empty(t, freshPrep.SessionID)
	assert.Len(t, freshPrep.PrincipalFingerprint, 16)
	assert.Len(t, freshPrep.ContentSHA256, 64)
	assert.NotEmpty(t, freshPrep.ExpiresAt)

	controller.mu.Lock()
	assert.Zero(t, controller.submits, "prepare_invoke must not submit work")
	controller.mu.Unlock()

	var freshInv asyncTaskReply
	_, err = ownerGW.callMCPTool(ctx, "invoke_agent", map[string]any{
		"agent":              map[string]string{"namespace": "kagent", "name": "review"},
		"message":            prompt,
		"message_id":         freshPrep.MessageID,
		"return_immediately": true,
	}, &freshInv)
	require.NoError(t, err)
	assert.Equal(t, "task", freshInv.Kind)
	assert.Equal(t, firstTask.ContextID, freshInv.SessionID)
	assert.Equal(t, firstTask.ContextID, freshInv.ContextID)
	assert.Equal(t, firstTask.ID, freshInv.TaskID)
	assert.Equal(t, freshPrep.MessageID, freshInv.MessageID)
	assert.Equal(t, "TASK_STATE_SUBMITTED", freshInv.State)

	controller.mu.Lock()
	assert.Equal(t, 1, controller.submits)
	assert.Equal(t, freshPrep.MessageID, controller.input.ID)
	controller.mu.Unlock()

	// Owner reads task through MCP get_task
	ref := taskRef{ID: freshInv.TaskID, ContextID: freshInv.SessionID}
	gotTask, err := ownerGW.readMCP(ctx, ref)
	require.NoError(t, err)
	assert.Equal(t, completed, gotTask.Status.State)
	require.Len(t, gotTask.History, 1)
	assert.Equal(t, freshPrep.MessageID, gotTask.History[0].ID)
	require.Len(t, gotTask.Artifacts, 1)
	require.Len(t, gotTask.Artifacts[0].Parts, 1)
	require.NotNil(t, gotTask.Artifacts[0].Parts[0].Text)
	assert.Equal(t, mockReply, *gotTask.Artifacts[0].Parts[0].Text)

	// Second caller gets not_found on get_task
	_, err = otherGW.readMCP(ctx, ref)
	require.ErrorIs(t, err, errTaskHidden)

	// Continuation: prepare_invoke -> invoke_agent(return_immediately: true)
	const followUpPrompt = "Summarize the review findings in one sentence."
	var contPrep prepareReceipt
	_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
		"session_id": freshInv.SessionID,
		"message":    followUpPrompt,
	}, &contPrep)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(contPrep.MessageID, "ddm-"))
	assert.NotEqual(t, freshPrep.MessageID, contPrep.MessageID)
	assert.Equal(t, "continue", contPrep.SessionMode)
	assert.Equal(t, freshInv.SessionID, contPrep.SessionID)
	assert.Equal(t, "kagent", contPrep.Agent.Namespace)
	assert.Equal(t, "review", contPrep.Agent.Name)

	var contInv asyncTaskReply
	_, err = ownerGW.callMCPTool(ctx, "invoke_agent", map[string]any{
		"session_id":         freshInv.SessionID,
		"message":            followUpPrompt,
		"message_id":         contPrep.MessageID,
		"return_immediately": true,
	}, &contInv)
	require.NoError(t, err)
	assert.Equal(t, "task", contInv.Kind)
	assert.Equal(t, freshInv.SessionID, contInv.SessionID)
	assert.Equal(t, freshInv.SessionID, contInv.ContextID)
	assert.Equal(t, secondTask.ID, contInv.TaskID)
	assert.NotEqual(t, freshInv.TaskID, contInv.TaskID)
	assert.Equal(t, contPrep.MessageID, contInv.MessageID)
	assert.Equal(t, "TASK_STATE_SUBMITTED", contInv.State)

	controller.mu.Lock()
	assert.Equal(t, 2, controller.submits)
	contInput, hasContInput := controller.inputs[contInv.TaskID]
	controller.mu.Unlock()
	require.True(t, hasContInput)
	assert.Equal(t, freshInv.SessionID, contInput.ContextID)
	assert.Equal(t, contPrep.MessageID, contInput.ID)

	// Both tasks remain independently readable via MCP get_task with their submitted prompts preserved.
	firstRead, err := ownerGW.readMCP(ctx, taskRef{ID: freshInv.TaskID, ContextID: freshInv.SessionID})
	require.NoError(t, err)
	require.Len(t, firstRead.History, 1)
	assert.Equal(t, freshPrep.MessageID, firstRead.History[0].ID)
	require.Len(t, firstRead.History[0].Parts, 1)
	require.NotNil(t, firstRead.History[0].Parts[0].Text)
	assert.JSONEq(t, prompt, *firstRead.History[0].Parts[0].Text)

	contRef := taskRef{ID: contInv.TaskID, ContextID: contInv.SessionID}
	contRead, err := ownerGW.readMCP(ctx, contRef)
	require.NoError(t, err)
	assert.Equal(t, completed, contRead.Status.State)
	require.Len(t, contRead.History, 1)
	assert.Equal(t, contPrep.MessageID, contRead.History[0].ID)
	require.Len(t, contRead.History[0].Parts, 1)
	require.NotNil(t, contRead.History[0].Parts[0].Text)
	assert.Equal(t, followUpPrompt, *contRead.History[0].Parts[0].Text)

	// Second caller gets not_found on the continuation task and cannot prepare_invoke on owner's session.
	_, err = otherGW.readMCP(ctx, contRef)
	require.ErrorIs(t, err, errTaskHidden)

	var otherPrep prepareReceipt
	_, err = otherGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
		"session_id": freshInv.SessionID,
		"message":    followUpPrompt,
	}, &otherPrep)
	require.ErrorIs(t, err, errTaskHidden)

	controller.mu.Lock()
	assert.Equal(t, 2, controller.submits)
	controller.mu.Unlock()
}

func TestAsyncMCPRecoveryContractsThroughFilter(t *testing.T) {
	const (
		ownerSubject = "system:serviceaccount:kagent:review-owner"
		otherSubject = "system:serviceaccount:kagent:review-other"
	)
	reviewAgent := map[string]string{"namespace": "kagent", "name": "review"}

	newStack := func(t *testing.T, publicPort int) (controller *historyStub, ownerGW, renewedGW, otherGW gateway, setOwnerUID func(string)) {
		t.Helper()
		controller = newHistoryStub(t, true, "")
		controller.allowInitialOwner = true
		controller.omitTaskIDs = make(map[string]bool)

		var uidMu sync.Mutex
		ownerUID := "a"
		setOwnerUID = func(uid string) {
			uidMu.Lock()
			ownerUID = uid
			uidMu.Unlock()
		}

		reviewFn := func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
			assert.Equal(t, orchestration.Audience, aud)
			var identity orchestration.Identity
			switch bearer {
			case fixtureOwner, fixtureOwnerRenewed:
				uidMu.Lock()
				uid := ownerUID
				uidMu.Unlock()
				identity.User.Username, identity.User.UID = ownerSubject, uid
			case fixtureOther:
				identity.User.Username, identity.User.UID = otherSubject, "b"
			default:
				return identity, nil
			}
			identity.Authenticated, identity.Audiences = true, []string{aud}
			return identity, nil
		}

		filter, err := orchestration.New(orchestration.Config{
			Hostname:   "localhost",
			PublicPort: publicPort,
			Audience:   orchestration.Audience,
			Subjects:   []string{ownerSubject, otherSubject},
			Agents:     []string{"review", "sample"},
		}, reviewFn, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
		require.NoError(t, err)

		edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
			rec := httptest.NewRecorder()
			rec.Header().Set(edgeHeader, "agentgateway")
			filter.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		origin := fmt.Sprintf("https://localhost:%d", publicPort)
		ownerGW = gateway{origin: origin, http: gatewayClient(edge, origin, fixtureOwner, fixtureRun)}
		renewedGW = gateway{origin: origin, http: gatewayClient(edge, origin, fixtureOwnerRenewed, fixtureRun)}
		otherGW = gateway{origin: origin, http: gatewayClient(edge, origin, fixtureOther, fixtureRun)}
		return controller, ownerGW, renewedGW, otherGW, setOwnerUID
	}

	t.Run("zero-crypto happy path and dropped-ack proxy seam recover fresh and continuation with renewed token", func(t *testing.T) {
		controller, ownerGW, renewedGW, _, _ := newStack(t, 18443)
		dropper := newDroppedAckClient(ownerGW)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		// Fresh turn: prepare_invoke with fixtureOwner -> dropped-ack invoke_agent -> find_invocation with fixtureOwnerRenewed.
		var freshPrep prepareReceipt
		_, err := ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": asyncFreshPrompt,
		}, &freshPrep)
		require.NoError(t, err)
		controller.mu.Lock()
		assert.Zero(t, controller.sendCalls)
		controller.mu.Unlock()

		require.NoError(t, dropper.invokeExpectDrop(ctx, map[string]any{
			"agent":              reviewAgent,
			"message":            asyncFreshPrompt,
			"message_id":         freshPrep.MessageID,
			"return_immediately": true,
		}))
		controller.mu.Lock()
		assert.Equal(t, 1, controller.sendCalls, "fresh dropped-ack dispatch must send exactly once")
		controller.mu.Unlock()

		var freshFound asyncTaskReply
		_, err = renewedGW.callMCPTool(ctx, "find_invocation", findInvocationArgs(freshPrep), &freshFound)
		require.NoError(t, err)
		assert.Equal(t, "task", freshFound.Kind)
		assert.NotEmpty(t, freshFound.SessionID)
		assert.Equal(t, freshFound.SessionID, freshFound.ContextID)
		assert.NotEmpty(t, freshFound.TaskID)
		assert.Equal(t, freshPrep.MessageID, freshFound.MessageID)
		assert.Equal(t, completed, freshFound.State)
		controller.mu.Lock()
		assert.Equal(t, 1, controller.sendCalls, "find_invocation must not dispatch extra SendMessage calls")
		controller.mu.Unlock()

		freshRead, err := renewedGW.readMCP(ctx, taskRef{ID: freshFound.TaskID, ContextID: freshFound.SessionID})
		require.NoError(t, err)
		assert.True(t, containsUserMessage(freshRead.History, newUserMessage(freshPrep.MessageID, asyncFreshPrompt)))

		// Continuation turn: prepare_invoke with fixtureOwner -> dropped-ack invoke_agent -> find_invocation with fixtureOwnerRenewed.
		var contPrep prepareReceipt
		_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"session_id": freshFound.SessionID,
			"message":    asyncContPrompt,
		}, &contPrep)
		require.NoError(t, err)
		assert.Equal(t, "continue", contPrep.SessionMode)
		assert.Equal(t, freshFound.SessionID, contPrep.SessionID)
		controller.mu.Lock()
		assert.Equal(t, 1, controller.sendCalls)
		controller.mu.Unlock()

		require.NoError(t, dropper.invokeExpectDrop(ctx, map[string]any{
			"session_id":         freshFound.SessionID,
			"message":            asyncContPrompt,
			"message_id":         contPrep.MessageID,
			"return_immediately": true,
		}))
		controller.mu.Lock()
		assert.Equal(t, 2, controller.sendCalls, "continuation dropped-ack dispatch must send exactly once")
		controller.mu.Unlock()

		var contFound asyncTaskReply
		_, err = renewedGW.callMCPTool(ctx, "find_invocation", findInvocationArgs(contPrep), &contFound)
		require.NoError(t, err)
		assert.Equal(t, "task", contFound.Kind)
		assert.Equal(t, freshFound.SessionID, contFound.SessionID)
		assert.Equal(t, freshFound.SessionID, contFound.ContextID)
		assert.NotEmpty(t, contFound.TaskID)
		assert.NotEqual(t, freshFound.TaskID, contFound.TaskID)
		assert.Equal(t, contPrep.MessageID, contFound.MessageID)
		controller.mu.Lock()
		assert.Equal(t, 2, controller.sendCalls, "continuation find_invocation must not dispatch extra SendMessage calls")
		controller.mu.Unlock()

		contRead, err := renewedGW.readMCP(ctx, taskRef{ID: contFound.TaskID, ContextID: contFound.SessionID})
		require.NoError(t, err)
		assert.True(t, containsUserMessage(contRead.History, newUserMessage(contPrep.MessageID, asyncContPrompt)))
	})

	t.Run("whitespace drift and 4-step ambiguous-dispatch contract refuse automatic retry", func(t *testing.T) {
		controller, ownerGW, renewedGW, _, _ := newStack(t, 18443)
		dropper := newDroppedAckClient(ownerGW)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		// Pre-dispatch whitespace drift fails invalid_argument with 0 sends; fresh prepare_invoke then succeeds.
		const baseMsg = "check whitespace drift"
		var driftPrep prepareReceipt
		_, err := ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": baseMsg,
		}, &driftPrep)
		require.NoError(t, err)

		require.NoError(t, requireMCPToolErrorCode(ctx, ownerGW, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            baseMsg + " ",
			"message_id":         driftPrep.MessageID,
			"return_immediately": true,
		}, "invalid_argument"))
		controller.mu.Lock()
		assert.Zero(t, controller.sendCalls, "whitespace drift must not dispatch SendMessage")
		controller.mu.Unlock()

		var correctedPrep prepareReceipt
		_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": baseMsg + " ",
		}, &correctedPrep)
		require.NoError(t, err)
		var correctedReply asyncTaskReply
		_, err = ownerGW.callMCPTool(ctx, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            baseMsg + " ",
			"message_id":         correctedPrep.MessageID,
			"return_immediately": true,
		}, &correctedReply)
		require.NoError(t, err)
		assert.Equal(t, "task", correctedReply.Kind)

		// 4-step ambiguous-dispatch contract:
		controller.mu.Lock()
		beforeAmbiguous := controller.sendCalls
		controller.mu.Unlock()

		const ambiguousPrompt = "ambiguous billing contract prompt"
		var ambPrep prepareReceipt
		_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": ambiguousPrompt,
		}, &ambPrep)
		require.NoError(t, err)

		// Step 1: Original send accepted by controller, ack dropped by in-process transport seam.
		require.NoError(t, dropper.invokeExpectDrop(ctx, map[string]any{
			"agent":              reviewAgent,
			"message":            ambiguousPrompt,
			"message_id":         ambPrep.MessageID,
			"return_immediately": true,
		}))
		controller.mu.Lock()
		assert.Equal(t, beforeAmbiguous+1, controller.sendCalls)
		lastTaskID := controller.taskOrder[len(controller.taskOrder)-1]
		// Obscure task history with omitted_bytes > 0 so reconciliation cannot prove outcome.
		controller.omitTaskIDs[lastTaskID] = true
		controller.mu.Unlock()

		// Step 2: Read-only find_invocation returns outcome_unknown.
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", findInvocationArgs(ambPrep), "outcome_unknown"))

		// Step 3: Whitespace-altered resend fails invalid_argument with 0 additional sends.
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            ambiguousPrompt + " ",
			"message_id":         ambPrep.MessageID,
			"return_immediately": true,
		}, "invalid_argument"))

		// Step 4: Client policy refuses automatic resend and fresh prepare_invoke without explicit human approval,
		// keeping the saved receipt available for human decision with no second dispatch.
		assert.True(t, strings.HasPrefix(ambPrep.MessageID, "ddm-"))
		controller.mu.Lock()
		assert.Equal(t, beforeAmbiguous+1, controller.sendCalls, "must remain at exactly 1 SendMessage without human billing-risk approval")
		controller.mu.Unlock()
	})

	t.Run("scope substitution, changed origin, recreated UID, scan caps and two-caller isolation", func(t *testing.T) {
		controller, ownerGW, renewedGW, otherGW, setOwnerUID := newStack(t, 18443)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		// Dispatch a fresh task and continuation task for isolation and scope checks.
		var freshPrep prepareReceipt
		_, err := ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": asyncFreshPrompt,
		}, &freshPrep)
		require.NoError(t, err)
		var freshReply asyncTaskReply
		_, err = ownerGW.callMCPTool(ctx, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            asyncFreshPrompt,
			"message_id":         freshPrep.MessageID,
			"return_immediately": true,
		}, &freshReply)
		require.NoError(t, err)

		var contPrep prepareReceipt
		_, err = ownerGW.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"session_id": freshReply.SessionID,
			"message":    asyncContPrompt,
		}, &contPrep)
		require.NoError(t, err)
		var contReply asyncTaskReply
		_, err = ownerGW.callMCPTool(ctx, "invoke_agent", map[string]any{
			"session_id":         freshReply.SessionID,
			"message":            asyncContPrompt,
			"message_id":         contPrep.MessageID,
			"return_immediately": true,
		}, &contReply)
		require.NoError(t, err)

		controller.mu.Lock()
		assert.Equal(t, 2, controller.sendCalls)
		controller.mu.Unlock()

		// Scope substitution: continuation receipt without session_id, wrong session_id, and fresh receipt with session_id.
		contNoSess := findInvocationArgs(contPrep)
		delete(contNoSess, "session_id")
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", contNoSess, "outcome_unknown"))
		contWrongSess := findInvocationArgs(contPrep)
		contWrongSess["session_id"] = firstTask.ContextID
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", contWrongSess, "outcome_unknown"))
		freshWithSess := findInvocationArgs(freshPrep)
		freshWithSess["session_id"] = freshReply.SessionID
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", freshWithSess, "outcome_unknown"))

		// Changed advertised origin (different publicPort on a second filter fronting the same controller).
		otherOriginFilter, err := orchestration.New(orchestration.Config{
			Hostname:   "localhost",
			PublicPort: 19443,
			Audience:   orchestration.Audience,
			Subjects:   []string{ownerSubject, otherSubject},
			Agents:     []string{"review", "sample"},
		}, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
			var id orchestration.Identity
			if bearer == fixtureOwnerRenewed {
				id.Authenticated, id.Audiences = true, []string{aud}
				id.User.Username, id.User.UID = ownerSubject, "a"
			}
			return id, nil
		}, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
		require.NoError(t, err)
		otherOriginEdge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set(edgeHeader, "agentgateway")
			otherOriginFilter.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		otherOriginGW := gateway{
			origin: "https://localhost:19443",
			http:   gatewayClient(otherOriginEdge, "https://localhost:19443", fixtureOwnerRenewed, fixtureRun),
		}
		require.NoError(t, requireMCPToolErrorCode(ctx, otherOriginGW, "find_invocation", findInvocationArgs(freshPrep), "outcome_unknown"))

		// Recreated SA UID invalidates find_invocation.
		setOwnerUID("a-recreated")
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", findInvocationArgs(freshPrep), "outcome_unknown"))
		setOwnerUID("a")

		// Two-caller isolation: Caller B gets not_found on direct get_task/list_tasks, outcome_unknown on find_invocation,
		// and invalid_argument trying to submit Caller A's message_id (0 SendMessage calls).
		contRef := taskRef{ID: contReply.TaskID, ContextID: contReply.SessionID}
		_, err = otherGW.readMCP(ctx, contRef)
		require.ErrorIs(t, err, errTaskHidden)
		_, err = otherGW.listMCPTasks(ctx, contRef.ContextID, 10, "", mcpFullMaxBytes)
		require.ErrorIs(t, err, errTaskHidden)
		require.NoError(t, requireMCPToolErrorCode(ctx, otherGW, "find_invocation", findInvocationArgs(freshPrep), "outcome_unknown"))
		require.NoError(t, requireMCPToolErrorCode(ctx, otherGW, "find_invocation", findInvocationArgs(contPrep), "outcome_unknown"))
		require.NoError(t, requireMCPToolErrorCode(ctx, otherGW, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            asyncFreshPrompt,
			"message_id":         freshPrep.MessageID,
			"return_immediately": true,
		}, "invalid_argument"))
		controller.mu.Lock()
		assert.Equal(t, 2, controller.sendCalls, "foreign caller attempts must not dispatch SendMessage")
		controller.mu.Unlock()

		// Fresh-scan cap truncation: >50 recent candidate sessions triggers outcome_unknown.
		now := time.Now().UTC()
		controller.mu.Lock()
		for i := range 55 {
			sid := fmt.Sprintf("sess-recent-%04d", i)
			controller.sessions[sid] = &stubSession{
				id: sid, owner: true, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: now,
			}
		}
		controller.mu.Unlock()
		require.NoError(t, requireMCPToolErrorCode(ctx, renewedGW, "find_invocation", findInvocationArgs(freshPrep), "outcome_unknown"))

		// Fresh-scan page-cap truncation: >10 pages (1005 old sessions + 1 recent) triggers outcome_unknown.
		pageCapCtrl, pageCapOwner, pageCapRenewed, _, _ := newStack(t, 18443)
		var capPrep prepareReceipt
		_, err = pageCapOwner.callMCPTool(ctx, "prepare_invoke", map[string]any{
			"agent":   reviewAgent,
			"message": "page cap test",
		}, &capPrep)
		require.NoError(t, err)
		var capReply asyncTaskReply
		_, err = pageCapOwner.callMCPTool(ctx, "invoke_agent", map[string]any{
			"agent":              reviewAgent,
			"message":            "page cap test",
			"message_id":         capPrep.MessageID,
			"return_immediately": true,
		}, &capReply)
		require.NoError(t, err)
		oldTime := now.Add(-2 * time.Hour)
		pageCapCtrl.mu.Lock()
		for i := range 1005 {
			sid := fmt.Sprintf("sess-old-page-%04d", i)
			pageCapCtrl.sessions[sid] = &stubSession{
				id: sid, owner: true, agent: "kagent/review", state: "RUNTIME_STATE_READY", createdAt: oldTime,
			}
		}
		pageCapCtrl.mu.Unlock()
		require.NoError(t, requireMCPToolErrorCode(ctx, pageCapRenewed, "find_invocation", findInvocationArgs(capPrep), "outcome_unknown"))
	})
}

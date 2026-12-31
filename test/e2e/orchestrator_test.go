//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

func orchestrationOrigin(t *testing.T) string {
	t.Helper()
	url, _, err := gatewayOriginAndCA()
	require.NoError(t, err)
	origin, ok := prreview.NormalizeGatewayOrigin(url)
	require.True(t, ok, "DRYDOCK_GATEWAY_URL must be the configured HTTPS gateway origin")
	return origin
}

func expectedPublicOrigin(t *testing.T, dialedOrigin string) string {
	t.Helper()
	normalizeDialed := func() string {
		u, err := url.Parse(strings.TrimRight(dialedOrigin, "/"))
		require.NoError(t, err)
		host := strings.ToLower(u.Hostname())
		port := u.Port()
		if port == "" || port == "443" {
			if strings.Contains(host, ":") {
				return "https://[" + host + "]"
			}
			return "https://" + host
		}
		return "https://" + net.JoinHostPort(host, port)
	}
	if os.Getenv("DRYDOCK_GATEWAY_URL") != "" {
		return normalizeDialed()
	}
	raw, err := localOrchestrationValues()
	require.NoError(t, err)
	if len(raw) == 0 {
		return normalizeDialed()
	}
	var vals struct {
		Orchestration struct {
			Hostname   string `json:"hostname"`
			PublicPort int    `json:"publicPort"`
		} `json:"orchestration"`
	}
	require.NoError(t, json.Unmarshal(raw, &vals))
	if vals.Orchestration.Hostname == "" {
		return normalizeDialed()
	}
	if vals.Orchestration.PublicPort == 0 || vals.Orchestration.PublicPort == 443 {
		return "https://" + vals.Orchestration.Hostname
	}
	return "https://" + net.JoinHostPort(vals.Orchestration.Hostname, strconv.Itoa(vals.Orchestration.PublicPort))
}

// orchestratorHeaders runs the header helper as Claude Code and Codex do: it mints a token for
// kagent/drydock-orchestrator, which the gateway must admit.
func orchestratorHeaders(t *testing.T) map[string]string {
	t.Helper()
	res := run(t, time.Minute, filepath.Join(repoRoot(t), "hack", "orchestrator.sh"), "header")
	require.Equal(t, 0, res.code, "header helper failed")
	if res.stderr != "" {
		t.Error("the helper wrote to stderr")
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(res.stdout), &headers); err != nil {
		t.Fatal("the helper must print one JSON object")
	}
	require.Len(t, headers, 1)
	if !mintedBearer.MatchString(headers["Authorization"]) {
		t.Fatal("the helper must print one minted bearer")
	}
	return headers
}

var (
	mintedBearer     = regexp.MustCompile(`^Bearer [A-Za-z0-9._~+/=-]+$`)
	errE2EDroppedAck = errors.New("dropped accepted async invoke_agent reply")
)

type e2eDroppedAckTransport struct {
	base    http.RoundTripper
	dropped atomic.Int32
	failure atomic.Value
}

func (t *e2eDroppedAckTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.Body == nil {
		return t.base.RoundTrip(r)
	}
	const maxMCPBody = 512 << 10
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBody+1))
	_ = r.Body.Close()
	if err != nil || len(body) > maxMCPBody {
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
			t.failure.Store("upstream gateway request failed")
		}
		return nil, err
	}
	if !dropReply {
		return resp, nil
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxMCPBody+1))
	_ = resp.Body.Close()
	if readErr != nil || len(respBody) > maxMCPBody {
		t.failure.Store("upstream gateway body read failed")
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
	allowlisted := func(v string, allowed ...string) string {
		if v == "" || slices.Contains(allowed, v) {
			return v
		}
		return "(unexpected)"
	}
	decodeErr := json.Unmarshal(respBody, &reply)
	rawCode, _ := reply.Result.Meta["kagent.dev/error-code"].(string)
	code := allowlisted(rawCode,
		"outcome_unknown", "not_found", "invalid_argument", "permission_denied", "unauthenticated",
		"already_exists", "failed_precondition", "resource_exhausted", "aborted", "unavailable", "internal",
	)
	kind := allowlisted(reply.Result.StructuredContent.Kind, "task", "message")
	if resp.StatusCode == http.StatusOK && decodeErr == nil && !reply.Result.IsError && reply.Result.StructuredContent.Kind == "task" {
		t.dropped.Add(1)
		return nil, errE2EDroppedAck
	}
	t.failure.Store(fmt.Sprintf("expected accepted async task 200 before drop, got status=%d isError=%t error_code=%q kind=%q",
		resp.StatusCode, reply.Result.IsError, code, kind))
	resp.Body = io.NopCloser(bytes.NewReader(respBody))
	resp.ContentLength = int64(len(respBody))
	return resp, nil
}

func newE2EDroppedAckClient(base *http.Client) (*http.Client, *e2eDroppedAckTransport) {
	dt := &e2eDroppedAckTransport{base: base.Transport}
	return &http.Client{
		Transport:     dt,
		Timeout:       base.Timeout,
		CheckRedirect: base.CheckRedirect,
	}, dt
}

type gatewayMCPTransport struct {
	headers map[string]string
	base    *http.Transport
}

func (h gatewayMCPTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	response, err := h.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	edges := response.Header.Values("X-Drydock-Edge")
	if response.StatusCode < 300 && (len(edges) != 1 || edges[0] != "agentgateway") {
		_ = response.Body.Close()
		return nil, errors.New("MCP response is missing X-Drydock-Edge: agentgateway")
	}
	return response, nil
}

func gatewayMCPClient(t *testing.T, headers map[string]string) *http.Client {
	t.Helper()
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	_, path, err := gatewayOriginAndCA()
	require.NoError(t, err)
	if path != "" {
		pem, err := os.ReadFile(path) //nolint:gosec // CA supplied by the E2E runner or read from the local gateway
		require.NoError(t, err)
		config.RootCAs = x509.NewCertPool()
		require.True(t, config.RootCAs.AppendCertsFromPEM(pem), "DRYDOCK_GATEWAY_CA must contain the fixture CA")
	}
	base := &http.Transport{TLSClientConfig: config}
	t.Cleanup(base.CloseIdleConnections)
	return &http.Client{
		Transport: gatewayMCPTransport{headers: headers, base: base},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("MCP gateway redirects are refused")
		},
	}
}

func connectGatewayMCP(ctx context.Context, url string, httpClient *http.Client) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-e2e", Version: "0"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
}

func callText(ctx context.Context, t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s request failed", name)
	}
	require.False(t, res.IsError, "%s returned a tool error", name)
	out, err := json.Marshal(res)
	require.NoError(t, err)
	return string(out)
}

func callStructured[T any](ctx context.Context, t *testing.T, s *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s request failed", name)
	}
	require.False(t, res.IsError, "%s returned a tool error", name)
	require.NotNil(t, res.StructuredContent, "%s omitted structured content", name)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func pollTaskCompleted(ctx context.Context, t *testing.T, s *mcp.ClientSession, sessionID, taskID string) string {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "get_task", Arguments: map[string]any{
			"session_id": sessionID,
			"task_id":    taskID,
		}})
		if err != nil {
			t.Fatal("get_task request failed")
		}
		require.False(t, res.IsError, "get_task returned a tool error")
		require.NotNil(t, res.StructuredContent, "get_task omitted structured content")
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var task struct {
			SessionID string `json:"session_id"`
			TaskID    string `json:"task_id"`
			State     string `json:"state"`
		}
		require.NoError(t, json.Unmarshal(raw, &task))
		require.Equal(t, sessionID, task.SessionID)
		require.Equal(t, taskID, task.TaskID)
		switch task.State {
		case "TASK_STATE_COMPLETED":
			out, err := json.Marshal(res)
			require.NoError(t, err)
			return string(out)
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			t.Fatalf("unexpected task state %q", task.State)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for task %s to complete (last state %q)", taskID, task.State)
		case <-ticker.C:
		}
	}
}

func TestOrchestratorGateway(t *testing.T) {
	failDiag(t)
	origin := orchestrationOrigin(t)
	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()

	s, err := connectGatewayMCP(ctx, origin+"/mcp", gatewayMCPClient(t, orchestratorHeaders(t)))
	if err != nil {
		t.Fatal("MCP initialization through the orchestration gateway failed")
	}
	defer func() { _ = s.Close() }()

	tools, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal("MCP tools/list through the orchestration gateway failed")
	}
	names := make([]string, 0, len(tools.Tools))
	var prepareTool, findTool, listRunsTool, cancelTool, suggestTool *mcp.Tool
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		switch tool.Name {
		case "prepare_invoke":
			prepareTool = tool
		case "find_invocation":
			findTool = tool
		case "list_runs":
			listRunsTool = tool
		case "cancel_task":
			cancelTool = tool
		case "suggest_agent":
			suggestTool = tool
		}
	}
	// suggest_agent is listed exactly when the release gives the filter a decision model, and not otherwise.
	orch := readOrchestrationRelease(t)
	wantTools := []string{"list_agents", "prepare_invoke", "invoke_agent", "find_invocation", "get_task", "list_sessions", "list_tasks", "list_runs", "cancel_task"}
	if orch.DecisionModel != "" {
		wantTools = append(wantTools, "suggest_agent")
	}
	assert.ElementsMatch(t, wantTools, names)
	require.NotNil(t, prepareTool)
	require.NotNil(t, prepareTool.Annotations)
	assert.True(t, prepareTool.Annotations.ReadOnlyHint)
	assert.False(t, prepareTool.Annotations.IdempotentHint)
	require.NotNil(t, findTool)
	require.NotNil(t, findTool.Annotations)
	assert.True(t, findTool.Annotations.ReadOnlyHint)
	assert.True(t, findTool.Annotations.IdempotentHint)
	require.NotNil(t, listRunsTool)
	require.NotNil(t, listRunsTool.Annotations)
	assert.True(t, listRunsTool.Annotations.ReadOnlyHint)
	assert.True(t, listRunsTool.Annotations.IdempotentHint)
	require.NotNil(t, cancelTool)
	require.NotNil(t, cancelTool.Annotations)
	assert.False(t, cancelTool.Annotations.ReadOnlyHint, "a stop changes the task")
	assert.True(t, cancelTool.Annotations.IdempotentHint, "a second stop starts nothing")
	require.NotNil(t, cancelTool.Annotations.DestructiveHint)
	assert.True(t, *cancelTool.Annotations.DestructiveHint, "a stopped run loses its work")
	if orch.DecisionModel != "" {
		require.NotNil(t, suggestTool, "the release has the decision model %q, so suggest_agent must be listed", orch.DecisionModel)
		require.NotNil(t, suggestTool.Annotations)
		assert.True(t, suggestTool.Annotations.ReadOnlyHint, "suggest_agent is advisory")
		assert.Contains(t, suggestTool.Description, "Advisory only")
	} else {
		assert.Nil(t, suggestTool, "with no decision model suggest_agent must not be listed")
	}

	t.Run("suggest_agent returns the mock's winner", func(t *testing.T) {
		if orch.DecisionModel == "" {
			t.Skip("the release has no decision model, so the tool is not listed (checked above)")
		}
		testSuggestAgent(ctx, t, s, orch)
	})

	t.Run("prepare_invoke chooses the agent with the decision model and sends nothing", func(t *testing.T) {
		if orch.DecisionModel == "" {
			t.Skip("the release has no decision model, so prepare_invoke cannot route (checked above)")
		}
		testPrepareRouting(ctx, t, s, orch)
	})

	t.Run("list_agents sees sample", func(t *testing.T) {
		assert.Contains(t, callText(ctx, t, s, "list_agents", map[string]any{}), "sample")
	})

	t.Run("invoke_agent runs the sample agent on the mock", func(t *testing.T) {
		before := readStats(t)
		out := callText(ctx, t, s, "invoke_agent", map[string]any{
			"agent":   map[string]any{"namespace": "kagent", "name": "sample"},
			"message": "say hello",
		})
		assert.Contains(t, out, fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		after := readStats(t)
		assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1, "inference went through the gateway to the mock")
	})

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

	t.Run("prepare_invoke and async invoke_agent run the sample agent on the mock", func(t *testing.T) {
		wantOrigin := expectedPublicOrigin(t, origin)
		acceptedStates := []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING", "TASK_STATE_COMPLETED"}

		before := settledStats(t)
		const freshMsg = "say hello asynchronously"
		receipt := callStructured[prepareReceipt](ctx, t, s, "prepare_invoke", map[string]any{
			"agent":   map[string]any{"namespace": "kagent", "name": "sample"},
			"message": freshMsg,
		})
		assert.True(t, strings.HasPrefix(receipt.MessageID, "ddm-"))
		assert.Equal(t, "fresh", receipt.SessionMode)
		assert.Empty(t, receipt.SessionID)
		assert.Equal(t, wantOrigin, receipt.Origin)
		assert.Equal(t, "kagent", receipt.Agent.Namespace)
		assert.Equal(t, "sample", receipt.Agent.Name)
		assert.Len(t, receipt.PrincipalFingerprint, 16)
		assert.Len(t, receipt.ContentSHA256, 64)
		_, err := time.Parse(time.RFC3339, receipt.ExpiresAt)
		require.NoError(t, err)
		assert.Equal(t, before, readStats(t), "prepare_invoke must not call the mock")

		freshTask := callStructured[asyncTaskReply](ctx, t, s, "invoke_agent", map[string]any{
			"agent":              map[string]any{"namespace": "kagent", "name": "sample"},
			"message":            freshMsg,
			"message_id":         receipt.MessageID,
			"return_immediately": true,
		})
		assert.Equal(t, "task", freshTask.Kind)
		require.NotEmpty(t, freshTask.SessionID)
		assert.Equal(t, freshTask.SessionID, freshTask.ContextID)
		require.NotEmpty(t, freshTask.TaskID)
		assert.Equal(t, receipt.MessageID, freshTask.MessageID)
		assert.Contains(t, acceptedStates, freshTask.State)

		freshOut := pollTaskCompleted(ctx, t, s, freshTask.SessionID, freshTask.TaskID)
		assert.Contains(t, freshOut, fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		assert.Contains(t, freshOut, receipt.MessageID)
		afterFresh := settledStats(t)
		assert.GreaterOrEqual(t, afterFresh.ViaGateway, before.ViaGateway+1, "fresh async inference went through the gateway to the mock")

		const followUpMsg = "follow up asynchronously"
		contReceipt := callStructured[prepareReceipt](ctx, t, s, "prepare_invoke", map[string]any{
			"session_id": freshTask.SessionID,
			"message":    followUpMsg,
		})
		assert.True(t, strings.HasPrefix(contReceipt.MessageID, "ddm-"))
		assert.NotEqual(t, receipt.MessageID, contReceipt.MessageID)
		assert.Equal(t, "continue", contReceipt.SessionMode)
		assert.Equal(t, freshTask.SessionID, contReceipt.SessionID)
		assert.Equal(t, wantOrigin, contReceipt.Origin)
		assert.Equal(t, "kagent", contReceipt.Agent.Namespace)
		assert.Equal(t, "sample", contReceipt.Agent.Name)
		assert.Equal(t, receipt.PrincipalFingerprint, contReceipt.PrincipalFingerprint)
		assert.Len(t, contReceipt.ContentSHA256, 64)
		assert.NotEqual(t, receipt.ContentSHA256, contReceipt.ContentSHA256)
		_, err = time.Parse(time.RFC3339, contReceipt.ExpiresAt)
		require.NoError(t, err)
		assert.Equal(t, afterFresh, readStats(t), "continuation prepare_invoke must not call the mock")

		contTask := callStructured[asyncTaskReply](ctx, t, s, "invoke_agent", map[string]any{
			"session_id":         freshTask.SessionID,
			"message":            followUpMsg,
			"message_id":         contReceipt.MessageID,
			"return_immediately": true,
		})
		assert.Equal(t, "task", contTask.Kind)
		assert.Equal(t, freshTask.SessionID, contTask.SessionID)
		assert.Equal(t, freshTask.SessionID, contTask.ContextID)
		require.NotEmpty(t, contTask.TaskID)
		assert.NotEqual(t, freshTask.TaskID, contTask.TaskID)
		assert.Equal(t, contReceipt.MessageID, contTask.MessageID)
		assert.Contains(t, acceptedStates, contTask.State)

		contOut := pollTaskCompleted(ctx, t, s, contTask.SessionID, contTask.TaskID)
		assert.Contains(t, contOut, fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		assert.Contains(t, contOut, contReceipt.MessageID)

		summary := callStructured[map[string]any](ctx, t, s, "get_task", map[string]any{
			"session_id": contTask.SessionID, "task_id": contTask.TaskID, "summary": true,
		})
		assert.Equal(t, "TASK_STATE_COMPLETED", summary["state"])
		assert.Contains(t, summary["reply"], fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		assert.NotContains(t, summary, "items")
		older, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "get_task", Arguments: map[string]any{
			"session_id": freshTask.SessionID, "task_id": freshTask.TaskID, "summary": true,
		}})
		require.NoError(t, err)
		requireRefused(t, older, "invalid_argument")
		afterCont := settledStats(t)
		assert.GreaterOrEqual(t, afterCont.ViaGateway, afterFresh.ViaGateway+1, "continuation async inference went through the gateway to the mock")

		// A request longer than the default max_bytes costs the summary neither its count nor any of its reply.
		longMsg := "read this: " + strings.Repeat("x ", 66<<10)
		longReceipt := callStructured[prepareReceipt](ctx, t, s, "prepare_invoke", map[string]any{
			"session_id": freshTask.SessionID, "message": longMsg,
		})
		longTask := callStructured[asyncTaskReply](ctx, t, s, "invoke_agent", map[string]any{
			"session_id": freshTask.SessionID, "message": longMsg,
			"message_id": longReceipt.MessageID, "return_immediately": true,
		})
		var long map[string]any
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
			long = callStructured[map[string]any](ctx, t, s, "get_task", map[string]any{
				"session_id": longTask.SessionID, "task_id": longTask.TaskID, "summary": true,
			})
			if long["state"] != "TASK_STATE_SUBMITTED" && long["state"] != "TASK_STATE_WORKING" {
				break
			}
			require.True(t, time.Now().Before(deadline), "the long request did not finish")
		}
		assert.Equal(t, "TASK_STATE_COMPLETED", long["state"])
		assert.Contains(t, long, "tool_calls")
		assert.NotContains(t, long, "clipped")
		assert.Contains(t, long["reply"], fmt.Sprintf(markerFmt, "claude-opus-5-6"))
	})

	t.Run("dropped-ack async invoke recovers via find_invocation pre-completion with zero extra mock calls", func(t *testing.T) {
		sampleAgent := map[string]any{"namespace": "kagent", "name": "sample"}
		before := settledStats(t)
		delayMsg := delayFault(9) + " — dropped ack recovery"

		receipt := callStructured[prepareReceipt](ctx, t, s, "prepare_invoke", map[string]any{
			"agent":   sampleAgent,
			"message": delayMsg,
		})
		assert.Equal(t, before, readStats(t), "prepare_invoke must not call the mock")

		// Mint tokens and open the warm recovery MCP session before dispatching the delayed run so
		// find_invocation runs immediately with the full 9s margin while the task is still in flight.
		freshDropHTTP, freshDropper := newE2EDroppedAckClient(gatewayMCPClient(t, orchestratorHeaders(t)))
		recoverySession, err := connectGatewayMCP(ctx, origin+"/mcp", gatewayMCPClient(t, orchestratorHeaders(t)))
		if err != nil {
			t.Fatal("fresh MCP recovery session through the orchestration gateway failed")
		}
		defer func() { _ = recoverySession.Close() }()

		freshDropSession, err := connectGatewayMCP(ctx, origin+"/mcp", freshDropHTTP)
		if err != nil {
			t.Fatal("dropped-ack MCP dispatch session through the orchestration gateway failed")
		}
		defer func() { _ = freshDropSession.Close() }()

		_, invokeErr := freshDropSession.CallTool(ctx, &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"agent":              sampleAgent,
				"message":            delayMsg,
				"message_id":         receipt.MessageID,
				"return_immediately": true,
			},
		})
		require.Equal(t, int32(1), freshDropper.dropped.Load(), "transport must drop the accepted invoke_agent reply: %v", freshDropper.failure.Load())
		require.ErrorIs(t, invokeErr, errE2EDroppedAck)

		// mockllm increments counters before sleeping for the 9s delay, so waiting for the increment
		// establishes an exact in-flight baseline while preserving the delay window.
		var inFlight mockStats
		eventually(t, taskTimeout, 200*time.Millisecond, "fresh delayed mock call is recorded in flight", func() (bool, string) {
			cur := readStats(t)
			if cur.ViaGateway > before.ViaGateway && cur.Models["claude-opus-5-6"] > before.Models["claude-opus-5-6"] {
				inFlight = cur
				return true, ""
			}
			return false, fmt.Sprintf("viaGateway=%d models=%v", cur.ViaGateway, cur.Models)
		})

		findArgs := map[string]any{
			"message_id":                     receipt.MessageID,
			"agent":                          map[string]any{"namespace": receipt.Agent.Namespace, "name": receipt.Agent.Name},
			"expected_principal_fingerprint": receipt.PrincipalFingerprint,
			"expected_content_sha256":        receipt.ContentSHA256,
		}
		recovered := callStructured[asyncTaskReply](ctx, t, recoverySession, "find_invocation", findArgs)
		assert.Equal(t, "task", recovered.Kind)
		require.NotEmpty(t, recovered.SessionID)
		assert.Equal(t, recovered.SessionID, recovered.ContextID)
		require.NotEmpty(t, recovered.TaskID)
		assert.Equal(t, receipt.MessageID, recovered.MessageID)
		assert.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, recovered.State,
			"find_invocation must recover the delayed task before completion")
		assertNoModelCall(t, inFlight)

		listed := callStructured[struct {
			SessionID string `json:"session_id"`
			Tasks     []struct {
				TaskID string `json:"task_id"`
			} `json:"tasks"`
		}](ctx, t, recoverySession, "list_tasks", map[string]any{
			"session_id": recovered.SessionID,
		})
		assert.Equal(t, recovered.SessionID, listed.SessionID)
		var sawTask bool
		for _, task := range listed.Tasks {
			if task.TaskID == recovered.TaskID {
				sawTask = true
				break
			}
		}
		assert.True(t, sawTask, "recovered task must be visible in list_tasks")
		assertNoModelCall(t, inFlight)

		doneOut := pollTaskCompleted(ctx, t, recoverySession, recovered.SessionID, recovered.TaskID)
		assert.Contains(t, doneOut, fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		assert.Contains(t, doneOut, receipt.MessageID)

		settled := settledStats(t)
		assert.GreaterOrEqual(t, settled.ViaGateway, before.ViaGateway+1, "dropped-ack fresh async inference went through the gateway to the mock")

		postDone := callStructured[asyncTaskReply](ctx, t, recoverySession, "find_invocation", findArgs)
		assert.Equal(t, recovered.SessionID, postDone.SessionID)
		assert.Equal(t, recovered.TaskID, postDone.TaskID)
		assert.Equal(t, receipt.MessageID, postDone.MessageID)
		assert.Equal(t, "TASK_STATE_COMPLETED", postDone.State)
		assertNoModelCall(t, settled)

		// Continuation dropped-ack recovery on the same session.
		contDelayMsg := delayFault(9) + " — dropped ack continuation recovery"
		contReceipt := callStructured[prepareReceipt](ctx, t, recoverySession, "prepare_invoke", map[string]any{
			"session_id": recovered.SessionID,
			"message":    contDelayMsg,
		})
		assert.Equal(t, "continue", contReceipt.SessionMode)
		assert.Equal(t, recovered.SessionID, contReceipt.SessionID)
		assertNoModelCall(t, settled)

		contDropHTTP, contDropper := newE2EDroppedAckClient(gatewayMCPClient(t, orchestratorHeaders(t)))
		contDropSession, err := connectGatewayMCP(ctx, origin+"/mcp", contDropHTTP)
		if err != nil {
			t.Fatal("dropped-ack continuation MCP dispatch session through the orchestration gateway failed")
		}
		defer func() { _ = contDropSession.Close() }()

		_, contInvokeErr := contDropSession.CallTool(ctx, &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"session_id":         recovered.SessionID,
				"message":            contDelayMsg,
				"message_id":         contReceipt.MessageID,
				"return_immediately": true,
			},
		})
		require.Equal(t, int32(1), contDropper.dropped.Load(), "transport must drop the accepted continuation invoke_agent reply: %v", contDropper.failure.Load())
		require.ErrorIs(t, contInvokeErr, errE2EDroppedAck)

		var contInFlight mockStats
		eventually(t, taskTimeout, 200*time.Millisecond, "continuation delayed mock call is recorded in flight", func() (bool, string) {
			cur := readStats(t)
			if cur.ViaGateway > settled.ViaGateway && cur.Models["claude-opus-5-6"] > settled.Models["claude-opus-5-6"] {
				contInFlight = cur
				return true, ""
			}
			return false, fmt.Sprintf("viaGateway=%d models=%v", cur.ViaGateway, cur.Models)
		})

		contFindArgs := map[string]any{
			"message_id":                     contReceipt.MessageID,
			"agent":                          map[string]any{"namespace": contReceipt.Agent.Namespace, "name": contReceipt.Agent.Name},
			"session_id":                     recovered.SessionID,
			"expected_principal_fingerprint": contReceipt.PrincipalFingerprint,
			"expected_content_sha256":        contReceipt.ContentSHA256,
		}
		contRecovered := callStructured[asyncTaskReply](ctx, t, recoverySession, "find_invocation", contFindArgs)
		assert.Equal(t, "task", contRecovered.Kind)
		assert.Equal(t, recovered.SessionID, contRecovered.SessionID)
		assert.Equal(t, recovered.SessionID, contRecovered.ContextID)
		require.NotEmpty(t, contRecovered.TaskID)
		assert.NotEqual(t, recovered.TaskID, contRecovered.TaskID)
		assert.Equal(t, contReceipt.MessageID, contRecovered.MessageID)
		assert.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, contRecovered.State,
			"find_invocation must recover the delayed continuation task before completion")
		assertNoModelCall(t, contInFlight)

		contDoneOut := pollTaskCompleted(ctx, t, recoverySession, contRecovered.SessionID, contRecovered.TaskID)
		assert.Contains(t, contDoneOut, fmt.Sprintf(markerFmt, "claude-opus-5-6"))
		assert.Contains(t, contDoneOut, contReceipt.MessageID)

		contSettled := settledStats(t)
		assert.GreaterOrEqual(t, contSettled.ViaGateway, settled.ViaGateway+1, "dropped-ack continuation async inference went through the gateway to the mock")

		contPostDone := callStructured[asyncTaskReply](ctx, t, recoverySession, "find_invocation", contFindArgs)
		assert.Equal(t, recovered.SessionID, contPostDone.SessionID)
		assert.Equal(t, contRecovered.TaskID, contPostDone.TaskID)
		assert.Equal(t, contReceipt.MessageID, contPostDone.MessageID)
		assert.Equal(t, "TASK_STATE_COMPLETED", contPostDone.State)
		assertNoModelCall(t, contSettled)

		// A pre-canceled client context on async invoke_agent aborts client-side with context.Canceled and triggers zero mock calls.
		cancelReceipt := callStructured[prepareReceipt](ctx, t, recoverySession, "prepare_invoke", map[string]any{
			"agent":   sampleAgent,
			"message": "pre-canceled async invocation must not call mock",
		})
		canceledCtx, cancelNow := context.WithCancel(ctx)
		cancelNow()
		_, cancelErr := recoverySession.CallTool(canceledCtx, &mcp.CallToolParams{
			Name: "invoke_agent",
			Arguments: map[string]any{
				"agent":              sampleAgent,
				"message":            "pre-canceled async invocation must not call mock",
				"message_id":         cancelReceipt.MessageID,
				"return_immediately": true,
			},
		})
		require.ErrorIs(t, cancelErr, context.Canceled)
		assertNoModelCall(t, contSettled)
	})
}

const (
	// inferenceGatewayURL is the in-cluster URL every ModelConfig sends its requests to.
	inferenceGatewayURL = "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1"

	triageTicket = "Title: Help is missing the diag target\n" +
		"After a fresh setup, make help omits diag. I expected the diagnostic command in the list."

	// syntheticDiff is a short constant diff with one path-traversal line. It holds no credential-shaped value
	// and none of the mock's fault text, which the mock would act on.
	syntheticDiff = "diff --git a/internal/files/serve.go b/internal/files/serve.go\n" +
		"--- a/internal/files/serve.go\n" +
		"+++ b/internal/files/serve.go\n" +
		"@@ -10,4 +10,4 @@ func Serve(w http.ResponseWriter, r *http.Request) {\n" +
		" \tname := r.URL.Query().Get(\"name\")\n" +
		"-\tpath := filepath.Join(baseDir, filepath.Base(name))\n" +
		"+\tpath := filepath.Join(baseDir, name)\n" +
		" \thttp.ServeFile(w, r, path)\n" +
		" }\n"

	// syntheticFindings is one pooled finding on one line, as security-verify takes it.
	syntheticFindings = `[{"id":"r1-F1","file":"internal/files/serve.go","line":11,` +
		`"evidence":"path := filepath.Join(baseDir, name)",` +
		`"exploit_path":"a name such as ../../outside leaves baseDir and is served",` +
		`"preconditions":"the name query parameter is attacker controlled",` +
		`"severity":"high","confidence":"high","title":"Path traversal in Serve"}]`

	// securityVerifyMessage is security-verify's input layout: the findings on one line, then the diff.
	securityVerifyMessage = "FINDINGS\n" + syntheticFindings + "\nDIFF\n" + syntheticDiff
)

// routedReceipt is the part of a prepare_invoke receipt that routing adds.
type routedReceipt struct {
	MessageID string `json:"message_id"`
	Agent     struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"agent"`
	SessionMode string `json:"session_mode"`
	Routing     *struct {
		Source     string  `json:"source"`
		Model      string  `json:"model"`
		Confidence float64 `json:"confidence"`
		Candidates []struct {
			Name        string   `json:"name"`
			Probability *float64 `json:"probability"`
		} `json:"candidates"`
	} `json:"routing"`
}

// testPrepareRouting calls prepare_invoke with no agent: the filter asks the decision model, which the mock
// answers at 0.8, above the filter's 0.7, so the receipt names the agent the task names. It only prepares, so
// the mock's chat counters must not move; with one candidate no model is called. A build agent is no candidate
// for a request without a workspace.
func testPrepareRouting(ctx context.Context, t *testing.T, s *mcp.ClientSession, orch orchestrationRelease) {
	t.Helper()
	allowed := slices.Sorted(slices.Values(orch.callableAgents()))
	allowed = slices.DeleteFunc(allowed, func(name string) bool { return slices.Contains(orch.builds, name) })
	require.NotEmpty(t, allowed, "the orchestration gateway admits at least one agent that is no build agent")
	message := "please hand this to " + allowed[len(allowed)-1]
	want := mockChoiceWinner(allowed, message)

	beforeChat, before := readDecisionStats(t)
	got := callStructured[routedReceipt](ctx, t, s, "prepare_invoke", map[string]any{"message": message})
	afterChat, after := readDecisionStats(t)
	assert.Equal(t, want, got.Agent.Name)
	assert.Equal(t, "kagent", got.Agent.Namespace)
	assert.Equal(t, "fresh", got.SessionMode)
	assert.Regexp(t, `^ddm-[0-9]{10}-[0-9a-f]{32}-[0-9a-f]{16}$`, got.MessageID)
	require.NotNil(t, got.Routing, "a receipt for a chosen agent carries routing")
	assert.Equal(t, beforeChat, afterChat, "prepare_invoke sends nothing: the mock's chat counters must not move")
	if len(allowed) == 1 {
		assert.Equal(t, "only-candidate", got.Routing.Source)
		assert.InDelta(t, 1.0, got.Routing.Confidence, 1e-9)
		assert.Equal(t, before, after, "with one candidate the decision model must not be called")
		return
	}
	assert.Equal(t, "decision-model", got.Routing.Source)
	assert.Equal(t, orch.DecisionModel, got.Routing.Model)
	assert.InDelta(t, 0.8, got.Routing.Confidence, 1e-9, "the mock's winner confidence, above the filter's 0.7")
	names := make([]string, 0, len(got.Routing.Candidates))
	for _, c := range got.Routing.Candidates {
		names = append(names, c.Name)
	}
	assert.ElementsMatch(t, allowed, names, "the receipt names every agent that takes the request")
	assert.Equal(t, before.Requests+1, after.Requests, "decisions.requests")
	assert.Equal(t, before.Models[orch.DecisionModel]+1, after.Models[orch.DecisionModel], "decisions.models[%s]", orch.DecisionModel)
}

// TestPersonasThroughGateway sends one task to each persona whose model is on the mock profile, through the
// HTTPS orchestration gateway, and requires the reply of the mock model the persona's overlay names. A
// later persona with such a model is one more row.
func TestPersonasThroughGateway(t *testing.T) {
	fixture := os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES")
	if fixture == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("set DRYDOCK_E2E_ORCHESTRATION_VALUES for an isolated mock kind fixture")
	}
	require.NotEmpty(t, fixture, "the CI orchestration fixture is required")
	failDiag(t)
	endpoint, err := url.Parse(orchestrationOrigin(t))
	require.NoError(t, err)
	host := endpoint.Hostname()
	require.True(t, host == "localhost" || net.ParseIP(host).IsLoopback(),
		"use a loopback HTTPS tunnel to the isolated mock kind gateway")

	tests := []struct {
		agent   string
		model   string
		message string
	}{
		{agent: "triage", model: "claude-haiku-5-5", message: triageTicket},
		{agent: "security-verify", model: "claude-opus-5-6", message: securityVerifyMessage},
	}
	for _, tc := range tests {
		t.Run(tc.agent, func(t *testing.T) {
			model, level, config := personaModelConfig(t, tc.agent)
			require.Equal(t, tc.model, model, "the %s persona's model", tc.agent)
			require.Equal(t, "kagent-default "+config, agentHarnessAndModel(t, tc.agent), "install the chart's %s persona", tc.agent)
			requireInstalledEffort(t, config, level)
			require.Equal(t, "OpenAI "+tc.model+" "+inferenceGatewayURL, jsonPath(t, nsKagent, "modelconfig/"+config,
				`{.spec.provider}{" "}{.spec.model}{" "}{.spec.openAI.baseUrl}`), "%s must use the in-cluster inference gateway", tc.agent)
			require.Equal(t, "OpenAI "+mockBaseURL, jsonPath(t, nsInference, "agentgatewaymodel/"+tc.model,
				`{.spec.provider}{" "}{.spec.baseURL}`), "the %s route must use the exact mock endpoint", tc.model)

			before := readStats(t)
			res := runTask(t, tc.agent, tc.message)
			require.Zero(t, res.code, "%s task failed: %s", tc.agent, res.stderr)
			require.Equal(t, fmt.Sprintf(markerFmt, tc.model)+"\n", res.stdout)

			after := readStats(t)
			assert.Greater(t, after.Models[tc.model], before.Models[tc.model], "the task must reach the mock model %s", tc.model)
			assert.Greater(t, after.ViaGateway, before.ViaGateway, "inference must go through AgentGateway")
			assertOtherModelsUnmoved(t, before, after, tc.model)
			// security-verify states a level of its own, so its ModelConfig is the level's, which holds the limit too.
			assert.Equal(t, claudeMaxTokens, readLimits(t)[tc.model], "max_tokens of the last request, on %s", config)
		})
	}
}

func TestOrchestratorGatewayRejects(t *testing.T) {
	failDiag(t)
	endpoint := orchestrationOrigin(t) + "/mcp"
	tests := []struct {
		name    string
		headers map[string]string
	}{
		{name: "missing bearer"},
		{name: "invalid bearer", headers: map[string]string{"Authorization": "Bearer invalid-fixture"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26",` +
				`"capabilities":{},"clientInfo":{"name":"drydock-e2e","version":"0"}}}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(init))
			require.NoError(t, err)
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			resp, err := gatewayMCPClient(t, tc.headers).Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}
}

// TestOrchestratorFailedInvocationKeepsReference sends an invoke_agent that the real controller fails (every model
// points at a dead backend) through the gateway's MCP filter. The caller must get the failed task's reference and
// nothing of the controller's own diagnostic, and must be able to read that task back. It swaps the inference
// profile and restores it afterwards, so it stays the last test in this file.
func TestOrchestratorFailedInvocationKeepsReference(t *testing.T) {
	failDiag(t)
	baseline(t)
	origin := orchestrationOrigin(t)
	before := readStats(t)
	breakInference(t)

	ctx, cancel := context.WithTimeout(t.Context(), failTimeout)
	defer cancel()
	s, err := connectGatewayMCP(ctx, origin+"/mcp", gatewayMCPClient(t, orchestratorHeaders(t)))
	if err != nil {
		t.Fatal("MCP initialization through the orchestration gateway failed")
	}
	defer func() { _ = s.Close() }()

	start := time.Now()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "invoke_agent", Arguments: map[string]any{
		"agent":   map[string]any{"namespace": "kagent", "name": "sample"},
		"message": "say hello",
	}})
	if err != nil {
		t.Fatal("invoke_agent request failed instead of returning a tool result")
	}
	t.Logf("failed invoke_agent returned in %s", time.Since(start).Round(time.Second))
	require.True(t, res.IsError, "invoke_agent must fail while every model points at a dead backend")
	require.NotNil(t, res.StructuredContent,
		"a failed invoke_agent must return its failed-task reference; got only %q", toolText(res))
	assert.NotContains(t, res.Meta, "kagent.dev/error-code", "a failed task is not a controller service error")

	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var ref map[string]string
	require.NoError(t, json.Unmarshal(raw, &ref), "the failed-task reference must be an object of strings")
	for key := range ref {
		assert.Contains(t, []string{"session_id", "context_id", "task_id", "state"}, key, "unexpected reference field")
	}
	require.NotEmpty(t, ref["session_id"])
	require.NotEmpty(t, ref["task_id"])
	assert.Equal(t, "TASK_STATE_FAILED", ref["state"])
	if contextID, ok := ref["context_id"]; ok {
		assert.Equal(t, ref["session_id"], contextID)
	}
	require.Len(t, res.Content, 1)
	assert.JSONEq(t, string(raw), toolText(res), "the text content must be the reference and no controller diagnostic")

	followUp, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "get_task", Arguments: map[string]any{
		"session_id": ref["session_id"], "task_id": ref["task_id"],
	}})
	if err != nil {
		t.Fatal("get_task request for the failed task failed instead of returning a tool result")
	}
	require.False(t, followUp.IsError, "the same caller must be able to read the failed task: %q", toolText(followUp))
	task, err := json.Marshal(followUp.StructuredContent)
	require.NoError(t, err)
	var got struct {
		SessionID string `json:"session_id"`
		TaskID    string `json:"task_id"`
	}
	require.NoError(t, json.Unmarshal(task, &got))
	assert.Equal(t, ref["session_id"], got.SessionID)
	assert.Equal(t, ref["task_id"], got.TaskID)

	assert.Equal(t, before, readStats(t), "the mock must not be reached")
	assertKagentUnchanged(t)
}

func toolText(res *mcp.CallToolResult) string {
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

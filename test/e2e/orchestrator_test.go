//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

var mintedBearer = regexp.MustCompile(`^Bearer [A-Za-z0-9._~+/=-]+$`)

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
	var prepareTool *mcp.Tool
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.Name == "prepare_invoke" {
			prepareTool = tool
		}
	}
	assert.ElementsMatch(t, []string{"list_agents", "prepare_invoke", "invoke_agent", "get_task", "list_sessions", "list_tasks"}, names)
	require.NotNil(t, prepareTool)
	require.NotNil(t, prepareTool.Annotations)
	assert.True(t, prepareTool.Annotations.ReadOnlyHint)
	assert.False(t, prepareTool.Annotations.IdempotentHint)

	t.Run("list_agents sees sample", func(t *testing.T) {
		assert.Contains(t, callText(ctx, t, s, "list_agents", map[string]any{}), "sample")
	})

	t.Run("invoke_agent runs the sample agent on the mock", func(t *testing.T) {
		before := readStats(t)
		out := callText(ctx, t, s, "invoke_agent", map[string]any{
			"agent":   map[string]any{"namespace": "kagent", "name": "sample"},
			"message": "say hello",
		})
		assert.Contains(t, out, fmt.Sprintf(markerFmt, "claude-opus-5-5"))
		after := readStats(t)
		assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1, "inference went through the gateway to the mock")
	})

	t.Run("prepare_invoke and async invoke_agent run the sample agent on the mock", func(t *testing.T) {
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
		assert.Contains(t, freshOut, fmt.Sprintf(markerFmt, "claude-opus-5-5"))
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
		assert.Contains(t, contOut, fmt.Sprintf(markerFmt, "claude-opus-5-5"))
		assert.Contains(t, contOut, contReceipt.MessageID)
		afterCont := settledStats(t)
		assert.GreaterOrEqual(t, afterCont.ViaGateway, afterFresh.ViaGateway+1, "continuation async inference went through the gateway to the mock")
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
	syntheticFindings = `[{"id":"r1-F1","title":"Path traversal in Serve","severity":"high",` +
		`"file":"internal/files/serve.go","line":11,"preconditions":"the name query parameter is attacker controlled",` +
		`"exploit_path":"a name such as ../../outside leaves baseDir and is served","evidence":"path := filepath.Join(baseDir, name)",` +
		`"confidence":"high"}]`

	// securityVerifyMessage is security-verify's input layout: the findings on one line, then the diff.
	securityVerifyMessage = "FINDINGS\n" + syntheticFindings + "\nDIFF\n" + syntheticDiff
)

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
		{agent: "security-verify", model: "claude-opus-5-5", message: securityVerifyMessage},
	}
	for _, tc := range tests {
		t.Run(tc.agent, func(t *testing.T) {
			require.Equal(t, "kagent-default "+tc.model, jsonPath(t, nsKagent, "agent/"+tc.agent,
				`{.spec.harnessRef.name}{" "}{.spec.template.inline.modelConfig.name}`), "install the chart's %s persona", tc.agent)
			require.Equal(t, "OpenAI "+tc.model+" "+inferenceGatewayURL, jsonPath(t, nsKagent, "modelconfig/"+tc.model,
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

// toolText returns the first text block of a tool result, or "" when there is none.
func toolText(res *mcp.CallToolResult) string {
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return ""
}

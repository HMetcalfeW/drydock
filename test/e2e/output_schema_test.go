//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/HMetcalfeW/drydock/internal/outputschema"
)

const (
	outputSchemaAgentName     = "e2e-claude-haiku-5-5"
	outputSchemaModelName     = "claude-haiku-5-5"
	outputSchemaMetadataKey   = "kagent.dev/a2a/output-schema-sha256"
	outputSchemaInvalidMarker = "DRYDOCK-MOCK-STRUCTURED-INVALID"
	outputSchemaSpikeJSON     = `{
		"$defs": {
			"finding": {
				"additionalProperties": false,
				"properties": {
					"line": {"type": "integer"},
					"severity": {"enum": ["high", "medium", "low"], "type": "string"},
					"summary": {"type": "string"}
				},
				"required": ["line", "severity", "summary"],
				"type": "object"
			}
		},
		"additionalProperties": false,
		"properties": {
			"approved": {"type": "boolean"},
			"findings": {
				"items": {"$ref": "#/$defs/finding"},
				"type": "array"
			},
			"kind": {"const": "spike-report", "type": "string"},
			"score": {"type": "number"},
			"summary": {"type": "string"}
		},
		"required": ["approved", "findings", "kind", "score", "summary"],
		"type": "object"
	}`
)

type outputSchemaA2APart struct {
	Text      *string         `json:"text,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	MediaType string          `json:"mediaType,omitempty"`
	Metadata  map[string]any  `json:"metadata,omitempty"`
}

type outputSchemaA2AMessage struct {
	ID    string                `json:"messageId"`
	Role  string                `json:"role"`
	Parts []outputSchemaA2APart `json:"parts"`
}

type outputSchemaA2AArtifact struct {
	ArtifactID string                `json:"artifactId,omitempty"`
	Name       string                `json:"name,omitempty"`
	Parts      []outputSchemaA2APart `json:"parts"`
}

type outputSchemaA2ATask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State   string                  `json:"state"`
		Message *outputSchemaA2AMessage `json:"message,omitempty"`
	} `json:"status"`
	Artifacts []outputSchemaA2AArtifact `json:"artifacts"`
}

type outputSchemaMCPTimeline struct {
	SessionID  string `json:"session_id"`
	TaskID     string `json:"task_id"`
	State      string `json:"state"`
	TotalItems *int   `json:"total_items"`
	FromItem   *int   `json:"from_item"`
	NextItem   int    `json:"next_item"`
	Truncated  bool   `json:"truncated"`
	Items      []struct {
		Index        *int                     `json:"index"`
		OmittedBytes int                      `json:"omitted_bytes"`
		Artifact     *outputSchemaA2AArtifact `json:"artifact"`
	} `json:"items"`
}

func extractManifestDoc(t testing.TB, manifest, kind, name string) string {
	t.Helper()
	for _, doc := range strings.Split(manifest, "\n---") {
		var obj chartObject
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj), doc)
		if obj.Kind == kind && obj.Metadata.Name == name {
			return strings.TrimSpace(doc) + "\n"
		}
	}
	require.Failf(t, "manifest document missing", "%s/%s", kind, name)
	return ""
}

func structuredRequestCount(st mockStats) int {
	if st.StructuredOutput == nil {
		return 0
	}
	return st.StructuredOutput.Requests
}

func assertStructuredStats(t testing.TB, before, after mockStats, wantSHA256 string) {
	t.Helper()
	assert.Greater(t, after.ViaGateway, before.ViaGateway, "inference must go through AgentGateway")
	assert.Greater(t, after.Models[outputSchemaModelName], before.Models[outputSchemaModelName], "model counter")
	require.NotNil(t, after.StructuredOutput, "mock-llm must record structured_output stats")
	assert.Greater(t, after.StructuredOutput.Requests, structuredRequestCount(before), "structured_output.requests must increase")
	require.NotNil(t, after.StructuredOutput.Last)
	assert.Equal(t, "json_schema", after.StructuredOutput.Last.Type)
	assert.Equal(t, "kagent_output", after.StructuredOutput.Last.Name)
	require.NotNil(t, after.StructuredOutput.Last.Strict)
	assert.True(t, *after.StructuredOutput.Last.Strict)
	assert.Equal(t, wantSHA256, after.StructuredOutput.Last.SchemaSHA256)
}

func findStructuredDataPart(artifacts []outputSchemaA2AArtifact) (outputSchemaA2APart, bool) {
	for _, art := range artifacts {
		for _, part := range art.Parts {
			if len(bytes.TrimSpace(part.Data)) > 0 {
				return part, true
			}
		}
	}
	return outputSchemaA2APart{}, false
}

func a2aStatusMessageText(msg *outputSchemaA2AMessage) string {
	if msg == nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range msg.Parts {
		if p.Text != nil {
			sb.WriteString(*p.Text)
		}
	}
	return sb.String()
}

func pollA2ATaskTerminal(ctx context.Context, t testing.TB, client *http.Client, endpoint, taskID string) outputSchemaA2ATask {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		reply, _ := callReviewA2A(ctx, t, client, endpoint, "GetTask", map[string]string{"id": taskID})
		require.Nil(t, reply.Error, "GetTask returned JSON-RPC error")
		var task outputSchemaA2ATask
		require.NoError(t, json.Unmarshal(reply.Result, &task), string(reply.Result))
		switch task.Status.State {
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return task
		}
		select {
		case <-ctx.Done():
			require.Failf(t, "timed out waiting for A2A task", "task %s last state %q", taskID, task.Status.State)
		case <-ticker.C:
		}
	}
}

func pollMCPTaskTerminal(ctx context.Context, t testing.TB, s *mcp.ClientSession, sessionID, taskID string) outputSchemaMCPTimeline {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		res, err := s.CallTool(ctx, &mcp.CallToolParams{
			Name: "get_task",
			Arguments: map[string]any{
				"session_id": sessionID,
				"task_id":    taskID,
			},
		})
		require.NoError(t, err, "get_task request failed")
		require.False(t, res.IsError, "get_task returned a tool error: %s", toolText(res))
		require.NotNil(t, res.StructuredContent, "get_task omitted structured content")
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var timeline outputSchemaMCPTimeline
		require.NoError(t, json.Unmarshal(raw, &timeline), string(raw))
		require.Equal(t, sessionID, timeline.SessionID)
		require.Equal(t, taskID, timeline.TaskID)
		switch timeline.State {
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return timeline
		}
		select {
		case <-ctx.Done():
			require.Failf(t, "timed out waiting for MCP task", "task %s last state %q", taskID, timeline.State)
		case <-ticker.C:
		}
	}
}

func fetchAllMCPTaskArtifacts(ctx context.Context, t testing.TB, s *mcp.ClientSession, sessionID, taskID string) (string, []outputSchemaA2AArtifact) {
	t.Helper()
	const maxPages = 16
	from := 0
	var artifacts []outputSchemaA2AArtifact
	for range maxPages {
		args := map[string]any{
			"session_id": sessionID,
			"task_id":    taskID,
		}
		if from > 0 {
			args["from_item"] = from
		}
		res, err := s.CallTool(ctx, &mcp.CallToolParams{
			Name:      "get_task",
			Arguments: args,
		})
		require.NoError(t, err, "get_task request failed")
		require.False(t, res.IsError, "get_task returned a tool error: %s", toolText(res))
		require.NotNil(t, res.StructuredContent, "get_task omitted structured content")
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var page outputSchemaMCPTimeline
		require.NoError(t, json.Unmarshal(raw, &page), string(raw))
		require.Equal(t, sessionID, page.SessionID)
		require.Equal(t, taskID, page.TaskID)
		require.NotNil(t, page.TotalItems, "get_task omitted total_items")
		require.NotNil(t, page.FromItem, "get_task omitted from_item")
		require.Equal(t, from, *page.FromItem)
		for i, item := range page.Items {
			require.NotNil(t, item.Index)
			require.Equal(t, from+i, *item.Index)
			assert.Zero(t, item.OmittedBytes, "timeline item %d had omitted bytes", from+i)
			if item.Artifact != nil {
				artifacts = append(artifacts, *item.Artifact)
			}
		}
		if page.NextItem > 0 {
			require.NotEmpty(t, page.Items)
			require.Equal(t, from+len(page.Items), page.NextItem)
			require.Less(t, page.NextItem, *page.TotalItems)
			require.True(t, page.Truncated)
			from = page.NextItem
			continue
		}
		require.Equal(t, 0, page.NextItem)
		require.False(t, page.Truncated, "final get_task page must not be truncated")
		require.Equal(t, *page.TotalItems, from+len(page.Items), "must inspect every item in task timeline")
		return page.State, artifacts
	}
	require.Failf(t, "get_task pagination exceeded limit", "session=%s task=%s", sessionID, taskID)
	return "", nil
}

// deleteOutputSchemaAgent deletes the Agent, waiting, and then its AgentTemplate, so kagent never holds an Agent
// whose template is gone. It returns the first failed delete, or the last result.
func deleteOutputSchemaAgent(t testing.TB) cmdResult {
	t.Helper()
	var res cmdResult
	for _, resource := range []string{"agent.api.kagent.dev/", "agenttemplate.api.kagent.dev/"} {
		res = run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=true", resource+outputSchemaAgentName)
		if res.code != 0 {
			return res
		}
	}
	return res
}

func TestOutputSchemaThroughGateway(t *testing.T) {
	// Register delete cleanup BEFORE failDiag so LIFO order runs hack/diag.sh
	// while the failing Agent still exists in the cluster.
	t.Cleanup(func() {
		if res := deleteOutputSchemaAgent(t); res.code != 0 {
			t.Errorf("deleting agent/%s failed (exit %d):\n%s", outputSchemaAgentName, res.code, res.combined())
		}
	})
	failDiag(t)
	baseline(t)

	compiled, err := outputschema.Compile([]byte(outputSchemaSpikeJSON))
	require.NoError(t, err)
	wantSHA256, err := outputschema.CanonicalSHA256([]byte(outputSchemaSpikeJSON))
	require.NoError(t, err)
	wantMarker := fmt.Sprintf(markerFmt, outputSchemaModelName)

	overlayBytes, err := yaml.Marshal(map[string]any{
		"agents": map[string]any{
			outputSchemaAgentName: map[string]any{
				"description":        "Structured output E2E spike agent.",
				"harness":            "kagent",
				"models":             []any{map[string]any{"use": outputSchemaModelName}},
				"outputSchemaJSON":   outputSchemaSpikeJSON,
				"outputSchemaStrict": true,
				"prompt":             map[string]any{"text": "Return a strict JSON spike report."},
			},
		},
	})
	require.NoError(t, err)
	overlayFile := filepath.Join(t.TempDir(), "output-schema-agent.yaml")
	require.NoError(t, os.WriteFile(overlayFile, overlayBytes, 0o600))

	manifest := helm(t, "template", release, chartPath(t), "--namespace", nsInference, "-f", overlayFile)
	templateDoc := extractManifestDoc(t, manifest, "AgentTemplate", outputSchemaAgentName)
	agentDoc := extractManifestDoc(t, manifest, "Agent", outputSchemaAgentName)

	// Remove any leftover Agent from an earlier run so kubectl wait cannot
	// immediately satisfy Ready=True against a stale observedGeneration.
	preDel := deleteOutputSchemaAgent(t)
	require.Equal(t, 0, preDel.code, "pre-delete agent/%s failed\nstdout: %s\nstderr: %s", outputSchemaAgentName, preDel.stdout, preDel.stderr)

	applyRes := runIn(t, 2*time.Minute, cmdEnv(t), templateDoc+"---\n"+agentDoc,
		"kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
	require.Equal(t, 0, applyRes.code, "stdout: %s\nstderr: %s", applyRes.stdout, applyRes.stderr)
	waitRes := run(t, 11*time.Minute, "kubectl", "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m", "agent/"+outputSchemaAgentName)
	require.Equal(t, 0, waitRes.code, "agent %s did not become Ready\nstdout: %s\nstderr: %s", outputSchemaAgentName, waitRes.stdout, waitRes.stderr)

	origin := orchestrationOrigin(t)
	a2aURL := origin + "/agents/kagent/" + outputSchemaAgentName
	cardURL := a2aURL + "/.well-known/agent-card.json"

	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()

	httpClient := gatewayMCPClient(t, orchestratorHeaders(t))
	mcpSession, err := connectGatewayMCP(ctx, origin+"/mcp", gatewayMCPClient(t, orchestratorHeaders(t)))
	require.NoError(t, err, "MCP initialization through orchestration gateway failed")
	defer func() { _ = mcpSession.Close() }()

	type prepareReceipt struct {
		MessageID string `json:"message_id"`
	}
	type asyncTaskReply struct {
		SessionID string `json:"session_id"`
		ContextID string `json:"context_id"`
		TaskID    string `json:"task_id"`
		State     string `json:"state"`
	}

	assertDataPart := func(t *testing.T, artifacts []outputSchemaA2AArtifact) {
		t.Helper()
		part, found := findStructuredDataPart(artifacts)
		require.True(t, found, "expected a structured DataPart artifact")
		mediaType, _, err := mime.ParseMediaType(part.MediaType)
		require.NoError(t, err, "mediaType=%q", part.MediaType)
		assert.Equal(t, "application/json", mediaType)
		assert.Equal(t, wantSHA256, part.Metadata[outputSchemaMetadataKey])
		require.NoError(t, outputschema.ValidateJSON(compiled, part.Data), string(part.Data))
		assert.Contains(t, string(part.Data), wantMarker)
	}

	t.Run("agent card", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		require.NoError(t, err)
		var card struct {
			Name               string   `json:"name"`
			DefaultOutputModes []string `json:"defaultOutputModes"`
		}
		require.NoError(t, json.Unmarshal(body, &card))
		assert.Equal(t, outputSchemaAgentName, card.Name)
		assert.Equal(t, []string{"application/json"}, card.DefaultOutputModes)
	})

	t.Run("positive A2A", func(t *testing.T) {
		before := readStats(t)
		msgID := "e2e-schema-a2a-" + randHex(t, 8)
		sendReply, _ := callReviewA2A(ctx, t, httpClient, a2aURL, "SendMessage", map[string]any{
			"message": map[string]any{
				"messageId": msgID,
				"role":      "ROLE_USER",
				"parts":     []map[string]string{{"text": "produce a structured spike report"}},
			},
			"configuration": map[string]bool{"returnImmediately": true},
		})
		require.Nil(t, sendReply.Error, "SendMessage returned JSON-RPC error")
		var sent struct {
			Task *outputSchemaA2ATask `json:"task"`
		}
		require.NoError(t, json.Unmarshal(sendReply.Result, &sent), string(sendReply.Result))
		require.NotNil(t, sent.Task)
		require.NotEmpty(t, sent.Task.ID)

		task := pollA2ATaskTerminal(ctx, t, httpClient, a2aURL, sent.Task.ID)
		require.Equal(t, "TASK_STATE_COMPLETED", task.Status.State, "status message: %s", a2aStatusMessageText(task.Status.Message))
		assertDataPart(t, task.Artifacts)
		assertStructuredStats(t, before, readStats(t), wantSHA256)
	})

	t.Run("positive MCP", func(t *testing.T) {
		agentRef := map[string]any{"namespace": nsKagent, "name": outputSchemaAgentName}

		t.Run("sync invoke_agent", func(t *testing.T) {
			before := readStats(t)
			res, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent":   agentRef,
					"message": "produce a structured spike report via sync mcp",
				},
			})
			require.NoError(t, err)
			require.False(t, res.IsError, "sync invoke_agent failed: %s", toolText(res))
			require.NotNil(t, res.StructuredContent)

			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			var out struct {
				SessionID string `json:"session_id"`
				TaskID    string `json:"task_id"`
				ContextID string `json:"context_id"`
				State     string `json:"state"`
				Text      string `json:"text"`
			}
			require.NoError(t, json.Unmarshal(raw, &out), string(raw))
			assert.Equal(t, "TASK_STATE_COMPLETED", out.State)
			require.NoError(t, outputschema.ValidateJSON(compiled, []byte(out.Text)), out.Text)
			assert.Contains(t, out.Text, wantMarker)

			txt := toolText(res)
			require.NoError(t, outputschema.ValidateJSON(compiled, []byte(txt)), txt)
			assert.Contains(t, txt, wantMarker)

			assertStructuredStats(t, before, readStats(t), wantSHA256)
		})

		t.Run("async invoke_agent and get_task", func(t *testing.T) {
			before := readStats(t)
			const msg = "produce a structured spike report via async mcp"
			receipt := callStructured[prepareReceipt](ctx, t, mcpSession, "prepare_invoke", map[string]any{
				"agent":   agentRef,
				"message": msg,
			})
			require.NotEmpty(t, receipt.MessageID)

			taskRef := callStructured[asyncTaskReply](ctx, t, mcpSession, "invoke_agent", map[string]any{
				"agent":              agentRef,
				"message":            msg,
				"message_id":         receipt.MessageID,
				"return_immediately": true,
			})
			require.NotEmpty(t, taskRef.SessionID)
			require.NotEmpty(t, taskRef.TaskID)

			timeline := pollMCPTaskTerminal(ctx, t, mcpSession, taskRef.SessionID, taskRef.TaskID)
			require.Equal(t, "TASK_STATE_COMPLETED", timeline.State)
			finalState, artifacts := fetchAllMCPTaskArtifacts(ctx, t, mcpSession, taskRef.SessionID, taskRef.TaskID)
			require.Equal(t, "TASK_STATE_COMPLETED", finalState)
			assertDataPart(t, artifacts)
			assertStructuredStats(t, before, readStats(t), wantSHA256)
		})
	})

	t.Run("negative A2A", func(t *testing.T) {
		before := readStats(t)
		msgID := "e2e-schema-a2a-bad-" + randHex(t, 8)
		sendReply, _ := callReviewA2A(ctx, t, httpClient, a2aURL, "SendMessage", map[string]any{
			"message": map[string]any{
				"messageId": msgID,
				"role":      "ROLE_USER",
				"parts":     []map[string]string{{"text": outputSchemaInvalidMarker + " trigger A2A output validation failure"}},
			},
			"configuration": map[string]bool{"returnImmediately": true},
		})
		require.Nil(t, sendReply.Error, "SendMessage returned JSON-RPC error")
		var sent struct {
			Task *outputSchemaA2ATask `json:"task"`
		}
		require.NoError(t, json.Unmarshal(sendReply.Result, &sent), string(sendReply.Result))
		require.NotNil(t, sent.Task)
		require.NotEmpty(t, sent.Task.ID)

		task := pollA2ATaskTerminal(ctx, t, httpClient, a2aURL, sent.Task.ID)
		assertStructuredStats(t, before, readStats(t), wantSHA256)
		assert.Equal(t, "TASK_STATE_FAILED", task.Status.State)
		// Since 1.1.0 kagent builds with google.golang.org/adk v2.9.0, whose adka2a executor (server/adka2a/v2,
		// processor.go defaultFailedTaskMessage and toTaskFailedUpdateEvent) sends a generic "agent run failed"
		// as the failed status text unless ExecutorConfig.ExposeErrorDetails is set; kagent's go/adk/pkg/a2a
		// executor.go does not set it. Through 1.0.1 (adk v2.6.0) the text carried the validation error, so
		// "output_validation_failed" was readable here. Now the code stays out of the status message, whose part
		// carries only the adk_is_error_message marker, and out of the event metadata (adk_error_code is set
		// only from an LLM error response). The MCP path never exposed it, and the cases below still assert that.
		require.NotNil(t, task.Status.Message, "a failed task must carry a status message")
		assert.Equal(t, "agent run failed", a2aStatusMessageText(task.Status.Message))
		assert.NotContains(t, a2aStatusMessageText(task.Status.Message), "output_validation_failed")
		_, found := findStructuredDataPart(task.Artifacts)
		assert.False(t, found, "invalid structured output must not emit a DataPart artifact")
	})

	t.Run("negative MCP", func(t *testing.T) {
		agentRef := map[string]any{"namespace": nsKagent, "name": outputSchemaAgentName}

		t.Run("sync invoke_agent", func(t *testing.T) {
			before := readStats(t)
			res, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent":   agentRef,
					"message": outputSchemaInvalidMarker + " trigger sync MCP output validation failure",
				},
			})
			require.NoError(t, err)
			require.True(t, res.IsError, "invalid structured output must fail sync invoke_agent")
			require.NotNil(t, res.StructuredContent)
			assert.NotContains(t, res.Meta, "kagent.dev/error-code")

			raw, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			var ref map[string]string
			require.NoError(t, json.Unmarshal(raw, &ref), string(raw))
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
			assert.JSONEq(t, string(raw), toolText(res))
			assert.NotContains(t, toolText(res), "output_validation_failed")

			followState, followArtifacts := fetchAllMCPTaskArtifacts(ctx, t, mcpSession, ref["session_id"], ref["task_id"])
			assert.Equal(t, "TASK_STATE_FAILED", followState)
			_, found := findStructuredDataPart(followArtifacts)
			assert.False(t, found, "failed sync MCP task must not emit a structured DataPart artifact")

			assertStructuredStats(t, before, readStats(t), wantSHA256)
		})

		t.Run("async invoke_agent and get_task", func(t *testing.T) {
			before := readStats(t)
			const msg = outputSchemaInvalidMarker + " trigger async MCP output validation failure"
			receipt := callStructured[prepareReceipt](ctx, t, mcpSession, "prepare_invoke", map[string]any{
				"agent":   agentRef,
				"message": msg,
			})
			require.NotEmpty(t, receipt.MessageID)

			// Call invoke_agent directly instead of callStructured: when the agent is warm
			// and mock-llm responds immediately, SendMessage(returnImmediately: true) can
			// already observe terminal TASK_STATE_FAILED, which sets res.IsError=true.
			invokeRes, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
				Name: "invoke_agent",
				Arguments: map[string]any{
					"agent":              agentRef,
					"message":            msg,
					"message_id":         receipt.MessageID,
					"return_immediately": true,
				},
			})
			require.NoError(t, err)
			require.NotNil(t, invokeRes.StructuredContent, "async invoke_agent omitted structured content: %s", toolText(invokeRes))
			invokeRaw, err := json.Marshal(invokeRes.StructuredContent)
			require.NoError(t, err)
			var taskRef asyncTaskReply
			require.NoError(t, json.Unmarshal(invokeRaw, &taskRef), string(invokeRaw))
			require.NotEmpty(t, taskRef.SessionID)
			require.NotEmpty(t, taskRef.TaskID)
			if invokeRes.IsError {
				assert.Equal(t, "TASK_STATE_FAILED", taskRef.State)
				assert.NotContains(t, invokeRes.Meta, "kagent.dev/error-code")
			} else {
				assert.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, taskRef.State)
			}

			timeline := pollMCPTaskTerminal(ctx, t, mcpSession, taskRef.SessionID, taskRef.TaskID)
			assert.Equal(t, "TASK_STATE_FAILED", timeline.State)
			finalState, artifacts := fetchAllMCPTaskArtifacts(ctx, t, mcpSession, taskRef.SessionID, taskRef.TaskID)
			assert.Equal(t, "TASK_STATE_FAILED", finalState)
			_, found := findStructuredDataPart(artifacts)
			assert.False(t, found, "failed async MCP task must not emit a structured DataPart artifact")
			assertStructuredStats(t, before, readStats(t), wantSHA256)
		})
	})

	assertKagentUnchanged(t)
}

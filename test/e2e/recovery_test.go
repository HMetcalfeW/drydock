//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	recoveryReviewPath = "/agents/kagent/review"
	maxRecoveryPages   = 64
	recoveryBaseSHA    = "cccccccccccccccccccccccccccccccccccccccc"
	recoveryHeadSHA    = "dddddddddddddddddddddddddddddddddddddddd"
	recoveryPrompt     = `{"base":"` + recoveryBaseSHA + `","head":"` + recoveryHeadSHA + `","criteria":"Report only defects in the changed code. Synthetic public lost-ack recovery input.",` +
		`"diff":"--- a/div.go\n+++ b/div.go\n@@ -1 +1 @@\n-func div(a, b int) int { return a * b }\n+func div(a, b int) int { return a / b }\n",` +
		`"head_files":[{"path":"div.go","numbered_lines":"1 | func div(a, b int) int { return a / b }\n"}]}`
)

type recoveryPart struct {
	Text *string         `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
	Raw  json.RawMessage `json:"raw,omitempty"`
	URL  json.RawMessage `json:"url,omitempty"`
}

type recoveryMessage struct {
	ID        string         `json:"messageId"`
	Role      string         `json:"role"`
	Parts     []recoveryPart `json:"parts"`
	TaskID    string         `json:"taskId,omitempty"`
	ContextID string         `json:"contextId,omitempty"`
}

type recoveryArtifact struct {
	Parts []recoveryPart `json:"parts"`
}

type recoveryTask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State string `json:"state"`
	} `json:"status"`
	History   []recoveryMessage  `json:"history"`
	Artifacts []recoveryArtifact `json:"artifacts"`
}

type recoveryTaskPage struct {
	Tasks         []recoveryTask `json:"tasks"`
	TotalSize     int            `json:"totalSize"`
	PageSize      int            `json:"pageSize"`
	NextPageToken *string        `json:"nextPageToken"`
}

type recoveryRPCReply struct {
	Version string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func mintScopedToken(t testing.TB, serviceAccount, duration string) string {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", nsKagent, "create", "token", serviceAccount,
		"--audience", invocationAud, "--duration", duration)
	require.Zero(t, res.code, "kubectl create token for %s failed", serviceAccount)
	token := strings.TrimSpace(res.stdout)
	if token == "" {
		t.Fatalf("kubectl create token returned an empty token for %s", serviceAccount)
	}
	return token
}

func callReviewA2A(ctx context.Context, t testing.TB, client *http.Client, endpoint, method string, params any) (recoveryRPCReply, []byte) {
	t.Helper()
	reqID := "e2e-rpc-" + randHex(t, 8)
	payload := mustJSON(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("A2A %s request failed", method)
	}
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode, "unexpected A2A %s status", method)
	if edges := resp.Header.Values("X-Drydock-Edge"); len(edges) != 1 || edges[0] != "agentgateway" {
		t.Fatalf("A2A %s response lacked required X-Drydock-Edge: agentgateway header", method)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		t.Fatalf("could not read bounded A2A %s response", method)
	}
	var reply recoveryRPCReply
	if jsonv2.Unmarshal(raw, &reply) != nil || reply.Version != "2.0" || reply.ID != reqID {
		t.Fatalf("invalid A2A %s JSON-RPC envelope", method)
	}
	return reply, raw
}

func hasSingleRecoveryUserMessage(history []recoveryMessage, msgID, text string) bool {
	users := 0
	for _, msg := range history {
		if msg.Role != "ROLE_USER" {
			continue
		}
		users++
		if msg.ID != msgID || len(msg.Parts) != 1 || msg.Parts[0].Text == nil ||
			len(msg.Parts[0].Data) != 0 || len(msg.Parts[0].Raw) != 0 || len(msg.Parts[0].URL) != 0 ||
			*msg.Parts[0].Text != text {
			return false
		}
	}
	return users == 1
}

func validRecoveryHistoryOwnership(history []recoveryMessage, taskID, contextID string) bool {
	for _, msg := range history {
		if (msg.TaskID != "" && msg.TaskID != taskID) || (msg.ContextID != "" && msg.ContextID != contextID) {
			return false
		}
	}
	return true
}

func recoveryArtifactText(artifacts []recoveryArtifact) (string, bool) {
	if len(artifacts) != 1 || len(artifacts[0].Parts) == 0 {
		return "", false
	}
	var sb strings.Builder
	for _, p := range artifacts[0].Parts {
		if p.Text == nil || len(p.Data) != 0 || len(p.Raw) != 0 || len(p.URL) != 0 {
			return "", false
		}
		sb.WriteString(*p.Text)
	}
	return sb.String(), true
}

func absentStructuredContent(v any) bool {
	raw, ok := v.(json.RawMessage)
	return v == nil || ok && (len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")))
}

func sanitizedRecoveryTaskDenial(reply recoveryRPCReply, raw []byte) bool {
	if reply.Error == nil || len(reply.Result) != 0 || reply.Error.Code != -32001 {
		return false
	}
	var strict recoveryRPCReply
	if jsonv2.Unmarshal(raw, &strict, jsonv2.RejectUnknownMembers(true)) != nil {
		return false
	}
	switch reply.Error.Message {
	case "Task not found":
		return len(reply.Error.Data) == 0 || bytes.Equal(bytes.TrimSpace(reply.Error.Data), []byte("null"))
	case "task not found":
		var details []struct {
			Type     string `json:"@type"`
			Domain   string `json:"domain"`
			Reason   string `json:"reason"`
			Metadata struct {
				Timestamp string `json:"timestamp"`
			} `json:"metadata"`
		}
		if jsonv2.Unmarshal(reply.Error.Data, &details, jsonv2.RejectUnknownMembers(true)) != nil || len(details) != 1 {
			return false
		}
		detail := details[0]
		if detail.Type != "type.googleapis.com/google.rpc.ErrorInfo" ||
			detail.Domain != "a2a-protocol.org" ||
			detail.Reason != "TASK_NOT_FOUND" {
			return false
		}
		parsed, err := time.Parse(time.RFC3339, detail.Metadata.Timestamp)
		return err == nil && detail.Metadata.Timestamp == parsed.UTC().Format(time.RFC3339)
	default:
		return false
	}
}

func sanitizedRecoveryMCPDenial(res *mcp.CallToolResult) bool {
	if res == nil || !res.IsError || res.Meta["kagent.dev/error-code"] != "not_found" ||
		!absentStructuredContent(res.StructuredContent) || len(res.Content) != 1 {
		return false
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	return ok && (text.Text == "Session not found" || text.Text == "session or task not found")
}

func listUnscopedReviewTasks(ctx context.Context, t testing.TB, client *http.Client, endpoint string) []recoveryTask {
	t.Helper()
	seenTasks := map[string]bool{}
	seenTokens := map[string]bool{}
	var tasks []recoveryTask
	total := 0
	token := ""
	for pageNum := 1; pageNum <= maxRecoveryPages; pageNum++ {
		params := map[string]any{"pageSize": 1}
		if token != "" {
			params["pageToken"] = token
		}
		reply, _ := callReviewA2A(ctx, t, client, endpoint, "ListTasks", params)
		if reply.Error != nil {
			t.Fatal("unscoped ListTasks returned a JSON-RPC error")
		}
		var page recoveryTaskPage
		if len(reply.Result) == 0 || jsonv2.Unmarshal(reply.Result, &page) != nil {
			t.Fatal("unscoped ListTasks returned an invalid result payload")
		}
		if pageNum == 1 {
			total = page.TotalSize
		}
		if total == 0 {
			if len(page.Tasks) != 0 || page.NextPageToken == nil || *page.NextPageToken != "" {
				t.Fatal("empty ListTasks page had unexpected tasks or nextPageToken")
			}
			return nil
		}
		if total < 0 || total > maxRecoveryPages {
			t.Fatal("ListTasks totalSize is out of test page bounds")
		}
		if page.TotalSize != total || page.PageSize != 1 || len(page.Tasks) != 1 || page.NextPageToken == nil {
			t.Fatal("ListTasks returned an incomplete page")
		}

		task := page.Tasks[0]
		if task.ID == "" || strings.TrimSpace(task.ID) != task.ID ||
			task.ContextID == "" || strings.TrimSpace(task.ContextID) != task.ContextID {
			t.Fatal("ListTasks returned a task with invalid id or contextId")
		}
		if seenTasks[task.ID] {
			t.Fatal("ListTasks returned a duplicate task across pages")
		}
		seenTasks[task.ID] = true
		tasks = append(tasks, task)

		next := *page.NextPageToken
		if next == "" {
			if len(tasks) != total {
				t.Fatal("ListTasks ended before returning totalSize tasks")
			}
			return tasks
		}
		if len(next) > 1024 || seenTokens[next] {
			t.Fatal("ListTasks returned an invalid or repeated nextPageToken")
		}
		seenTokens[next] = true
		token = next
	}
	t.Fatal("ListTasks exceeded page limit")
	return nil
}

// TestReviewLostAckRecoveryDispatchesOnce proves that when a caller submits one review task over
// A2A and loses the returned task/context acknowledgement, the model runs once and settles BEFORE
// any recovery call starts; a renewed ServiceAccount token for the same subject then recovers the
// single new completed task from unscoped A2A ListTasks (omitting historyLength), reads identical
// history over GetTask and MCP get_task, receives sanitized cross-subject denials for another
// subject on both protocols, and triggers zero additional model dispatches across the entire
// recovery and verification sequence.
func TestReviewLostAckRecoveryDispatchesOnce(t *testing.T) {
	fixture := os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES")
	if fixture == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("set DRYDOCK_E2E_ORCHESTRATION_VALUES for an isolated mock kind fixture")
	}
	require.NotEmpty(t, fixture, "the CI orchestration fixture is required")
	failDiag(t)
	baseline(t)

	origin := orchestrationOrigin(t)
	endpoint, err := url.Parse(origin)
	require.NoError(t, err)
	host := endpoint.Hostname()
	require.True(t, host == "localhost" || net.ParseIP(host).IsLoopback(),
		"use a loopback HTTPS tunnel to the isolated mock kind gateway")

	token1 := mintScopedToken(t, "drydock-e2e-owner", "10m")
	token2 := mintScopedToken(t, "drydock-e2e-owner", "15m")
	otherToken := mintScopedToken(t, "drydock-e2e-other", "10m")
	if token1 == token2 {
		t.Fatal("renewed owner token must be distinct from the first owner token")
	}
	if token1 == otherToken || token2 == otherToken {
		t.Fatal("owner tokens must be distinct from the other caller token")
	}

	client1 := gatewayMCPClient(t, map[string]string{"Authorization": "Bearer " + token1})
	client2 := gatewayMCPClient(t, map[string]string{"Authorization": "Bearer " + token2})
	otherClient := gatewayMCPClient(t, map[string]string{"Authorization": "Bearer " + otherToken})

	const model = "claude-opus-5-5"
	wantArtifact := fmt.Sprintf(markerFmt, model)
	reviewURL := origin + recoveryReviewPath
	msgID := "e2e-lost-ack-" + randHex(t, 12)

	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()

	// Snapshot the owner's prior tasks and settled mock counters BEFORE sending.
	beforeTasks := listUnscopedReviewTasks(ctx, t, client2, reviewURL)
	before := settledStats(t)

	// Send one A2A SendMessage using token1 and deliberately discard the returned task/context IDs.
	sendReply, _ := callReviewA2A(ctx, t, client1, reviewURL, "SendMessage", map[string]any{
		"message": map[string]any{
			"messageId": msgID,
			"role":      "ROLE_USER",
			"parts":     []map[string]string{{"text": recoveryPrompt}},
		},
		"configuration": map[string]bool{"returnImmediately": true},
	})
	if sendReply.Error != nil || len(sendReply.Result) == 0 || bytes.Equal(bytes.TrimSpace(sendReply.Result), []byte("null")) {
		t.Fatal("SendMessage did not return a valid non-error result")
	}

	// Wait strictly on mock /stats until the single model call has run and settled—zero recovery RPCs yet.
	eventually(t, taskTimeout, 2*time.Second, "single mock Opus completion recorded", func() (bool, string) {
		cur := readStats(t)
		return cur.Models[model] > before.Models[model], fmt.Sprintf("%s count=%d", model, cur.Models[model])
	})
	settled := settledStats(t)
	assert.Greater(t, settled.Models[model], before.Models[model], "the review task must reach the mock Opus model")
	assert.Greater(t, settled.ViaGateway, before.ViaGateway, "inference must go through AgentGateway")
	assertOtherModelsUnmoved(t, before, settled, model)

	// Now recover the lost task purely from msgID + prompt using renewed token2 via unscoped ListTasks.
	var recovered recoveryTask
	eventually(t, taskTimeout, 2*time.Second, "renewed owner recovers single completed task via unscoped ListTasks", func() (bool, string) {
		tasks := listUnscopedReviewTasks(ctx, t, client2, reviewURL)
		var matches []recoveryTask
		for _, task := range tasks {
			if hasSingleRecoveryUserMessage(task.History, msgID, recoveryPrompt) {
				matches = append(matches, task)
			}
		}
		if len(matches) > 1 {
			t.Fatal("unscoped ListTasks returned multiple tasks matching the lost-ack messageId")
		}
		if len(matches) == 0 {
			return false, "task not yet visible in ListTasks"
		}
		candidate := matches[0]
		switch candidate.Status.State {
		case "TASK_STATE_COMPLETED":
			if len(tasks) != len(beforeTasks)+1 {
				t.Fatalf("expected exactly one new task after lost-ack SendMessage (before=%d after=%d)", len(beforeTasks), len(tasks))
			}
			if !validRecoveryHistoryOwnership(candidate.History, candidate.ID, candidate.ContextID) {
				t.Fatal("recovered ListTasks history message carried mismatched taskId or contextId")
			}
			recovered = candidate
			return true, ""
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
			return false, "state=" + candidate.Status.State
		default:
			t.Fatalf("recovered task ended in unexpected terminal state %s", candidate.Status.State)
			return false, ""
		}
	})

	// Verify A2A GetTask (omitting historyLength) under token2 returns exact identical History and artifact.
	getReply, _ := callReviewA2A(ctx, t, client2, reviewURL, "GetTask", map[string]string{"id": recovered.ID})
	if getReply.Error != nil {
		t.Fatal("owner GetTask returned a JSON-RPC error")
	}
	var fetched recoveryTask
	if len(getReply.Result) == 0 || jsonv2.Unmarshal(getReply.Result, &fetched) != nil {
		t.Fatal("owner GetTask returned an invalid task payload")
	}
	if fetched.ID != recovered.ID || fetched.ContextID != recovered.ContextID {
		t.Error("owner GetTask returned a different task or context than ListTasks")
	}
	assert.Equal(t, "TASK_STATE_COMPLETED", fetched.Status.State)
	if !validRecoveryHistoryOwnership(fetched.History, fetched.ID, fetched.ContextID) {
		t.Error("owner GetTask history message carried mismatched taskId or contextId")
	}
	if !reflect.DeepEqual(recovered.History, fetched.History) {
		t.Error("ListTasks without historyLength did not match GetTask history")
	}
	a2aArt, ok := recoveryArtifactText(fetched.Artifacts)
	if !ok || a2aArt != wantArtifact {
		t.Error("owner GetTask did not return the expected mock artifact")
	}

	// Verify MCP get_task under token2 returns the same completed task, user message, and artifact.
	ownerMCP, err := connectGatewayMCP(ctx, origin+"/mcp", client2)
	if err != nil {
		t.Fatal("owner MCP initialization failed")
	}
	defer func() { _ = ownerMCP.Close() }()
	mcpRes, err := ownerMCP.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_task",
		Arguments: map[string]any{
			"session_id": recovered.ContextID,
			"task_id":    recovered.ID,
			"max_bytes":  128 << 10,
		},
	})
	if err != nil || mcpRes == nil || mcpRes.IsError || absentStructuredContent(mcpRes.StructuredContent) {
		t.Fatal("owner MCP get_task did not return a valid structured task timeline")
	}
	rawTimeline, err := json.Marshal(mcpRes.StructuredContent)
	if err != nil {
		t.Fatal("could not encode owner MCP structured content")
	}
	var timeline struct {
		SessionID string `json:"session_id"`
		TaskID    string `json:"task_id"`
		State     string `json:"state"`
		From      int    `json:"from_item"`
		Next      int    `json:"next_item"`
		Truncated bool   `json:"truncated"`
		Total     int    `json:"total_items"`
		Items     []struct {
			Index    int               `json:"index"`
			Omitted  int               `json:"omitted_bytes"`
			Message  *recoveryMessage  `json:"message"`
			Artifact *recoveryArtifact `json:"artifact"`
		} `json:"items"`
	}
	if jsonv2.Unmarshal(rawTimeline, &timeline) != nil {
		t.Fatal("owner MCP get_task returned malformed timeline JSON")
	}
	if timeline.SessionID != recovered.ContextID || timeline.TaskID != recovered.ID {
		t.Error("owner MCP get_task returned a different task or session")
	}
	assert.Equal(t, "TASK_STATE_COMPLETED", timeline.State)
	assert.Zero(t, timeline.From)
	assert.Zero(t, timeline.Next)
	assert.False(t, timeline.Truncated)
	assert.Len(t, timeline.Items, timeline.Total)
	var mcpMsgs []recoveryMessage
	var mcpArts []recoveryArtifact
	for i, item := range timeline.Items {
		assert.Equal(t, i, item.Index)
		assert.Zero(t, item.Omitted)
		assert.NotEqual(t, item.Message == nil, item.Artifact == nil, "each MCP timeline item must hold either a message or an artifact")
		if item.Message != nil {
			mcpMsgs = append(mcpMsgs, *item.Message)
		}
		if item.Artifact != nil {
			mcpArts = append(mcpArts, *item.Artifact)
		}
	}
	if !validRecoveryHistoryOwnership(mcpMsgs, recovered.ID, recovered.ContextID) {
		t.Error("owner MCP get_task history message carried mismatched taskId or contextId")
	}
	assert.True(t, hasSingleRecoveryUserMessage(mcpMsgs, msgID, recoveryPrompt), "MCP get_task must preserve the exact single original user message")
	mcpArt, ok := recoveryArtifactText(mcpArts)
	if !ok || mcpArt != wantArtifact {
		t.Error("owner MCP get_task did not return the expected mock artifact")
	}

	// Verify another subject receives strict sanitized task-hidden denial on both A2A GetTask and MCP get_task.
	otherA2A, otherA2ARaw := callReviewA2A(ctx, t, otherClient, reviewURL, "GetTask", map[string]string{"id": recovered.ID})
	assert.True(t, sanitizedRecoveryTaskDenial(otherA2A, otherA2ARaw), "other caller did not receive the sanitized A2A task denial")

	otherMCP, err := connectGatewayMCP(ctx, origin+"/mcp", otherClient)
	if err != nil {
		t.Fatal("other caller MCP initialization failed")
	}
	defer func() { _ = otherMCP.Close() }()
	otherRes, err := otherMCP.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_task",
		Arguments: map[string]any{
			"session_id": recovered.ContextID,
			"task_id":    recovered.ID,
			"max_bytes":  128 << 10,
		},
	})
	if err != nil {
		t.Fatal("other caller MCP get_task request failed")
	}
	assert.True(t, sanitizedRecoveryMCPDenial(otherRes), "other caller did not receive the sanitized MCP session/task denial")

	// Proves zero additional model dispatches occurred across the entire recovery and cross-protocol verification sequence.
	assertNoModelCall(t, settled)
	assertKagentUnchanged(t)
}

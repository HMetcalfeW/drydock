package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	mcpPath = "/mcp"
	// Allow room for the original prompt, the result, and their JSON encoding.
	maxTimelineBytes = 1 << 20
)

type mcpTransport struct {
	client *a2aClient
	failed atomic.Bool
}

func (t *mcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != t.client.origin+mcpPath || req.Host != req.URL.Host {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("MCP request is outside the configured AgentGateway endpoint")
	}
	if t.failed.Load() {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("MCP transport rejected the AgentGateway response")
	}
	request := req.Clone(req.Context())
	t.client.setGatewayHeaders(request)
	resp, err := t.client.http.Transport.RoundTrip(request)
	if err != nil {
		return nil, errors.New("MCP AgentGateway connection failed")
	}
	if (resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest) || !hasGatewayMarker(resp) {
		// Prevent version negotiation from falling back after a boundary failure.
		t.failed.Store(true)
		_ = resp.Body.Close()
		return nil, errors.New("MCP response redirected or lacked the expected edge marker")
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxReplyBytes)
	return resp, nil
}

func verifyMCP(ctx context.Context, path string, out io.Writer, connect connector) error {
	r, err := prreview.LoadReceipt(path)
	if err != nil {
		return err
	}
	if r.Reviewer != reviewer || r.State != completed || r.Result == nil {
		return errors.New("MCP verification requires a completed receipt with a validated result for the review agent")
	}
	client, err := connect()
	if err != nil {
		return err
	}
	if client.origin != r.GatewayOrigin {
		return errors.New("receipt belongs to a different AgentGateway origin")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	// The MCP timeline identifies a session and task. The reviewer-specific
	// A2A route establishes that those identifiers belong to the review agent.
	t, err := client.boundTask(ctx, r, r.TaskID, r.ContextID)
	if err != nil {
		return err
	}
	if !matchesReceiptResult(t, r) {
		return errors.New("A2A task did not confirm the validated receipt result")
	}
	t, err = client.readMCPTask(ctx, r)
	if err != nil {
		return err
	}
	if matches, users := t.originalMessages(r); matches != 1 || users != 1 {
		return errors.New("MCP get_task did not confirm the original review input")
	}
	if !matchesReceiptResult(t, r) {
		return errors.New("MCP get_task did not confirm the validated receipt result")
	}
	_, err = fmt.Fprintln(out, "MCP verified the completed review receipt")
	return err
}

func matchesReceiptResult(t task, r prreview.Receipt) bool {
	if t.Status.State != completed {
		return false
	}
	result, err := validatedResult(r.Snapshot, t)
	return err == nil && result.Base == r.Result.Base && result.Head == r.Result.Head &&
		slices.Equal(result.Findings, r.Result.Findings)
}

func (c *a2aClient) readMCPTask(ctx context.Context, r prreview.Receipt) (task, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-pr-review", Version: "1.0"}, &mcp.ClientOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	httpClient := *c.http
	httpClient.Transport = &mcpTransport{client: c}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.origin + mcpPath,
		HTTPClient:           &httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
		MaxEventSize:         maxReplyBytes,
	}, nil)
	if err != nil {
		return task{}, errors.New("MCP AgentGateway initialization failed")
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_task",
		Arguments: map[string]any{
			"session_id": r.ContextID,
			"task_id":    r.TaskID,
			"max_bytes":  maxTimelineBytes,
		},
	})
	if err != nil || result == nil || result.IsError || result.InputRequests != nil {
		return task{}, errors.New("MCP get_task failed")
	}
	return decodeTimeline(result.StructuredContent, r)
}

type timeline struct {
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

func decodeTimeline(content any, r prreview.Receipt) (task, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return task{}, errors.New("invalid MCP get_task structured content")
	}
	var reply timeline
	if err := json.Unmarshal(raw, &reply); err != nil {
		return task{}, errors.New("invalid MCP get_task structured content")
	}
	if reply.TaskID != r.TaskID || reply.SessionID != r.ContextID {
		return task{}, errors.New("MCP get_task returned a different task or session")
	}
	if reply.From != 0 || reply.Next != 0 || reply.Truncated || reply.Total != len(reply.Items) {
		return task{}, errors.New("MCP get_task timeline is incomplete")
	}
	t := task{ID: reply.TaskID, ContextID: reply.SessionID}
	t.Status.State = reply.State
	for i, item := range reply.Items {
		if item.Index != i || item.Omitted != 0 {
			return task{}, errors.New("MCP get_task timeline contains an invalid item")
		}
		switch {
		case item.Message != nil && item.Artifact == nil:
			t.History = append(t.History, *item.Message)
		case item.Artifact != nil && item.Message == nil:
			t.Artifacts = append(t.Artifacts, *item.Artifact)
		default:
			return task{}, errors.New("MCP get_task timeline contains an invalid item")
		}
	}
	return t, nil
}

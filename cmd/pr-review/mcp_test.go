package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const fixtureAcceptance = "drydock-acceptance-0123456789abcdef0123456789abcdef"

func TestVerifyMCPReceipt(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{"verified", ""},
		{"no result", "completed receipt"},
		{"wrong origin", "different AgentGateway origin"},
		{"different reviewer", "completed receipt"},
		{"A2A did not confirm review agent task", "GetTask"},
		{"redirect", "MCP AgentGateway initialization failed"},
		{"wrong edge", "MCP AgentGateway initialization failed"},
		{"tool denial", "MCP get_task failed"},
		{"different task", "different task or session"},
		{"different session", "different task or session"},
		{"foreign history", "original review input"},
		{"changed prompt", "original review input"},
		{"incomplete history", "timeline is incomplete"},
		{"invalid output", "validated receipt result"},
		{"changed result", "validated receipt result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, r, input := sampleReceipt(t, completed)
			r.Result = &prreview.Result{Base: r.Snapshot.Base, Head: r.Snapshot.Head, Findings: []prreview.Finding{}}
			switch tc.name {
			case "no result":
				r.Result = nil
			case "wrong origin":
				r.GatewayOrigin = "https://other.example.invalid"
			case "different reviewer":
				r.Reviewer = "kagent/sample"
			}
			require.NoError(t, prreview.SaveReceipt(path, r))
			original := readReceiptFixture(t, path)
			f := &mcpFixture{t: t, mode: tc.name, receipt: r, input: input}
			var out bytes.Buffer
			err := run(t.Context(), []string{"verify-mcp", "--receipt", path}, &out, f.connect)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, "MCP verified the completed review receipt\n", out.String())
				assert.Equal(t, []string{"GetTask", "server/discover", "tools/call"}, f.calls)
			} else {
				require.ErrorContains(t, err, tc.want)
				assert.NotContains(t, err.Error(), fixtureToken)
				assert.NotContains(t, err.Error(), "private reply details")
				assert.Empty(t, out.String())
			}
			switch tc.name {
			case "no result", "wrong origin", "different reviewer":
				assert.Empty(t, f.calls)
			case "A2A did not confirm review agent task":
				assert.Equal(t, []string{"GetTask"}, f.calls)
			case "redirect", "wrong edge":
				assert.Equal(t, []string{"GetTask", "server/discover"}, f.calls)
			}
			assert.Equal(t, original, readReceiptFixture(t, path))
		})
	}
}

type mcpFixture struct {
	t       *testing.T
	mode    string
	receipt prreview.Receipt
	input   message
	calls   []string
}

func (f *mcpFixture) connect() (*a2aClient, error) {
	c := newA2AClient(fixtureOrigin, fixtureToken)
	c.acceptanceID = fixtureAcceptance
	c.http.Transport = stubTransport(f.serve)
	return c, nil
}

func (f *mcpFixture) serve(req *http.Request) (*http.Response, error) {
	assert.Equal(f.t, "Bearer "+fixtureToken, req.Header.Get("Authorization"))
	assert.Equal(f.t, fixtureAcceptance, req.Header.Get("X-Drydock-Acceptance-ID"))
	assert.Equal(f.t, http.MethodPost, req.Method)
	var rpc struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	defer func() { _ = req.Body.Close() }()
	require.NoError(f.t, json.NewDecoder(req.Body).Decode(&rpc))
	f.calls = append(f.calls, rpc.Method)
	if req.URL.Path == reviewerPath {
		assert.Equal(f.t, "GetTask", rpc.Method)
		assert.JSONEq(f.t, `{"id":"`+f.receipt.TaskID+`"}`, string(rpc.Params))
		if f.mode == "A2A did not confirm review agent task" {
			return testResponse(http.StatusNotFound, "private reply details"), nil
		}
		return mcpWireReply(f.t, rpc.ID, f.task()), nil
	}
	assert.Equal(f.t, fixtureOrigin+mcpPath, req.URL.String())
	switch rpc.Method {
	case "server/discover":
		return f.discover(rpc.ID), nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		require.NoError(f.t, json.Unmarshal(rpc.Params, &params))
		assert.Equal(f.t, "get_task", params.Name)
		want, err := json.Marshal(map[string]any{
			"session_id": f.receipt.ContextID, "task_id": f.receipt.TaskID, "max_bytes": maxTimelineBytes,
		})
		require.NoError(f.t, err)
		assert.JSONEq(f.t, string(want), string(params.Arguments))
		return mcpWireReply(f.t, rpc.ID, f.toolResult()), nil
	default:
		f.t.Errorf("unexpected MCP request %q", rpc.Method)
		return testResponse(http.StatusBadRequest, ""), nil
	}
}

func (f *mcpFixture) task() task {
	r := f.receipt
	result := `{"base":"` + r.Snapshot.Base + `","head":"` + r.Snapshot.Head + `","findings":[]}`
	return makeTask(r.TaskID, r.ContextID, completed, f.input, result)
}

func (f *mcpFixture) discover(id json.RawMessage) *http.Response {
	if f.mode == "redirect" {
		resp := testResponse(http.StatusTemporaryRedirect, "")
		resp.Header.Set("Location", "https://other.example.invalid/mcp")
		return resp
	}
	resp := mcpWireReply(f.t, id, map[string]any{
		"supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}},
	})
	if f.mode == "wrong edge" {
		resp.Header.Del("X-Drydock-Edge")
	}
	return resp
}

func (f *mcpFixture) toolResult() map[string]any {
	t := f.task()
	switch f.mode {
	case "tool denial":
		return map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": "private reply details"}}}
	case "different task":
		t.ID = "task-foreign"
	case "different session":
		t.ContextID = "session-foreign"
	case "foreign history":
		t.History[0].ID = "message-foreign"
	case "changed prompt":
		t.History[0].Parts = []part{{Text: new("private reply details")}}
	case "invalid output":
		t.Artifacts[0].Parts[0].Text = new(strings.ReplaceAll(*t.Artifacts[0].Parts[0].Text, f.receipt.Snapshot.Head, f.receipt.Snapshot.Base))
	case "changed result":
		t.Artifacts[0].Parts[0].Text = new(strings.ReplaceAll(*t.Artifacts[0].Parts[0].Text, "[]",
			`[{"severity":"high","path":"src.go","line":1,"reasoning":"private reply details"}]`))
	}
	return map[string]any{"structuredContent": map[string]any{
		"session_id": t.ContextID, "task_id": t.ID, "state": t.Status.State, "total_items": 2,
		"truncated": f.mode == "incomplete history", "items": []any{
			map[string]any{"index": 0, "message": t.History[0]},
			map[string]any{"index": 1, "artifact": t.Artifacts[0]},
		},
	}}
}

func mcpWireReply(t *testing.T, id json.RawMessage, result any) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	require.NoError(t, err)
	resp := testResponse(http.StatusOK, string(body))
	resp.Header.Set("Content-Type", "application/json")
	return resp
}

func TestDecodeTimeline(t *testing.T) {
	t.Parallel()
	r := prreview.Receipt{TaskID: "task-1", ContextID: "ctx-1"}
	msg := map[string]any{"messageId": "m-1", "role": "ROLE_USER", "parts": []any{map[string]any{"text": "hi"}}}
	art := map[string]any{"parts": []any{map[string]any{"text": "result"}}}

	tests := []struct {
		name      string
		items     []any
		wantErr   string
		wantHist  int
		wantArtif int
	}{
		{
			name:      "message and artifact items",
			items:     []any{map[string]any{"index": 0, "message": msg}, map[string]any{"index": 1, "artifact": art}},
			wantHist:  1,
			wantArtif: 1,
		},
		{
			name:    "neither message nor artifact",
			items:   []any{map[string]any{"index": 0}},
			wantErr: "invalid item",
		},
		{
			name:    "both message and artifact",
			items:   []any{map[string]any{"index": 0, "message": msg, "artifact": art}},
			wantErr: "invalid item",
		},
		{
			name:    "index mismatch",
			items:   []any{map[string]any{"index": 1, "message": msg}},
			wantErr: "invalid item",
		},
		{
			name:    "omitted bytes nonzero",
			items:   []any{map[string]any{"index": 0, "omitted_bytes": 12, "message": msg}},
			wantErr: "invalid item",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := map[string]any{
				"task_id":     r.TaskID,
				"session_id":  r.ContextID,
				"state":       completed,
				"total_items": len(tc.items),
				"items":       tc.items,
			}
			got, err := decodeTimeline(content, r)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got.History, tc.wantHist)
			assert.Len(t, got.Artifacts, tc.wantArtif)
		})
	}
}

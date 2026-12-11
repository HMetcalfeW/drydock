package gatewayreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fixtureHost  = "localhost:18443"
	fixtureURL   = "https://" + fixtureHost
	fixtureOwner = "owner-fixture"
	fixtureOther = "other-fixture"
	fixtureRun   = "drydock-acceptance-00000000000000000000000000000001"
	fixtureReply = `{"base":"` + baseSHA + `","head":"` + headSHA + `","findings":[]}`
)

var firstTask = taskRef{ID: "3ad9ea95-2fe9-4db0-a8a7-06dc4fa4abca", ContextID: "a98978af-4736-43a0-8dfb-d2d61f07da09"}
var controlTask = taskRef{ID: "59e159a2-a360-4d4a-8a2b-1028735eb539", ContextID: "0d3e44c7-ff83-49cb-aa42-ec804c8d9f80"}

func fixtureEnv(key string) string {
	return map[string]string{
		"DRYDOCK_GATEWAY_URL":              fixtureURL,
		"DRYDOCK_GATEWAY_TOKEN":            fixtureOwner,
		"DRYDOCK_GATEWAY_OTHER_TOKEN":      fixtureOther,
		"DRYDOCK_GATEWAY_OTHER_TASK_ID":    controlTask.ID,
		"DRYDOCK_GATEWAY_OTHER_CONTEXT_ID": controlTask.ContextID,
	}[key]
}

type fixture struct {
	t          *testing.T
	variant    string
	output     string
	controlA2A string
	controlMCP string
	controller bool
	mu         sync.Mutex
	submits    int
	ownerReads int
	input      message
}

type fixtureRequest struct {
	ID      json.RawMessage `json:"id"`
	Version string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (f *fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.controller {
		assert.Equal(f.t, fixtureControllerHost, r.URL.Host)
		assert.Equal(f.t, "http", r.URL.Scheme)
		assert.Empty(f.t, r.Header.Get(runHeader))
	} else {
		assert.Equal(f.t, fixtureHost, r.URL.Host)
		assert.Equal(f.t, "https", r.URL.Scheme)
		assert.Equal(f.t, fixtureRun, r.Header.Get(runHeader))
	}
	assert.Empty(f.t, r.Header.Get("X-User-Id"))
	owner := r.Header.Get("Authorization") == "Bearer "+fixtureOwner
	if !owner {
		assert.Equal(f.t, "Bearer "+fixtureOther, r.Header.Get("Authorization"))
		owner = f.variant == "same effective subject"
	}
	if r.URL.Path == reviewerRoute+cardSuffix || r.URL.Path == sampleRoute+cardSuffix {
		assert.True(f.t, owner)
		assert.Equal(f.t, http.MethodGet, r.Method)
		assert.Equal(f.t, "1.0", r.Header.Get("A2A-Version"))
		return f.card(strings.TrimSuffix(r.URL.Path, cardSuffix))
	}
	if r.Method == http.MethodGet && r.URL.Path == mcpRoute {
		assert.False(f.t, f.controller)
		assert.Equal(f.t, "text/event-stream", r.Header.Get("Accept"))
		status := http.StatusMethodNotAllowed
		if f.variant == "MCP GET misses filter" {
			status = http.StatusNotFound
		}
		return fixtureResponse(status, "text/plain", ""), nil
	}
	assert.Equal(f.t, http.MethodPost, r.Method)
	defer func() { _ = r.Body.Close() }()
	var call fixtureRequest
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		return nil, err
	}
	assert.Equal(f.t, "2.0", call.Version)
	switch r.URL.Path {
	case reviewerRoute:
		assert.Equal(f.t, "1.0", r.Header.Get("A2A-Version"))
		return f.a2a(call, owner)
	case mcpRoute:
		return f.mcp(call, owner)
	default:
		return nil, errors.New("unexpected fixture request path")
	}
}

func (f *fixture) card(route string) (*http.Response, error) {
	name := strings.TrimPrefix(route, "/agents/kagent/")
	endpoint := fixtureURL + route
	if f.controller || (f.variant == "wrong sample card URL" && name == "sample") {
		endpoint = "https://another.invalid" + route
	}
	if f.variant == "wrong card port" {
		endpoint = "https://localhost" + route
	}
	if f.variant == "wrong card" {
		name = "another-agent"
	}
	return fixtureResponse(http.StatusOK, "application/json", `{"name":"`+name+`","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","tenant":"kagent/`+name+`","url":"`+endpoint+`"}]}`), nil
}

func (f *fixture) a2a(call fixtureRequest, owner bool) (*http.Response, error) {
	switch call.Method {
	case "SendMessage":
		assert.True(f.t, owner)
		f.submits++
		var params struct {
			Message       message         `json:"message"`
			Configuration map[string]bool `json:"configuration"`
		}
		if err := json.Unmarshal(call.Params, &params); err != nil {
			return nil, err
		}
		assert.True(f.t, params.Configuration["returnImmediately"])
		assert.NotEmpty(f.t, params.Message.ID)
		assert.Equal(f.t, "ROLE_USER", params.Message.Role)
		assert.Equal(f.t, []part{{Text: new(prompt)}}, params.Message.Parts)
		f.input = params.Message
		if f.variant == "lost acknowledgement" {
			return nil, errors.New("fixture lost the acknowledgement")
		}
		return wireResponse(call.ID, "result", map[string]any{"task": firstTask}, false)
	case "GetTask":
		var request taskRef
		if err := json.Unmarshal(call.Params, &request); err != nil {
			return nil, err
		}
		assert.Contains(f.t, []string{firstTask.ID, controlTask.ID}, request.ID)
		leak := request.ID == firstTask.ID && f.variant == "A2A cross-subject disclosure"
		if owner == (request.ID == controlTask.ID) && !leak {
			return f.denyA2A(call.ID, request.ID)
		}
		ref := firstTask
		if request.ID == controlTask.ID {
			ref = controlTask
		}
		return wireResponse(call.ID, "result", f.task(ref, false), false)
	default:
		return nil, errors.New("unexpected fixture A2A method")
	}
}

// a2aTaskNotFoundData matches the typed error detail emitted by a2a-go v2.7.0.
const a2aTaskNotFoundData = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"a2a-protocol.org","metadata":{"timestamp":"2026-12-07T12:34:56Z"},"reason":"TASK_NOT_FOUND"}]`

func (f *fixture) denyA2A(id json.RawMessage, taskID string) (*http.Response, error) {
	code := -32001
	if taskID == firstTask.ID {
		switch f.variant {
		case "unrelated A2A RPC error":
			code = -32602
		case "unrelated A2A HTTP denial":
			return fixtureResponse(http.StatusForbidden, "application/json", `{}`), nil
		}
	}
	return wireResponse(id, "error", map[string]any{"code": code, "message": "task not found", "data": json.RawMessage(a2aTaskNotFoundData)}, false)
}

func (f *fixture) task(ref taskRef, mcp bool) reviewTask {
	task := reviewTask{taskRef: ref}
	task.Status.State = completed
	if ref == controlTask {
		text := f.controlA2A
		if mcp {
			text = f.controlMCP
		}
		if text != "" {
			task.Artifacts = []artifact{{Parts: []part{{Text: &text}}}}
		}
		return task
	}
	if !mcp {
		f.ownerReads++
		if f.ownerReads == 1 {
			task.Status.State = "TASK_STATE_WORKING"
		}
	}
	task.History = []message{f.input}
	if f.variant == "wrong submission" {
		task.History[0].ID = "unexpected-message"
	}
	output := f.output
	if mcp && f.variant == "different artifact" {
		output += "\n"
	}
	if f.variant == "wrong A2A context" && !mcp || f.variant == "wrong MCP context" && mcp {
		task.ContextID = "different-context"
	}
	task.Artifacts = []artifact{{Parts: []part{{Text: &output}}}}
	return task
}

func TestOtherControlArtifact(t *testing.T) {
	t.Setenv("CI", "true")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	t.Setenv("GITHUB_JOB", "e2e")
	for _, tc := range []struct {
		name, ciMock, mode, a2aText, mcpText, want string
	}{
		{"hosted mock matches both", "true", mockMode, mockReply, mockReply, ""},
		{"A2A marker absent", "true", mockMode, "", mockReply, "mock artifact through A2A"},
		{"MCP marker differs", "true", mockMode, mockReply, mockReply + " extra", "mock artifact through MCP"},
		{"live control remains general", "true", liveMode, fixtureReply, fixtureReply, ""},
		{"operator mock control remains general", "", mockMode, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRYDOCK_GATEWAY_CI_MOCK", tc.ciMock)
			f := &fixture{t: t, controlA2A: tc.a2aText, controlMCP: tc.mcpText}
			cfg, err := loadAcceptance(tc.mode, fixtureEnv, f, fixtureRun)
			require.NoError(t, err)
			err = cfg.preflightOther(t.Context())
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func (f *fixture) mcp(call fixtureRequest, owner bool) (*http.Response, error) {
	switch call.Method {
	case "server/discover":
		if f.controller {
			return wireResponse(call.ID, "error", map[string]any{"code": -32601, "message": "Method not found"}, false)
		}
		return wireResponse(call.ID, "result", map[string]any{
			"supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}},
		}, false)
	case "initialize":
		assert.True(f.t, f.controller)
		return wireResponse(call.ID, "result", map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "kagent", "version": "v1.0.1"},
		}, true)
	case "notifications/initialized":
		return fixtureResponse(http.StatusAccepted, "", ""), nil
	case "tools/call":
		return f.mcpGetTask(call, owner)
	default:
		return nil, errors.New("unexpected fixture MCP method")
	}
}

func (f *fixture) mcpGetTask(call fixtureRequest, owner bool) (*http.Response, error) {
	var params struct {
		Name      string `json:"name"`
		Arguments struct {
			ID        string `json:"task_id"`
			SessionID string `json:"session_id"`
			MaxBytes  int    `json:"max_bytes"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	if f.controller && params.Name == "get_session" {
		return f.mcpSession(call.ID, params.Arguments.SessionID, owner)
	}
	assert.Equal(f.t, "get_task", params.Name)
	assert.Equal(f.t, 128<<10, params.Arguments.MaxBytes)
	ref := taskRef{ID: params.Arguments.ID, ContextID: params.Arguments.SessionID}
	assert.Contains(f.t, []taskRef{firstTask, controlTask}, ref)
	leak := ref == firstTask && f.variant == "MCP cross-subject disclosure"
	if owner == (ref == controlTask) && !leak {
		code := "not_found"
		if ref == firstTask && f.variant == "unrelated MCP denial" {
			code = "permission_denied"
		}
		return mcpDenial(call.ID, code, "session or task not found")
	}
	task := f.task(ref, true)
	items := []any{}
	for _, msg := range task.History {
		items = append(items, map[string]any{"index": len(items), "message": msg})
	}
	for _, art := range task.Artifacts {
		items = append(items, map[string]any{"index": len(items), "artifact": art})
	}
	return wireResponse(call.ID, "result", map[string]any{
		"structuredContent": map[string]any{
			"session_id": task.ContextID, "task_id": task.ID, "state": task.Status.State,
			"total_items": len(items), "from_item": 0, "items": items, "truncated": f.variant == "incomplete MCP" && ref == firstTask,
		},
	}, true)
}

func (f *fixture) mcpSession(id json.RawMessage, sessionID string, owner bool) (*http.Response, error) {
	assert.Contains(f.t, []string{controlTask.ContextID, firstTask.ContextID}, sessionID)
	if owner == (sessionID == controlTask.ContextID) {
		return mcpDenial(id, "not_found", "Session not found")
	}
	return wireResponse(id, "result", map[string]any{
		"structuredContent": map[string]any{"session": map[string]string{"id": sessionID, "agent": "kagent/review"}},
	}, true)
}

func mcpDenial(id json.RawMessage, code, text string) (*http.Response, error) {
	return wireResponse(id, "result", map[string]any{
		"isError": true, "_meta": map[string]string{"kagent.dev/error-code": code},
		"content": []any{map[string]string{"type": "text", "text": text}},
	}, true)
}

func wireResponse(id json.RawMessage, field string, value any, eventStream bool) (*http.Response, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, field: value})
	if err != nil {
		return nil, err
	}
	if eventStream {
		return fixtureResponse(http.StatusOK, "text/event-stream", "event: message\ndata: "+string(body)+"\n\n"), nil
	}
	return fixtureResponse(http.StatusOK, "application/json", string(body)), nil
}

func fixtureResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{edgeHeader: {"agentgateway"}, "Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestCrossProtocolFixture(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		output      string
		wantError   string
		wantSubmits int
	}{
		{"valid structured review", liveMode, fixtureReply, "", 1},
		{"mock route and identity", mockMode, mockReply, "", 1},
		{"wrong card", liveMode, fixtureReply, "reviewer preflight", 0},
		{"wrong card port", liveMode, fixtureReply, "configured gateway URL", 0},
		{"wrong sample card URL", mockMode, mockReply, "sample preflight", 0},
		{"MCP GET misses filter", liveMode, fixtureReply, "MCP GET did not return HTTP 405", 0},
		{"same effective subject", liveMode, fixtureReply, "other caller did not read its completed control task", 0},
		{"lost acknowledgement", liveMode, fixtureReply, "single review submission unresolved", 1},
		{"wrong A2A context", liveMode, fixtureReply, "different task or context", 1},
		{"wrong MCP context", liveMode, fixtureReply, "different or invalid task or context", 1},
		{"incomplete MCP", liveMode, fixtureReply, "timeline is incomplete", 1},
		{"wrong submission", liveMode, fixtureReply, "history did not match", 1},
		{"different artifact", liveMode, fixtureReply, "different artifact text", 1},
		{"mock cannot satisfy live", liveMode, mockReply, "did not validate", 1},
		{"live cannot satisfy mock", mockMode, fixtureReply, "did not return the configured mock model marker", 1},
		{"unrelated A2A RPC error", liveMode, fixtureReply, "A2A did not return the expected cross-subject task denial", 1},
		{"unrelated A2A HTTP denial", liveMode, fixtureReply, "A2A did not return the expected cross-subject task denial", 1},
		{"A2A cross-subject disclosure", liveMode, fixtureReply, "A2A did not return the expected cross-subject task denial", 1},
		{"unrelated MCP denial", liveMode, fixtureReply, "MCP did not return the expected cross-subject session denial", 1},
		{"MCP cross-subject disclosure", liveMode, fixtureReply, "MCP did not return the expected cross-subject session denial", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{t: t, variant: tc.name, output: tc.output}
			cfg, err := loadAcceptance(tc.mode, fixtureEnv, f, fixtureRun)
			require.NoError(t, err)
			cfg.interval = 0
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = cfg.verify(ctx)
			f.mu.Lock()
			defer f.mu.Unlock()
			assert.Equal(t, tc.wantSubmits, f.submits)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOriginAndTransport(t *testing.T) {
	for _, invalid := range []string{"", "http://review.gateway.invalid", fixtureURL + "/agents", fixtureURL + "?", fixtureURL + "#", "https://user@review.gateway.invalid"} {
		_, err := gatewayOrigin(invalid)
		require.Error(t, err)
	}
	origin, err := gatewayOrigin("https://REVIEW.gateway.invalid:443/")
	require.NoError(t, err)
	assert.Equal(t, "https://review.gateway.invalid", origin)
	origin, err = gatewayOrigin(fixtureURL)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, url, method, host string
		respond                 func() *http.Response
		want                    string
	}{
		{name: "another origin", url: "https://outside.invalid" + reviewerRoute, method: http.MethodPost, want: "outside the gateway"},
		{name: "override host", url: fixtureURL + reviewerRoute, method: http.MethodPost, host: "outside.invalid", want: "outside the gateway"},
		{name: "wrong path", url: fixtureURL + "/agents/kagent/sample", method: http.MethodPost, want: "outside the gateway"},
		{name: "wrong method", url: fixtureURL + reviewerRoute, method: http.MethodGet, want: "outside the gateway"},
		{name: "query", url: fixtureURL + mcpRoute + "?agent=review", method: http.MethodPost, want: "outside the gateway"},
		{name: "missing marker", url: fixtureURL + mcpRoute, method: http.MethodPost, want: "edge marker", respond: func() *http.Response {
			r := fixtureResponse(http.StatusOK, "application/json", "")
			r.Header.Del(edgeHeader)
			return r
		}},
		{name: "redirect", url: fixtureURL + mcpRoute, method: http.MethodPost, want: "redirect refused", respond: func() *http.Response {
			r := fixtureResponse(http.StatusTemporaryRedirect, "application/json", "")
			r.Header.Set("Location", "https://outside.invalid/mcp")
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if tc.respond == nil || calls > 1 {
					return nil, errors.New("unexpected request")
				}
				return tc.respond(), nil
			})
			client := gatewayClient(rt, origin, fixtureOwner, fixtureRun)
			r, err := http.NewRequestWithContext(t.Context(), tc.method, tc.url, bytes.NewReader(nil))
			require.NoError(t, err)
			if tc.host != "" {
				r.Host = tc.host
			}
			res, err := client.Do(r)
			if res != nil {
				_ = res.Body.Close()
			}
			if tc.respond != nil {
				assert.Equal(t, 1, calls)
			} else {
				assert.Zero(t, calls)
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// planted is in every fake's error text, reply body and caller input; none of it may reach a log line.
const planted = "PLANTED-SECRET"

type logLine struct {
	Level, Func, Op, Class string
	Status                 int
}

func captureLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// logged reads the lines and fails on any key outside the closed set and on any planted or caller value.
func logged(t *testing.T, buf *syncBuffer) []logLine {
	t.Helper()
	out := buf.String()
	for _, secret := range []string{planted, testTokenA, testKubeToken, testRepoURL, "octocat", "fixture.test", "Bearer"} {
		assert.NotContains(t, out, secret)
	}
	var lines []logLine
	for raw := range strings.Lines(out) {
		var keys map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &keys))
		for key := range keys {
			assert.Contains(t, []string{"time", "level", "msg", "func", "op", "class", "status"}, key)
		}
		var line logLine
		require.NoError(t, json.Unmarshal([]byte(raw), &line))
		lines = append(lines, line)
	}
	return lines
}

func assertLines(t *testing.T, buf *syncBuffer, want ...logLine) {
	t.Helper()
	for i := range want {
		if want[i].Level == "" {
			want[i].Level = "ERROR"
		}
	}
	assert.Equal(t, want, logged(t, buf))
}

type fault func(*http.Request) (*http.Response, error)

type timeoutError struct{}

func (timeoutError) Error() string { return "timed out " + planted }
func (timeoutError) Timeout() bool { return true }

func failWith(err error) fault {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

func respond(status int, body io.Reader) fault {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body),
		}, nil
	}
}

// respondText builds its reader for each request: the shared faults answer many.
func respondText(status int, body string) fault {
	return func(r *http.Request) (*http.Response, error) { return respond(status, strings.NewReader(body))(r) }
}

var (
	faultTransportError = failWith(errors.New("dial http://controller.fixture.test " + planted))
	faultStatus         = respondText(http.StatusInternalServerError, planted)
	faultGarbage        = respondText(http.StatusOK, "{"+planted)
	faultOversized      = respondText(http.StatusOK, strings.Repeat("a", maxReplyBytes+1))
	faultCutShort       = respond(http.StatusOK, iotest.ErrReader(errors.New(planted)))
)

// rpcFault answers the JSON-RPC request it was given with the members of reply beside its ID.
func rpcFault(member string, value any) fault {
	return func(r *http.Request) (*http.Response, error) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, member: value})
		if err != nil {
			return nil, err
		}
		return respond(http.StatusOK, bytes.NewReader(data))(r)
	}
}

func toolReply(isError bool, code string, structured any) fault {
	result := map[string]any{"content": []any{map[string]any{"type": "text", "text": planted}}, "isError": isError}
	if code != "" {
		result["_meta"] = map[string]any{kagentErrorCode: code}
	}
	if structured != nil {
		result["structuredContent"] = structured
	}
	return rpcFault("result", result)
}

// faultClient serves base, except for the requests named target: an MCP tool, an A2A method, "agent_card",
// or "connect" for the MCP handshake.
func faultClient(base http.Handler, target string, f fault) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		name := req.Method
		switch {
		case r.Method == http.MethodGet:
			name = "agent_card"
		case r.URL.Path != "/mcp":
		case req.Method == "tools/call":
			name = req.Params.Name
		default:
			name = "connect"
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if name == target && f != nil {
			return f(r)
		}
		return recordingTransport{base}.RoundTrip(r)
	})}
}

func loggingFilter(t *testing.T, client *http.Client) (*filter, *syncBuffer) {
	t.Helper()
	logger, buf := captureLogger()
	cfg := fixtureConfig()
	cfg.Logger = logger
	h, err := New(cfg, fixtureReview, "http://controller.fixture.test", client)
	require.NoError(t, err)
	return h.(*filter), buf
}

func callerContext(parent context.Context, t *testing.T) context.Context {
	t.Helper()
	id, err := fixtureReview(parent, testTokenA, Audience)
	require.NoError(t, err)
	return context.WithValue(context.WithValue(parent, bearerKey{}, testTokenA), identityKey{}, id)
}

func sessionController(t *testing.T) *findTestController {
	t.Helper()
	ctrl := newFindTestController(t)
	ctrl.addSession(findTestSession{id: "session-a", ownerToken: testTokenA, agent: "kagent/review"})
	ctrl.addTask(findTestTask{sessionID: "session-a", taskID: "task-a", state: "TASK_STATE_COMPLETED"})
	return ctrl
}

func TestControllerToolFailuresAreLoggedOnce(t *testing.T) {
	t.Parallel()
	call := func(op, class string, status int) logLine {
		return logLine{Func: "CallTool", Op: op, Class: class, Status: status}
	}
	result := func(op, class string) logLine { return logLine{Func: "reportResult", Op: op, Class: class} }
	connect := func(class string, status int) logLine {
		return logLine{Func: "connectMCP", Op: "initialize", Class: class, Status: status}
	}
	for _, tc := range []struct {
		name   string
		target string
		fault  fault
		want   []logLine
	}{
		{"success", "", nil, nil},
		{"connect transport", "connect", faultTransportError, []logLine{connect(classTransport, 0)}},
		{"connect status", "connect", faultStatus, []logLine{connect(classStatus, 500)}},
		{"connect timeout", "connect", failWith(timeoutError{}), []logLine{connect(classTimeout, 0)}},
		{"session transport", "get_session", faultTransportError, []logLine{call("get_session", classTransport, 0)}},
		{"session tool error", "get_session", toolReply(true, "unavailable", nil), []logLine{result("get_session", classToolError)}},
		{"session not found", "get_session", toolReply(true, "not_found", nil), nil},
		{
			"another session's reply", "get_session",
			toolReply(false, "", map[string]any{"session": map[string]any{"id": "other", "agent": "kagent/review"}}),
			[]logLine{result("get_session", classRejected)},
		},
		{"agent outside the scope", "get_session", toolReply(false, "", map[string]any{"session": map[string]any{"id": "session-a", "agent": "kagent/other"}}), nil},
		{"task transport", "get_task", faultTransportError, []logLine{call("get_task", classTransport, 0)}},
		{"task timeout", "get_task", failWith(timeoutError{}), []logLine{call("get_task", classTimeout, 0)}},
		{"task status", "get_task", faultStatus, []logLine{call("get_task", classStatus, 500)}},
		{"task unauthorized", "get_task", respondText(http.StatusUnauthorized, planted), []logLine{call("get_task", classStatus, 401)}},
		{"task garbage", "get_task", faultGarbage, []logLine{call("get_task", classDecode, 0)}},
		{"task oversized", "get_task", faultOversized, []logLine{call("get_task", classTooLarge, 200)}},
		{"task cut short", "get_task", faultCutShort, []logLine{call("get_task", classTransport, 200)}},
		{"task protocol error", "get_task", rpcFault("error", map[string]any{"code": -32603, "message": planted}), []logLine{call("get_task", classRPCError, 0)}},
		{"task tool error without a code", "get_task", toolReply(true, "", nil), []logLine{result("get_task", classToolError)}},
		{"task internal error", "get_task", toolReply(true, "internal", nil), []logLine{result("get_task", classToolError)}},
		{"task exhausted", "get_task", toolReply(true, "resource_exhausted", nil), []logLine{result("get_task", classToolError)}},
		{"task unauthenticated", "get_task", toolReply(true, "unauthenticated", nil), []logLine{result("get_task", classToolError)}},
		{"task aborted", "get_task", toolReply(true, "aborted", nil), []logLine{result("get_task", classToolError)}},
		{"task precondition", "get_task", toolReply(true, "failed_precondition", nil), []logLine{result("get_task", classToolError)}},
		{"task not found", "get_task", toolReply(true, "not_found", nil), nil},
		{"task forbidden", "get_task", toolReply(true, "permission_denied", nil), nil},
		{"task invalid", "get_task", toolReply(true, "invalid_argument", nil), nil},
		{"task already there", "get_task", toolReply(true, "already_exists", nil), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, buf := loggingFilter(t, faultClient(sessionController(t), tc.target, tc.fault))
			res, _, err := f.getTask(callerContext(t.Context(), t), nil, taskInput{SessionID: "session-a", TaskID: "task-a", MaxBytes: maxMCPResult})
			assertLines(t, buf, tc.want...)
			// What the caller sees does not change.
			switch {
			case err != nil:
				assert.Equal(t, errBackend, err)
			case len(tc.want) != 0:
				require.True(t, res.IsError)
				text, ok := res.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				assert.Contains(t, []string{errBackend.Error(), "controller rejected the request"}, text.Text)
			}
		})
	}
}

func TestInvokeAgentFailuresAreLogged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply fault
		want  []logLine
	}{
		{"a failed task is not a failed call", toolReply(true, "", map[string]any{
			"session_id": "s-1", "context_id": "s-1", "task_id": "t-1", "state": "TASK_STATE_FAILED",
		}), nil},
		{"not accepted", rpcFault("result", map[string]any{
			"isError": true, "content": []any{map[string]any{"type": "text", "text": notAcceptedText}},
		}), []logLine{{Func: "reportResult", Op: "invoke_agent", Class: classToolError}}},
		{"an unrecognised error", toolReply(true, "", nil), []logLine{{Func: "reportResult", Op: "invoke_agent", Class: classToolError}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, buf := loggingFilter(t, faultClient(sessionController(t), "invoke_agent", tc.reply))
			_, _, err := f.invokeAgent(callerContext(t.Context(), t), nil, invokeInput{
				Agent: &agentRef{agentNamespace, "review"}, Message: planted,
			})
			require.NoError(t, err)
			assertLines(t, buf, tc.want...)
		})
	}
}

func TestCallerGoingAwayAndDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ctx  func(*testing.T) (context.Context, context.CancelFunc)
		want logLine
	}{
		{
			"canceled",
			func(t *testing.T) (context.Context, context.CancelFunc) {
				t.Helper()
				return context.WithCancel(t.Context())
			},
			logLine{Level: "DEBUG", Func: "CallTool", Op: "get_task", Class: classCanceled},
		},
		{
			"deadline",
			func(t *testing.T) (context.Context, context.CancelFunc) {
				t.Helper()
				return newLateDeadlineContext(t)
			},
			logLine{Level: "ERROR", Func: "CallTool", Op: "get_task", Class: classTimeout},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tc.ctx(t)
			defer cancel()
			f, buf := loggingFilter(t, faultClient(sessionController(t), "get_task", func(r *http.Request) (*http.Response, error) {
				// Both kinds end here: a timer could end the context before get_task is reached.
				cancel()
				<-r.Context().Done()
				return nil, r.Context().Err()
			}))
			_, _, err := f.getTask(callerContext(ctx, t), nil, taskInput{SessionID: "session-a", TaskID: "task-a"})
			assert.Equal(t, errBackend, err)
			assertLines(t, buf, tc.want)
		})
	}
}

func TestFindInvocationFailuresAreLoggedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		target string
		fault  fault
		want   []logLine
	}{
		{"nothing found", "", nil, nil},
		{"connect", "connect", faultTransportError, []logLine{{Func: "connectMCP", Op: "initialize", Class: classTransport}}},
		{"sessions transport", "list_sessions", faultStatus, []logLine{{Func: "CallTool", Op: "list_sessions", Class: classStatus, Status: 500}}},
		{"sessions tool error", "list_sessions", toolReply(true, "internal", nil), []logLine{{Func: "decode", Op: "list_sessions", Class: classToolError}}},
		{"sessions unreadable", "list_sessions", toolReply(false, "", map[string]any{"sessions": 1}), []logLine{{Func: "decode", Op: "list_sessions", Class: classDecode}}},
		{"sessions missing", "list_sessions", toolReply(false, "", map[string]any{}), []logLine{{Func: "findInvocation", Op: "find_invocation", Class: classRejected}}},
		{"tasks tool error", "list_tasks", toolReply(true, "not_found", nil), []logLine{{Func: "decode", Op: "list_tasks", Class: classToolError}}},
		{"another task's timeline", "get_task", toolReply(false, "", map[string]any{"total_items": 0, "from_item": 0}), []logLine{{Func: "findInvocation", Op: "find_invocation", Class: classRejected}}},
		{"timeline unreadable", "get_task", toolReply(false, "", map[string]any{"total_items": "x"}), []logLine{{Func: "decode", Op: "get_task", Class: classDecode}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, continued := range []bool{false, true} {
				if continued && tc.target == "list_sessions" {
					continue
				}
				ctrl := sessionController(t)
				f, buf := loggingFilter(t, faultClient(ctrl, tc.target, tc.fault))
				ctx := callerContext(t.Context(), t)
				sessionID := ""
				if continued {
					sessionID = "session-a"
				}
				id, ok := callerIdentity(ctx)
				require.True(t, ok)
				agent := agentRef{agentNamespace, "review"}
				messageID, fp, hash, _, err := mintAsyncMessageID(f.currentTime(), f.publicOrigin, id, agent, sessionScope(sessionID), planted)
				require.NoError(t, err)
				res, _, err := f.findInvocation(ctx, nil, findInvocationInput{
					MessageID: messageID, Agent: agent, SessionID: sessionID,
					ExpectedPrincipalFingerprint: fp, ExpectedContentSHA256: hash,
				})
				require.NoError(t, err)
				require.True(t, res.IsError)
				assert.Equal(t, "outcome_unknown", res.Meta[kagentErrorCode])
				assertLines(t, buf, tc.want...)
			}
		})
	}
}

func TestSendFailuresAreLogged(t *testing.T) {
	t.Parallel()
	send := func(f, class string, status int) []logLine {
		return []logLine{{Func: f, Op: "SendMessage", Class: class, Status: status}}
	}
	for _, tc := range []struct {
		name  string
		fault fault
		want  []logLine
	}{
		{"success", nil, nil},
		{"transport", faultTransportError, send("a2aRequest", classTransport, 0)},
		{"status", faultStatus, send("a2aRequest", classStatus, 500)},
		{"oversized", faultOversized, send("a2aRequest", classTooLarge, 200)},
		{"uncorrelated", faultGarbage, send("invokeAgentAsync", classDecode, 0)},
		{"protocol error", rpcFault("error", map[string]any{"code": -32603, "message": planted}), send("reportSend", classRPCError, 0)},
		{"refused", rpcFault("error", map[string]any{"code": -32602, "message": planted}), nil},
		{"unusable result", rpcFault("result", map[string]any{"task": map[string]any{"id": planted + " x"}}), send("reportSend", classRejected, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, buf := loggingFilter(t, faultClient(newAsyncTestController(t), "SendMessage", tc.fault))
			ctx := callerContext(t.Context(), t)
			agent := agentRef{agentNamespace, "review"}
			_, prepared, err := f.prepareInvoke(ctx, nil, prepareInvokeInput{Agent: &agent, Message: planted})
			require.NoError(t, err)
			_, _, err = f.invokeAgent(ctx, nil, invokeInput{
				Agent: &agent, Message: planted, MessageID: prepared.MessageID, ReturnImmediately: true,
			})
			require.NoError(t, err)
			assertLines(t, buf, tc.want...)
		})
	}
}

func TestA2AFailuresAreLogged(t *testing.T) {
	t.Parallel()
	getTask := `{"jsonrpc":"2.0","id":"` + strings.Repeat("c", 128) + `","method":"GetTask","params":{"id":"task-a"}}`
	continueSend := `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m-1","role":"ROLE_USER",` +
		`"contextId":"session-a","parts":[{"text":"` + planted + `"}]}}}`
	// A reply at the bound that only the caller's longer ID takes over it.
	atTheBound := func(r *http.Request) (*http.Response, error) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		head := `{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"x":"`
		return respondText(http.StatusOK, head+strings.Repeat("a", maxReplyBytes-len(head)-3)+`"}}`)(r)
	}
	op := func(f, op, class string, status int) []logLine {
		return []logLine{{Func: f, Op: op, Class: class, Status: status}}
	}
	for _, tc := range []struct {
		name, method, path, body, target string
		fault                            fault
		status                           int
		want                             []logLine
	}{
		{"success", http.MethodPost, testRoute, getTask, "", nil, 200, nil},
		{"transport", http.MethodPost, testRoute, getTask, "GetTask", faultTransportError, 502, op("a2aRequest", "GetTask", classTransport, 0)},
		{"status", http.MethodPost, testRoute, getTask, "GetTask", faultStatus, 502, op("a2aRequest", "GetTask", classStatus, 500)},
		{"oversized", http.MethodPost, testRoute, getTask, "GetTask", faultOversized, 502, op("a2aRequest", "GetTask", classTooLarge, 200)},
		{"uncorrelated", http.MethodPost, testRoute, getTask, "GetTask", faultGarbage, 502, op("dispatchA2A", "GetTask", classDecode, 0)},
		{"too large once rewritten", http.MethodPost, testRoute, getTask, "GetTask", atTheBound, 502, op("dispatchA2A", "GetTask", classTooLarge, 0)},
		{"ownership transport", http.MethodPost, testRoute, continueSend, "ListTasks", faultTransportError, 502, op("a2aRequest", "ListTasks", classTransport, 0)},
		{"ownership invalid JSON", http.MethodPost, testRoute, continueSend, "ListTasks", faultGarbage, 502, op("ownershipCall", "ListTasks", classDecode, 0)},
		{"ownership uncorrelated", http.MethodPost, testRoute, continueSend, "ListTasks", respondText(200, `{}`), 200, op("ownershipCall", "ListTasks", classDecode, 0)},
		{"card status", http.MethodGet, testRoute + cardSuffix, "", "agent_card", respondText(404, planted), 404, op("a2aRequest", "agent_card", classStatus, 404)},
		{"card unreadable", http.MethodGet, testRoute + cardSuffix, "", "agent_card", faultGarbage, 502, op("serveCard", "agent_card", classDecode, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, buf := loggingFilter(t, faultClient(newAsyncTestController(t), tc.target, tc.fault))
			assert.Equal(t, tc.status, request(t, f, tc.method, tc.path, testTokenA, tc.body).Code)
			assertLines(t, buf, tc.want...)
		})
	}
}

// Each refusal at the limit of calls writes one line, which logged holds to hold no token and no caller value.
func TestCallRefusalIsLogged(t *testing.T) {
	t.Parallel()
	f, buf := loggingFilter(t, faultClient(newAsyncTestController(t), "", nil))
	for range cap(f.calls) {
		f.calls <- struct{}{}
	}
	want := logLine{Func: "ServeHTTP", Op: "admit", Class: classCallsAtLimit, Status: http.StatusTooManyRequests}
	for _, path := range []string{testRoute, "/mcp"} {
		assert.Equal(t, http.StatusTooManyRequests, request(t, f, http.MethodPost, path, testTokenA, planted).Code)
	}
	assertLines(t, buf, want, want)
}

// kubeAPI is an AgentAPI whose API server is f.
func kubeAPI(t *testing.T, f fault, credential func() (string, error)) *AgentAPI {
	t.Helper()
	if credential == nil {
		credential = func() (string, error) { return testKubeToken, nil }
	}
	api, err := NewAgentAPI(&http.Client{Transport: roundTripFunc(f)}, "https://kube.fixture.test", credential)
	require.NoError(t, err)
	return api
}

func noCredential() (string, error) { return "", errors.New(planted) }

func TestKubernetesFailuresAreLogged(t *testing.T) {
	t.Parallel()
	absent := respondText(404, statusBody(404, "NotFound", planted))
	for _, tc := range []struct {
		name       string
		fault      fault
		credential func() (string, error)
		class      string
		status     int
	}{
		{"transport", faultTransportError, nil, classTransport, 0},
		{"timeout", failWith(timeoutError{}), nil, classTimeout, 0},
		{"status", faultStatus, nil, classStatus, 500},
		{"forbidden", respondText(403, statusBody(403, "Forbidden", planted)), nil, classStatus, 403},
		{"unreadable", faultGarbage, nil, classDecode, 0},
		{"oversized", faultOversized, nil, classTooLarge, 200},
		{"cut short", faultCutShort, nil, classTransport, 200},
		{"credential", absent, noCredential, classCredential, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, buf := loggingFilter(t, &http.Client{})
			f.runs = newRuns(kubeAPI(t, tc.fault, tc.credential))
			ctx := t.Context()

			_, failed, err := f.ensureRun(ctx, makeTestIdentity(testSubject, "uid"), "review", "m-1",
				workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
			// What the caller sees does not change.
			if tc.name == "forbidden" {
				require.NoError(t, err)
				assertFailure(t, failed, "permission_denied")
			} else {
				assert.Nil(t, failed)
				assert.Equal(t, errBackend, err)
			}
			assertLines(t, buf, logLine{Func: "ensureRun", Op: "agent_ensure", Class: tc.class, Status: tc.status})

			g, goneBuf := loggingFilter(t, &http.Client{})
			g.runs = f.runs
			_, err = g.continuationGone(callerContext(ctx, t), agentRef{agentNamespace, testRunName})
			assert.Equal(t, errBackend, err)
			assertLines(t, goneBuf, logLine{Func: "continuationGone", Op: "agent_present", Class: tc.class, Status: tc.status})
		})
	}
}

func TestKubernetesRefusalsAreLogged(t *testing.T) {
	t.Parallel()
	quota := statusBody(403, "Forbidden", "exceeded quota: "+planted)
	for _, tc := range []struct {
		name   string
		mutate func(*wsKube)
		class  string
		status int
		want   bool
	}{
		{"success", func(*wsKube) {}, "", 0, false},
		{"quota", func(k *wsKube) { k.createStatus, k.createBody = 403, quota }, classStatus, 403, true},
		{"create refused", func(k *wsKube) { k.createStatus, k.createBody = 422, planted }, classStatus, 422, true},
		{"admission open", func(k *wsKube) { k.canaryStatus, k.canaryBody = 201, "{}" }, "admission_not_enforcing", 201, true},
		{"another policy's denial", func(k *wsKube) { k.canaryBody = policyDenial(planted) }, "admission_not_enforcing", 422, true},
		{"name conflict", func(k *wsKube) {
			name := runAgentName(principalFingerprint("https://"+testHost, makeTestIdentity(testSubject, "uid")), "sample", testRepoURL, testRepoCommit, false)
			k.put(name, &clusterAgent{uid: "u", created: k.clock.now(), ready: true, spec: map[string]any{"other": planted}})
		}, classConflict, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := captureLogger()
			e := newWSEnv(t, func(c *Config) { c.Logger = logger })
			tc.mutate(e.kube)
			_, failed, err := e.edge.ensureRun(t.Context(), makeTestIdentity(testSubject, "uid"), "sample", "m-1",
				workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
			require.NoError(t, err)
			if !tc.want {
				assert.Nil(t, failed)
				assertLines(t, buf)
				return
			}
			assert.NotNil(t, failed)
			assertLines(t, buf, logLine{Func: "ensureRun", Op: "agent_ensure", Class: tc.class, Status: tc.status})
		})
	}
}

func TestSweepFailureNamesItsCause(t *testing.T) {
	t.Parallel()
	logger, buf := captureLogger()
	NewSweeper(kubeAPI(t, faultStatus, nil), Limits{}, logger).pass(t.Context())
	out := buf.String()
	assert.Contains(t, out, `"class":"status","status":500`)
	assert.NotContains(t, out, planted)
}

func TestTokenReviewFailuresAreLogged(t *testing.T) {
	t.Parallel()
	ok := func() (string, error) { return testKubeToken, nil }
	for _, tc := range []struct {
		name       string
		fault      fault
		credential func() (string, error)
		want       *logLine
	}{
		{"success", respondText(201, `{"status":{"authenticated":false}}`), ok, nil},
		{"transport", faultTransportError, ok, &logLine{Class: classTransport}},
		{"status", respondText(403, planted), ok, &logLine{Class: classStatus, Status: 403}},
		{"unreadable", faultGarbage, ok, &logLine{Class: classDecode, Status: 200}},
		{"oversized", faultOversized, ok, &logLine{Class: classTooLarge}},
		{"credential", faultStatus, noCredential, &logLine{Class: classCredential}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := captureLogger()
			cfg := fixtureConfig()
			cfg.Logger = logger
			review := TokenReviewer(&http.Client{Transport: roundTripFunc(tc.fault)}, "https://kube.fixture.test", tc.credential)
			h, err := New(cfg, review, "http://controller.fixture.test", &http.Client{})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, fixtureRequest(http.MethodPost, "/mcp", testTokenA, `{}`))
			if tc.want == nil {
				assert.Equal(t, http.StatusUnauthorized, w.Code)
				assertLines(t, buf)
				return
			}
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
			tc.want.Func, tc.want.Op = "authenticate", "token_review"
			assertLines(t, buf, *tc.want)
		})
	}
}

// A connect is several requests; its line names what failed, not what followed.
func TestConnectFailureNamesTheRequestThatFailed(t *testing.T) {
	t.Parallel()
	initialized := func(r *http.Request) (*http.Response, error) {
		res, err := rpcFault("result", map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"serverInfo": map[string]any{"name": "stub", "version": "1"},
		})(r)
		if err == nil {
			res.Header.Set("Mcp-Session-Id", "s-1")
		}
		return res, err
	}
	for _, tc := range []struct {
		name    string
		replies map[string]fault
		want    logLine
		deletes int32
	}{
		{
			"the closing DELETE is not the failure",
			map[string]fault{
				"server/discover":           rpcFault("error", map[string]any{"code": -32601, "message": planted}),
				"initialize":                initialized,
				"notifications/initialized": faultStatus,
				http.MethodDelete:           respondText(http.StatusMethodNotAllowed, planted),
			},
			logLine{Func: "connectMCP", Op: "initialize", Class: classStatus, Status: 500},
			1,
		},
		{
			"an earlier request's status is not the failure",
			map[string]fault{
				"server/discover": respondText(http.StatusNotFound, planted),
				"initialize":      rpcFault("error", map[string]any{"code": -32603, "message": planted}),
			},
			logLine{Func: "connectMCP", Op: "initialize", Class: classRPCError},
			0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var deletes atomic.Int32
			f, buf := loggingFilter(t, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				name := r.Method
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				} else {
					var body []byte
					if r.Body != nil {
						body, _ = io.ReadAll(r.Body)
					}
					var req rpcRequest
					_ = json.Unmarshal(body, &req)
					name, r.Body = req.Method, io.NopCloser(bytes.NewReader(body))
				}
				reply, ok := tc.replies[name]
				if !ok {
					return nil, errors.New("unexpected request " + name)
				}
				return reply(r)
			})})
			_, err := f.connectMCP(callerContext(t.Context(), t))
			require.Error(t, err)
			assert.Equal(t, tc.deletes, deletes.Load())
			assertLines(t, buf, tc.want)
		})
	}
}

// The ownership check reads any controller error as "Task not found"; only a failure of the controller is logged.
func TestOwnershipControllerErrorsAreLogged(t *testing.T) {
	t.Parallel()
	send := `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m-1","role":"ROLE_USER",` +
		`%s,"parts":[{"text":"` + planted + `"}]}}}`
	for _, call := range []struct{ method, ref string }{
		{"ListTasks", `"contextId":"session-a"`},
		{"GetTask", `"taskId":"task-a"`},
	} {
		for _, tc := range []struct {
			code   int
			logged bool
		}{{-32603, true}, {-31401, true}, {-32004, true}, {-32001, false}, {-31403, false}, {-32600, false}, {-32602, false}} {
			t.Run(fmt.Sprintf("%s %d", call.method, tc.code), func(t *testing.T) {
				t.Parallel()
				reply := rpcFault("error", map[string]any{"code": tc.code, "message": planted})
				f, buf := loggingFilter(t, faultClient(newAsyncTestController(t), call.method, reply))
				w := request(t, f, http.MethodPost, testRoute, testTokenA, fmt.Sprintf(send, call.ref))
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Contains(t, w.Body.String(), `"code":-32001,"message":"Task not found"`, "what the caller sees does not change")
				if !tc.logged {
					assertLines(t, buf)
					return
				}
				assertLines(t, buf, logLine{Func: "ownershipCall", Op: call.method, Class: classRPCError})
			})
		}
	}
	for _, code := range []int{-32603, -32001} {
		t.Run(fmt.Sprintf("async invoke_agent %d", code), func(t *testing.T) {
			t.Parallel()
			reply := rpcFault("error", map[string]any{"code": code, "message": planted})
			ctrl := newAsyncTestController(t)
			f, buf := loggingFilter(t, faultClient(ctrl, "ListTasks", reply))
			ctx := callerContext(t.Context(), t)
			_, prepared, err := f.prepareInvoke(ctx, nil, prepareInvokeInput{SessionID: "session-a", Message: planted})
			require.NoError(t, err)
			require.NotNil(t, prepared)
			res, _, err := f.invokeAgent(ctx, nil, invokeInput{
				SessionID: "session-a", Message: planted, MessageID: prepared.MessageID, ReturnImmediately: true,
			})
			require.NoError(t, err)
			assert.Equal(t, "not_found", res.Meta[kagentErrorCode])
			assert.Zero(t, ctrl.sendCount.Load())
			if code == -32001 {
				assertLines(t, buf)
				return
			}
			assertLines(t, buf, logLine{Func: "ownershipCall", Op: "ListTasks", Class: classRPCError})
		})
	}
}

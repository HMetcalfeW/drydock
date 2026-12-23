package orchestration

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const taskNotFoundReply = `{"jsonrpc":"2.0","id":"call-1","error":{"code":-32001,"message":"Task not found"}}`

// ownershipController answers like a controller that scopes tasks to the bearer. tamper replaces the
// reply to one method so a test can make the filter's own lookup fail or lie.
type ownershipController struct {
	mu      sync.Mutex
	tasks   map[string]map[string]taskRef // bearer -> task ID -> task
	tamper  map[string]func(http.ResponseWriter, rpcRequest)
	calls   []string
	callIDs []string
	sent    []string
}

func newOwnershipController() *ownershipController {
	return &ownershipController{
		tasks: map[string]map[string]taskRef{
			testTokenA: {"task-a": {ID: "task-a", ContextID: "context-a"}, "task-a2": {ID: "task-a2", ContextID: "context-a"}},
			testTokenB: {"task-b": {ID: "task-b", ContextID: "context-b"}},
		},
		tamper: map[string]func(http.ResponseWriter, rpcRequest){},
	}
}

func (c *ownershipController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var call rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call.Method)
	c.callIDs = append(c.callIDs, string(call.ID))
	if tamper := c.tamper[call.Method]; tamper != nil {
		tamper(w, call)
		return
	}
	switch call.Method {
	case "GetTask":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(call.Params, &p)
		task, ok := c.tasks[bearer][p.ID]
		if !ok {
			writeRPCError(w, call.ID, -32001, "task not found")
			return
		}
		writeResult(w, call.ID, task)
	case "ListTasks":
		var p struct {
			ContextID string `json:"contextId"`
		}
		_ = json.Unmarshal(call.Params, &p)
		var found []taskRef
		for _, task := range c.tasks[bearer] {
			if task.ContextID == p.ContextID {
				found = append(found, task)
			}
		}
		if len(found) == 0 {
			writeResult(w, call.ID, map[string]any{"tasks": []taskRef{}})
			return
		}
		writeResult(w, call.ID, map[string]any{"tasks": found[:1]})
	case "SendMessage":
		c.sent = append(c.sent, bearer)
		writeResult(w, call.ID, map[string]any{"task": taskRef{ID: "new", ContextID: "new"}})
	default:
		http.Error(w, "unexpected method", http.StatusNotImplemented)
	}
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func sendBody(ids string) string {
	return `{"jsonrpc":"2.0","id":"call-1","method":"SendMessage","params":{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"continue"}]` + ids + `}}}`
}

func TestSendMessageOwnership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		token   string
		ids     string
		forward bool
		checks  []string
	}{
		{"new work needs no proof", testTokenA, ``, true, nil},
		{"owner continues its task", testTokenA, `,"taskId":"task-a"`, true, []string{"GetTask"}},
		{"owner continues its task in its context", testTokenA, `,"taskId":"task-a","contextId":"context-a"`, true, []string{"GetTask"}},
		{"owner continues in its context", testTokenA, `,"contextId":"context-a"`, true, []string{"ListTasks", "GetTask"}},
		{"foreign task", testTokenB, `,"taskId":"task-a"`, false, []string{"GetTask"}},
		{"foreign context", testTokenB, `,"contextId":"context-a"`, false, []string{"ListTasks"}},
		{"foreign task with the foreign context", testTokenB, `,"taskId":"task-a","contextId":"context-a"`, false, []string{"GetTask"}},
		{"own task with a foreign context", testTokenB, `,"taskId":"task-b","contextId":"context-a"`, false, []string{"GetTask"}},
		{"own task with a context it does not belong to", testTokenA, `,"taskId":"task-a","contextId":"context-b"`, false, []string{"GetTask"}},
		{"foreign task with its own context", testTokenB, `,"taskId":"task-a","contextId":"context-b"`, false, []string{"GetTask"}},
		{"unknown task", testTokenA, `,"taskId":"missing"`, false, []string{"GetTask"}},
		{"context with no task", testTokenA, `,"contextId":"fresh-context"`, false, []string{"ListTasks"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newOwnershipController()
			h := fixtureFilter(t, fixtureReview, controller.ServeHTTP)
			w := request(t, h, http.MethodPost, testRoute, tc.token, sendBody(tc.ids))
			require.Equal(t, http.StatusOK, w.Code)
			if tc.forward {
				assert.Equal(t, []string{tc.token}, controller.sent)
				assert.Contains(t, w.Body.String(), `"result"`)
			} else {
				assert.Empty(t, controller.sent, "a refused message must not reach the controller")
				assert.JSONEq(t, taskNotFoundReply, w.Body.String())
			}
			assert.Equal(t, append(append([]string{}, tc.checks...), sentMethods(tc.forward)...), controller.calls)
		})
	}
}

func sentMethods(forward bool) []string {
	if forward {
		return []string{"SendMessage"}
	}
	return nil
}

// A task that does not exist and a task someone else owns draw the same reply, byte for byte.
func TestSendMessageDenialDoesNotDiscloseExistence(t *testing.T) {
	h := fixtureFilter(t, fixtureReview, newOwnershipController().ServeHTTP)
	foreign := request(t, h, http.MethodPost, testRoute, testTokenB, sendBody(`,"taskId":"task-a"`))
	missing := request(t, h, http.MethodPost, testRoute, testTokenB, sendBody(`,"taskId":"nobody-has-this"`))
	assert.Equal(t, foreign.Body.String(), missing.Body.String())
	foreignContext := request(t, h, http.MethodPost, testRoute, testTokenB, sendBody(`,"contextId":"context-a"`))
	missingContext := request(t, h, http.MethodPost, testRoute, testTokenB, sendBody(`,"contextId":"nobody-has-this"`))
	assert.Equal(t, foreignContext.Body.String(), missingContext.Body.String())
	assert.Equal(t, foreign.Body.String(), foreignContext.Body.String())
}

func TestSendMessageRejectsMalformedIDsBeforeAnyLookup(t *testing.T) {
	for _, tc := range []struct{ name, ids string }{
		{"task path traversal", `,"taskId":"../task-a"`},
		{"task with a space", `,"taskId":"task a"`},
		{"task too long", `,"taskId":"` + strings.Repeat("a", 129) + `"`},
		{"context with a slash", `,"contextId":"context/a"`},
		{"context too long", `,"contextId":"` + strings.Repeat("a", 129) + `"`},
		{"context with a newline", `,"contextId":"context\na"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newOwnershipController()
			h := fixtureFilter(t, fixtureReview, controller.ServeHTTP)
			w := request(t, h, http.MethodPost, testRoute, testTokenA, sendBody(tc.ids))
			assert.Contains(t, w.Body.String(), `"code":-32602`)
			assert.Empty(t, controller.calls)
		})
	}
}

func TestSendMessageFailsClosedWhenTheOwnershipCheckFails(t *testing.T) {
	reply := func(code int, body string) func(http.ResponseWriter, rpcRequest) {
		return func(w http.ResponseWriter, _ rpcRequest) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	}
	replyWithID := func(code int, bodyFn func(id string) string) func(http.ResponseWriter, rpcRequest) {
		return func(w http.ResponseWriter, call rpcRequest) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(bodyFn(string(call.ID))))
		}
	}
	for _, tc := range []struct {
		name      string
		ids       string
		method    string
		tamper    func(http.ResponseWriter, rpcRequest)
		getTamper func(http.ResponseWriter, rpcRequest)
		wantCalls []string
		status    int
		denial    bool
	}{
		{"task check returns 500", `,"taskId":"task-a"`, "GetTask", reply(http.StatusInternalServerError, ``), nil, nil, http.StatusOK, true},
		{"task check returns 403", `,"taskId":"task-a"`, "GetTask", reply(http.StatusForbidden, ``), nil, nil, http.StatusOK, true},
		{"task check returns a redirect", `,"taskId":"task-a"`, "GetTask", reply(http.StatusTemporaryRedirect, ``), nil, nil, http.StatusOK, true},
		{"task check returns invalid JSON", `,"taskId":"task-a"`, "GetTask", reply(http.StatusOK, `{`), nil, nil, http.StatusBadGateway, false},
		{"task check returns no result", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string { return `{"jsonrpc":"2.0","id":` + id + `}` }), nil, nil, http.StatusOK, true},
		{"task check returns a null result", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string { return `{"jsonrpc":"2.0","id":` + id + `,"result":null}` }), nil, nil, http.StatusOK, true},
		{"task check returns an error and a result", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":"no"},"result":{"id":"task-a","contextId":"context-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns another task", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"task-b","contextId":"context-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns no context", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"task-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns a non-object result", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":"task-a"}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns mismatched id", `,"taskId":"task-a"`, "GetTask",
			reply(http.StatusOK, `{"jsonrpc":"2.0","id":"wrong","result":{"id":"task-a","contextId":"context-a"}}`), nil, nil, http.StatusOK, true},
		{"task check returns wrong jsonrpc version", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"1.0","id":` + id + `,"result":{"id":"task-a","contextId":"context-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns duplicate id key", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":"wrong","id":` + id + `,"result":{"id":"task-a","contextId":"context-a"}}`
			}), nil, nil, http.StatusBadGateway, false},
		{"task check returns malformed error", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":"bad"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns unknown envelope key", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"extra":true,"result":{"id":"task-a","contextId":"context-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns case-alias contextId", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"task-a","ContextId":"context-a"}}`
			}), nil, nil, http.StatusOK, true},
		{"task check returns duplicate id in payload", `,"taskId":"task-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"task-b","id":"task-a","contextId":"context-a"}}`
			}), nil, nil, http.StatusBadGateway, false},
		{"context listing returns 500", `,"contextId":"context-a"`, "ListTasks", reply(http.StatusInternalServerError, ``), nil, nil, http.StatusOK, true},
		{"context listing returns mismatched id", `,"contextId":"context-a"`, "ListTasks",
			reply(http.StatusOK, `{"jsonrpc":"2.0","id":"wrong","result":{"tasks":[{"id":"task-a","contextId":"context-a"}]}}`), nil, nil, http.StatusOK, true},
		{"context listing returns wrong jsonrpc version", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"1.0","id":` + id + `,"result":{"tasks":[{"id":"task-a","contextId":"context-a"}]}}`
			}), nil, nil, http.StatusOK, true},
		{"context listing returns a task of another context", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tasks":[{"id":"task-b","contextId":"context-b"}]}}`
			}), nil, nil, http.StatusOK, true},
		{"context listing returns no tasks array", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{}}`
			}), nil, nil, http.StatusOK, true},
		{"context listing returns case-alias tasks key", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"Tasks":[{"id":"task-a","contextId":"context-a"}]}}`
			}), nil, nil, http.StatusOK, true},
		{"context listing returns case-aliased task ID", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tasks":[{"ID":"task-a","contextId":"context-a"}]}}`
			}),
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"ID":"task-a","contextId":"context-a"}}`
			}),
			[]string{"ListTasks"}, http.StatusOK, true},
		{"context listing returns omitted task ID", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tasks":[{"contextId":"context-a"}]}}`
			}),
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"contextId":"context-a"}}`
			}),
			[]string{"ListTasks"}, http.StatusOK, true},
		{"context listing returns empty task ID", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tasks":[{"id":"","contextId":"context-a"}]}}`
			}),
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"","contextId":"context-a"}}`
			}),
			[]string{"ListTasks"}, http.StatusOK, true},
		{"context listing returns invalid task ID", `,"contextId":"context-a"`, "ListTasks",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"tasks":[{"id":"../task-a","contextId":"context-a"}]}}`
			}),
			nil, []string{"ListTasks"}, http.StatusOK, true},
		{"context listing nominates a task the read then refuses", `,"contextId":"context-a"`, "GetTask", reply(http.StatusInternalServerError, ``), nil, nil, http.StatusOK, true},
		{"context listing nominates a task of another context", `,"contextId":"context-a"`, "GetTask",
			replyWithID(http.StatusOK, func(id string) string {
				return `{"jsonrpc":"2.0","id":` + id + `,"result":{"id":"task-a","contextId":"context-b"}}`
			}), nil, nil, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := newOwnershipController()
			controller.tamper[tc.method] = tc.tamper
			if tc.getTamper != nil {
				controller.tamper["GetTask"] = tc.getTamper
			}
			h := fixtureFilter(t, fixtureReview, controller.ServeHTTP)
			w := request(t, h, http.MethodPost, testRoute, testTokenA, sendBody(tc.ids))
			assert.Equal(t, tc.status, w.Code)
			if tc.denial {
				assert.JSONEq(t, taskNotFoundReply, w.Body.String())
			} else {
				assert.Equal(t, "Bad Gateway\n", w.Body.String())
			}
			if tc.wantCalls != nil {
				assert.Equal(t, tc.wantCalls, controller.calls)
			}
			assert.Empty(t, controller.sent, "an unproven continuation must not reach the controller")
		})
	}
}

func TestReadTaskRejectsInvalidIDBeforeControllerCall(t *testing.T) {
	controller := newOwnershipController()
	h, ok := fixtureFilter(t, fixtureReview, controller.ServeHTTP).(*filter)
	require.True(t, ok)
	for _, id := range []string{"", "../task-a", "task a"} {
		ref, owned, err := h.readTask(t.Context(), testTokenA, "review", id)
		require.NoError(t, err)
		assert.False(t, owned)
		assert.Equal(t, taskRef{}, ref)
	}
	assert.Empty(t, controller.calls)
}

func TestSendMessageOwnershipUsesUniqueControllerIDsAndAllowsExtraTaskFields(t *testing.T) {
	controller := newOwnershipController()
	controller.tamper["ListTasks"] = func(w http.ResponseWriter, call rpcRequest) {
		writeResult(w, call.ID, map[string]any{
			"tasks":     []map[string]any{{"id": "task-a", "contextId": "context-a", "status": map[string]string{"state": "TASK_STATE_WORKING"}}},
			"totalSize": 1,
		})
	}
	controller.tamper["GetTask"] = func(w http.ResponseWriter, call rpcRequest) {
		writeResult(w, call.ID, map[string]any{
			"id":        "task-a",
			"contextId": "context-a",
			"status":    map[string]string{"state": "TASK_STATE_WORKING"},
			"history":   []any{},
			"artifacts": []any{},
		})
	}
	h := fixtureFilter(t, fixtureReview, controller.ServeHTTP)
	w := request(t, h, http.MethodPost, testRoute, testTokenA, sendBody(`,"contextId":"context-a"`))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []string{testTokenA}, controller.sent)
	assert.Equal(t, []string{"ListTasks", "GetTask", "SendMessage"}, controller.calls)
	require.Len(t, controller.callIDs, 3)
	seen := map[string]bool{}
	for _, raw := range controller.callIDs {
		var id string
		require.NoError(t, json.Unmarshal([]byte(raw), &id))
		assert.True(t, strings.HasPrefix(id, "drydock-rpc-"), "id=%q", id)
		assert.NotEqual(t, "call-1", id)
		assert.False(t, seen[id], "duplicate controller ID %q", id)
		seen[id] = true
	}
	var got struct {
		ID json.RawMessage `json:"id"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, `"call-1"`, string(got.ID))
}

func TestSendMessageFailsClosedWhenTheControllerIsUnreachable(t *testing.T) {
	for _, ids := range []string{`,"taskId":"task-a"`, `,"contextId":"context-a"`} {
		t.Run(ids, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("connection refused")
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, fixtureRequest(http.MethodPost, testRoute, testTokenA, sendBody(ids)))
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.Equal(t, 1, calls, "only the ownership lookup may be attempted")
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

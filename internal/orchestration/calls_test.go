package orchestration

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	callsRefused = "drydock is serving its limit of 4 calls at once (orchestration.maxCalls). This call was not started: " +
		"nothing was created, sent to an agent or billed. Send the same call again, with the same message_id if it has one.\n"
	getTaskCall     = `{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"task-a"}}`
	sendMessageCall = `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m-1","role":"ROLE_USER","parts":[{"text":"x"}]},"configuration":{"returnImmediately":true}}}`
)

// callsEnv is a filter that serves as few calls at once as an operator may set, with every outbound call
// counted. The controller holds each call until release says how it ends; a nil fault is a normal answer, and a
// closed release answers every call.
type callsEnv struct {
	t *testing.T
	h *filter

	reviews, controller, kube, github, decisions atomic.Int32

	arrived chan struct{}
	release chan fault
	done    chan *httptest.ResponseRecorder
}

func newCallsEnv(t *testing.T, review ReviewFunc) *callsEnv {
	t.Helper()
	e := &callsEnv{
		t: t, arrived: make(chan struct{}, 256), release: make(chan fault, 1),
		done: make(chan *httptest.ResponseRecorder, 256),
	}
	counted := func(n *atomic.Int32) fault {
		return func(r *http.Request) (*http.Response, error) {
			n.Add(1)
			return respondText(http.StatusInternalServerError, "")(r)
		}
	}
	base := newAsyncTestController(t)
	held := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		e.controller.Add(1)
		if !keeps(r) {
			return recordingTransport{base}.RoundTrip(r)
		}
		e.arrived <- struct{}{}
		select {
		case f := <-e.release:
			if f != nil {
				return f(r)
			}
			return recordingTransport{base}.RoundTrip(r)
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	cfg := fixtureConfig()
	cfg.Limits.MaxCalls = minMaxCalls
	cfg.DecisionsModel, cfg.DecisionsURL = testDecisionsModel, testDecisionsURL
	cfg.Definitions = map[string]Definition{
		"review": {Model: "claude-opus-5-6", Provider: "mock"},
		"sample": {Model: "claude-sonnet-5-5", Provider: "mock"},
	}
	cfg.WorkspaceAgents = []string{"review", "sample"}
	cfg.Runs = kubeAPI(t, counted(&e.kube), nil)
	cfg.Logger = slog.New(slog.DiscardHandler)
	h, err := New(cfg, func(ctx context.Context, token, audience string) (Identity, error) {
		e.reviews.Add(1)
		return review(ctx, token, audience)
	}, "http://controller.fixture.test", &http.Client{Transport: held})
	require.NoError(t, err)
	e.h = h.(*filter)
	e.h.decisions.client = &http.Client{Transport: roundTripFunc(counted(&e.decisions))}
	e.h.runs.commits = newCommitCheckerAt("https://github.fixture.test", "https://api.fixture.test",
		"https://raw.fixture.test", roundTripFunc(counted(&e.github)))
	return e
}

// heldCall is a call that stays in the filter until the controller answers it.
type heldCall struct{ path, body string }

var (
	heldA2A = heldCall{testRoute, getTaskCall}
	heldMCP = heldCall{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_task",` +
		`"arguments":{"session_id":"session-a","task_id":"task-a"}}}`}
)

// keeps reports whether the controller holds this request: any A2A one, and of an MCP call the tool it asked
// for, not the requests that set up its session.
func keeps(r *http.Request) bool {
	if r.URL.Path != "/mcp" {
		return true
	}
	if r.GetBody == nil {
		return false
	}
	body, err := r.GetBody()
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(body)
	return err == nil && strings.Contains(string(raw), `"name":"get_task"`)
}

// hold starts a call and returns once the controller has it, so it holds a slot. t.Context ends what is still
// held when the test does.
func (e *callsEnv) hold(ctx context.Context, call heldCall) {
	e.t.Helper()
	go func() {
		w := httptest.NewRecorder()
		r := fixtureRequest(http.MethodPost, call.path, testTokenA, call.body).WithContext(ctx)
		r.Header.Set("Accept", "application/json, text/event-stream")
		e.h.ServeHTTP(w, r)
		e.done <- w
	}()
	select {
	case <-e.arrived:
	case w := <-e.done:
		require.FailNowf(e.t, "the call was not served", "%d %s", w.Code, w.Body.String())
	}
}

// fill takes every slot, mcpCalls of them with MCP tool calls and the rest with A2A calls.
func (e *callsEnv) fill(mcpCalls int) {
	e.t.Helper()
	for i := range minMaxCalls {
		call := heldA2A
		if i < mcpCalls {
			call = heldMCP
		}
		e.hold(e.t.Context(), call)
	}
}

func (e *callsEnv) send(path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := fixtureRequest(http.MethodPost, path, testTokenA, body).WithContext(bounded(e.t))
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

// bounded ends a request that a broken cap would leave waiting on the held controller.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// counts are the calls made to everything behind the filter.
func (e *callsEnv) counts() [4]int32 {
	return [4]int32{e.controller.Load(), e.kube.Load(), e.github.Load(), e.decisions.Load()}
}

func assertRefused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, callsRefused, w.Body.String())
	assert.Equal(t, "text/plain; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Empty(t, w.Header().Values("Retry-After"))
}

func TestCallsAtOnce(t *testing.T) {
	t.Parallel()
	toolCall := func(tool, arguments string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + arguments + `}}`
	}
	workspace := `"workspace":{"url":"` + testRepoURL + `","commit":"` + testRepoCommit + `"}`
	for _, tc := range []struct {
		name, path, body string
		// reaches is what the same call reaches once there is a slot, which shows that the count can move.
		reaches func(*callsEnv) *atomic.Int32
	}{
		{
			"MCP tools/call that asks the decision model", "/mcp",
			toolCall("prepare_invoke", `{"message":"x",`+workspace+`}`),
			func(e *callsEnv) *atomic.Int32 { return &e.decisions },
		},
		{
			"MCP tools/call with a repository", "/mcp",
			toolCall("prepare_invoke", `{"agent":{"namespace":"kagent","name":"sample"},"message":"x",`+workspace+`}`),
			func(e *callsEnv) *atomic.Int32 { return &e.github },
		},
		{
			"MCP tools/call that reads the run agents", "/mcp",
			toolCall("list_sessions", `{"agent":{"namespace":"kagent","name":"review"}}`),
			func(e *callsEnv) *atomic.Int32 { return &e.kube },
		},
		{"MCP tools/list", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil},
		{"A2A SendMessage", testRoute, sendMessageCall, func(e *callsEnv) *atomic.Int32 { return &e.controller }},
		{"A2A GetTask", testRoute, getTaskCall, func(e *callsEnv) *atomic.Int32 { return &e.controller }},
	} {
		for _, pool := range []struct {
			name string
			mcp  int
		}{
			{"held by A2A calls", 0},
			{"held by MCP tool calls", minMaxCalls},
			{"held by both", minMaxCalls / 2},
		} {
			t.Run(tc.name+", "+pool.name, func(t *testing.T) {
				t.Parallel()
				e := newCallsEnv(t, fixtureReview)
				e.fill(pool.mcp)
				counts, reviews := e.counts(), e.reviews.Load()
				assertRefused(t, e.send(tc.path, tc.body))
				assert.Equal(t, counts, e.counts(), "controller, Agent API, GitHub, decision model")
				assert.Equal(t, reviews+1, e.reviews.Load())

				close(e.release)
				for range minMaxCalls {
					w := <-e.done
					assert.Equal(t, http.StatusOK, w.Code)
					assert.NotContains(t, w.Body.String(), `"isError":true`)
				}
				var reached int32
				if tc.reaches != nil {
					reached = tc.reaches(e).Load()
				}
				// One more than the pool holds, so each call gave its slot back.
				for range minMaxCalls + 1 {
					assert.NotEqual(t, http.StatusTooManyRequests, e.send(tc.path, tc.body).Code)
				}
				if tc.reaches != nil {
					assert.Greater(t, tc.reaches(e).Load(), reached)
				}
			})
		}
	}
}

func TestCallsAtOnceSlotIsReleased(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// outcome is the controller's answer to one held call; nil with expire is that call's deadline.
		outcome fault
		expire  bool
		status  int
	}{
		{name: "answered", status: http.StatusOK},
		{name: "upstream timeout", outcome: failWith(timeoutError{}), status: http.StatusBadGateway},
		{name: "upstream transport failure", outcome: faultTransportError, status: http.StatusBadGateway},
		{name: "upstream status", outcome: faultStatus, status: http.StatusBadGateway},
		{name: "the call's deadline", expire: true, status: http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newCallsEnv(t, fixtureReview)
			ctx, expire := newLateDeadlineContext(t)
			e.hold(ctx, heldA2A)
			for range minMaxCalls - 1 {
				e.hold(t.Context(), heldA2A)
			}
			assertRefused(t, e.send(testRoute, getTaskCall))
			if tc.expire {
				expire()
			} else {
				e.release <- tc.outcome
			}
			assert.Equal(t, tc.status, (<-e.done).Code)
			e.hold(t.Context(), heldA2A)
			assertRefused(t, e.send(testRoute, getTaskCall))
		})
	}
	t.Run("a panic in the handler", func(t *testing.T) {
		t.Parallel()
		e := newCallsEnv(t, fixtureReview)
		for range minMaxCalls + 1 {
			e.release <- func(*http.Request) (*http.Response, error) { panic("fixture") }
			require.PanicsWithValue(t, "fixture", func() { e.send(testRoute, getTaskCall) })
		}
		e.release <- nil
		assert.Equal(t, http.StatusOK, e.send(testRoute, getTaskCall).Code)
	})
}

// countingReader yields size bytes and counts those that were read.
type countingReader struct{ size, read int }

func (c *countingReader) Read(p []byte) (int, error) {
	n := min(len(p), c.size-c.read)
	if n == 0 {
		return 0, io.EOF
	}
	for i := range p[:n] {
		p[i] = ' '
	}
	c.read += n
	return n, nil
}

func TestCallsAtOnceFullPool(t *testing.T) {
	t.Parallel()
	t.Run("what takes no slot is never refused", func(t *testing.T) {
		t.Parallel()
		e := newCallsEnv(t, fixtureReview)
		e.fill(0)
		assert.Equal(t, http.StatusNoContent, request(t, e.h, http.MethodGet, "/readyz", "", "").Code)
		for _, path := range []string{"/mcp", testRoute} {
			for token, status := range map[string]int{
				"": http.StatusUnauthorized, "expired": http.StatusUnauthorized, "unknown": http.StatusForbidden,
			} {
				assert.Equal(t, status, request(t, e.h, http.MethodPost, path, token, getTaskCall).Code, "%s %q", path, token)
			}
		}
	})
	for _, tc := range []struct {
		name       string
		size, read int
	}{
		{"a refused body is read whole", maxRequestBytes, maxRequestBytes},
		{"a refused body over the bound is not read past it", 4 * maxRequestBytes, maxRequestBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newCallsEnv(t, fixtureReview)
			e.fill(0)
			body := &countingReader{size: tc.size}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, testRoute, body)
			r.Header.Set("Authorization", "Bearer "+testTokenA)
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, r)
			assertRefused(t, w)
			assert.Equal(t, tc.read, body.read)
		})
	}
	t.Run("a caller still writing its body reads the refusal", func(t *testing.T) {
		t.Parallel()
		e := newCallsEnv(t, fixtureReview)
		e.fill(0)
		srv := httptest.NewServer(e.h)
		t.Cleanup(srv.Close)
		body, ctx := strings.Repeat(" ", maxRequestBytes), bounded(t)
		post := func() (string, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+testRoute, strings.NewReader(body))
			if err != nil {
				return "", err
			}
			r.Header.Set("Authorization", "Bearer "+testTokenA)
			resp, err := srv.Client().Do(r)
			if err != nil {
				return "", err
			}
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			return resp.Status + " " + string(got), err
		}
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				got, err := post()
				if err != nil {
					got = err.Error()
				}
				assert.Equal(t, "429 Too Many Requests "+callsRefused, got)
			})
		}
		wg.Wait()
	})
	t.Run("a call that waits for its TokenReview takes no slot", func(t *testing.T) {
		t.Parallel()
		const waiting = 100
		entered, answer := make(chan struct{}, waiting), make(chan struct{})
		e := newCallsEnv(t, func(ctx context.Context, token, audience string) (Identity, error) {
			if token == "slow" {
				entered <- struct{}{}
				<-answer
				token = testTokenA
			}
			return fixtureReview(ctx, token, audience)
		})
		var wg sync.WaitGroup
		codes, ctx := make(chan int, waiting), bounded(t)
		for range waiting {
			wg.Go(func() {
				w := httptest.NewRecorder()
				e.h.ServeHTTP(w, fixtureRequest(http.MethodPost, testRoute, "slow", getTaskCall).WithContext(ctx))
				codes <- w.Code
			})
		}
		for range waiting {
			<-entered
		}
		e.fill(0)
		close(answer)
		wg.Wait()
		for range waiting {
			assert.Equal(t, http.StatusTooManyRequests, <-codes)
		}
	})
}

// A receipt holds nothing of the process that made it, so another replica accepts it.
func TestTwoFilters(t *testing.T) {
	t.Parallel()
	ctrl := newAsyncTestController(t)
	replica := func() *mcp.ClientSession {
		h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", contextAwareClient(ctrl))
		require.NoError(t, err)
		return connectFixture(t, h, testTokenA)
	}
	first, second := replica(), replica()
	agent := map[string]any{"namespace": agentNamespace, "name": "review"}
	prepared, err := first.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare_invoke", Arguments: map[string]any{
		"agent": agent, "message": "scan",
	}})
	require.NoError(t, err)
	require.False(t, prepared.IsError, "%v", prepared.Content)
	receipt := decodeStructured[prepareInvokeOutput](t, prepared)
	for _, tc := range []struct {
		name, message string
		accepted      bool
	}{
		{"another message is refused", "other", false},
		{"the prepared message is sent", "scan", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := ctrl.sendCount.Load()
			result, err := second.CallTool(t.Context(), &mcp.CallToolParams{Name: "invoke_agent", Arguments: map[string]any{
				"agent": agent, "message": tc.message, "message_id": receipt.MessageID, "return_immediately": true,
			}})
			require.NoError(t, err)
			assert.Equal(t, !tc.accepted, result.IsError, "%v", result.Content)
			assert.Equal(t, tc.accepted, ctrl.sendCount.Load() > sent)
		})
	}
}

// Two replicas sweep the same Agents at once. Both list before either deletes, so the slower delete of each
// Agent finds it gone.
func TestTwoSweepers(t *testing.T) {
	t.Parallel()
	rules := Limits{}.sweepRules()
	stuck, old := sweepAgent(1, rules.grace, false), sweepAgent(2, rules.maxAge, true)
	fresh, ready := sweepAgent(3, 0, false), sweepAgent(4, 0, true)
	cluster := newSweepCluster(stuck, old, fresh, ready)
	var listed sync.WaitGroup
	listed.Add(2)
	api, rec := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
		cluster.handle(w, r)
		if r.Method == http.MethodGet {
			listed.Done()
			listed.Wait()
		}
	})
	logs := &syncBuffer{}
	var passes sync.WaitGroup
	for range 2 {
		s := NewSweeper(api, Limits{}, slog.New(slog.NewJSONHandler(logs, nil)))
		s.now = func() time.Time { return sweepNow }
		passes.Go(func() { s.pass(t.Context()) })
	}
	passes.Wait()

	var deleted []string
	for _, r := range rec.all() {
		if r.Method == http.MethodDelete {
			deleted = append(deleted, r.Path[strings.LastIndex(r.Path, "/")+1:])
		}
	}
	assert.ElementsMatch(t, []string{stuck.Name, stuck.Name, old.Name, old.Name}, deleted, "both tried, and only the planned")
	assert.False(t, cluster.has(stuck.Name))
	assert.False(t, cluster.has(old.Name))
	assert.Equal(t, 2, cluster.count())
	assert.NotContains(t, logs.String(), `"level":"ERROR"`)
}

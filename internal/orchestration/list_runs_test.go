package orchestration

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSession is a session in the controller of listRunsEnv; turns is what get_session returns for it.
type fakeSession struct {
	owner, id, agent, created, updated string
	turns                              []map[string]any
}

// listRunsEnv is a wsEnv whose controller lists the caller's own sessions of every agent ordered by ID, as
// list_sessions without an agent does, pageSize at a time, and reads each with its turns.
type listRunsEnv struct {
	*wsEnv
	mu       sync.Mutex
	sessions []fakeSession
	pageSize int
	lists    []map[string]any
	gets     []map[string]any
	// onList and onGet, when set and true, replace the reply.
	onList func(w http.ResponseWriter, r *http.Request, req rpcRequest, page int) bool
	onGet  func(w http.ResponseWriter, r *http.Request, req rpcRequest, id string) bool
}

func newListRunsEnv(t *testing.T, mutate ...func(*Config)) *listRunsEnv {
	t.Helper()
	e := &listRunsEnv{wsEnv: newWSEnv(t, mutate...), pageSize: 100}
	e.ctrl.reads.onListSessions = e.serveList
	e.ctrl.reads.onGetSession = e.serveGet
	return e
}

func (e *listRunsEnv) own(token string) []fakeSession {
	var out []fakeSession
	for _, s := range e.sessions {
		if s.owner == token {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b fakeSession) int { return strings.Compare(a.id, b.id) })
	return out
}

func (e *listRunsEnv) serveList(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, raw json.RawMessage) bool {
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		e.t.Errorf("list_sessions arguments: %v", err)
		return false
	}
	e.mu.Lock()
	e.lists = append(e.lists, args)
	page, onList, own, size := len(e.lists), e.onList, e.own(token), e.pageSize
	e.mu.Unlock()
	if onList != nil && onList(w, r, req, page) {
		return true
	}
	pageToken, _ := args["page_token"].(string)
	offset, _ := strconv.Atoi(pageToken)
	end := min(offset+size, len(own))
	rows := []map[string]any{}
	for _, s := range own[min(offset, len(own)):end] {
		rows = append(rows, map[string]any{
			"id": s.id, "agent": s.agent, "state": ready, "created_at": s.created, "updated_at": s.updated,
			"name": planted, "title": planted, "failure": map[string]string{"message": planted},
		})
	}
	structured := map[string]any{"sessions": rows}
	if end < len(own) {
		structured["next_page_token"] = strconv.Itoa(end)
	}
	writeResult(w, req.ID, map[string]any{
		"content": []any{map[string]string{"type": "text", "text": planted}}, "structuredContent": structured,
	})
	return true
}

func (e *listRunsEnv) serveGet(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, raw json.RawMessage) bool {
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		e.t.Errorf("get_session arguments: %v", err)
		return false
	}
	id, _ := args["session_id"].(string)
	e.mu.Lock()
	e.gets = append(e.gets, args)
	onGet, own := e.onGet, e.own(token)
	e.mu.Unlock()
	if onGet != nil && onGet(w, r, req, id) {
		return true
	}
	i := slices.IndexFunc(own, func(s fakeSession) bool { return s.id == id })
	if i < 0 {
		writeToolError(w, req.ID, "not_found")
		return true
	}
	writeSessionRead(w, req.ID, own[i].id, own[i].agent, own[i].turns)
	return true
}

func writeToolError(w http.ResponseWriter, id json.RawMessage, code string) {
	writeResult(w, id, map[string]any{
		"content": []any{map[string]string{"type": "text", "text": planted}}, "isError": true,
		"_meta": map[string]any{kagentErrorCode: code},
	})
}

func writeSessionRead(w http.ResponseWriter, id json.RawMessage, session, agent string, turns []map[string]any) {
	writeResult(w, id, map[string]any{
		"content": []any{map[string]string{"type": "text", "text": planted}},
		"structuredContent": map[string]any{
			"session": map[string]any{"id": session, "agent": agent, "name": planted, "title": planted},
			"turns":   turns,
		},
	})
}

// turn is a task as get_session returns it, with calls tool calls and text the caller must not be shown.
func turn(task, state string, calls int) map[string]any {
	toolCalls := []map[string]any{}
	for range calls {
		toolCalls = append(toolCalls, map[string]any{"name": planted, "arguments": planted})
	}
	return map[string]any{
		"task_id": task, "state": state, "reply": planted, "tool_calls": toolCalls, "artifacts": 0,
	}
}

// add installs a session with one turn and no tool calls, changed at 10:00 plus minute minutes.
func (e *listRunsEnv) add(token, id, agent string, minute int, state string) {
	at := time.Date(2026, 12, 18, 10, minute, 0, 0, time.UTC).Format(time.RFC3339Nano)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessions = append(e.sessions, fakeSession{
		owner: token, id: id, agent: agent, created: at, updated: at, turns: []map[string]any{turn("task-"+id, state, 0)},
	})
}

// fingerprint is the caller's, as a receipt states it.
func (e *listRunsEnv) fingerprint(token string) string {
	e.t.Helper()
	return e.prepare(e.session(token), nil).PrincipalFingerprint
}

// addAgent installs the Agent the gateway would create for caller A and this template, and returns its name.
func (e *listRunsEnv) addAgent(template, url, commit string, mutate ...func(*clusterAgent)) string {
	e.t.Helper()
	name := runAgentName(e.fingerprint(testTokenA), template, url, commit, false)
	a := &clusterAgent{uid: "uid-" + name, created: e.clock.now(), ready: true, spec: thinSpec(template, url, commit, "", false)}
	for _, m := range mutate {
		m(a)
	}
	e.kube.put(name, a)
	return name
}

func notReady(a *clusterAgent) { a.ready = false }

type runsReply struct {
	res  *mcp.CallToolResult
	list runList
}

// listRuns calls list_runs and counts what it asked of the controller and the API server.
func (e *listRunsEnv) listRuns(token string) runsReply {
	e.t.Helper()
	s := e.session(token)
	e.mu.Lock()
	e.lists, e.gets = nil, nil
	e.mu.Unlock()
	e.ctrl.reads.resetCounters()
	res := e.call(s, "list_runs", map[string]any{})
	out := runsReply{res: res}
	if !res.IsError {
		out.list = decodeStructured[runList](e.t, res)
	}
	return out
}

func (r runsReply) sessions() []string {
	ids := []string{}
	for _, run := range r.list.Runs {
		ids = append(ids, run.SessionID)
	}
	return ids
}

func (r runsReply) preparing() []string {
	names := []string{}
	for _, p := range r.list.Preparing {
		names = append(names, p.RunAgent)
	}
	return names
}

func (e *listRunsEnv) upstream() (lists, gets int, tools []string) {
	e.mu.Lock()
	lists, gets = len(e.lists), len(e.gets)
	e.mu.Unlock()
	e.ctrl.reads.mu.Lock()
	defer e.ctrl.reads.mu.Unlock()
	return lists, gets, slices.Clone(e.ctrl.reads.toolNames)
}

func (e *listRunsEnv) assertReadOnly() {
	e.t.Helper()
	e.assertNothingSentOrWritten()
	e.ctrl.sends.mu.Lock()
	defer e.ctrl.sends.mu.Unlock()
	assert.Empty(e.t, e.ctrl.sends.a2aCalls, "no A2A call")
}

func TestListRuns(t *testing.T) {
	t.Run("ordinary and repository runs are one list, waiting first, then newest", func(t *testing.T) {
		e := newListRunsEnv(t)
		run := e.addAgent("sample.high", testRepoURL, testRepoCommit)
		e.add(testTokenA, "waiting", "kagent/"+run, 1, "TASK_STATE_INPUT_REQUIRED")
		e.add(testTokenA, "older", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "newest", "kagent/review", 3, "TASK_STATE_WORKING")
		e.sessions[1].turns = []map[string]any{turn("task-older", "TASK_STATE_COMPLETED", 2)}
		listsBefore := e.events.count("list")

		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		want := `{"runs":[
			{"agent":{"namespace":"kagent","name":"sample"},"session_id":"waiting","task_id":"task-waiting",
			 "state":"TASK_STATE_INPUT_REQUIRED","tool_calls":0,
			 "created_at":"2026-12-18T10:01:00Z","updated_at":"2026-12-18T10:01:00Z",
			 "workspace":{"url":"` + testRepoURL + `","commit":"` + testRepoCommit + `"},"effort":"high"},
			{"agent":{"namespace":"kagent","name":"review"},"session_id":"newest","task_id":"task-newest",
			 "state":"TASK_STATE_WORKING","tool_calls":0,
			 "created_at":"2026-12-18T10:03:00Z","updated_at":"2026-12-18T10:03:00Z"},
			{"agent":{"namespace":"kagent","name":"sample"},"session_id":"older","task_id":"task-older",
			 "state":"TASK_STATE_COMPLETED","tool_calls":2,
			 "created_at":"2026-12-18T10:02:00Z","updated_at":"2026-12-18T10:02:00Z"}],
			"preparing":[],"truncated":false}`
		assert.JSONEq(t, want, mustJSON(t, got.res.StructuredContent))
		require.Len(t, got.res.Content, 1)
		text, ok := got.res.Content[0].(*mcp.TextContent)
		require.True(t, ok)
		assert.JSONEq(t, want, text.Text)
		assert.NotContains(t, mustJSON(t, got.res), planted, "no reply, title or session name")
		t.Logf("example answer: %s", text.Text)

		lists, gets, tools := e.upstream()
		assert.Equal(t, 1, e.events.count("list")-listsBefore)
		assert.Equal(t, 1, lists)
		assert.Equal(t, 3, gets)
		assert.Len(t, tools, 4, "one call for each page and row, no other")
		assert.Equal(t, map[string]any{"page_size": float64(100), "all_states": true}, e.lists[0])
		assert.Equal(t, map[string]any{"session_id": "newest", "last_turns": float64(1), "max_bytes": float64(4096)}, e.gets[0])
		e.assertReadOnly()
	})

	t.Run("no runs gives empty lists", func(t *testing.T) {
		e := newListRunsEnv(t)
		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		assert.JSONEq(t, `{"runs":[],"preparing":[],"truncated":false}`, mustJSON(t, got.res.StructuredContent))
		e.assertReadOnly()
	})

	t.Run("a filter without per-request Agents lists sessions", func(t *testing.T) {
		e := newListRunsEnv(t, func(c *Config) { c.Runs, c.WorkspaceAgents = nil, nil })
		e.add(testTokenA, "one", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenA)
		assert.Equal(t, []string{"one"}, got.sessions())
		assert.Zero(t, e.events.count("list"))
	})

	t.Run("a swept Agent leaves the generated name and no workspace", func(t *testing.T) {
		e := newListRunsEnv(t)
		name := runAgentName(e.fingerprint(testTokenA), "sample", testRepoURL, testRepoCommit, false)
		e.add(testTokenA, "swept", "kagent/"+name, 1, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenA)
		require.Len(t, got.list.Runs, 1)
		assert.Equal(t, agentRef{agentNamespace, name}, got.list.Runs[0].Agent)
		assert.Nil(t, got.list.Runs[0].Workspace)
		assert.Empty(t, got.list.Runs[0].Effort)
	})

	t.Run("an Agent whose name does not recompute adds no workspace and is not preparing", func(t *testing.T) {
		e := newListRunsEnv(t)
		forged := runNamePrefix + strings.Repeat("0", 20)
		idle := runNamePrefix + strings.Repeat("1", 20)
		for _, name := range []string{forged, idle} {
			e.kube.put(name, &clusterAgent{
				uid: "uid-" + name, created: e.clock.now(), spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false),
			})
		}
		e.add(testTokenA, "one", "kagent/"+forged, 1, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenA)
		require.Len(t, got.list.Runs, 1)
		assert.Equal(t, forged, got.list.Runs[0].Agent.Name)
		assert.Nil(t, got.list.Runs[0].Workspace)
		assert.Empty(t, got.list.Preparing)
	})

	t.Run("sessions of agents that are not admitted are dropped unread", func(t *testing.T) {
		e := newListRunsEnv(t)
		for i, agent := range []string{
			"kagent/not-admitted", "other/sample", "sample", "other/" + runNamePrefix + strings.Repeat("0", 20),
		} {
			e.add(testTokenA, "hidden-"+strconv.Itoa(i), agent, 10+i, "TASK_STATE_COMPLETED")
		}
		e.add(testTokenA, "shown", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenA)
		assert.Equal(t, []string{"shown"}, got.sessions())
		assert.False(t, got.list.Truncated, "a dropped session is not a run left out")
		_, gets, _ := e.upstream()
		assert.Equal(t, 1, gets)
	})

	t.Run("a session with no task and one that expired after the list are dropped", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.add(testTokenA, "empty", "kagent/sample", 3, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "expired", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "kept", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.sessions[0].turns = []map[string]any{}
		e.onGet = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, id string) bool {
			if id != "expired" {
				return false
			}
			writeToolError(w, req.ID, "not_found")
			return true
		}
		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		assert.Equal(t, []string{"kept"}, got.sessions())
	})

	t.Run("a run whose newest turn does not fit the reply is left out and truncates", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			omitted   int
			truncated bool
		}{
			{"the turn was omitted", 1, true},
			{"the session has no turn", 0, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newListRunsEnv(t)
				e.add(testTokenA, "no-turns", "kagent/sample", 2, "TASK_STATE_COMPLETED")
				e.add(testTokenA, "kept", "kagent/sample", 1, "TASK_STATE_COMPLETED")
				e.onGet = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, id string) bool {
					if id != "no-turns" {
						return false
					}
					writeResult(w, req.ID, map[string]any{"content": []any{}, "structuredContent": map[string]any{
						"session":       map[string]any{"id": id, "agent": "kagent/sample"},
						"omitted_turns": tc.omitted, "turns": []any{},
					}})
					return true
				}
				got := e.listRuns(testTokenA)
				require.False(t, got.res.IsError, "%+v", got.res)
				assert.Equal(t, []string{"kept"}, got.sessions())
				assert.Equal(t, tc.truncated, got.list.Truncated)
			})
		}
	})

	t.Run("updated_at, not created_at, chooses and orders the rows", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows int
			want []string
		}{
			{"the order", 0, []string{"changed-last", "made-last"}},
			{"the cut", 1, []string{"changed-last"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newListRunsEnv(t, func(c *Config) { c.Limits.ListRuns = tc.rows })
				e.add(testTokenA, "made-last", "kagent/sample", 5, "TASK_STATE_COMPLETED")
				e.add(testTokenA, "changed-last", "kagent/sample", 9, "TASK_STATE_COMPLETED")
				e.sessions[1].created = "2026-12-18T10:01:00Z"
				got := e.listRuns(testTokenA)
				require.False(t, got.res.IsError, "%+v", got.res)
				assert.Equal(t, tc.want, got.sessions())
				require.NotEmpty(t, got.list.Runs)
				assert.Equal(t, "2026-12-18T10:01:00Z", got.list.Runs[0].CreatedAt)
				assert.Equal(t, "2026-12-18T10:09:00Z", got.list.Runs[0].UpdatedAt)
			})
		}
	})

	t.Run("rows without updated_at sort by created_at, and equal times by session ID", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.add(testTokenA, "b", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "a", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "c", "kagent/sample", 5, "TASK_STATE_COMPLETED")
		e.sessions[2].updated = ""
		assert.Equal(t, []string{"c", "a", "b"}, e.listRuns(testTokenA).sessions())
	})

	t.Run("equal times sort by session ID, whatever order the controller lists them in", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.add(testTokenA, "a", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "b", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.onList = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ int) bool {
			rows := []map[string]any{}
			for _, s := range []fakeSession{e.sessions[1], e.sessions[0]} {
				rows = append(rows, map[string]any{
					"id": s.id, "agent": s.agent, "created_at": s.created, "updated_at": s.updated,
				})
			}
			writeResult(w, req.ID, map[string]any{"content": []any{}, "structuredContent": map[string]any{"sessions": rows}})
			return true
		}
		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		assert.Equal(t, []string{"a", "b"}, got.sessions())
	})

	t.Run("a session that is on two pages is one run", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.pageSize = 1
		e.add(testTokenA, "twice", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "twice", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "z-once", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		assert.Equal(t, []string{"twice", "z-once"}, got.sessions())
		assert.False(t, got.list.Truncated, "a repeated row is not a run left out")
		lists, gets, _ := e.upstream()
		assert.Equal(t, 3, lists)
		assert.Equal(t, 2, gets, "each session is read once")
	})
}

func TestListRunsLimits(t *testing.T) {
	// Three sessions whose order by ID is the reverse of their order by time.
	three := func(t *testing.T, rows, pageSize int) *listRunsEnv {
		t.Helper()
		e := newListRunsEnv(t, func(c *Config) { c.Limits.ListRuns = rows })
		e.pageSize = pageSize
		e.add(testTokenA, "a-oldest", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "b-middle", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "c-newest", "kagent/sample", 3, "TASK_STATE_COMPLETED")
		return e
	}
	for _, tc := range []struct {
		name                    string
		rows, pageSize, pageCap int
		want                    []string
		lists                   int
		truncated               bool
	}{
		{"reads every page before it chooses", 1, 1, 10, []string{"c-newest"}, 3, true},
		{"the default shows all", 0, 1, 10, []string{"c-newest", "b-middle", "a-oldest"}, 3, false},
		{"the row limit cuts the oldest", 2, 100, 10, []string{"c-newest", "b-middle"}, 1, true},
		{"exactly the row limit", 3, 100, 10, []string{"c-newest", "b-middle", "a-oldest"}, 1, false},
		{"the page cap leaves a page unread", 20, 1, 2, []string{"b-middle", "a-oldest"}, 2, true},
		{"exactly the page cap", 20, 1, 3, []string{"c-newest", "b-middle", "a-oldest"}, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := three(t, tc.rows, tc.pageSize)
			e.edge.findMaxSessionPages = tc.pageCap
			got := e.listRuns(testTokenA)
			require.False(t, got.res.IsError, "%+v", got.res)
			assert.Equal(t, tc.want, got.sessions())
			assert.Equal(t, tc.truncated, got.list.Truncated)
			lists, gets, tools := e.upstream()
			assert.Equal(t, tc.lists, lists)
			assert.Equal(t, len(tc.want), gets)
			assert.Len(t, tools, tc.lists+len(tc.want))
		})
	}
}

func TestListRunsPreparing(t *testing.T) {
	e := newListRunsEnv(t)
	commit := func(c string) string { return strings.Repeat(c, 40) }
	add := func(c string, mutate ...func(*clusterAgent)) string {
		return e.addAgent("sample", testRepoURL, commit(c), mutate...)
	}
	deadline := e.edge.runs.readyDeadline
	fresh := add("1", notReady)
	wasReady := add("2", notReady, func(a *clusterAgent) {
		a.everReady, a.created = true, e.clock.now().Add(-deadline-time.Hour)
	})
	add("3", notReady, func(a *clusterAgent) { a.created = e.clock.now().Add(-deadline) })
	add("4", notReady, func(a *clusterAgent) { a.deleting = true })
	add("5")
	running := add("6", notReady)
	e.add(testTokenA, "one", "kagent/"+running, 1, "TASK_STATE_WORKING")

	got := e.listRuns(testTokenA)
	require.False(t, got.res.IsError, "%+v", got.res)
	assert.Equal(t, []string{fresh, wasReady}, got.preparing(), "newest first")
	assert.Equal(t, []string{"one"}, got.sessions())
	require.Len(t, got.list.Preparing, 2)
	assert.Equal(t, preparingRun{
		Agent: agentRef{agentNamespace, "sample"}, RunAgent: fresh,
		CreatedAt: e.clock.now().UTC().Format(time.RFC3339),
		Workspace: workspaceInput{URL: testRepoURL, Commit: commit("1")},
	}, got.list.Preparing[0])
	e.assertReadOnly()
}

func TestListRunsPreparingEffort(t *testing.T) {
	for _, tc := range []struct{ name, template, effort string }{
		{"a chosen level is named", "sample.high", `,"effort":"high"`},
		{"the default level is not", "sample", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListRunsEnv(t)
			run := e.addAgent(tc.template, testRepoURL, testRepoCommit, notReady)
			got := e.listRuns(testTokenA)
			require.False(t, got.res.IsError, "%+v", got.res)
			assert.JSONEq(t, `{"runs":[],"truncated":false,"preparing":[{
				"agent":{"namespace":"kagent","name":"sample"},"run_agent":"`+run+`",
				"created_at":"`+e.clock.now().UTC().Format(time.RFC3339)+`",
				"workspace":{"url":"`+testRepoURL+`","commit":"`+testRepoCommit+`"}`+tc.effort+`}]}`,
				mustJSON(t, got.res.StructuredContent))
		})
	}
}

// A waiting Agent's session can be on a page that the cap leaves unread, so none is then said to have no session.
func TestListRunsPreparingPageCap(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pageCap    int
		unread     bool
		wantedRuns []string
	}{
		{"a page is left unread", 1, true, []string{"a-first"}},
		{"every page is read", 2, false, []string{"b-run", "a-first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListRunsEnv(t)
			e.pageSize, e.edge.findMaxSessionPages = 1, tc.pageCap
			started := e.addAgent("sample", testRepoURL, testRepoCommit, notReady)
			idle := e.addAgent("sample", otherRepoURL, otherCommit, notReady)
			e.add(testTokenA, "a-first", "kagent/sample", 1, "TASK_STATE_COMPLETED")
			e.add(testTokenA, "b-run", "kagent/"+started, 2, "TASK_STATE_WORKING")

			got := e.listRuns(testTokenA)
			require.False(t, got.res.IsError, "%+v", got.res)
			assert.Equal(t, tc.wantedRuns, got.sessions())
			assert.Equal(t, tc.unread, got.list.Truncated)
			want := []string{idle}
			if tc.unread {
				want = []string{}
			}
			assert.Equal(t, want, got.preparing())
		})
	}
}

func TestListRunsIsolation(t *testing.T) {
	e := newListRunsEnv(t)
	run := e.addAgent("sample", testRepoURL, testRepoCommit)
	pending := e.addAgent("sample", otherRepoURL, otherCommit, notReady)
	e.add(testTokenA, "a-ordinary", "kagent/sample", 1, "TASK_STATE_COMPLETED")
	e.add(testTokenA, "a-run", "kagent/"+run, 2, "TASK_STATE_INPUT_REQUIRED")
	require.Equal(t, []string{pending}, e.listRuns(testTokenA).preparing())

	t.Run("another caller sees nothing of them", func(t *testing.T) {
		got := e.listRuns(testTokenB)
		require.False(t, got.res.IsError, "%+v", got.res)
		assert.JSONEq(t, `{"runs":[],"preparing":[],"truncated":false}`, mustJSON(t, got.res.StructuredContent))
		raw := mustJSON(t, got.res)
		for _, secret := range []string{"a-ordinary", "a-run", run, pending, testRepoURL, otherRepoURL} {
			assert.NotContains(t, raw, secret)
		}
		_, gets, _ := e.upstream()
		assert.Zero(t, gets)
	})

	t.Run("a session on another caller's Agent gets no workspace", func(t *testing.T) {
		e.add(testTokenB, "b-run", "kagent/"+run, 3, "TASK_STATE_COMPLETED")
		got := e.listRuns(testTokenB)
		require.Len(t, got.list.Runs, 1)
		assert.Equal(t, run, got.list.Runs[0].Agent.Name)
		assert.Nil(t, got.list.Runs[0].Workspace)
		assert.Empty(t, got.list.Preparing)
	})
}

func TestListRunsFailures(t *testing.T) {
	// listPage answers every list_sessions with this page.
	listPage := func(structured map[string]any) func(*listRunsEnv) {
		return func(e *listRunsEnv) {
			e.onList = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ int) bool {
				writeResult(w, req.ID, map[string]any{"content": []any{}, "structuredContent": structured})
				return true
			}
		}
	}
	row := func(change map[string]any) map[string]any {
		out := map[string]any{"id": "one", "agent": "kagent/sample", "updated_at": "2026-12-18T10:00:00Z"}
		maps.Copy(out, change)
		return out
	}
	onGet := func(write func(w http.ResponseWriter, id json.RawMessage)) func(*listRunsEnv) {
		return func(e *listRunsEnv) {
			e.onGet = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, id string) bool {
				if id != "second" {
					return false
				}
				write(w, req.ID)
				return true
			}
		}
	}
	turns := func(turns ...map[string]any) func(*listRunsEnv) {
		return onGet(func(w http.ResponseWriter, id json.RawMessage) {
			writeSessionRead(w, id, "second", "kagent/sample", turns)
		})
	}
	unavailable := func(w http.ResponseWriter) { http.Error(w, planted, http.StatusInternalServerError) }
	for _, tc := range []struct {
		name   string
		breaks func(*listRunsEnv)
		code   string
	}{
		{"the Agent list fails", func(e *listRunsEnv) { e.kube.listStatus, e.kube.listBody = 500, planted }, ""},
		{"list_sessions is refused", func(e *listRunsEnv) {
			e.onList = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ int) bool {
				writeToolError(w, req.ID, "unavailable")
				return true
			}
		}, "unavailable"},
		{"list_sessions gets no reply", func(e *listRunsEnv) {
			e.onList = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest, _ int) bool {
				unavailable(w)
				return true
			}
		}, ""},
		{"the second page fails", func(e *listRunsEnv) {
			e.pageSize = 1
			e.onList = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, page int) bool {
				if page < 2 {
					return false
				}
				writeToolError(w, req.ID, "internal")
				return true
			}
		}, "internal"},
		{"a page with no sessions member", listPage(map[string]any{}), ""},
		{"a row with a bad session ID", listPage(map[string]any{"sessions": []any{row(map[string]any{"id": "../x"})}}), ""},
		{"a row with no agent", listPage(map[string]any{"sessions": []any{row(map[string]any{"agent": ""})}}), ""},
		{"a row with a bad time", listPage(map[string]any{"sessions": []any{row(map[string]any{"created_at": planted})}}), ""},
		{"a page token that repeats", listPage(map[string]any{"sessions": []any{}, "next_page_token": "again"}), ""},
		{"a page token that is too long", listPage(map[string]any{
			"sessions": []any{}, "next_page_token": strings.Repeat("x", 1025),
		}), ""},
		{"one get_session is refused", onGet(func(w http.ResponseWriter, id json.RawMessage) {
			writeToolError(w, id, "unavailable")
		}), "unavailable"},
		{"one get_session gets no reply", onGet(func(w http.ResponseWriter, _ json.RawMessage) { unavailable(w) }), ""},
		{"get_session answers for another session", onGet(func(w http.ResponseWriter, id json.RawMessage) {
			writeSessionRead(w, id, "first", "kagent/sample", nil)
		}), ""},
		{"get_session names an agent that is not admitted", onGet(func(w http.ResponseWriter, id json.RawMessage) {
			writeSessionRead(w, id, "second", "kagent/not-admitted", nil)
		}), "permission_denied"},
		{"two turns", turns(turn("t1", "TASK_STATE_COMPLETED", 0), turn("t2", "TASK_STATE_COMPLETED", 0)), ""},
		{"a turn with a bad task ID", turns(turn("../x", "TASK_STATE_COMPLETED", 0)), ""},
		{"a turn with an unknown state", turns(turn("t1", planted, 0)), ""},
		{"a turn with no state", turns(turn("t1", "", 0)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			e := newListRunsEnv(t, func(c *Config) { c.Logger = logger })
			e.add(testTokenA, "first", "kagent/sample", 2, "TASK_STATE_COMPLETED")
			e.add(testTokenA, "second", "kagent/sample", 1, "TASK_STATE_COMPLETED")
			tc.breaks(e)
			got := e.listRuns(testTokenA)
			if tc.code == "" {
				assert.True(t, got.res.IsError)
				assert.NotContains(t, got.res.Meta, kagentErrorCode)
			} else {
				assertFailure(t, got.res, tc.code)
			}
			assert.Nil(t, got.res.StructuredContent, "never a partial list")
			assert.NotContains(t, mustJSON(t, got.res), planted)
			assert.NotContains(t, mustJSON(t, got.res), "first")
			lines := 1
			if tc.code == "permission_denied" {
				lines = 0 // A refusal, as get_task's, is no failed call.
			}
			assert.Len(t, logged(t, buf), lines, "%s", buf.String())
			e.assertReadOnly()
		})
	}

	t.Run("the read budget runs out", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.add(testTokenA, "first", "kagent/sample", 2, "TASK_STATE_COMPLETED")
		e.add(testTokenA, "second", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		wait := stall(t)
		e.onGet = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, id string) bool {
			if id != "second" {
				return false
			}
			done := make(chan struct{})
			go func() { wait(); close(done) }()
			select {
			case <-r.Context().Done():
			case <-done:
			}
			return true
		}
		e.edge.runsReadBudget = 500 * time.Millisecond
		start := time.Now()
		got := e.listRuns(testTokenA)
		assert.True(t, got.res.IsError)
		assert.Nil(t, got.res.StructuredContent, "never a partial list")
		assert.Less(t, time.Since(start), 8*time.Second)
	})

	for _, tc := range []struct {
		name        string
		during      func(e *listRunsEnv, cancel context.CancelFunc)
		lists, gets int
	}{
		{"the page read", func(e *listRunsEnv, cancel context.CancelFunc) {
			e.pageSize = 1
			e.onList = func(http.ResponseWriter, *http.Request, rpcRequest, int) bool {
				cancel()
				return false
			}
		}, 1, 0},
		{"the second row", func(e *listRunsEnv, cancel context.CancelFunc) {
			e.onGet = func(_ http.ResponseWriter, _ *http.Request, _ rpcRequest, id string) bool {
				if id == "second" {
					cancel()
				}
				return false
			}
		}, 1, 2},
	} {
		t.Run("the request is cancelled during "+tc.name, func(t *testing.T) {
			e := newListRunsEnv(t)
			e.add(testTokenA, "first", "kagent/sample", 3, "TASK_STATE_COMPLETED")
			e.add(testTokenA, "second", "kagent/sample", 2, "TASK_STATE_COMPLETED")
			e.add(testTokenA, "third", "kagent/sample", 1, "TASK_STATE_COMPLETED")
			id := makeTestIdentity(testSubject, testTokenA+"-uid")
			ctx, cancel := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, id))
			defer cancel()
			tc.during(e, cancel)
			res, list, err := e.edge.listOwnRuns(ctx, nil, listRunsInput{})
			require.ErrorIs(t, err, errBackend)
			assert.Nil(t, res)
			assert.Nil(t, list)
			lists, gets, tools := e.upstream()
			assert.Equal(t, tc.lists, lists)
			assert.Equal(t, tc.gets, gets)
			assert.Len(t, tools, tc.lists+tc.gets, "no further read")
		})
	}

	t.Run("an argument is refused", func(t *testing.T) {
		e := newListRunsEnv(t)
		e.add(testTokenA, "one", "kagent/sample", 1, "TASK_STATE_COMPLETED")
		s := e.session(testTokenA)
		for _, args := range []map[string]any{
			{"agent": agentArg("sample")}, {"page_size": 100}, {"principal_fingerprint": "0123456789abcdef"},
		} {
			res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_runs", Arguments: args})
			assert.True(t, err != nil || res.IsError, "%v: %+v", args, res)
		}
		lists, gets, _ := e.upstream()
		assert.Zero(t, lists+gets)
		assert.Zero(t, e.events.count("list"))
	})
}

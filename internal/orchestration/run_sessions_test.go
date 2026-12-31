package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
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

const (
	otherRepoURL = "https://github.com/octocat/Spoon-Knife"
	ready        = "RUNTIME_STATE_READY"
	suspended    = "RUNTIME_STATE_SUSPENDED"
)

var otherCommit = strings.Repeat("b", 40)

type runQuery struct {
	token, agent string
	args         sessionListInput
}

// runsEnv is a wsEnv whose controller answers list_sessions as kagent does: the caller's own sessions of the
// asked agent, ready ones unless all_states, paged by page_size.
type runsEnv struct {
	*wsEnv
	mu      sync.Mutex
	queries []runQuery
	// answer, when set, replaces the reply to a query for a per-request Agent.
	answer func(w http.ResponseWriter, r *http.Request, req rpcRequest, q runQuery) bool
}

func newRunsEnv(t *testing.T, mutate ...func(*Config)) *runsEnv {
	t.Helper()
	e := &runsEnv{wsEnv: newWSEnv(t, mutate...)}
	e.ctrl.reads.onListSessions = func(w http.ResponseWriter, r *http.Request, req rpcRequest, token string, raw json.RawMessage) bool {
		var args sessionListInput
		if err := json.Unmarshal(raw, &args); err != nil {
			t.Errorf("list_sessions arguments: %v", err)
			return false
		}
		q := runQuery{token: token, agent: canonicalAgentName(args.Agent), args: args}
		e.mu.Lock()
		e.queries = append(e.queries, q)
		answer := e.answer
		e.mu.Unlock()
		if answer != nil && isRunRef(args.Agent) && answer(w, r, req, q) {
			return true
		}
		e.listAsKagent(w, req.ID, q)
		return true
	}
	return e
}

func (e *runsEnv) listAsKagent(w http.ResponseWriter, id json.RawMessage, q runQuery) {
	e.ctrl.reads.mu.Lock()
	var own []findTestSession
	for _, s := range e.ctrl.reads.sessions {
		if s.ownerToken == q.token && s.agent == q.agent && (q.args.AllStates || s.state == ready) {
			own = append(own, s)
		}
	}
	e.ctrl.reads.mu.Unlock()
	slices.SortFunc(own, func(a, b findTestSession) int { return strings.Compare(a.id, b.id) })
	offset, _ := strconv.Atoi(q.args.PageToken)
	offset = min(offset, len(own))
	end := min(offset+q.args.PageSize, len(own))
	rows := []map[string]any{}
	text := []string{}
	for _, s := range own[offset:end] {
		rows = append(rows, map[string]any{
			"id": s.id, "agent": s.agent, "state": s.state, "created_at": s.createdAt, "updated_at": s.createdAt,
			"name": planted, "operation": planted, "effort": planted, "failure": map[string]string{"message": planted},
			"workspace": map[string]string{"url": otherRepoURL, "commit": otherCommit},
		})
		text = append(text, s.id+" ("+s.agent+")")
	}
	if len(text) == 0 {
		text = []string{"No ready Sessions found."}
	}
	structured := map[string]any{"sessions": rows}
	if end < len(own) {
		structured["next_page_token"] = strconv.Itoa(end)
	}
	writeResult(w, id, map[string]any{
		"content":           []any{map[string]string{"type": "text", "text": strings.Join(text, "\n")}},
		"structuredContent": structured,
	})
}

func (e *runsEnv) asked() []runQuery {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.queries)
}

func (e *runsEnv) askedAgents() []string {
	var out []string
	for _, q := range e.asked() {
		out = append(out, q.agent)
	}
	return out
}

func (e *runsEnv) forget() {
	e.mu.Lock()
	e.queries = nil
	e.mu.Unlock()
	e.ctrl.reads.resetCounters()
}

// fingerprint is the caller's, as a receipt states it.
func (e *runsEnv) fingerprint(token string) string {
	e.t.Helper()
	return e.prepare(e.session(token), nil).PrincipalFingerprint
}

// addRun installs the Agent the gateway would create for this caller, definition, repository and commit.
func (e *runsEnv) addRun(token, definition, url, commit string) string {
	e.t.Helper()
	name := runAgentName(e.fingerprint(token), definition, url, commit, false)
	e.kube.put(name, &clusterAgent{uid: "uid-" + name, created: e.clock.now(), ready: true, spec: thinSpec(definition, url, commit, "", false)})
	return name
}

func (e *runsEnv) addRunSession(token, agent, id, state string) {
	e.ctrl.reads.addSession(findTestSession{
		id: id, ownerToken: token, agent: agentNamespace + "/" + agent, state: state, createdAt: "2026-12-18T11:00:00Z",
	})
}

// listed is a list_sessions result as it crossed the wire.
type listed struct {
	raw        string
	structured map[string]json.RawMessage
	texts      []string
	isError    bool
}

func (l listed) runs(t *testing.T) []runSession {
	t.Helper()
	var out []runSession
	if raw := l.structured["runs"]; raw != nil {
		require.NoError(t, json.Unmarshal(raw, &out))
	}
	return out
}

func (l listed) runIDs(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, r := range l.runs(t) {
		ids = append(ids, r.ID)
	}
	return ids
}

// list calls list_sessions and keeps the reply's bytes.
func (e *runsEnv) list(token string, args map[string]any) listed {
	e.t.Helper()
	var mu sync.Mutex
	var last []byte
	s := connectFixture(e.t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		e.edge.ServeHTTP(rec, r)
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		body := rec.Body.Bytes()
		if strings.Contains(string(body), `"content"`) {
			mu.Lock()
			last = body
			mu.Unlock()
		}
		_, _ = w.Write(body)
	}), token)
	if args == nil {
		args = map[string]any{"agent": agentArg("sample")}
	}
	e.call(s, "list_sessions", args)
	mu.Lock()
	defer mu.Unlock()
	var reply struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent map[string]json.RawMessage `json:"structuredContent"`
			IsError           bool                       `json:"isError"`
		} `json:"result"`
	}
	require.NoError(e.t, json.Unmarshal(last, &reply), "%s", last)
	out := listed{raw: string(last), structured: reply.Result.StructuredContent, isError: reply.Result.IsError}
	for _, c := range reply.Result.Content {
		out.texts = append(out.texts, c.Text)
	}
	return out
}

// assertToday requires the reply a filter without runs would give: kagent's two keys and one text block.
func assertToday(t *testing.T, got listed) {
	t.Helper()
	assert.False(t, got.isError, got.raw)
	assert.Contains(t, got.structured, "sessions")
	assert.NotContains(t, got.structured, "runs")
	assert.NotContains(t, got.structured, "runs_truncated")
	assert.Len(t, got.texts, 1)
}

// result is the reply without its JSON-RPC envelope, whose ID differs from call to call.
func (l listed) result(t *testing.T) string {
	t.Helper()
	var reply struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(l.raw), &reply))
	return string(reply.Result)
}

func TestListSessionsRuns(t *testing.T) {
	t.Run("an owned run is listed with its repository and commit, and kagent's answer is unchanged", func(t *testing.T) {
		e := newRunsEnv(t)
		e.addRunSession(testTokenA, "sample", "plain-1", ready)
		e.addRunSession(testTokenA, "sample", "plain-2", ready)
		args := map[string]any{"agent": agentArg("sample"), "page_size": 1}
		before := e.list(testTokenA, args)
		assertToday(t, before)
		// The whole real path: the gateway creates the Agent, so the listed name is the one it derived.
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		require.False(t, e.invoke(s, prep).IsError)
		e.addRunSession(testTokenA, prep.RunAgent, "run-1", ready)
		e.forget()

		got := e.list(testTokenA, args)
		require.False(t, got.isError, got.raw)
		assert.Equal(t, string(before.structured["sessions"]), string(got.structured["sessions"]))
		require.NotEmpty(t, got.structured["next_page_token"])
		assert.Equal(t, string(before.structured["next_page_token"]), string(got.structured["next_page_token"]))
		assert.Equal(t, []string{"next_page_token", "runs", "sessions"}, slices.Sorted(maps.Keys(got.structured)))
		assert.JSONEq(t, `[{"id":"run-1","agent":"kagent/`+prep.RunAgent+`","state":"RUNTIME_STATE_READY",`+
			`"created_at":"2026-12-18T11:00:00Z","updated_at":"2026-12-18T11:00:00Z",`+
			`"workspace":{"url":"`+testRepoURL+`","commit":"`+testRepoCommit+`"}}]`, string(got.structured["runs"]))
		require.Len(t, got.texts, 2)
		assert.Equal(t, before.texts[0], got.texts[0])
		assert.JSONEq(t, `{"runs":`+string(got.structured["runs"])+`}`, got.texts[1])
		assert.NotContains(t, got.texts[1], planted)
		assert.NotContains(t, string(got.structured["runs"]), planted)
		t.Logf("example reply: %s", got.result(t))
		assert.Equal(t, []string{"kagent/sample", "kagent/" + prep.RunAgent}, e.askedAgents())
		assert.Equal(t, sessionListInput{
			Agent: agentRef{agentNamespace, prep.RunAgent}, PageSize: 100, AllStates: true,
		}, e.asked()[1].args)
	})

	t.Run("runs lists every state, and agents that are deleting or not Ready", func(t *testing.T) {
		e := newRunsEnv(t)
		for i, tc := range []struct {
			state    string
			deleting bool
			ready    bool
		}{{suspended, false, true}, {ready, true, true}, {"RUNTIME_STATE_FAILED", false, false}} {
			commit := strings.Repeat(strconv.Itoa(i), 40)
			name := e.addRun(testTokenA, "sample", testRepoURL, commit)
			e.kube.agents[name].deleting, e.kube.agents[name].ready = tc.deleting, tc.ready
			e.addRunSession(testTokenA, name, fmt.Sprintf("run-%d", i), tc.state)
		}
		got := e.list(testTokenA, map[string]any{"agent": agentArg("sample"), "all_states": false})
		assert.ElementsMatch(t, []string{"run-0", "run-1", "run-2"}, got.runIDs(t))
		assert.JSONEq(t, `[]`, string(got.structured["sessions"]), "all_states still governs sessions")
	})

	t.Run("every owned run Agent is asked once with the caller's bearer, newest first", func(t *testing.T) {
		e := newRunsEnv(t)
		older := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
		newer := e.addRun(testTokenA, "sample", otherRepoURL, otherCommit)
		e.kube.agents[older].created = e.clock.now().Add(-time.Hour)
		e.addRunSession(testTokenA, older, "run-older", ready)
		e.addRunSession(testTokenA, newer, "run-newer", suspended)
		e.forget()
		got := e.list(testTokenA, nil)
		assert.Equal(t, []string{"run-newer", "run-older"}, got.runIDs(t))
		assert.Equal(t, workspaceInput{URL: otherRepoURL, Commit: otherCommit}, got.runs(t)[0].Workspace)
		assert.Equal(t, []string{"kagent/sample", "kagent/" + newer, "kagent/" + older}, e.askedAgents())
		for _, q := range e.asked() {
			assert.Equal(t, testTokenA, q.token)
		}
		assert.Equal(t, int32(2), e.ctrl.reads.initCalls.Load(), "one session for kagent's page, one for all the runs")
		assert.Equal(t, 1, e.events.count("list"))
		assert.Zero(t, e.events.count("get"))
		assert.Zero(t, e.writes())
	})

	t.Run("an owned Agent with no session, and a run whose Agent was removed, change nothing", func(t *testing.T) {
		e := newRunsEnv(t)
		e.addRunSession(testTokenA, "sample", "plain-1", ready)
		before := e.list(testTokenA, nil)
		assertToday(t, before)

		name := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
		assert.Equal(t, before.result(t), e.list(testTokenA, nil).result(t), "the session expired or never began")

		e.addRunSession(testTokenA, name, "run-1", ready)
		assert.Equal(t, []string{"run-1"}, e.list(testTokenA, nil).runIDs(t))
		e.kube.drop(name)
		e.forget()
		assert.Equal(t, before.result(t), e.list(testTokenA, nil).result(t))
		assert.Equal(t, []string{"kagent/sample"}, e.askedAgents())
	})

	t.Run("no Kubernetes request", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate []func(*Config)
			args   map[string]any
		}{
			{name: "an agent that takes no workspace", args: map[string]any{"agent": agentArg("review")}},
			{name: "a filter with no Kubernetes client", mutate: []func(*Config){func(c *Config) { c.Runs = nil }}},
			{name: "a later page", args: map[string]any{"agent": agentArg("sample"), "page_token": "0"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newRunsEnv(t, tc.mutate...)
				name := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
				e.addRunSession(testTokenA, name, "run-1", ready)
				e.forget()
				assertToday(t, e.list(testTokenA, tc.args))
				assert.Zero(t, e.events.count("list")+e.events.count("get"))
				assert.Len(t, e.asked(), 1)
			})
		}
	})

	t.Run("a refused or failed first page is returned as it was, with no Kubernetes request", func(t *testing.T) {
		e := newRunsEnv(t)
		s := e.session(testTokenA)
		for name, args := range map[string]map[string]any{
			"a per-request agent named by the caller": {"agent": agentArg(testRunName)},
			"a bad page size":                         {"agent": agentArg("sample"), "page_size": 101},
		} {
			res := e.call(s, "list_sessions", args)
			assert.True(t, res.IsError, name)
		}
		assertFailure(t, e.call(s, "list_sessions", map[string]any{"agent": agentArg(testRunName)}), "permission_denied")
		e.ctrl.reads.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, _ json.RawMessage) bool {
			writeResult(w, req.ID, map[string]any{
				"isError": true, "_meta": map[string]string{kagentErrorCode: "invalid_argument"},
				"content": []any{map[string]string{"type": "text", "text": planted}},
			})
			return true
		}
		assertFailure(t, e.call(s, "list_sessions", map[string]any{"agent": agentArg("sample")}), "invalid_argument")
		assert.Zero(t, e.events.count("list"))
	})
}

func TestListSessionsRunsAreTheCallersOwn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		url, commit  string
		otherSecrets []string
	}{
		{name: "the same repository and commit", url: testRepoURL, commit: testRepoCommit},
		{name: "another repository and commit", url: otherRepoURL, commit: otherCommit, otherSecrets: []string{otherRepoURL, otherCommit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunsEnv(t)
			a := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
			b := e.addRun(testTokenB, "sample", tc.url, tc.commit)
			require.NotEqual(t, a, b)
			e.addRunSession(testTokenA, a, "session-of-a", ready)
			e.addRunSession(testTokenB, b, "session-of-b", ready)
			for _, who := range []struct {
				token, agent, session, otherAgent, otherSession string
			}{
				{testTokenA, a, "session-of-a", b, "session-of-b"},
				{testTokenB, b, "session-of-b", a, "session-of-a"},
			} {
				e.forget()
				got := e.list(who.token, nil)
				assert.Equal(t, []string{who.session}, got.runIDs(t))
				assert.NotContains(t, got.raw, who.otherAgent)
				assert.NotContains(t, got.raw, who.otherSession)
				assert.Equal(t, []string{"kagent/sample", "kagent/" + who.agent}, e.askedAgents())
				if who.token == testTokenA {
					for _, secret := range tc.otherSecrets {
						assert.NotContains(t, got.raw, secret)
					}
				}
			}
		})
	}

	t.Run("another caller's runs change nothing: not the reply, not a controller call, not a log line", func(t *testing.T) {
		logger, buf := captureLogger()
		e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
		e.forget()
		before := e.list(testTokenA, nil)
		assertToday(t, before)

		b := e.addRun(testTokenB, "sample", testRepoURL, testRepoCommit)
		e.addRunSession(testTokenB, b, "session-of-b", ready)
		e.forget()
		got := e.list(testTokenA, nil)
		assert.Equal(t, before.result(t), got.result(t))
		assert.Equal(t, []string{"kagent/sample"}, e.askedAgents(), "no query may name another caller's Agent")
		assert.Equal(t, int32(1), e.ctrl.reads.initCalls.Load(), "and no extra controller session is opened")
		assert.Empty(t, buf.String())
	})

	t.Run("an Agent under the caller's name with another spec is neither listed nor queried", func(t *testing.T) {
		e := newRunsEnv(t, func(c *Config) {
			c.Definitions["review"] = Definition{Model: "claude-sonnet-5-5", Provider: "mock"}
		})
		name := runAgentName(e.fingerprint(testTokenA), "sample", testRepoURL, testRepoCommit, false)
		e.addRunSession(testTokenA, name, "session-x", ready)
		spec := func(mutate func(map[string]any)) any {
			var out map[string]any
			require.NoError(t, json.Unmarshal([]byte(mustJSON(t, thinSpec("sample", testRepoURL, testRepoCommit, "", false))), &out))
			mutate(out)
			return out
		}
		repos := func(list ...repoSpec) func(map[string]any) {
			return func(m map[string]any) { m["workspace"] = map[string]any{"repositories": list} }
		}
		own := repoSpec{URL: testRepoURL, Ref: testRepoCommit}
		for label, bad := range map[string]any{
			"another definition":  thinSpec("review", testRepoURL, testRepoCommit, "", false),
			"another commit":      thinSpec("sample", testRepoURL, otherCommit, "", false),
			"another repository":  thinSpec("sample", otherRepoURL, testRepoCommit, "", false),
			"another harness":     spec(func(m map[string]any) { m["harnessRef"] = map[string]any{"name": "claude-default"} }),
			"a second repository": spec(repos(own, repoSpec{URL: otherRepoURL, Ref: otherCommit})),
			"no repository":       spec(repos()),
			"no workspace":        spec(func(m map[string]any) { delete(m, "workspace") }),
			"an extra key":        spec(func(m map[string]any) { m["egressPolicyRefs"] = []any{} }),
		} {
			t.Run(label, func(t *testing.T) {
				e.kube.put(name, &clusterAgent{uid: "uid-x", created: e.clock.now(), ready: true, spec: bad})
				e.forget()
				assertToday(t, e.list(testTokenA, nil))
				assert.Equal(t, []string{"kagent/sample"}, e.askedAgents())
			})
		}
		t.Run("the thin spec itself is listed", func(t *testing.T) {
			e.kube.put(name, &clusterAgent{uid: "uid-x", created: e.clock.now(), ready: true, spec: spec(func(map[string]any) {})})
			assert.Equal(t, []string{"session-x"}, e.list(testTokenA, nil).runIDs(t))
		})
	})

	t.Run("the caller's run of another definition, a release Agent and another name are ignored", func(t *testing.T) {
		e := newRunsEnv(t, func(c *Config) {
			c.Definitions["review"] = Definition{Model: "claude-sonnet-5-5", Provider: "mock"}
		})
		other := e.addRun(testTokenA, "review", testRepoURL, testRepoCommit)
		e.addRunSession(testTokenA, other, "session-of-review", ready)
		for _, name := range []string{"sample", "dd-run-not-a-name"} {
			e.kube.put(name, &clusterAgent{uid: "u", created: e.clock.now(), ready: true, spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false)})
		}
		e.forget()
		assertToday(t, e.list(testTokenA, nil))
		assert.Equal(t, []string{"kagent/sample"}, e.askedAgents())
	})
}

// runAnswer answers a query for a per-request Agent with these members of a tool result.
func runAnswer(result map[string]any) func(http.ResponseWriter, *http.Request, rpcRequest, runQuery) bool {
	return func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ runQuery) bool {
		writeResult(w, req.ID, result)
		return true
	}
}

// upstreamText is a server diagnostic in a failed read, which no reply may carry.
const upstreamText = "PLANTED-UPSTREAM"

// twoSessions gives token two plain sessions of the definition, so a page of one has a next_page_token.
func (e *runsEnv) twoSessions(token string) {
	e.addRunSession(token, "sample", "plain-"+token+"-1", ready)
	e.addRunSession(token, "sample", "plain-"+token+"-2", ready)
}

func pageOfOne() map[string]any { return map[string]any{"agent": agentArg("sample"), "page_size": 1} }

// assertUnavailable requires before, the reply with nothing to add, byte for byte, beside the flag alone.
func assertUnavailable(t *testing.T, before, got listed) {
	t.Helper()
	assert.False(t, got.isError, got.raw)
	assert.Equal(t, []string{"next_page_token", "runs_unavailable", "sessions"}, slices.Sorted(maps.Keys(got.structured)),
		"no runs and no runs_truncated beside the flag")
	assert.Equal(t, "true", string(got.structured["runs_unavailable"]))
	assert.Equal(t, string(before.structured["sessions"]), string(got.structured["sessions"]))
	assert.Equal(t, string(before.structured["next_page_token"]), string(got.structured["next_page_token"]))
	assert.Equal(t, []string{before.texts[0], `{"runs_unavailable":true}`}, got.texts)
	assert.NotContains(t, got.raw, upstreamText)
}

// assertFailed requires a whole-call failure: the fixed text alone, with no session and no run.
func assertFailed(t *testing.T, got listed) {
	t.Helper()
	assert.True(t, got.isError, got.raw)
	assert.Nil(t, got.structured)
	assert.Equal(t, []string{errBackend.Error()}, got.texts)
}

func TestListSessionsRunsUnavailable(t *testing.T) {
	item := `{"metadata":{"name":"` + testRunName + `","uid":"","creationTimestamp":"` + upstreamText + `"}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   logLine
	}{
		{"fails", http.StatusInternalServerError, upstreamText, logLine{Class: classStatus, Status: 500}},
		{"is forbidden", http.StatusForbidden, upstreamText, logLine{Class: classStatus, Status: 403}},
		{"does not read", http.StatusOK, "{" + upstreamText, logLine{Class: classDecode, Status: 200}},
		{"holds an Agent that does not decode", http.StatusOK, `{"items":[` + item + `]}`, logLine{Class: classDecode}},
		{"does not end", http.StatusOK, `{"metadata":{"continue":"more"},"items":[]}`, logLine{Class: classTooLarge}},
	} {
		t.Run("the Kubernetes LIST "+tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
			e.twoSessions(testTokenA)
			e.twoSessions(testTokenB)
			beforeA, beforeB := e.list(testTokenA, pageOfOne()), e.list(testTokenB, pageOfOne())
			run := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
			e.addRunSession(testTokenA, run, "run-1", ready)
			e.kube.listStatus, e.kube.listBody = tc.status, tc.body
			want := tc.want
			want.Func, want.Op = "listRunSessions", "agent_list"
			// The caller with a run and the caller with none are told the same, and both keep their sessions.
			assertUnavailable(t, beforeA, e.list(testTokenA, pageOfOne()))
			assertUnavailable(t, beforeB, e.list(testTokenB, pageOfOne()))
			assertLines(t, buf, want, want)
		})
	}

	other := map[string]any{"id": "session-of-b", "agent": "kagent/dd-run-" + strings.Repeat("e", 20), "state": ready}
	rows := func(r ...map[string]any) map[string]any {
		return map[string]any{"content": []any{}, "structuredContent": map[string]any{"sessions": r}}
	}
	// failSecond runs the case on the second of two owned run Agents, after the first has given its row.
	for _, tc := range []struct {
		name  string
		reply func(run string) (status int, result map[string]any)
		want  logLine
	}{
		{"is a row of another agent", func(string) (int, map[string]any) { return 0, rows(other) },
			logLine{Func: "listRunSessions", Op: "list_sessions", Class: classRejected}},
		{"is a good row beside a row of another agent", func(run string) (int, map[string]any) {
			return 0, rows(map[string]any{"id": "run-2", "agent": "kagent/" + run}, other)
		}, logLine{Func: "listRunSessions", Op: "list_sessions", Class: classRejected}},
		{"is a row with no resource ID", func(run string) (int, map[string]any) {
			return 0, rows(map[string]any{"id": "../" + upstreamText, "agent": "kagent/" + run})
		}, logLine{Func: "listRunSessions", Op: "list_sessions", Class: classRejected}},
		{"has no sessions key", func(string) (int, map[string]any) {
			return 0, map[string]any{"content": []any{}, "structuredContent": map[string]any{}}
		}, logLine{Func: "listRunSessions", Op: "list_sessions", Class: classRejected}},
		{"has no structured content", func(string) (int, map[string]any) { return 0, map[string]any{"content": []any{}} },
			logLine{Func: "decode", Op: "list_sessions", Class: classDecode}},
		{"is a tool error", func(string) (int, map[string]any) {
			return 0, map[string]any{
				"isError": true, "_meta": map[string]string{kagentErrorCode: "not_found"},
				"content": []any{map[string]string{"type": "text", "text": upstreamText}},
			}
		}, logLine{Func: "decode", Op: "list_sessions", Class: classToolError}},
		{"is an HTTP failure", func(string) (int, map[string]any) { return http.StatusBadGateway, nil },
			logLine{Func: "CallTool", Op: "list_sessions", Class: classStatus, Status: 502}},
	} {
		t.Run("a run query whose answer "+tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
			e.twoSessions(testTokenA)
			before := e.list(testTokenA, pageOfOne())
			first := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
			second := e.addRun(testTokenA, "sample", otherRepoURL, otherCommit)
			e.kube.agents[second].created = e.clock.now().Add(-time.Hour)
			e.addRunSession(testTokenA, first, "run-1", ready)
			e.answer = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, q runQuery) bool {
				if q.agent != "kagent/"+second {
					return false
				}
				status, result := tc.reply(second)
				if status != 0 {
					w.WriteHeader(status)
					_, _ = io.WriteString(w, upstreamText)
					return true
				}
				writeResult(w, req.ID, result)
				return true
			}
			e.forget()
			got := e.list(testTokenA, pageOfOne())
			assert.Len(t, e.asked(), 3, "the first run was read")
			assertUnavailable(t, before, got)
			assert.NotContains(t, got.raw, "run-1")
			assert.NotContains(t, got.raw, "session-of-b")
			assertLines(t, buf, tc.want)
		})
	}

	t.Run("the second controller session cannot be opened", func(t *testing.T) {
		logger, buf := captureLogger()
		e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
		e.twoSessions(testTokenA)
		before := e.list(testTokenA, pageOfOne())
		e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
		e.ctrl.reads.onInit = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest) bool {
			if e.ctrl.reads.initCalls.Load() < 2 {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		e.forget()
		assertUnavailable(t, before, e.list(testTokenA, pageOfOne()))
		assert.NotEmpty(t, buf.String())
		assert.NotContains(t, buf.String(), testRepoCommit)
	})

	t.Run("a failure among more run Agents than are read leaves no runs_truncated", func(t *testing.T) {
		e := newRunsEnv(t)
		e.twoSessions(testTokenA)
		before := e.list(testTokenA, pageOfOne())
		for i := range maxRunAgents + 1 {
			e.addRun(testTokenA, "sample", testRepoURL, fmt.Sprintf("%040d", i))
		}
		e.answer = runAnswer(map[string]any{"content": []any{}})
		assertUnavailable(t, before, e.list(testTokenA, pageOfOne()))
	})

	t.Run("another caller's Agent is never read, so its failure cannot set the flag", func(t *testing.T) {
		e := newRunsEnv(t)
		b := e.addRun(testTokenB, "sample", otherRepoURL, otherCommit)
		e.addRunSession(testTokenB, b, "session-of-b", ready)
		e.answer = func(w http.ResponseWriter, _ *http.Request, _ rpcRequest, q runQuery) bool {
			if q.agent != "kagent/"+b {
				return false
			}
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		e.forget()
		assertToday(t, e.list(testTokenA, nil))
		a := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
		e.addRunSession(testTokenA, a, "run-1", ready)
		got := e.list(testTokenA, nil)
		assert.Equal(t, []string{"run-1"}, got.runIDs(t))
		assert.NotContains(t, got.structured, "runs_unavailable")
		assert.NotContains(t, e.askedAgents(), "kagent/"+b)
		// Its own owner does see it.
		assert.Equal(t, "true", string(e.list(testTokenB, nil).structured["runs_unavailable"]))
	})
}

func TestListSessionsRunsStillFail(t *testing.T) {
	// The controller's page for the definition has no structured object; the run Agents answer as kagent does.
	bare := func(t *testing.T, e *runsEnv) {
		t.Helper()
		e.ctrl.reads.onListSessions = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, token string, raw json.RawMessage) bool {
			var args sessionListInput
			if err := json.Unmarshal(raw, &args); err != nil {
				t.Errorf("list_sessions arguments: %v", err)
				return false
			}
			if isRunRef(args.Agent) {
				e.listAsKagent(w, req.ID, runQuery{token: token, agent: canonicalAgentName(args.Agent), args: args})
			} else {
				writeResult(w, req.ID, map[string]any{"content": []any{}})
			}
			return true
		}
	}
	for _, tc := range []struct {
		name       string
		listStatus int
	}{{"runs", 0}, {"the flag", http.StatusInternalServerError}} {
		t.Run("a page with no structured object cannot take "+tc.name, func(t *testing.T) {
			logger, buf := captureLogger()
			e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
			run := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
			e.addRunSession(testTokenA, run, "run-1", ready)
			e.kube.listStatus = tc.listStatus
			bare(t, e)
			assertFailed(t, e.list(testTokenA, nil))
			assert.Contains(t, buf.String(), `"class":"`+classDecode+`"`)
		})
	}
	t.Run("a page with no structured object and nothing to add is returned as it was", func(t *testing.T) {
		e := newRunsEnv(t)
		bare(t, e)
		got := e.list(testTokenA, nil)
		assert.False(t, got.isError, got.raw)
		assert.Nil(t, got.structured)
	})

	for _, tc := range []struct {
		name    string
		during  func(e *runsEnv, cancel context.CancelFunc)
		queries int
	}{
		{"the Kubernetes LIST", func(e *runsEnv, cancel context.CancelFunc) { e.kube.onList = cancel }, 1},
		{"a run query", func(e *runsEnv, cancel context.CancelFunc) {
			e.answer = func(http.ResponseWriter, *http.Request, rpcRequest, runQuery) bool {
				cancel()
				return false
			}
		}, 2},
	} {
		t.Run("the request is cancelled during "+tc.name, func(t *testing.T) {
			e := newRunsEnv(t)
			id := makeTestIdentity(testSubject, testTokenA+"-uid")
			for _, commit := range []string{testRepoCommit, otherCommit} {
				e.addRun(testTokenA, "sample", testRepoURL, commit)
			}
			ctx, cancel := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, id))
			defer cancel()
			tc.during(e, cancel)
			e.forget()
			res, _, err := e.edge.listSessions(ctx, nil, sessionListInput{Agent: agentRef{agentNamespace, "sample"}})
			require.ErrorIs(t, err, errBackend)
			assert.Nil(t, res)
			assert.Len(t, e.asked(), tc.queries, "no further run is queried")
		})
	}
}

func TestListSessionsRunsBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sessions  int
		truncated bool
	}{{"100 sessions on one run Agent", 100, false}, {"101 sessions on one run Agent", 101, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunsEnv(t)
			name := e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
			for i := range tc.sessions {
				e.addRunSession(testTokenA, name, fmt.Sprintf("run-%03d", i), suspended)
			}
			e.forget()
			got := e.list(testTokenA, nil)
			assert.Len(t, got.runs(t), 100)
			assert.Len(t, e.asked(), 2, "one page of one Agent")
			assertTruncated(t, got, tc.truncated)
		})
	}
	for _, tc := range []struct {
		name      string
		agents    int
		withRows  bool
		truncated bool
	}{
		{"20 run Agents", 20, true, false},
		{"21 run Agents", 21, true, true},
		{"21 run Agents whose newest 20 have no session", 21, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunsEnv(t)
			var names []string
			for i := range tc.agents {
				name := e.addRun(testTokenA, "sample", testRepoURL, fmt.Sprintf("%040d", i))
				e.kube.agents[name].created = e.clock.now().Add(time.Duration(i-tc.agents) * time.Minute)
				names = append(names, name)
				if tc.withRows {
					e.addRunSession(testTokenA, name, fmt.Sprintf("run-%02d", i), ready)
				}
			}
			e.forget()
			got := e.list(testTokenA, nil)
			asked := e.askedAgents()
			require.Len(t, asked, 1+20)
			if tc.truncated {
				assert.NotContains(t, asked, "kagent/"+names[0], "the oldest is the one left out")
			}
			if tc.withRows {
				assert.Len(t, got.runs(t), 20)
			} else {
				assert.JSONEq(t, `[]`, string(got.structured["runs"]))
			}
			assertTruncated(t, got, tc.truncated)
		})
	}
}

func assertTruncated(t *testing.T, got listed, want bool) {
	t.Helper()
	require.Len(t, got.texts, 2)
	if !want {
		assert.NotContains(t, got.structured, "runs_truncated")
		assert.NotContains(t, got.texts[1], "runs_truncated")
		return
	}
	assert.Equal(t, "true", string(got.structured["runs_truncated"]))
	assert.Contains(t, got.texts[1], `"runs_truncated":true`)
}

// stall blocks the Kubernetes fake's handler until the test ends. The bound is for a filter with no budget of its own, which
// then gets the late answer and fails the test.
func stall(t *testing.T) func() {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return func() {
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}
}

// stallQuery stalls the query for this run Agent until the gateway gives the request up. The fake controller
// runs inside the client's RoundTrip, so its handler has to watch the request's context as a connection would.
func (e *runsEnv) stallQuery(run string) {
	e.answer = func(_ http.ResponseWriter, r *http.Request, _ rpcRequest, q runQuery) bool {
		if q.agent != "kagent/"+run {
			return false
		}
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(10 * time.Second):
			return false
		}
	}
}

func TestListSessionsRunsSlow(t *testing.T) {
	t.Run("the budget is 20 seconds of the request's 90", func(t *testing.T) {
		assert.Equal(t, 20*time.Second, newRunsEnv(t).edge.runsReadBudget)
		assert.Less(t, defaultRunsReadBudget, RequestTimeout)
	})

	for _, tc := range []struct {
		name string
		// stallAt is 0 for the LIST, else the run query that stalls.
		stallAt int
		want    logLine
	}{
		{"the LIST", 0, logLine{Func: "listRunSessions", Op: "agent_list", Class: classTimeout}},
		{"the first run query", 1, logLine{Func: "CallTool", Op: "list_sessions", Class: classTimeout}},
		{"a later run query, after rows were read", 2, logLine{Func: "CallTool", Op: "list_sessions", Class: classTimeout}},
	} {
		t.Run("a stalled read of "+tc.name+" keeps the page", func(t *testing.T) {
			logger, buf := captureLogger()
			e := newRunsEnv(t, func(c *Config) { c.Logger = logger })
			e.twoSessions(testTokenA)
			before := e.list(testTokenA, pageOfOne())
			runs := []string{
				e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit),
				e.addRun(testTokenA, "sample", otherRepoURL, otherCommit),
			}
			e.kube.agents[runs[1]].created = e.clock.now().Add(-time.Hour)
			e.addRunSession(testTokenA, runs[0], "run-1", ready)
			e.addRunSession(testTokenA, runs[1], "run-2", ready)
			e.edge.runsReadBudget = 2 * time.Second
			if tc.stallAt == 0 {
				e.kube.onList = stall(t)
			} else {
				e.stallQuery(runs[tc.stallAt-1])
			}
			e.forget()
			got := e.list(testTokenA, pageOfOne())
			assertUnavailable(t, before, got)
			assert.NotContains(t, got.raw, "run-1")
			assert.Len(t, e.asked(), 1+tc.stallAt)
			assertLines(t, buf, tc.want)
		})
	}

	t.Run("a request with less than the budget left fails at its own deadline", func(t *testing.T) {
		e := newRunsEnv(t)
		e.addRun(testTokenA, "sample", testRepoURL, testRepoCommit)
		e.kube.onList = stall(t)
		id := makeTestIdentity(testSubject, testTokenA+"-uid")
		ctx, cancel := context.WithTimeout(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA), identityKey{}, id), 2*time.Second)
		defer cancel()
		res, _, err := e.edge.listSessions(ctx, nil, sessionListInput{Agent: agentRef{agentNamespace, "sample"}})
		require.ErrorIs(t, err, errBackend)
		assert.Nil(t, res)
		assert.Equal(t, 1, e.events.count("list"), "the deadline passed in the runs read")
	})
}

func TestListSessionsRunsRowCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		// sessions is the number on each run Agent, newest first.
		sessions  []int
		rows      int
		queried   int
		truncated bool
	}{
		{"199 rows", []int{100, 99}, 199, 2, false},
		{"200 rows from every Agent", []int{100, 100}, 200, 2, false},
		{"200 rows before the last Agent, which is not asked", []int{100, 100, 1}, 200, 2, true},
		{"200 rows before a last Agent with no session", []int{100, 100, 0}, 200, 2, true},
		{"201 rows, cut within the last Agent", []int{100, 99, 2}, 200, 3, true},
		{"200 rows reached part way through", []int{100, 99, 5, 5}, 200, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRunsEnv(t)
			var want, asked []string
			asked = []string{"kagent/sample"}
			for i, n := range tc.sessions {
				name := e.addRun(testTokenA, "sample", testRepoURL, fmt.Sprintf("%040d", i))
				e.kube.agents[name].created = e.clock.now().Add(-time.Duration(i) * time.Minute)
				if i < tc.queried {
					asked = append(asked, "kagent/"+name)
				}
				for j := range n {
					id := fmt.Sprintf("run-%d-%03d", i, j)
					want = append(want, id)
					e.addRunSession(testTokenA, name, id, suspended)
				}
			}
			e.forget()
			got := e.list(testTokenA, nil)
			assert.Equal(t, want[:tc.rows], got.runIDs(t), "the newest Agents' rows are the ones kept")
			assert.Equal(t, asked, e.askedAgents())
			assertTruncated(t, got, tc.truncated)
		})
	}
}

func TestListSessionsRunsDescribed(t *testing.T) {
	e := newRunsEnv(t)
	tools, err := e.session(testTokenA).ListTools(t.Context(), &mcp.ListToolsParams{})
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		if tool.Name != "list_sessions" {
			continue
		}
		assert.Contains(t, tool.Description, "runs")
		assert.Contains(t, mustJSON(t, tool.InputSchema), "runs always lists every state")
		return
	}
	t.Fatal("list_sessions is not listed")
}

package orchestration

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const localCommit = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"

// fakeStore is the snapshot store's metadata side: what it holds, and what it was asked.
type fakeStore struct {
	url string

	mu    sync.Mutex
	held  map[string]string // "<fingerprint>/<commit>" to the JSON answered
	meta  http.HandlerFunc  // when set, answers instead
	asked []string
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	s := &fakeStore{held: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.asked = append(s.asked, r.Method+" "+r.URL.Path)
		meta := s.meta
		body, ok := s.held[strings.TrimPrefix(r.URL.Path, "/snapshots/")]
		s.mu.Unlock()
		switch {
		case meta != nil:
			meta(w, r)
		case ok:
			reply(http.StatusOK, body)(w, r)
		default:
			reply(http.StatusNotFound, `{"error":"not_found"}`)(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// hold gives the store the fingerprint's snapshot of localCommit.
func (s *fakeStore) hold(fingerprint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[fingerprint+"/"+localCommit] = `{"files":3,"bytes":4096}`
}

func (s *fakeStore) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.held)
}

func (s *fakeStore) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// localEnv is a workspace filter with a store that holds one snapshot of caller A, and a GitHub that fails
// the test when asked.
type localEnv struct {
	*wsEnv
	store     *fakeStore
	mine      string // caller A's fingerprint
	url, path string
}

func callerFingerprint(e *wsEnv, token, subject string) string {
	return principalFingerprint(e.edge.publicOrigin, makeTestIdentity(subject, token+"-uid"))
}

func noGitHub(e *wsEnv) {
	fail := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.t.Errorf("GitHub was asked for %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	e.setGitHub(fail)
	e.setSize(fail)
}

func newLocalEnv(t *testing.T, mutate ...func(*Config)) *localEnv {
	t.Helper()
	store := newFakeStore(t)
	e := &localEnv{store: store}
	e.wsEnv = newWSEnv(t, append([]func(*Config){func(c *Config) { c.SnapshotStore = store.url }}, mutate...)...)
	noGitHub(e.wsEnv)
	e.mine = callerFingerprint(e.wsEnv, testTokenA, testSubject)
	e.url = snapshotURLPrefix + e.mine + "/" + localCommit
	e.path = "GET /snapshots/" + e.mine + "/" + localCommit
	store.hold(e.mine)
	return e
}

func (e *localEnv) arg() map[string]any { return map[string]any{"url": e.url, "commit": localCommit} }

func (e *localEnv) prepareArgs(ws map[string]any) map[string]any {
	return map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": ws}
}

func (e *localEnv) findArgs(prep prepareInvokeOutput, ws map[string]any) map[string]any {
	return map[string]any{
		"message_id": prep.MessageID, "agent": agentArg("sample"), "workspace": ws,
		"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
	}
}

func TestSnapshotWorkspaceRun(t *testing.T) {
	t.Parallel()
	e := newLocalEnv(t)
	s := e.session(testTokenA)
	prep := e.prepare(s, e.arg())
	assert.Equal(t, &workspaceInput{URL: e.url, Commit: localCommit}, prep.Workspace)
	assert.Equal(t, "verified", prep.CommitCheck)
	assert.Equal(t, sizeCheckWithin, prep.SizeCheck)
	assert.True(t, prep.Local)
	assert.False(t, prep.Private)
	require.NotNil(t, prep.Files)
	require.NotNil(t, prep.Bytes)
	assert.Equal(t, int64(3), *prep.Files)
	assert.Equal(t, int64(4096), *prep.Bytes)
	run := runAgentName(e.mine, "sample", e.url, localCommit, false)
	assert.Equal(t, run, prep.RunAgent)
	assert.Equal(t, []string{e.path}, e.store.requests())
	e.assertNothingSentOrWritten()

	res := e.call(s, "invoke_agent", invokeArgs(prep, e.arg()))
	require.False(t, res.IsError, "%+v", res)
	ids, paths := e.sent()
	assert.Equal(t, []string{prep.MessageID}, ids)
	assert.Equal(t, []string{agentPathPrefix + run}, paths)
	require.Contains(t, e.kube.agents, run)
	repos := repositoriesOf(t, e.kube.agents[run].spec)
	require.Len(t, repos, 1)
	assert.Equal(t, e.url, repos[0].URL)
	assert.Equal(t, localCommit, repos[0].Ref)
	assert.NotContains(t, mustJSON(t, e.kube.agents[run].spec), "credential")
	assert.Equal(t, []string{e.path, e.path}, e.store.requests(), "asked again before the Agent is created")
	assert.Zero(t, e.originRequests())
}

func TestSnapshotWorkspaceRefused(t *testing.T) {
	t.Parallel()
	other := func(e *localEnv) string { return callerFingerprint(e.wsEnv, testTokenB, testOther) }
	at := func(url string) func(*localEnv) map[string]any {
		return func(e *localEnv) map[string]any {
			return map[string]any{"url": strings.ReplaceAll(url, "FP", e.mine), "commit": localCommit}
		}
	}
	const host = "https://drydock-snapshots.kagent.svc"
	upper := strings.ToUpper(localCommit)
	for _, tc := range []struct {
		name       string
		ws         func(*localEnv) map[string]any
		code, text string
	}{
		{"another caller's fingerprint, though the store holds it", func(e *localEnv) map[string]any {
			e.store.hold(other(e))
			return map[string]any{"url": snapshotURLPrefix + other(e) + "/" + localCommit, "commit": localCommit}
		}, "workspace_not_found", failSnapshotMissing.Text},
		{"a commit that is not the last segment", func(e *localEnv) map[string]any {
			return map[string]any{"url": e.url, "commit": testRepoCommit}
		}, "invalid_argument", "commit must be the last segment"},
		{"a ref", func(e *localEnv) map[string]any { return map[string]any{"url": e.url, "ref": "main"} }, "invalid_argument", "takes its commit, not a ref"},
		{"a ref and a commit", func(e *localEnv) map[string]any {
			return map[string]any{"url": e.url, "commit": localCommit, "ref": "main"}
		}, "invalid_argument", "takes its commit, not a ref"},
		{"the controller's host", at("https://kagent-controller.kagent.svc/FP/" + localCommit), "invalid_argument", "url must be"},
		{"the full cluster name", at("https://drydock-snapshots.kagent.svc.cluster.local/FP/" + localCommit), "invalid_argument", "url must be"},
		{"another namespace", at("https://drydock-snapshots.default.svc/FP/" + localCommit), "invalid_argument", "url must be"},
		{"a port", at(host + ":8443/FP/" + localCommit), "invalid_argument", "url must be"},
		{"a suffix on the host", at(host + ".example.com/FP/" + localCommit), "invalid_argument", "url must be"},
		{"http", at("http://drydock-snapshots.kagent.svc/FP/" + localCommit), "invalid_argument", "url must be"},
		{"a trailing slash", at(host + "/FP/" + localCommit + "/"), "invalid_argument", "url must be"},
		{"a longer path", at(host + "/FP/" + localCommit + "/" + localCommit), "invalid_argument", "url must be"},
		{"dots in the path", at(host + "/FP/../" + localCommit), "invalid_argument", "url must be"},
		{"a short fingerprint", at(host + "/0123456789abcde/" + localCommit), "invalid_argument", "url must be"},
		{"upper-case hex", func(e *localEnv) map[string]any {
			return map[string]any{"url": snapshotURLPrefix + e.mine + "/" + upper, "commit": upper}
		}, "invalid_argument", "url must be"},
		{"a 64-hex commit", func(e *localEnv) map[string]any {
			long := strings.Repeat("a", 64)
			return map[string]any{"url": snapshotURLPrefix + e.mine + "/" + long, "commit": long}
		}, "invalid_argument", "url must be"},
		{"a snapshot the store does not hold", func(e *localEnv) map[string]any {
			e.store.expire()
			return e.arg()
		}, "workspace_not_found", "Run drydock-snapshot again, the preview and then --send"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newLocalEnv(t)
			ws := tc.ws(e)
			res := e.call(e.session(testTokenA), "prepare_invoke", e.prepareArgs(ws))
			assertFailure(t, res, tc.code)
			assert.Contains(t, resultText(t, res), tc.text)
			assert.NotContains(t, resultText(t, res), "ddm-")
			if tc.name != "a snapshot the store does not hold" {
				assert.Empty(t, e.store.requests(), "the store is not asked")
			}
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.originRequests())
		})
	}
}

// A message ID that binds the workspace is not enough: invoke_agent checks again.
func TestSnapshotWorkspaceInvokeChecksAgain(t *testing.T) {
	t.Parallel()
	mint := func(e *localEnv, ws workspaceInput) prepareInvokeOutput {
		id, _, _, _, err := mintAsyncMessageID(wsNow, e.edge.publicOrigin, makeTestIdentity(testSubject, testTokenA+"-uid"),
			agentRef{agentNamespace, "sample"}, workspaceScope(ws, e.edge.definitions["sample"]), wsMessage)
		require.NoError(e.t, err)
		return prepareInvokeOutput{MessageID: id}
	}
	for _, tc := range []struct {
		name string
		ws   func(*localEnv) workspaceInput
		code string
	}{
		{"expired since prepare", func(e *localEnv) workspaceInput {
			e.store.expire()
			return workspaceInput{URL: e.url, Commit: localCommit}
		}, "workspace_not_found"},
		{"another caller's", func(e *localEnv) workspaceInput {
			fp := callerFingerprint(e.wsEnv, testTokenB, testOther)
			e.store.hold(fp)
			return workspaceInput{URL: snapshotURLPrefix + fp + "/" + localCommit, Commit: localCommit}
		}, "workspace_not_found"},
		{"a commit that is not the last segment", func(e *localEnv) workspaceInput {
			return workspaceInput{URL: e.url, Commit: testRepoCommit}
		}, "invalid_argument"},
		{"the store fails", func(e *localEnv) workspaceInput {
			e.store.meta = reply(http.StatusInternalServerError, "boom")
			return workspaceInput{URL: e.url, Commit: localCommit}
		}, "workspace_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newLocalEnv(t)
			ws := tc.ws(e)
			prep := mint(e, ws)
			res := e.call(e.session(testTokenA), "invoke_agent", invokeArgs(prep, map[string]any{"url": ws.URL, "commit": ws.Commit}))
			assertFailure(t, res, tc.code)
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.originRequests())
		})
	}
}

func TestSnapshotStoreErrors(t *testing.T) {
	t.Parallel()
	// Where a redirect leads, so that following one would look like success.
	elsewhere := httptest.NewServer(reply(http.StatusOK, `{"files":1,"bytes":1}`))
	t.Cleanup(elsewhere.Close)
	for _, tc := range []struct {
		name string
		meta http.HandlerFunc
	}{
		{"a server error", reply(http.StatusInternalServerError, serverText)},
		{"an answer that is not JSON", reply(http.StatusOK, serverText)},
		{"negative numbers", reply(http.StatusOK, `{"files":-1,"bytes":1}`)},
		{"an answer too long", reply(http.StatusOK, `{"files":1,"bytes":1,"x":"`+strings.Repeat("x", maxStoreReply)+`"}`)},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
		}},
		{"a broken answer", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("{"))
		}},
		{"a dropped connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, logs := captureLogger()
			e := newLocalEnv(t, func(c *Config) { c.Logger = logger })
			e.store.meta = tc.meta
			res := e.call(e.session(testTokenA), "prepare_invoke", e.prepareArgs(e.arg()))
			assertFailure(t, res, "workspace_unresolved")
			assert.NotContains(t, resultText(t, res), serverText)
			assert.Contains(t, logs.String(), `"op":"`+opSnapshotMeta+`"`)
			assert.NotContains(t, logs.String(), serverText)
			e.assertNothingSentOrWritten()
		})
	}
}

// With no store the filter has no snapshot form: the URL is a foreign one, everywhere.
func TestSnapshotWorkspaceWithoutStore(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	noGitHub(e)
	url := snapshotURLPrefix + callerFingerprint(e, testTokenA, testSubject) + "/" + localCommit
	ws := map[string]any{"url": url, "commit": localCommit}
	s := e.session(testTokenA)
	prepare := func(ws map[string]any) *mcp.CallToolResult {
		return e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": ws})
	}
	res := prepare(ws)
	assertFailure(t, res, "invalid_argument")
	foreign := prepare(map[string]any{"url": "https://gitlab.com/a/b", "commit": localCommit})
	assert.Equal(t, resultText(t, foreign), resultText(t, res))
	prep := prepareInvokeOutput{MessageID: "ddm-none", PrincipalFingerprint: "0123456789abcdef", ContentSHA256: contentSHA256(wsMessage)}
	assertFailure(t, e.call(s, "invoke_agent", invokeArgs(prep, ws)), "invalid_argument")
	assertFailure(t, e.call(s, "find_invocation", (&localEnv{wsEnv: e}).findArgs(prep, ws)), "invalid_argument")
	e.assertNothingSentOrWritten()
}

// A run holds its files: what follows it does not ask the store, and keeps working without one.
func TestSnapshotRunOutlivesSnapshot(t *testing.T) {
	t.Parallel()
	seed := func(e *localEnv) string {
		run := runAgentName(e.mine, "sample", e.url, localCommit, false)
		e.kube.put(run, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true, spec: thinSpec("sample", e.url, localCommit, "", false)})
		return run
	}

	t.Run("invoke with the Agent present, and find_invocation", func(t *testing.T) {
		t.Parallel()
		e := newLocalEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, e.arg())
		run := seed(e)
		e.store.expire()
		res := e.call(s, "invoke_agent", invokeArgs(prep, e.arg()))
		require.False(t, res.IsError, "%+v", res)
		e.ctrl.reads.addSession(findTestSession{id: "sess-1", ownerToken: testTokenA, agent: "kagent/" + run, state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339)})
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", wsMessage)}})
		found := e.call(s, "find_invocation", e.findArgs(prep, e.arg()))
		require.False(t, found.IsError, "%+v", found)
		assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, found).TaskID)
		assert.Len(t, e.store.requests(), 1, "only prepare asked")
		assert.Zero(t, e.originRequests())
	})

	for _, withStore := range []bool{true, false} {
		name := "a session is continued with no snapshot left"
		if !withStore {
			name = "a session is continued with the store no longer configured"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newLocalEnv(t, func(c *Config) {
				if !withStore {
					c.SnapshotStore = ""
				}
			})
			e.store.expire()
			run := seed(e)
			e.seedSessionOf(run)
			s := e.session(testTokenA)
			cont := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
			res := e.call(s, "prepare_invoke", cont)
			require.False(t, res.IsError, "%+v", res)
			prep := decodeStructured[prepareInvokeOutput](t, res)
			cont["message_id"], cont["return_immediately"] = prep.MessageID, true
			sent := e.call(s, "invoke_agent", cont)
			require.False(t, sent.IsError, "%+v", sent)
			assert.Empty(t, e.store.requests())
			assert.Zero(t, e.originRequests())
		})
	}
}

// seedSessionOf gives caller A the session "sess-run" on the run.
func (e *localEnv) seedSessionOf(run string) {
	e.ctrl.reads.addSession(findTestSession{
		id: "sess-run", ownerToken: testTokenA, agent: "kagent/" + run, state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339),
	})
	e.ctrl.sends.onListTasks = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
		writeResult(w, req.ID, map[string]any{"tasks": []taskRef{{ID: "task-run", ContextID: "sess-run"}}})
		return true
	}
	e.ctrl.sends.onGetTask = func(w http.ResponseWriter, req rpcRequest, _ string) bool {
		writeResult(w, req.ID, taskRef{ID: "task-run", ContextID: "sess-run"})
		return true
	}
}

func TestSnapshotRunsAreListedToTheirCallerOnly(t *testing.T) {
	t.Parallel()
	for _, withStore := range []bool{true, false} {
		t.Run(map[bool]string{true: "with a store", false: "with the store no longer configured"}[withStore], func(t *testing.T) {
			t.Parallel()
			e := newRunsEnv(t, func(c *Config) {
				if withStore {
					c.SnapshotStore = "http://store.fixture.test"
				}
			})
			url := snapshotURLPrefix + callerFingerprint(e.wsEnv, testTokenA, testSubject) + "/" + localCommit
			run := e.addRun(testTokenA, "sample", url, localCommit)
			e.addRunSession(testTokenA, run, "run-local", ready)
			assert.Equal(t, []string{"run-local"}, e.list(testTokenA, nil).runIDs(t))
			assert.NotContains(t, mustJSON(t, e.list(testTokenB, nil).result(t)), "run-local")
			assert.Zero(t, e.originRequests())
		})
	}
}

// list_runs shows a run on a folder with the workspace it was given, and asks neither the store nor GitHub.
func TestSnapshotRunsInListRuns(t *testing.T) {
	t.Parallel()
	for _, withStore := range []bool{true, false} {
		t.Run(map[bool]string{true: "with a store", false: "with the store no longer configured"}[withStore], func(t *testing.T) {
			t.Parallel()
			store := newFakeStore(t)
			e := newListRunsEnv(t, func(c *Config) {
				if withStore {
					c.SnapshotStore = store.url
				}
			})
			noGitHub(e.wsEnv)
			prefix := snapshotURLPrefix + callerFingerprint(e.wsEnv, testTokenA, testSubject) + "/"
			started, waiting := prefix+localCommit, prefix+otherCommit
			e.add(testTokenA, "local", "kagent/"+e.addAgent("sample", started, localCommit), 1, "TASK_STATE_COMPLETED")
			pending := e.addAgent("sample", waiting, otherCommit, notReady)

			got := e.listRuns(testTokenA)
			require.False(t, got.res.IsError, "%+v", got.res)
			require.Equal(t, []string{"local"}, got.sessions())
			assert.Equal(t, "sample", got.list.Runs[0].Agent.Name)
			assert.Equal(t, &workspaceInput{URL: started, Commit: localCommit}, got.list.Runs[0].Workspace)
			require.Equal(t, []string{pending}, got.preparing())
			assert.Equal(t, workspaceInput{URL: waiting, Commit: otherCommit}, got.list.Preparing[0].Workspace)

			other := e.listRuns(testTokenB)
			require.False(t, other.res.IsError, "%+v", other.res)
			assert.Empty(t, other.sessions())
			assert.Empty(t, other.preparing())
			assert.Empty(t, store.requests())
			assert.Zero(t, e.originRequests())
		})
	}
}

func TestSnapshotRunNeverReady(t *testing.T) {
	t.Parallel()
	e := newLocalEnv(t)
	s := e.session(testTokenA)
	prep := e.prepare(s, e.arg())
	e.kube.put(prep.RunAgent, &clusterAgent{uid: "uid-old", created: e.clock.now().Add(-6 * time.Minute), spec: thinSpec("sample", e.url, localCommit, "", false)})
	res := e.call(s, "invoke_agent", invokeArgs(prep, e.arg()))
	assertFailure(t, res, "workspace_failed")
	assert.Contains(t, resultText(t, res), "The snapshot may have expired, or the worker pool was full")
	assert.NotContains(t, resultText(t, res), "repository")
	assert.Zero(t, e.ctrl.sends.sendCount.Load())
}

func TestSnapshotWorkspaceRouted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		ws    func(url string) map[string]any
		code  string
		calls int
	}{
		{"the filter chooses the agent", func(url string) map[string]any { return map[string]any{"url": url, "commit": localCommit} }, "", 1},
		{"a ref is refused before the model", func(url string) map[string]any { return map[string]any{"url": url, "ref": "main"} }, "invalid_argument", 0},
		{"a wrong commit is refused before the model", func(url string) map[string]any { return map[string]any{"url": url, "commit": testRepoCommit} }, "invalid_argument", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newFakeStore(t)
			e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout, func(c *Config) { c.SnapshotStore = store.url })
			noGitHub(e.wsEnv)
			fp := callerFingerprint(e.wsEnv, testTokenA, testSubject)
			store.hold(fp)
			res := e.route(e.session(testTokenA), routeMessage, tc.ws(snapshotURLPrefix+fp+"/"+localCommit))
			assert.Equal(t, tc.calls, e.gw.calls())
			if tc.code != "" {
				assertFailure(t, res, tc.code)
				return
			}
			require.False(t, res.IsError, "%+v", res)
			prep := decodeStructured[prepareInvokeOutput](t, res)
			assert.True(t, prep.Local)
			assert.Equal(t, "review", prep.Agent.Name)
			assert.Zero(t, e.originRequests())
		})
	}
}

func TestSnapshotWorkspaceIsDescribed(t *testing.T) {
	t.Parallel()
	const sentence = "For a folder on your computer, run drydock-snapshot there and pass the workspace that its --send prints."
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   bool
	}{
		{"with a store", func(c *Config) { c.SnapshotStore = "http://store.fixture.test" }, true},
		{"without a store", func(*Config) {}, false},
		{"with a store and no runs", func(c *Config) { c.SnapshotStore, c.Runs = "http://store.fixture.test", nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, tc.mutate)
			tools, err := e.session(testTokenA).ListTools(t.Context(), nil)
			require.NoError(t, err)
			said := map[string]bool{}
			for _, tool := range tools.Tools {
				said[tool.Name] = strings.Contains(tool.Description, sentence)
			}
			assert.Equal(t, tc.want, said["prepare_invoke"])
			assert.Equal(t, tc.want, said["invoke_agent"])
			assert.False(t, said["find_invocation"])
		})
	}
}

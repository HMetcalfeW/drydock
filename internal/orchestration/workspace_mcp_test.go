package orchestration

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wsMessage = "perform a security review"

var wsNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// wsKube is a kagent Agent API that holds any number of Agents by name.
type wsKube struct {
	mu     sync.Mutex
	clock  *fakeClock
	events *eventLog
	agents map[string]*clusterAgent
	// canaryStatus and canaryBody answer the dry-run create; a non-zero createStatus answers the real create
	// with createBody instead of installing the Agent; a non-zero getStatus fails every read.
	canaryStatus int
	canaryBody   string
	createStatus int
	createBody   string
	getStatus    int
	// A non-zero listStatus answers every list of the collection with listBody.
	listStatus int
	listBody   string
	// onList, when set, runs on each list of the collection, before it is answered.
	onList     func()
	deletedUID string
	// canaries is the spec of each dry-run create.
	canaries []any
}

func (k *wsKube) put(name string, a *clusterAgent) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.agents[name] = a
}

func (k *wsKube) has(name string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.agents[name] != nil
}

func (k *wsKube) drop(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.agents, name)
}

func (k *wsKube) setAllReady() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, a := range k.agents {
		a.ready = true
	}
}

func (k *wsKube) spec(name string) any {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.agents[name].spec
}

func (k *wsKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	write := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body) //nolint:gosec // a test server echoes its own fixture text
	}
	body, _ := io.ReadAll(r.Body)
	name := strings.TrimPrefix(r.URL.Path, agentsPath+"/")
	switch {
	case r.Method == http.MethodPost && r.URL.RawQuery == "dryRun=All":
		k.events.add("canary")
		var obj struct {
			Spec any `json:"spec"`
		}
		_ = json.Unmarshal(body, &obj)
		k.canaries = append(k.canaries, obj.Spec)
		write(k.canaryStatus, k.canaryBody)
	case r.Method == http.MethodPost:
		k.events.add("create")
		var obj struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec any `json:"spec"`
		}
		_ = json.Unmarshal(body, &obj)
		if k.createStatus != 0 {
			write(k.createStatus, k.createBody)
			return
		}
		k.agents[obj.Metadata.Name] = &clusterAgent{uid: "uid-created", created: k.clock.now().Truncate(time.Second), spec: obj.Spec}
		write(http.StatusCreated, `{}`)
	case r.Method == http.MethodGet && r.URL.Path == agentsPath:
		k.events.add("list")
		if k.onList != nil {
			k.onList()
		}
		if k.listStatus != 0 {
			write(k.listStatus, k.listBody)
			return
		}
		items := []json.RawMessage{}
		for _, n := range slices.Sorted(maps.Keys(k.agents)) {
			a := k.agents[n]
			items = append(items, json.RawMessage(agentObjectWith(n, a.uid, a.created, a.changed, a.deleting, a.everReady || a.ready, &a.ready, a.spec)))
		}
		data, _ := json.Marshal(map[string]any{"metadata": map[string]any{}, "items": items})
		write(http.StatusOK, string(data))
	case r.Method == http.MethodGet:
		k.events.add("get")
		switch a := k.agents[name]; {
		case k.getStatus != 0:
			write(k.getStatus, statusBody(k.getStatus, "InternalError", "boom"))
		case a == nil:
			write(http.StatusNotFound, statusBody(404, "NotFound", "not found"))
		default:
			write(http.StatusOK, agentObjectWith(name, a.uid, a.created, a.changed, a.deleting, a.everReady || a.ready, &a.ready, a.spec))
		}
	case r.Method == http.MethodDelete:
		var opts struct {
			Preconditions struct {
				UID string `json:"uid"`
			} `json:"preconditions"`
		}
		_ = json.Unmarshal(body, &opts)
		k.events.add("delete")
		k.deletedUID = opts.Preconditions.UID
		delete(k.agents, name)
		write(http.StatusOK, `{}`)
	default:
		write(http.StatusNotFound, statusBody(404, "NotFound", "not found"))
	}
}

// wsController is the controller: MCP reads and the session store on /mcp, A2A everywhere else.
type wsController struct {
	reads *findTestController
	sends *asyncTestController
}

func (c *wsController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/mcp" {
		c.reads.ServeHTTP(w, r)
		return
	}
	c.sends.ServeHTTP(w, r)
}

// wsEnv is a filter that may run requests on per-request Agents, with a fake controller, API server, GitHub
// and clock.
type wsEnv struct {
	t      *testing.T
	kube   *wsKube
	clock  *fakeClock
	events *eventLog
	ctrl   *wsController
	edge   *filter
	// github is the answer to the commit check and size the one to the size check; swap them with setGitHub
	// and setSize.
	github atomic.Pointer[http.HandlerFunc]
	size   atomic.Pointer[http.HandlerFunc]
}

func (e *wsEnv) setSize(h http.HandlerFunc) { e.size.Store(&h) }

func (e *wsEnv) setGitHub(h http.HandlerFunc) { e.github.Store(&h) }

func gitHubServes() http.HandlerFunc { return reply(http.StatusOK, pkt("shallow-info\n")) }
func gitHubMissing() http.HandlerFunc {
	return reply(http.StatusOK, pkt("ERR upload-pack: not our ref\n"))
}

func newWSEnv(t *testing.T, mutate ...func(*Config)) *wsEnv {
	t.Helper()
	e := &wsEnv{t: t, events: &eventLog{}, clock: &fakeClock{t: time.Now().Truncate(time.Second)}}
	e.kube = &wsKube{
		clock: e.clock, events: e.events, agents: map[string]*clusterAgent{},
		canaryStatus: http.StatusUnprocessableEntity, canaryBody: policyDenial("found: labels"),
	}
	// A wait that sleeps once finds the Agent Ready.
	e.clock.onSleep = func(int) { e.kube.setAllReady() }
	kubeSrv := httptest.NewTLSServer(e.kube)
	t.Cleanup(kubeSrv.Close)
	api, err := NewAgentAPI(kubeSrv.Client(), kubeSrv.URL, func() (string, error) { return testKubeToken, nil })
	require.NoError(t, err)
	e.setGitHub(gitHubServes())
	e.setSize(gitHubSize())
	gh := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSizeRequest(r) {
			e.events.add("size")
			(*e.size.Load())(w, r)
			return
		}
		e.events.add("github")
		(*e.github.Load())(w, r)
	}))
	t.Cleanup(gh.Close)
	// raw.githubusercontent.com: the size handler answers it too.
	raw := httptest.NewTLSServer(asRaw(func(w http.ResponseWriter, r *http.Request) {
		e.events.add("raw")
		(*e.size.Load())(w, r)
	}))
	t.Cleanup(raw.Close)

	e.ctrl = &wsController{reads: newFindTestController(t), sends: newAsyncTestController(t)}
	cfg := fixtureConfig()
	cfg.Definitions = map[string]Definition{"sample": {Model: "claude-sonnet-5-5", Provider: "mock"}}
	cfg.WorkspaceAgents = []string{"sample"}
	cfg.Runs = api
	for _, m := range mutate {
		m(&cfg)
	}
	h, err := New(cfg, fixtureReview, "http://controller.fixture.test", contextAwareClient(e.ctrl))
	require.NoError(t, err)
	e.edge = h.(*filter)
	e.edge.now = func() time.Time { return wsNow }
	if e.edge.runs != nil {
		e.edge.runs.commits = unhurried(newCommitCheckerAt(gh.URL, gh.URL, raw.URL, gh.Client().Transport))
		e.edge.runs.now, e.edge.runs.sleep = e.clock.now, e.clock.sleep
	}
	return e
}

func (e *wsEnv) session(token string) *mcp.ClientSession { return connectFixture(e.t, e.edge, token) }

func (e *wsEnv) call(s *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	e.t.Helper()
	res, err := s.CallTool(e.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(e.t, err)
	return res
}

func wsArg() map[string]any { return map[string]any{"url": testRepoURL, "commit": testRepoCommit} }

func agentArg(name string) map[string]any {
	return map[string]any{"namespace": agentNamespace, "name": name}
}

func (e *wsEnv) prepare(s *mcp.ClientSession, ws map[string]any) prepareInvokeOutput {
	e.t.Helper()
	args := map[string]any{"agent": agentArg("sample"), "message": wsMessage}
	if ws != nil {
		args["workspace"] = ws
	}
	res := e.call(s, "prepare_invoke", args)
	require.False(e.t, res.IsError, "%+v", res)
	return decodeStructured[prepareInvokeOutput](e.t, res)
}

func invokeArgs(prep prepareInvokeOutput, ws map[string]any) map[string]any {
	args := map[string]any{
		"agent": agentArg("sample"), "message": wsMessage, "message_id": prep.MessageID, "return_immediately": true,
	}
	if ws != nil {
		args["workspace"] = ws
	}
	return args
}

func (e *wsEnv) invoke(s *mcp.ClientSession, prep prepareInvokeOutput) *mcp.CallToolResult {
	e.t.Helper()
	return e.call(s, "invoke_agent", invokeArgs(prep, wsArg()))
}

// writes counts the calls that change or probe the cluster.
func (e *wsEnv) writes() int {
	return e.events.count("create") + e.events.count("canary") + e.events.count("delete")
}

func (e *wsEnv) runName(prep prepareInvokeOutput) string {
	return runAgentName(prep.PrincipalFingerprint, "sample", testRepoURL, testRepoCommit, false)
}

// sent returns the message IDs and paths of every SendMessage the controller received.
func (e *wsEnv) sent() (ids, paths []string) {
	e.ctrl.sends.mu.Lock()
	defer e.ctrl.sends.mu.Unlock()
	for _, c := range e.ctrl.sends.a2aCalls {
		if c.method != "SendMessage" {
			continue
		}
		var p sendMessage
		_ = json.Unmarshal(c.params, &p)
		ids, paths = append(ids, p.Message.ID), append(paths, c.path)
	}
	return ids, paths
}

func (e *wsEnv) assertNothingSentOrWritten() {
	e.t.Helper()
	assert.Zero(e.t, e.ctrl.sends.sendCount.Load(), "nothing may be sent")
	assert.Zero(e.t, e.writes(), "nothing may be created, probed or deleted")
}

func assertFailure(t *testing.T, res *mcp.CallToolResult, code string) {
	t.Helper()
	assert.True(t, res.IsError)
	assert.Equal(t, code, res.Meta[kagentErrorCode])
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			for _, secret := range []string{testKubeToken, testTokenA, testTokenB, "drydock-agents", "quota: "} {
				assert.NotContains(t, text.Text, secret, "no credential or server text reaches the caller")
			}
		}
	}
}

func TestWorkspaceBindVectorsPinned(t *testing.T) {
	t.Parallel()
	// Vectors computed with SHA-256 over the plan's byte layout before this change, so a refactor of the
	// bind cannot move an in-flight receipt.
	hash := contentSHA256("review this patch")
	require.Equal(t, "46305d9996fb1855b0018fb5450b57d9be06c40abe0c48903b76881b3a85148f", hash)
	const fp, epoch, nonce = "0123456789abcdef", "1766000000", "00112233445566778899aabbccddeeff"
	for _, tc := range []struct{ name, scope, want string }{
		{"fresh", sessionScope(""), "c5cb133b2f8d83c7"},
		{"session", sessionScope("session-a"), "b00f2f39324f9e0a"},
		{"workspace", workspaceScope(workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, Definition{Model: "claude-sonnet-5-5", Provider: "anthropic"}), "320f702507de0117"},
		{"a snapshot", workspaceScope(workspaceInput{URL: snapshotURLPrefix + fp + "/90e435c42d21b363c29b80363048f0c1998cbb42", Commit: "90e435c42d21b363c29b80363048f0c1998cbb42"}, Definition{Model: "claude-sonnet-5-5", Provider: "anthropic"}), "6895e0fb8dc2d262"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, asyncBindingHex(fp, epoch, nonce, "kagent/review", tc.scope, hash))
		})
	}
}

func TestWorkspaceBindCoversEveryInput(t *testing.T) {
	t.Parallel()
	id := makeTestIdentity(testSubject, testTokenA+"-uid")
	in := workspaceInput{URL: testRepoURL, Commit: testRepoCommit}
	def := Definition{Model: "m", Provider: "mock"}
	agent := agentRef{agentNamespace, "sample"}
	msgID, _, _, _, err := mintAsyncMessageID(wsNow, "https://o.example.test", id, agent, workspaceScope(in, def), wsMessage)
	require.NoError(t, err)
	valid := func(in workspaceInput, d Definition) bool {
		return validateAsyncMessageID(msgID, wsNow, "https://o.example.test", id, agent, workspaceScope(in, d), wsMessage)
	}
	assert.True(t, valid(in, def))
	for _, tc := range []struct {
		name string
		in   workspaceInput
		def  Definition
	}{
		{"url", workspaceInput{URL: "https://github.com/octocat/Spoon-Knife", Commit: in.Commit}, def},
		{"commit", workspaceInput{URL: in.URL, Commit: strings.Repeat("a", 40)}, def},
		{"model", in, Definition{Model: "other", Provider: def.Provider}},
		{"provider", in, Definition{Model: def.Model, Provider: "anthropic"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.False(t, valid(tc.in, tc.def))
		})
	}
	assert.False(t, validateAsyncMessageID(msgID, wsNow, "https://o.example.test", id, agent, sessionScope(""), wsMessage),
		"a workspace receipt is not a fresh receipt")
}

func TestWorkspacePrepare(t *testing.T) {
	t.Run("the receipt covers the repository, the commit, the destination and the Agent's name", func(t *testing.T) {
		e := newWSEnv(t)
		prep := e.prepare(e.session(testTokenA), wsArg())
		assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, prep.Workspace)
		assert.Equal(t, e.runName(prep), prep.RunAgent)
		assert.Regexp(t, `^dd-run-[0-9a-f]{20}$`, prep.RunAgent)
		assert.Equal(t, "verified", prep.CommitCheck)
		assert.Equal(t, "claude-sonnet-5-5", prep.Model)
		assert.Equal(t, "mock", prep.Provider)
		assert.Equal(t, agentRef{agentNamespace, "sample"}, prep.Agent)
		assert.Equal(t, "fresh", prep.SessionMode)
		assert.Equal(t, 1, e.events.count("github"))
		assert.Equal(t, 1, e.events.count("size"))
		assert.Equal(t, "within_limit", prep.SizeCheck)
		e.assertNothingSentOrWritten()
		assert.Zero(t, e.events.count("get"), "prepare is read-only: it never touches the cluster")
	})
	t.Run("a plain receipt names the destination of a declared agent only", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		plain := e.prepare(s, nil)
		assert.Equal(t, "mock", plain.Provider)
		assert.Nil(t, plain.Workspace)
		assert.Empty(t, plain.RunAgent)
		assert.Empty(t, plain.CommitCheck)
		other := decodeStructured[prepareInvokeOutput](t, e.call(s, "prepare_invoke",
			map[string]any{"agent": agentArg("review"), "message": wsMessage}))
		assert.Empty(t, other.Model)
		assert.Empty(t, other.Provider)
		assert.Zero(t, e.events.count("github"), "no workspace, no GitHub call")
	})
	t.Run("an unanswered or odd GitHub check is unverified, not a refusal", func(t *testing.T) {
		e := newWSEnv(t)
		e.setGitHub(reply(http.StatusInternalServerError, "boom"))
		assert.Equal(t, "unverified", e.prepare(e.session(testTokenA), wsArg()).CommitCheck)
	})
	t.Run("a commit GitHub does not serve is workspace_not_found and nothing else happens", func(t *testing.T) {
		e := newWSEnv(t)
		e.setGitHub(gitHubMissing())
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
		assertFailure(t, res, "workspace_not_found")
		e.assertNothingSentOrWritten()
	})
	t.Run("refusals touch neither GitHub nor the cluster", func(t *testing.T) {
		bad := func(url, commit string) map[string]any { return map[string]any{"url": url, "commit": commit} }
		for _, tc := range []struct {
			name string
			args map[string]any
			code string
		}{
			{"http", map[string]any{"workspace": bad("http://github.com/o/r", testRepoCommit)}, "invalid_argument"},
			{"another host", map[string]any{"workspace": bad("https://gitlab.com/o/r", testRepoCommit)}, "invalid_argument"},
			{"a dot git suffix", map[string]any{"workspace": bad(testRepoURL+".git", testRepoCommit)}, "invalid_argument"},
			{"a trailing slash", map[string]any{"workspace": bad(testRepoURL+"/", testRepoCommit)}, "invalid_argument"},
			{"a short commit", map[string]any{"workspace": bad(testRepoURL, "7fd1a60")}, "invalid_argument"},
			{"an upper-case commit", map[string]any{"workspace": bad(testRepoURL, strings.ToUpper(testRepoCommit))}, "invalid_argument"},
			{"a branch", map[string]any{"workspace": bad(testRepoURL, "main")}, "invalid_argument"},
			{"an empty workspace", map[string]any{"workspace": bad("", "")}, "invalid_argument"},
			{"a session", map[string]any{"workspace": wsArg(), "agent": nil, "session_id": "sess-run"}, "invalid_argument"},
			{"an agent that takes no workspace", map[string]any{"workspace": wsArg(), "agent": agentArg("review")}, "permission_denied"},
			{"a per-request agent named by the caller", map[string]any{"workspace": wsArg(), "agent": agentArg(testRunName)}, "permission_denied"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newWSEnv(t)
				args := map[string]any{"agent": agentArg("sample"), "message": wsMessage}
				for k, v := range tc.args {
					if v == nil {
						delete(args, k)
						continue
					}
					args[k] = v
				}
				assertFailure(t, e.call(e.session(testTokenA), "prepare_invoke", args), tc.code)
				e.assertNothingSentOrWritten()
				assert.Zero(t, e.events.count("github"))
			})
		}
	})
	t.Run("the workspace shape is closed: an extra key or a missing one never gets as far as a handler", func(t *testing.T) {
		for name, ws := range map[string]map[string]any{
			"a credential key": {"url": testRepoURL, "commit": testRepoCommit, "token": "x"},
			"no commit":        {"url": testRepoURL},
			"no url":           {"commit": testRepoCommit},
		} {
			t.Run(name, func(t *testing.T) {
				e := newWSEnv(t)
				res, err := e.session(testTokenA).CallTool(t.Context(), &mcp.CallToolParams{
					Name: "prepare_invoke", Arguments: map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": ws},
				})
				assert.True(t, err != nil || res.IsError)
				e.assertNothingSentOrWritten()
				assert.Zero(t, e.events.count("github"))
			})
		}
	})
	t.Run("a second caller gets another Agent for the same inputs", func(t *testing.T) {
		e := newWSEnv(t)
		a, b := e.prepare(e.session(testTokenA), wsArg()), e.prepare(e.session(testTokenB), wsArg())
		assert.NotEqual(t, a.PrincipalFingerprint, b.PrincipalFingerprint)
		assert.NotEqual(t, a.RunAgent, b.RunAgent)
	})
}

func TestWorkspaceInvoke(t *testing.T) {
	t.Run("creates the Agent, waits for Ready and sends exactly once under the prepared ID", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		res := e.invoke(s, prep)
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, asyncTaskResult{
			Kind: "task", SessionID: "session-async-1", ContextID: "session-async-1", TaskID: "task-async-1",
			MessageID: prep.MessageID, State: "TASK_STATE_SUBMITTED",
		}, decodeStructured[asyncTaskResult](t, res))
		assert.Equal(t, 1, e.events.count("canary"))
		assert.Equal(t, 1, e.events.count("create"))
		assert.Zero(t, e.events.count("delete"))
		assert.Equal(t, 2, e.events.count("github"), "once at prepare and once before the create")
		wantSpec, err := json.Marshal(thinSpec("sample", testRepoURL, testRepoCommit, "", false))
		require.NoError(t, err)
		assert.JSONEq(t, string(wantSpec), mustJSON(t, e.kube.spec(prep.RunAgent)))
		ids, paths := e.sent()
		assert.Equal(t, []string{prep.MessageID}, ids)
		assert.Equal(t, []string{agentPathPrefix + prep.RunAgent}, paths)
		e.ctrl.sends.mu.Lock()
		assert.Equal(t, testTokenA, e.ctrl.sends.a2aCalls[0].token, "the caller's own bearer sends")
		e.ctrl.sends.mu.Unlock()
		assert.Zero(t, e.ctrl.reads.initCalls.Load(), "a fresh send needs no controller MCP session")
	})
	t.Run("a retry reuses the Agent and a second receipt reuses it too", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		require.False(t, e.invoke(s, prep).IsError)
		require.False(t, e.invoke(s, prep).IsError)
		assert.Equal(t, 1, e.events.count("create"), "no second Agent")
		assert.Equal(t, 1, e.events.count("canary"))
		assert.Equal(t, 2, e.events.count("github"), "an existing Agent is not checked again")
		again := e.prepare(s, wsArg())
		require.False(t, e.invoke(s, again).IsError)
		assert.Equal(t, 1, e.events.count("create"))
		ids, _ := e.sent()
		assert.Equal(t, []string{prep.MessageID, prep.MessageID, again.MessageID}, ids,
			"the same ID twice is the caller's repeat; the filter never mints or resends by itself")
	})
	t.Run("an Agent that is not Ready in time is workspace_preparing, with nothing sent and the Agent kept", func(t *testing.T) {
		e := newWSEnv(t)
		e.clock.onSleep = nil
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		res := e.invoke(s, prep)
		assertFailure(t, res, "workspace_preparing")
		assert.Equal(t, map[string]any{
			"kind": "preparing", "run_agent": prep.RunAgent, "message_id": prep.MessageID, "retry_after_seconds": float64(15),
		}, structuredMap(t, res))
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
		assert.True(t, e.kube.has(prep.RunAgent))
		assert.Zero(t, e.events.count("delete"))
		// The identical call, once the Agent is Ready, sends once under the same ID and creates nothing more.
		e.kube.setAllReady()
		require.False(t, e.invoke(s, prep).IsError)
		ids, _ := e.sent()
		assert.Equal(t, []string{prep.MessageID}, ids)
		assert.Equal(t, 1, e.events.count("create"))
	})
	t.Run("an Agent not Ready 5 minutes after creation is deleted by UID and nothing is sent", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		e.kube.put(prep.RunAgent, &clusterAgent{
			uid: "uid-old", created: e.clock.now().Add(-6 * time.Minute),
			spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false),
		})
		assertFailure(t, e.invoke(s, prep), "workspace_failed")
		assert.Equal(t, "uid-old", e.kube.deletedUID)
		assert.False(t, e.kube.has(prep.RunAgent))
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("a commit that stopped being served before the create is workspace_not_found", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		e.setGitHub(gitHubMissing())
		assertFailure(t, e.invoke(s, prep), "workspace_not_found")
		e.assertNothingSentOrWritten()
	})
	t.Run("cluster refusals have fixed texts, create nothing more and send nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			setup  func(*wsKube)
			code   string
			create int
		}{
			{"admission not enforcing", func(k *wsKube) { k.canaryStatus, k.canaryBody = http.StatusCreated, `{}` }, "failed_precondition", 0},
			{"the quota is full", func(k *wsKube) {
				k.createStatus, k.createBody = http.StatusForbidden, statusBody(403, "Forbidden", quotaMessage)
			}, "resource_exhausted", 1},
			{"the create is refused", func(k *wsKube) {
				k.createStatus, k.createBody = http.StatusForbidden, statusBody(403, "Forbidden", "denied by someone")
			}, "permission_denied", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newWSEnv(t)
				s := e.session(testTokenA)
				prep := e.prepare(s, wsArg())
				tc.setup(e.kube)
				assertFailure(t, e.invoke(s, prep), tc.code)
				assert.Equal(t, tc.create, e.events.count("create"))
				assert.Zero(t, e.ctrl.sends.sendCount.Load())
			})
		}
	})
	t.Run("an Agent under the name with another spec is a conflict: nothing is created, deleted or sent", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		e.kube.put(prep.RunAgent, &clusterAgent{uid: "uid-other", created: e.clock.now(), ready: true, spec: thinSpec("review", testRepoURL, testRepoCommit, "", false)})
		assertFailure(t, e.invoke(s, prep), "internal")
		e.assertNothingSentOrWritten()
	})
	t.Run("an API server failure is a backend error with nothing sent", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		e.kube.getStatus = http.StatusInternalServerError
		res := e.invoke(s, prep)
		assert.True(t, res.IsError)
		assert.NotContains(t, res.Meta, kagentErrorCode)
		e.assertNothingSentOrWritten()
	})
}

func TestWorkspaceInvokeRefusals(t *testing.T) {
	prepared := func(e *wsEnv, s *mcp.ClientSession) prepareInvokeOutput { return e.prepare(s, wsArg()) }
	for _, tc := range []struct {
		name string
		do   func(e *wsEnv, s *mcp.ClientSession, prep prepareInvokeOutput) *mcp.CallToolResult
		code string
	}{
		{"another repository than the receipt", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.call(s, "invoke_agent", invokeArgs(p, map[string]any{"url": "https://github.com/octocat/Spoon-Knife", "commit": testRepoCommit}))
		}, "invalid_argument"},
		{"another commit than the receipt", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.call(s, "invoke_agent", invokeArgs(p, map[string]any{"url": testRepoURL, "commit": strings.Repeat("b", 40)}))
		}, "invalid_argument"},
		{"no workspace for a receipt that had one", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.call(s, "invoke_agent", invokeArgs(p, nil))
		}, "invalid_argument"},
		{"a workspace for a receipt that had none", func(e *wsEnv, s *mcp.ClientSession, _ prepareInvokeOutput) *mcp.CallToolResult {
			return e.invoke(s, e.prepare(s, nil))
		}, "invalid_argument"},
		{"a model changed after prepare", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			e.edge.definitions["sample"] = Definition{Model: "claude-opus-5-6", Provider: "mock"}
			return e.invoke(s, p)
		}, "invalid_argument"},
		{"a provider changed after prepare", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			e.edge.definitions["sample"] = Definition{Model: "claude-sonnet-5-5", Provider: "anthropic"}
			return e.invoke(s, p)
		}, "invalid_argument"},
		{"another caller's receipt", func(e *wsEnv, _ *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.invoke(e.session(testTokenB), p)
		}, "invalid_argument"},
		{"a malformed workspace", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.call(s, "invoke_agent", invokeArgs(p, map[string]any{"url": "http://github.com/o/r", "commit": testRepoCommit}))
		}, "invalid_argument"},
		{"a synchronous call", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			args := invokeArgs(p, wsArg())
			delete(args, "return_immediately")
			return e.call(s, "invoke_agent", args)
		}, "invalid_argument"},
		{"a session", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			args := invokeArgs(p, wsArg())
			delete(args, "agent")
			args["session_id"] = "sess-run"
			return e.call(s, "invoke_agent", args)
		}, "invalid_argument"},
		{"an agent that takes no workspace", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			args := invokeArgs(p, wsArg())
			args["agent"] = agentArg("review")
			return e.call(s, "invoke_agent", args)
		}, "permission_denied"},
		{"a per-request agent named by the caller, asynchronously", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			args := invokeArgs(p, wsArg())
			args["agent"] = agentArg(p.RunAgent)
			return e.call(s, "invoke_agent", args)
		}, "permission_denied"},
		{"a per-request agent named by the caller, synchronously", func(e *wsEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
			return e.call(s, "invoke_agent", map[string]any{"agent": agentArg(p.RunAgent), "message": wsMessage})
		}, "permission_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newWSEnv(t)
			s := e.session(testTokenA)
			prep := prepared(e, s)
			assertFailure(t, tc.do(e, s, prep), tc.code)
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("get"), "a refused call never reaches ensure")
		})
	}
}

// seedRunSession gives caller A a session on the per-request Agent and, with present, the Agent itself.
func (e *wsEnv) seedRunSession(present bool) {
	const run = testRunName
	e.ctrl.reads.addSession(findTestSession{
		id: "sess-run", ownerToken: testTokenA, agent: "kagent/" + run, state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339),
	})
	e.ctrl.sends.onListTasks = func(w http.ResponseWriter, req rpcRequest, token string) bool {
		var p listTasks
		_ = json.Unmarshal(req.Params, &p)
		if token == testTokenA && p.ContextID == "sess-run" {
			writeResult(w, req.ID, map[string]any{"tasks": []taskRef{{ID: "task-run", ContextID: "sess-run"}}})
			return true
		}
		return false
	}
	e.ctrl.sends.onGetTask = func(w http.ResponseWriter, req rpcRequest, token string) bool {
		var p getTask
		_ = json.Unmarshal(req.Params, &p)
		if token == testTokenA && p.ID == "task-run" {
			writeResult(w, req.ID, taskRef{ID: "task-run", ContextID: "sess-run"})
			return true
		}
		return false
	}
	if present {
		e.kube.put(run, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true, spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false)})
	}
}

func TestWorkspaceContinuation(t *testing.T) {
	const run = testRunName
	cont := func(extra map[string]any) map[string]any {
		args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
		for k, v := range extra {
			args[k] = v
		}
		return args
	}
	t.Run("with the Agent present, prepare and the asynchronous send continue the session", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		s := e.session(testTokenA)
		res := e.call(s, "prepare_invoke", cont(nil))
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		assert.Equal(t, agentRef{agentNamespace, run}, prep.Agent, "the receipt names the per-request agent the session resolved to")
		assert.Equal(t, "continue", prep.SessionMode)
		assert.Empty(t, prep.Model)
		send := e.call(s, "invoke_agent", cont(map[string]any{"message_id": prep.MessageID, "return_immediately": true, "message": "and the tests?"}))
		require.False(t, send.IsError, "%+v", send)
		ids, paths := e.sent()
		assert.Equal(t, []string{prep.MessageID}, ids)
		assert.Equal(t, []string{agentPathPrefix + run}, paths)
		assert.Zero(t, e.writes(), "a continuation never creates")
	})
	t.Run("with the Agent gone every send path is workspace_gone and sends nothing", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		s := e.session(testTokenA)
		prep := decodeStructured[prepareInvokeOutput](t, e.call(s, "prepare_invoke", cont(nil)))
		e.kube.drop(run)
		assertFailure(t, e.call(s, "prepare_invoke", cont(nil)), "workspace_gone")
		assertFailure(t, e.call(s, "invoke_agent", cont(map[string]any{"message_id": prep.MessageID, "return_immediately": true, "message": "and the tests?"})), "workspace_gone")
		assertFailure(t, e.call(s, "invoke_agent", cont(nil)), "workspace_gone")
		e.ctrl.reads.mu.Lock()
		assert.NotContains(t, e.ctrl.reads.toolNames, "invoke_agent", "the synchronous path stops before the controller's invoke_agent")
		e.ctrl.reads.mu.Unlock()
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("the synchronous path reaches the controller when the Agent is present", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		_ = e.call(e.session(testTokenA), "invoke_agent", cont(nil))
		e.ctrl.reads.mu.Lock()
		defer e.ctrl.reads.mu.Unlock()
		assert.Contains(t, e.ctrl.reads.toolNames, "invoke_agent")
	})
	t.Run("an API server failure sends nothing", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		s := e.session(testTokenA)
		prep := decodeStructured[prepareInvokeOutput](t, e.call(s, "prepare_invoke", cont(nil)))
		e.kube.getStatus = http.StatusInternalServerError
		for _, args := range []map[string]any{cont(nil), cont(map[string]any{"message_id": prep.MessageID, "return_immediately": true})} {
			res := e.call(s, "invoke_agent", args)
			assert.True(t, res.IsError)
			assert.NotContains(t, res.Meta, kagentErrorCode)
		}
		res := e.call(s, "prepare_invoke", cont(nil))
		assert.True(t, res.IsError)
		assert.NotContains(t, res.Meta, kagentErrorCode)
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("a filter with no Kubernetes client treats every such session as gone, and still reads", func(t *testing.T) {
		e := newWSEnv(t, func(c *Config) { c.Runs = nil })
		e.seedRunSession(false)
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, "m-1", "task-run", "sess-run", "q")}})
		s := e.session(testTokenA)
		assertFailure(t, e.call(s, "prepare_invoke", cont(nil)), "workspace_gone")
		assert.False(t, e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize}).IsError)
	})
	t.Run("reads work with the Agent absent", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(false)
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, "m-1", "task-run", "sess-run", "q"), findAgentItem(1, "a")}})
		s := e.session(testTokenA)
		assert.False(t, e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize}).IsError)
		assert.False(t, e.call(s, "get_task", map[string]any{"session_id": "sess-run", "task_id": "task-run", "max_bytes": maxMCPResult}).IsError)
		assert.Zero(t, e.events.count("get"), "a read never asks the cluster whether the Agent exists")
	})
	t.Run("another caller cannot continue the session", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		res := e.call(e.session(testTokenB), "prepare_invoke", cont(nil))
		assertFailure(t, res, "not_found")
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("a session of an agent that is neither allowed nor generated is still refused", func(t *testing.T) {
		e := newWSEnv(t)
		e.ctrl.reads.addSession(findTestSession{id: "sess-run", ownerToken: testTokenA, agent: "kagent/private", state: "RUNTIME_STATE_READY"})
		assertFailure(t, e.call(e.session(testTokenA), "prepare_invoke", cont(nil)), "permission_denied")
	})
	t.Run("a caller cannot list sessions of a per-request agent by name", func(t *testing.T) {
		e := newWSEnv(t)
		res := e.call(e.session(testTokenA), "list_sessions", map[string]any{"agent": agentArg(run)})
		assertFailure(t, res, "permission_denied")
		assert.Zero(t, e.ctrl.reads.totalRequests.Load())
	})
}

func TestWorkspaceFindInvocation(t *testing.T) {
	findArgs := func(prep prepareInvokeOutput, ws map[string]any) map[string]any {
		args := map[string]any{
			"message_id": prep.MessageID, "agent": agentArg(prep.Agent.Name),
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
		}
		if ws != nil {
			args["workspace"] = ws
		}
		return args
	}
	seed := func(e *wsEnv, prep prepareInvokeOutput, session string) {
		e.ctrl.reads.addSession(findTestSession{
			id: session, ownerToken: testTokenA, agent: "kagent/" + e.runName(prep), state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339),
		})
		e.ctrl.reads.addTask(findTestTask{sessionID: session, taskID: "task-1", state: "TASK_STATE_WORKING",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", session, wsMessage)}})
	}
	t.Run("finds the one task of the derived per-request Agent, with the receipt's workspace", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		seed(e, prep, "sess-1")
		res := e.call(s, "find_invocation", findArgs(prep, wsArg()))
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, asyncTaskResult{Kind: "task", SessionID: "sess-1", ContextID: "sess-1", TaskID: "task-1", MessageID: prep.MessageID, State: "TASK_STATE_WORKING"},
			decodeStructured[asyncTaskResult](t, res))
		assert.Zero(t, e.writes())
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("without the workspace, with another commit or with another destination it is outcome_unknown", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		seed(e, prep, "sess-1")
		assertFailure(t, e.call(s, "find_invocation", findArgs(prep, nil)), "outcome_unknown")
		assertFailure(t, e.call(s, "find_invocation", findArgs(prep, map[string]any{"url": testRepoURL, "commit": strings.Repeat("c", 40)})), "outcome_unknown")
		assertFailure(t, e.call(e.session(testTokenB), "find_invocation", findArgs(prep, wsArg())), "outcome_unknown")
		e.edge.definitions["sample"] = Definition{Model: "claude-opus-5-6", Provider: "mock"}
		assertFailure(t, e.call(s, "find_invocation", findArgs(prep, wsArg())), "outcome_unknown")
	})
	t.Run("refusals", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		withSession := findArgs(prep, wsArg())
		withSession["session_id"] = "sess-1"
		assertFailure(t, e.call(s, "find_invocation", withSession), "invalid_argument")
		noDefinition := findArgs(prep, wsArg())
		noDefinition["agent"] = agentArg("review")
		assertFailure(t, e.call(s, "find_invocation", noDefinition), "permission_denied")
		byName := findArgs(prep, nil)
		byName["agent"] = agentArg(prep.RunAgent)
		assertFailure(t, e.call(s, "find_invocation", byName), "permission_denied")
		malformed := findArgs(prep, map[string]any{"url": "http://github.com/o/r", "commit": testRepoCommit})
		assertFailure(t, e.call(s, "find_invocation", malformed), "invalid_argument")
	})
	t.Run("a continuation receipt naming the per-request agent reconciles; another name does not", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		s := e.session(testTokenA)
		prep := decodeStructured[prepareInvokeOutput](t, e.call(s, "prepare_invoke", map[string]any{"session_id": "sess-run", "message": wsMessage}))
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-1", state: "TASK_STATE_COMPLETED",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-run", wsMessage)}})
		args := findArgs(prep, nil)
		args["session_id"] = "sess-run"
		res := e.call(s, "find_invocation", args)
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, res).TaskID)
		args["agent"] = agentArg("dd-run-ffffffffffffffffffff")
		assertFailure(t, e.call(s, "find_invocation", args), "outcome_unknown")
	})
}

func TestRunAgentsAreNotPublicA2A(t *testing.T) {
	e := newWSEnv(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, agentPathPrefix + testRunName},
		{http.MethodGet, agentPathPrefix + testRunName + cardSuffix},
		{http.MethodPost, agentPathPrefix + testRunName + cardSuffix},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := request(t, e.edge, tc.method, tc.path, testTokenA, `{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{}}`)
			assert.Equal(t, http.StatusNotFound, w.Code)
		})
	}
	assert.Zero(t, e.ctrl.sends.totalRequests.Load(), "no upstream call")
	assert.Zero(t, e.writes())
}

func TestA2ARequestReachesOnlyGeneratedNamesBeyondTheEndpoints(t *testing.T) {
	t.Parallel()
	var got atomic.Pointer[string]
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.Method + " " + r.URL.Path
		got.Store(&p)
		writeResult(w, json.RawMessage(`"x"`), map[string]any{})
	})
	h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", contextAwareClient(upstream))
	require.NoError(t, err)
	f := h.(*filter)
	for _, tc := range []struct {
		name, method, path string
		reaches            bool
	}{
		{"a generated name", http.MethodPost, agentPathPrefix + testRunName, true},
		{"a release agent", http.MethodPost, agentPathPrefix + "review", true},
		{"a card of a generated name", http.MethodGet, agentPathPrefix + testRunName + cardSuffix, false},
		{"a GET of a generated name", http.MethodGet, agentPathPrefix + testRunName, false},
		{"a short hash", http.MethodPost, agentPathPrefix + "dd-run-9dc0663f717cd8d7862", false},
		{"a long hash", http.MethodPost, agentPathPrefix + testRunName + "0", false},
		{"upper case", http.MethodPost, agentPathPrefix + "dd-run-9DC0663F717CD8D78621", false},
		{"a sub-path", http.MethodPost, agentPathPrefix + testRunName + "/x", false},
		{"another namespace", http.MethodPost, "/agents/other/" + testRunName, false},
		{"an unlisted agent", http.MethodPost, agentPathPrefix + "private", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got.Store(nil)
			var body []byte
			if tc.method == http.MethodPost {
				body = []byte(`{"jsonrpc":"2.0","id":"1","method":"SendMessage"}`)
			}
			_, _, err := f.a2aRequest(context.Background(), "test", tc.method, tc.path, "tok", body)
			if tc.reaches {
				require.NoError(t, err)
				require.NotNil(t, got.Load())
				assert.Equal(t, tc.method+" "+tc.path, *got.Load())
				return
			}
			require.ErrorIs(t, err, errBackend)
			assert.Nil(t, got.Load(), "refused before any request")
		})
	}
}

func TestNewDefinitions(t *testing.T) {
	t.Parallel()
	good := Definition{Model: "m", Provider: "mock"}
	many := map[string]Definition{}
	agents := []string{}
	for i := range maxDefinitions + 1 {
		name := "agent-" + strings.Repeat("a", i+1)
		many[name], agents = good, append(agents, name)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		ok     bool
	}{
		{"an allowed agent", func(c *Config) { c.Definitions = map[string]Definition{"sample": good} }, true},
		{"with no client", func(c *Config) { c.Definitions = map[string]Definition{"sample": good}; c.Runs = nil }, true},
		{"none", func(c *Config) { c.Definitions = nil }, true},
		{"a workspace agent with a definition", func(c *Config) {
			c.Definitions, c.WorkspaceAgents = map[string]Definition{"sample": good}, []string{"sample"}
		}, true},
		{"a workspace agent without a definition", func(c *Config) { c.WorkspaceAgents = []string{"sample"} }, false},
		{"a workspace agent that is not allowed", func(c *Config) {
			c.Definitions, c.WorkspaceAgents = map[string]Definition{"sample": good}, []string{"private"}
		}, false},
		{"an agent that is not allowed", func(c *Config) { c.Definitions = map[string]Definition{"private": good} }, false},
		{"no model", func(c *Config) { c.Definitions = map[string]Definition{"sample": {Provider: "mock"}} }, false},
		{"no provider", func(c *Config) { c.Definitions = map[string]Definition{"sample": {Model: "m"}} }, false},
		{"too many", func(c *Config) { c.Agents, c.Definitions = agents, many }, false},
		{"an allowed agent named like a per-request agent", func(c *Config) { c.Agents = append(c.Agents, testRunName) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig()
			tc.mutate(&cfg)
			_, err := New(cfg, fixtureReview, "http://controller.fixture.test", http.DefaultClient)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
	t.Run("the limit is exactly 31", func(t *testing.T) {
		t.Parallel()
		cfg := fixtureConfig()
		cfg.Agents, cfg.Definitions = agents[:maxDefinitions], map[string]Definition{}
		for _, a := range agents[:maxDefinitions] {
			cfg.Definitions[a] = good
		}
		_, err := New(cfg, fixtureReview, "http://controller.fixture.test", http.DefaultClient)
		assert.NoError(t, err)
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

func structuredMap(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, res.StructuredContent)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(mustJSON(t, res.StructuredContent)), &out))
	return out
}

func TestCloseIdleConnectionsClosesTheCommitChecker(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	states := map[net.Conn]http.ConnState{}
	var conn atomic.Value
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, pkt("shallow-info\n"))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		states[c] = s
		mu.Unlock()
		conn.Store(c)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	stateOf := func(c net.Conn) http.ConnState {
		mu.Lock()
		defer mu.Unlock()
		return states[c]
	}

	cfg := fixtureConfig()
	api, err := NewAgentAPI(http.DefaultClient, "https://kubernetes.default.svc", func() (string, error) { return "x", nil })
	require.NoError(t, err)
	cfg.Runs = api
	h, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
	require.NoError(t, err)
	f := h.(*filter)
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	f.runs.commits = unhurried(newCommitCheckerAt(srv.URL, srv.URL, srv.URL, transport))
	require.Equal(t, verdictServed, servedVerdict(f.runs.commits.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
	c, ok := conn.Load().(net.Conn)
	require.True(t, ok)
	require.Eventually(t, func() bool { return stateOf(c) == http.StateIdle }, 5*time.Second, 5*time.Millisecond)

	f.CloseIdleConnections()
	assert.Eventually(t, func() bool { return stateOf(c) == http.StateClosed }, 5*time.Second, 5*time.Millisecond,
		"cleanup must close the commit checker's idle connection")
	assert.NotPanics(t, f.CloseIdleConnections)

	noRuns, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
	require.NoError(t, err)
	assert.NotPanics(t, noRuns.(*filter).CloseIdleConnections, "no Kubernetes client is a no-op")
}

func TestWorkspaceDeletingAgentIsNotUsed(t *testing.T) {
	t.Run("a fresh request is preparing and sends nothing", func(t *testing.T) {
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		e.kube.put(prep.RunAgent, &clusterAgent{
			uid: "uid-run", created: e.clock.now(), ready: true, deleting: true, spec: thinSpec("sample", testRepoURL, testRepoCommit, "", false),
		})
		assertFailure(t, e.invoke(s, prep), "workspace_preparing")
		e.assertNothingSentOrWritten()
	})
	t.Run("a continuation is gone", func(t *testing.T) {
		e := newWSEnv(t)
		e.seedRunSession(true)
		e.kube.agents[testRunName].deleting = true
		assertFailure(t, e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"session_id": "sess-run", "message": wsMessage}), "workspace_gone")
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
}

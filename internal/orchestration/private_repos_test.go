package orchestration

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPrivateURL = "https://github.com/example-org/private-repo"
	testRefName    = "github-read-example"
)

func privateRepositories(c *Config) {
	c.PrivateRepositories = map[string]string{testPrivateURL: testRefName}
}

func privateArg() map[string]any {
	return map[string]any{"url": testPrivateURL, "commit": testRepoCommit}
}

// originRequests counts what reached the servers that stand for github.com, api.github.com and
// raw.githubusercontent.com.
func (e *wsEnv) originRequests() int {
	return e.events.count("github") + e.events.count("size") + e.events.count("raw")
}

func repositoriesOf(t *testing.T, spec any) []repoSpec {
	t.Helper()
	var out agentSpec
	require.NoError(t, json.Unmarshal([]byte(mustJSON(t, spec)), &out))
	require.NotNil(t, out.Workspace)
	return out.Workspace.Repositories
}

func TestNewChecksPrivateRepositories(t *testing.T) {
	t.Parallel()
	many := func(n int) map[string]string {
		out := map[string]string{}
		for i := range n {
			out[fmt.Sprintf("https://github.com/example-org/repo-%d", i)] = testRefName
		}
		return out
	}
	one := func(url, secret string) map[string]string { return map[string]string{url: secret} }
	for _, tc := range []struct {
		name string
		repo map[string]string
		ok   bool
	}{
		{"none", nil, true},
		{"empty", map[string]string{}, true},
		{"one", one(testPrivateURL, testRefName), true},
		{"a dotted Secret name", one(testPrivateURL, "github.read-example"), true},
		{"32 entries", many(32), true},
		{"33 entries", many(33), false},
		{"http", one("http://github.com/example-org/private-repo", testRefName), false},
		{"another host", one("https://gitlab.com/example-org/private-repo", testRefName), false},
		{"a host in another case", one("https://GitHub.com/example-org/private-repo", testRefName), false},
		{"with .git", one(testPrivateURL+".git", testRefName), false},
		{"a trailing slash", one(testPrivateURL+"/", testRefName), false},
		{"a longer path", one(testPrivateURL+"/tree", testRefName), false},
		{"no repository", one("https://github.com/example-org", testRefName), false},
		{"user information", one("https://x@github.com/example-org/private-repo", testRefName), false},
		{"no Secret name", one(testPrivateURL, ""), false},
		{"an upper case Secret name", one(testPrivateURL, "GitHub-Read-Example"), false},
		{"an underscore", one(testPrivateURL, "github_read_example"), false},
		{"a namespace in the name", one(testPrivateURL, "kagent/github-read-example"), false},
		{"a label of 64 characters", one(testPrivateURL, strings.Repeat("a", 64)), false},
		{"the pair swapped", one(testRefName, testPrivateURL), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig()
			cfg.PrivateRepositories = tc.repo
			_, err := New(cfg, fixtureReview, "http://controller.fixture.test", &http.Client{})
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for url, secret := range tc.repo {
				assert.NotContains(t, err.Error(), url)
				if secret != "" {
					assert.NotContains(t, err.Error(), secret)
				}
			}
		})
	}
}

// A listed repository is prepared, invoked, repeated while preparing, recreated and looked up with no request
// to GitHub at all, and no answer or log line names its Secret.
func TestPrivateRepositoryRunAsksGitHubNothing(t *testing.T) {
	t.Parallel()
	logger, logs := captureLogger()
	e := newWSEnv(t, privateRepositories, func(c *Config) { c.Logger = logger })
	e.clock.onSleep = nil // the Agent does not become Ready by itself
	s := e.session(testTokenA)
	var answers []string
	keep := func(res *mcp.CallToolResult) *mcp.CallToolResult {
		answers = append(answers, mustJSON(t, res))
		return res
	}

	res := keep(e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": privateArg()}))
	require.False(t, res.IsError, "%+v", res)
	prep := decodeStructured[prepareInvokeOutput](t, res)
	assert.True(t, prep.Private)
	assert.Equal(t, "unverified", prep.CommitCheck)
	assert.Equal(t, "not_checked", prep.SizeCheck)
	assert.Equal(t, &workspaceInput{URL: testPrivateURL, Commit: testRepoCommit}, prep.Workspace)
	assert.Equal(t, runAgentName(prep.PrincipalFingerprint, "sample", testPrivateURL, testRepoCommit, false), prep.RunAgent)
	assert.Zero(t, e.originRequests(), "prepare_invoke")
	e.assertNothingSentOrWritten()

	invoke := func() *mcp.CallToolResult {
		return keep(e.call(s, "invoke_agent", invokeArgs(prep, privateArg())))
	}
	assertFailure(t, invoke(), "workspace_preparing")
	assert.Equal(t, 1, e.events.count("canary"))
	assert.Equal(t, 1, e.events.count("create"))
	require.True(t, e.kube.has(prep.RunAgent))
	assert.Equal(t, []repoSpec{{URL: testPrivateURL, Ref: testRepoCommit, CredentialRef: &credentialRef{Name: testRefName, Key: "authorization"}}},
		repositoriesOf(t, e.kube.spec(prep.RunAgent)))
	assertFailure(t, invoke(), "workspace_preparing") // the Agent is there
	assert.Equal(t, 1, e.events.count("create"))
	e.kube.drop(prep.RunAgent)
	assertFailure(t, invoke(), "workspace_preparing") // and now it is made again
	assert.Equal(t, 2, e.events.count("create"))
	e.kube.setAllReady()
	require.False(t, invoke().IsError)
	ids, _ := e.sent()
	assert.Equal(t, []string{prep.MessageID}, ids)
	keep(e.call(s, "find_invocation", map[string]any{
		"message_id": prep.MessageID, "agent": agentArg("sample"), "workspace": privateArg(),
		"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
	}))
	assert.Zero(t, e.originRequests(), "invoke_agent, its repeats and find_invocation")

	for _, answer := range append(answers, logs.String()) {
		assert.NotContains(t, answer, testRefName)
	}

	// The positive control: the same filter asks about a repository that is not listed, and names no credential.
	public := e.prepare(s, wsArg())
	assert.False(t, public.Private)
	assert.Equal(t, "verified", public.CommitCheck)
	assert.Equal(t, "within_limit", public.SizeCheck)
	assert.Positive(t, e.events.count("github"))
	assert.Positive(t, e.events.count("size"))
	assert.NotContains(t, mustJSON(t, public), `"private"`)
	e.clock.onSleep = func(int) { e.kube.setAllReady() }
	res = e.invoke(s, public)
	require.False(t, res.IsError, "%s", mustJSON(t, res))
	assert.Equal(t, []repoSpec{{URL: testRepoURL, Ref: testRepoCommit}}, repositoriesOf(t, e.kube.spec(public.RunAgent)))
}

func TestPrivateRepositoryURLIsMatchedByItsBytes(t *testing.T) {
	t.Parallel()
	t.Run("another case is not listed", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, privateRepositories)
		s := e.session(testTokenA)
		ws := map[string]any{"url": "https://github.com/Example-Org/private-repo", "commit": testRepoCommit}
		prep := e.prepare(s, ws)
		assert.False(t, prep.Private)
		assert.Equal(t, 1, e.events.count("github"))
		assert.Equal(t, 1, e.events.count("size"))
		require.False(t, e.call(s, "invoke_agent", invokeArgs(prep, ws)).IsError)
		assert.Nil(t, repositoriesOf(t, e.kube.spec(prep.RunAgent))[0].CredentialRef)
	})
	t.Run("with .git it is refused as before", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, privateRepositories)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage,
			"workspace": map[string]any{"url": testPrivateURL + ".git", "commit": testRepoCommit}})
		assertFailure(t, res, "invalid_argument")
		assert.Zero(t, e.originRequests())
		e.assertNothingSentOrWritten()
	})
}

func TestPrivateRepositoryTakesNoRef(t *testing.T) {
	t.Parallel()
	const text = "a private repository takes a full commit; resolve the branch with your own credential (git ls-remote) and pass commit"
	never := func(http.ResponseWriter, *http.Request) { t.Error("the model must not be asked") }
	for _, tc := range []struct {
		name  string
		agent bool
		ws    map[string]any
	}{
		{"a branch", true, map[string]any{"url": testPrivateURL, "ref": "main"}},
		{"HEAD", true, map[string]any{"url": testPrivateURL, "ref": "HEAD"}},
		{"a ref beside a commit", true, map[string]any{"url": testPrivateURL, "ref": "main", "commit": testRepoCommit}},
		{"a branch, with the agent left to routing", false, map[string]any{"url": testPrivateURL, "ref": "main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newRoutingEnv(t, never, decisionsTimeout, privateRepositories)
			args := map[string]any{"message": routeMessage, "workspace": tc.ws}
			if tc.agent {
				args["agent"] = agentArg("sample")
			}
			res := e.call(e.session(testTokenA), "prepare_invoke", args)
			assertFailure(t, res, "invalid_argument")
			assert.Equal(t, text, resultText(t, res))
			assert.Zero(t, e.gw.calls())
			assert.Zero(t, e.originRequests())
			e.assertNothingSentOrWritten()
		})
	}
	t.Run("a routed request with a commit asks GitHub nothing", func(t *testing.T) {
		t.Parallel()
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout, privateRepositories)
		res := e.route(e.session(testTokenA), routeMessage, privateArg())
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		assert.True(t, prep.Private)
		assert.Equal(t, 1, e.gw.calls())
		assert.Zero(t, e.originRequests())
	})
}

func TestPrivateRepositoryNeverReady(t *testing.T) {
	t.Parallel()
	const start = "the per-request agent was not ready 5 minutes after it was created and has been removed; nothing was sent. The commit may not be pushed, "
	for _, tc := range []struct{ name, url, secret, want string }{
		{"listed", testPrivateURL, testRefName,
			start + "the worker pool was full, or the operator's repository credential is missing or has expired. A person decides whether to try again"},
		{"not listed", testRepoURL, "",
			start + "the repository may not be public, or the worker pool was full. A person decides whether to try again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, privateRepositories)
			s := e.session(testTokenA)
			ws := map[string]any{"url": tc.url, "commit": testRepoCommit}
			prep := e.prepare(s, ws)
			e.kube.put(prep.RunAgent, &clusterAgent{uid: "uid-old", created: e.clock.now().Add(-6 * time.Minute),
				spec: thinSpec("sample", tc.url, testRepoCommit, tc.secret, false)})
			res := e.call(s, "invoke_agent", invokeArgs(prep, ws))
			assertFailure(t, res, "workspace_failed")
			assert.Equal(t, tc.want, resultText(t, res))
			assert.False(t, e.kube.has(prep.RunAgent))
			assert.Zero(t, e.ctrl.sends.sendCount.Load())
		})
	}
}

func TestPrivateRepositoryRefusesAnotherCredential(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, secret string }{
		{"no credential", ""},
		{"another Secret", "github-read-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, logs := captureLogger()
			e := newWSEnv(t, privateRepositories, func(c *Config) { c.Logger = logger })
			s := e.session(testTokenA)
			prep := e.prepare(s, privateArg())
			e.kube.put(prep.RunAgent, &clusterAgent{uid: "uid-planted", created: e.clock.now(), ready: true,
				spec: thinSpec("sample", testPrivateURL, testRepoCommit, tc.secret, false)})
			res := e.call(s, "invoke_agent", invokeArgs(prep, privateArg()))
			assert.True(t, res.IsError)
			assert.Zero(t, e.ctrl.sends.sendCount.Load())
			assert.Zero(t, e.writes())
			for _, out := range []string{mustJSON(t, res), logs.String()} {
				assert.NotContains(t, out, testRefName)
				assert.NotContains(t, out, "github-read-other")
			}
		})
	}
}

// A refusal of the API server that quotes the Secret's name reaches neither the caller nor the log.
func TestPrivateRepositoryNoSecretNameInFailures(t *testing.T) {
	t.Parallel()
	leak := `credentialRef ` + testRefName + ` refused`
	for _, tc := range []struct {
		name   string
		breaks func(*wsKube)
	}{
		{"the create", func(k *wsKube) { k.createStatus, k.createBody = 403, statusBody(403, "Forbidden", leak) }},
		{"the canary", func(k *wsKube) { k.canaryStatus, k.canaryBody = 422, statusBody(422, "Invalid", leak) }},
		{"the read", func(k *wsKube) { k.getStatus = 500 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, logs := captureLogger()
			e := newWSEnv(t, privateRepositories, func(c *Config) { c.Logger = logger })
			s := e.session(testTokenA)
			prep := e.prepare(s, privateArg())
			tc.breaks(e.kube)
			res := e.call(s, "invoke_agent", invokeArgs(prep, privateArg()))
			assert.True(t, res.IsError)
			assert.Zero(t, e.ctrl.sends.sendCount.Load())
			assert.NotContains(t, mustJSON(t, res), testRefName)
			assert.NotEmpty(t, logs.String())
			assert.NotContains(t, logs.String(), testRefName)
		})
	}
}

// Listing, continuation and the sweep treat the Agent of a listed repository like any other.
func TestPrivateRepositoryAgentLifetime(t *testing.T) {
	t.Parallel()
	t.Run("its sessions are listed, and only with its own Secret", func(t *testing.T) {
		t.Parallel()
		e := newRunsEnv(t, privateRepositories)
		name := runAgentName(e.fingerprint(testTokenA), "sample", testPrivateURL, testRepoCommit, false)
		e.addRunSession(testTokenA, name, "session-private", ready)
		put := func(secret string) {
			e.kube.put(name, &clusterAgent{uid: "uid-x", created: e.clock.now(), ready: true,
				spec: thinSpec("sample", testPrivateURL, testRepoCommit, secret, false)})
			e.forget()
		}
		put(testRefName)
		got := e.list(testTokenA, nil)
		assert.Equal(t, []string{"session-private"}, got.runIDs(t))
		assert.NotContains(t, got.raw, testRefName)
		put("github-read-other")
		e.list(testTokenA, nil)
		assert.False(t, slices.Contains(e.askedAgents(), "kagent/"+name))
		assert.Zero(t, e.originRequests())
	})
	t.Run("a continuation sends to it and creates nothing", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, privateRepositories)
		e.seedRunSession(true)
		e.kube.put(testRunName, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true,
			spec: thinSpec("sample", testPrivateURL, testRepoCommit, testRefName, false)})
		s := e.session(testTokenA)
		args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
		res := e.call(s, "prepare_invoke", args)
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		assert.False(t, prep.Private, "a continuation has no workspace")
		args["message_id"], args["return_immediately"] = prep.MessageID, true
		require.False(t, e.call(s, "invoke_agent", args).IsError)
		_, paths := e.sent()
		assert.Equal(t, []string{agentPathPrefix + testRunName}, paths)
		assert.Zero(t, e.writes())
		assert.Zero(t, e.originRequests())
	})
	t.Run("the sweep removes it when it is old", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, privateRepositories)
		logger, logs := captureLogger()
		e.kube.put(testRunName, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true,
			spec: thinSpec("sample", testPrivateURL, testRepoCommit, testRefName, false)})
		sweeper := NewSweeper(e.edge.runs.api, Limits{}, logger)
		sweeper.now = func() time.Time { return e.clock.now().Add(time.Minute) }
		sweeper.pass(t.Context())
		assert.True(t, e.kube.has(testRunName), "a young one stays")
		sweeper.now = func() time.Time { return e.clock.now().Add(48 * time.Hour) }
		sweeper.pass(t.Context())
		assert.False(t, e.kube.has(testRunName))
		assert.NotContains(t, logs.String(), testRefName)
	})
}

// A session takes another message only while the operator's list still gives its Agent's credential, and
// list_sessions agrees. An Agent without a credential is not affected by the list.
func TestPrivateRepositoryDelisting(t *testing.T) {
	t.Parallel()
	const refusal = "this session's private repository is no longer listed by the operator, or its entry changed; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"
	listedAs := func(name string) map[string]string { return map[string]string{testPrivateURL: name} }
	for _, tc := range []struct {
		name          string
		agentSecret   string
		before, after map[string]string
		sends         bool
	}{
		{"the entry is unchanged", testRefName, listedAs(testRefName), listedAs(testRefName), true},
		{"the entry was removed", testRefName, listedAs(testRefName), map[string]string{}, false},
		{"the Secret name changed", testRefName, listedAs(testRefName), listedAs("github-read-other"), false},
		{"a public Agent whose URL is listed later", "", map[string]string{}, listedAs(testRefName), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newRunsEnv(t, func(c *Config) { c.PrivateRepositories = tc.before })
			name := runAgentName(e.fingerprint(testTokenA), "sample", testPrivateURL, testRepoCommit, false)
			e.seedRunSession(false)
			e.ctrl.reads.mu.Lock()
			e.ctrl.reads.sessions[0].agent = agentNamespace + "/" + name
			e.ctrl.reads.mu.Unlock()
			e.kube.put(name, &clusterAgent{uid: "uid-run", created: e.clock.now(), ready: true,
				spec: thinSpec("sample", testPrivateURL, testRepoCommit, tc.agentSecret, false)})
			s := e.session(testTokenA)
			args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
			first := e.call(s, "prepare_invoke", args)
			require.False(t, first.IsError, "%+v", first)
			messageID := decodeStructured[prepareInvokeOutput](t, first).MessageID
			e.edge.runs.private = tc.after
			e.forget()

			for _, caller := range []struct {
				name, tool string
				extra      map[string]any
			}{
				{"prepare", "prepare_invoke", nil},
				{"asynchronous send", "invoke_agent", map[string]any{"message_id": messageID, "return_immediately": true}},
				{"synchronous send", "invoke_agent", nil},
			} {
				call := maps.Clone(args)
				maps.Copy(call, caller.extra)
				gets := e.events.count("get")
				res := e.call(s, caller.tool, call)
				assert.Equal(t, gets+1, e.events.count("get"), "%s reads the Agent once", caller.name)
				if !tc.sends {
					assertFailure(t, res, "permission_denied")
					assert.Equal(t, refusal, resultText(t, res), caller.name)
				} else if caller.name != "synchronous send" {
					assert.False(t, res.IsError, "%s: %+v", caller.name, res)
				}
			}

			_, paths := e.sent()
			e.ctrl.reads.mu.Lock()
			synchronous := slices.Contains(e.ctrl.reads.toolNames, "invoke_agent")
			e.ctrl.reads.mu.Unlock()
			assert.Equal(t, tc.sends, synchronous, "the synchronous send reaches the controller")
			if tc.sends {
				assert.Equal(t, []string{agentPathPrefix + name}, paths)
			} else {
				assert.Empty(t, paths)
				assert.Zero(t, e.ctrl.sends.sendCount.Load())
				assert.False(t, e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize}).IsError)
			}
			assert.Zero(t, e.writes())

			e.list(testTokenA, nil)
			assert.Equal(t, tc.sends, slices.Contains(e.askedAgents(), "kagent/"+name), "list_sessions asks about the run")
		})
	}
}

// A credential that is not exactly the listed one never continues a session, whatever else the spec holds.
func TestAgentCredentialCurrent(t *testing.T) {
	t.Parallel()
	private := map[string]string{testPrivateURL: testRefName}
	thin := mustJSON(t, thinSpec("sample", testPrivateURL, testRepoCommit, testRefName, false))
	for _, tc := range []struct {
		name string
		spec string
		want bool
	}{
		{"the listed credential", thin, true},
		{"no credential", mustJSON(t, thinSpec("sample", testPrivateURL, testRepoCommit, "", false)), true},
		{"another data key", strings.Replace(thin, `"key":"authorization"`, `"key":"other"`, 1), false},
		{"an unadmitted key in the credential", strings.Replace(thin, `"key":"authorization"`, `"key":"authorization","optional":true`, 1), false},
		{"an unadmitted key beside it", strings.Replace(thin, `{`, `{"extra":true,`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state, err := decodeAgent(testRunName, []byte(`{"metadata":{"name":"`+testRunName+`","uid":"u","creationTimestamp":"2026-12-18T11:00:00Z"},"spec":`+tc.spec+`}`))
			require.NoError(t, err)
			assert.Equal(t, tc.want, state.credentialCurrent(private))
		})
	}
}

// A client learns the rules for a private repository from the tool's description and schema.
func TestPrivateRepositoryIsDescribed(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	tools, err := e.session(testTokenA).ListTools(t.Context(), nil)
	require.NoError(t, err)
	i := slices.IndexFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == "prepare_invoke" })
	require.GreaterOrEqual(t, i, 0)
	assert.Contains(t, tools.Tools[i].Description, "a private repository works only if the operator listed it, takes a full commit, and has neither its commit nor its size checked")
	in := mustJSON(t, tools.Tools[i].InputSchema)
	assert.Contains(t, in, "or of a private one that the operator listed. A private one takes commit, not ref, and its commit and size are not checked.")
	out := mustJSON(t, tools.Tools[i].OutputSchema)
	assert.Contains(t, out, "true for a private repository that the operator listed.")
	assert.Contains(t, out, "request limit was reached or the repository is private.")
}

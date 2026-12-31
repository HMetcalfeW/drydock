package orchestration

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The names of testFingerprint's runs of testRepoURL at testRepoCommit, computed by hand with shasum over
// "drydock-run-v1\0<fingerprint>\0<definition>\0<harness>\0<url>\0<commit>". triageRunName is otherDefinition's on
// kagent-default, as it was before build agents had a Harness of their own.
const (
	triageRunName = "dd-run-03216294cae3e55790d5"
	buildRunName  = "dd-run-a2b8196ae583df0191c6" // definition "build", Harness drydock-build
)

const (
	refusedNoWorkspace = "this agent builds a repository: pass workspace with a url and a commit"
	refusedSnapshot    = "this agent builds only a public github.com repository, not an uploaded folder"
	refusedPrivate     = "this agent builds only a public github.com repository, not a listed private one"
)

// buildAgents declares "build", a build agent, beside the review agent "sample".
func buildAgents(c *Config) {
	c.Agents = []string{"build", "review", "sample"}
	c.Definitions = map[string]Definition{
		"build":  {Model: "claude-sonnet-5-5", Provider: "mock"},
		"sample": {Model: "claude-sonnet-5-5", Provider: "mock"},
	}
	c.WorkspaceAgents = []string{"build", "sample"}
	c.BuildAgents = []string{"build"}
}

func TestRunNameHashesTheHarness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, definition string
		build            bool
		want             string
	}{
		{"an existing review run keeps its name", otherDefinition, false, triageRunName},
		{"a build run is named for the build Harness", "build", true, buildRunName},
		{"the same inputs on the review Harness", "build", false, "dd-run-60b3e468c4950ff48272"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, runAgentName(testFingerprint, tc.definition, testRepoURL, testRepoCommit, tc.build))
		})
	}
}

func TestAgentManifestByHarness(t *testing.T) {
	t.Parallel()
	head := `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"Agent","metadata":{"name":"` + testRunName +
		`","namespace":"kagent"},"spec":{"template":{"ref":{"name":`
	workspace := `"workspace":{"repositories":[{"url":"` + testRepoURL + `","ref":"` + testRepoCommit + `"}]}`
	for _, tc := range []struct {
		name, definition string
		build            bool
		want             string
	}{
		{"a review Agent is byte for byte what it was", "sample", false,
			head + `"sample"}},"harnessRef":{"name":"kagent-default"},` + workspace + `}}`},
		{"a build Agent has the build Harness and its one EgressPolicy", "build", true,
			head + `"build"}},"harnessRef":{"name":"drydock-build"},` + workspace + `,"egressPolicyRefs":[{"name":"drydock-build"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, err := agentManifest(testRunName, tc.definition, testRepoURL, testRepoCommit, "", tc.build, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(body))
		})
	}
}

// The canary proves admission for the object that is then created, so both carry the build shape.
func TestAgentAPIBuildBodies(t *testing.T) {
	t.Parallel()
	api, rec := newKubeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "dryRun=All" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, policyDenial("found: labels"))
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	require.NoError(t, api.create(t.Context(), testRunName, "build", testRepoURL, testRepoCommit, "", true))
	require.NoError(t, api.admissionEnforcing(t.Context(), testRunName, "build", testRepoURL, testRepoCommit, "", true))
	reqs := rec.all()
	require.Len(t, reqs, 2)

	spec := `"spec":{"template":{"ref":{"name":"build"}},"harnessRef":{"name":"drydock-build"},` +
		`"egressPolicyRefs":[{"name":"drydock-build"}],` +
		`"workspace":{"repositories":[{"url":"` + testRepoURL + `","ref":"` + testRepoCommit + `"}]}}`
	meta := `{"apiVersion":"api.kagent.dev/v1alpha3","kind":"Agent","metadata":{"name":"` + testRunName + `","namespace":"kagent"`
	assert.JSONEq(t, meta+`},`+spec+`}`, reqs[0].Body)
	assert.JSONEq(t, meta+`,"labels":{"drydock-admission-canary":"true"}},`+spec+`}`, reqs[1].Body)
}

// Thin and matches decide what the filter reuses and lists as a run of its own.
func TestBuildAgentShape(t *testing.T) {
	t.Parallel()
	type object = map[string]any
	entry := object{"name": "drydock-build"}
	for _, tc := range []struct {
		name, harness       string
		refs                any // nil: no egressPolicyRefs key
		thin, review, build bool
	}{
		{"a review Agent", "kagent-default", nil, true, true, false},
		{"a build Agent", "drydock-build", []any{entry}, true, false, true},
		{"the build Harness with no egressPolicyRefs", "drydock-build", nil, false, false, false},
		{"the build Harness with an empty list", "drydock-build", []any{}, false, false, false},
		{"a second entry", "drydock-build", []any{entry, object{"name": "open"}}, false, false, false},
		{"the entry twice", "drydock-build", []any{entry, entry}, false, false, false},
		{"another policy", "drydock-build", []any{object{"name": "open"}}, false, false, false},
		{"a group key", "drydock-build", []any{object{"name": "drydock-build", "group": "example.test"}}, false, false, false},
		{"a kind key", "drydock-build", []any{object{"name": "drydock-build", "kind": "EgressPolicy"}}, false, false, false},
		{"an entry with no name", "drydock-build", []any{object{}}, false, false, false},
		{"a review Agent with the build entry", "kagent-default", []any{entry}, false, false, false},
		{"a review Agent with another entry", "kagent-default", []any{object{"name": "open"}}, false, false, false},
		{"a review Agent with an empty list", "kagent-default", []any{}, false, false, false},
		{"another Harness with the entry", "open", []any{entry}, false, false, false},
		{"another Harness with no egressPolicyRefs", "open", nil, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := object{
				"template": object{"ref": object{"name": "build"}}, "harnessRef": object{"name": tc.harness},
				"workspace": object{"repositories": []any{object{"url": testRepoURL, "ref": testRepoCommit}}},
			}
			if tc.refs != nil {
				spec["egressPolicyRefs"] = tc.refs
			}
			state, err := decodeAgent(testRunName, []byte(agentObject(testRunName, "uid-1", time.Now(), ptr(true), spec)))
			require.NoError(t, err)
			assert.Equal(t, tc.thin, state.Thin, "thin")
			assert.Equal(t, tc.review, state.matches("build", testRepoURL, testRepoCommit, "", false), "as a review Agent")
			assert.Equal(t, tc.build, state.matches("build", testRepoURL, testRepoCommit, "", true), "as a build Agent")
		})
	}
}

func buildArgs(ws map[string]any) map[string]any {
	args := map[string]any{"agent": agentArg("build"), "message": wsMessage}
	if ws != nil {
		args["workspace"] = ws
	}
	return args
}

func buildInvokeArgs(prep prepareInvokeOutput, ws map[string]any) map[string]any {
	args := invokeArgs(prep, ws)
	args["agent"] = agentArg("build")
	return args
}

// prepareBuild prepares a repository run of the build agent.
func (e *wsEnv) prepareBuild(s *mcp.ClientSession) prepareInvokeOutput {
	e.t.Helper()
	res := e.call(s, "prepare_invoke", buildArgs(wsArg()))
	require.False(e.t, res.IsError, "%s", toolText(res))
	return decodeStructured[prepareInvokeOutput](e.t, res)
}

// startBuild prepares and sends a repository run of the build agent and returns its receipt.
func (e *wsEnv) startBuild(s *mcp.ClientSession) prepareInvokeOutput {
	e.t.Helper()
	prep := e.prepareBuild(s)
	res := e.call(s, "invoke_agent", buildInvokeArgs(prep, wsArg()))
	require.False(e.t, res.IsError, "%s", toolText(res))
	return prep
}

// assertBuildRefused requires the refusal, and that nothing was asked of anyone, created or sent.
func (e *wsEnv) assertBuildRefused(t *testing.T, res *mcp.CallToolResult, text string) {
	t.Helper()
	assertFailure(t, res, "permission_denied")
	assert.Equal(t, text, resultText(t, res))
	assert.Nil(t, res.StructuredContent, "no receipt")
	assert.Zero(t, e.originRequests(), "no commit or size check")
	assert.Zero(t, e.ctrl.sends.totalRequests.Load(), "no controller request")
	assert.Zero(t, e.ctrl.reads.totalRequests.Load(), "no controller request")
	assert.Zero(t, e.ctrl.sends.sendCount.Load(), "nothing may be sent")
	assert.Zero(t, e.writes(), "nothing may be created, probed or deleted")
}

// A build agent takes one public github.com repository and nothing else.
func TestBuildAgentRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		ws          func(*localEnv) map[string]any // nil: no workspace
		prepareOnly bool                           // invoke_agent's workspace takes no ref
		text        string
	}{
		{"no workspace", nil, false, refusedNoWorkspace},
		{"an uploaded folder", (*localEnv).arg, false, refusedSnapshot},
		{"an uploaded folder by ref", func(e *localEnv) map[string]any {
			return map[string]any{"url": e.url, "ref": "main"}
		}, true, refusedSnapshot},
		{"a listed private repository", func(*localEnv) map[string]any { return privateArg() }, false, refusedPrivate},
		{"a listed private repository by ref", func(*localEnv) map[string]any {
			return map[string]any{"url": testPrivateURL, "ref": "main"}
		}, true, refusedPrivate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newLocalEnv(t, buildAgents, privateRepositories)
			s := e.session(testTokenA)
			// A well formed message ID, which the review agent's prepare mints with no request to anyone.
			messageID := e.prepare(s, nil).MessageID
			var ws map[string]any
			if tc.ws != nil {
				ws = tc.ws(e)
			}
			type call struct {
				name, tool string
				args       map[string]any
			}
			calls := []call{{"prepare_invoke", "prepare_invoke", buildArgs(ws)}}
			if !tc.prepareOnly {
				calls = append(calls, call{"invoke_agent", "invoke_agent", buildInvokeArgs(prepareInvokeOutput{MessageID: messageID}, ws)})
			}
			if ws == nil {
				calls = append(calls, call{"invoke_agent, synchronous", "invoke_agent", buildArgs(nil)})
			}
			for _, c := range calls {
				t.Run(c.name, func(t *testing.T) {
					e.assertBuildRefused(t, e.call(s, c.tool, c.args), tc.text)
					assert.Empty(t, e.store.requests(), "the snapshot store is not asked")
				})
			}
		})
	}
}

// Routing offers a build agent only for a request that one can take, so a caller who named no agent never gets
// a build agent's refusal.
func TestBuildAgentChosenByRouting(t *testing.T) {
	t.Parallel()
	const noFit = "no agent takes this request: a build agent needs a workspace with the url of a public github.com repository and a commit"
	for _, tc := range []struct {
		name string
		ws   func(*wsEnv) map[string]any
		// others are the agents besides "build" that take the request.
		others []string
	}{
		{"no workspace", func(*wsEnv) map[string]any { return nil }, []string{"review", "sample", "second"}},
		{"an uploaded folder", func(e *wsEnv) map[string]any {
			url := snapshotURLPrefix + callerFingerprint(e, testTokenA, testSubject) + "/" + localCommit
			return map[string]any{"url": url, "commit": localCommit}
		}, []string{"sample", "second"}},
		{"a listed private repository", func(*wsEnv) map[string]any { return privateArg() }, []string{"sample", "second"}},
	} {
		newEnv := func(t *testing.T, mutate func(*Config)) (*routingEnv, *fakeStore) {
			t.Helper()
			store := newFakeStore(t)
			return newRoutingEnv(t, choiceReply("build", 0.99, ""), time.Second, buildAgents, privateRepositories,
				func(c *Config) { c.SnapshotStore = store.url }, mutate), store
		}
		t.Run(tc.name+": the model is not offered the build agent", func(t *testing.T) {
			t.Parallel()
			e, store := newEnv(t, func(c *Config) {
				c.Agents = append(c.Agents, "second")
				c.Definitions["second"] = Definition{Model: "claude-sonnet-5-5", Provider: "mock"}
				c.WorkspaceAgents = append(c.WorkspaceAgents, "second")
			})
			e.assertUndecided(e.route(e.session(testTokenA), wsMessage, tc.ws(e.wsEnv)), tc.others...)
			require.Equal(t, 1, e.gw.calls())
			assert.ElementsMatch(t, tc.others, e.criteriaKeys())
			assert.Empty(t, store.requests())
		})
		t.Run(tc.name+": only build agents are left", func(t *testing.T) {
			t.Parallel()
			e, store := newEnv(t, func(c *Config) {
				c.Agents, c.WorkspaceAgents = []string{"build"}, []string{"build"}
				delete(c.Definitions, "sample")
			})
			e.assertBuildRefused(t, e.route(e.session(testTokenA), wsMessage, tc.ws(e.wsEnv)), noFit)
			assert.Zero(t, e.gw.calls(), "no model is asked")
			assert.Empty(t, store.requests())
		})
	}
	t.Run("a public repository is prepared for the build Harness", func(t *testing.T) {
		t.Parallel()
		e := newRoutingEnv(t, choiceReply("build", 0.99, ""), time.Second, buildAgents)
		res := e.route(e.session(testTokenA), wsMessage, wsArg())
		require.False(t, res.IsError, "%s", toolText(res))
		prep := decodeStructured[prepareInvokeOutput](t, res)
		assert.Equal(t, "build", prep.Agent.Name)
		assert.Equal(t, runAgentName(prep.PrincipalFingerprint, "build", testRepoURL, testRepoCommit, true), prep.RunAgent)
		assert.ElementsMatch(t, []string{"build", "sample"}, e.criteriaKeys())
	})
}

// A build agent takes no effort, whatever levels are configured for its name: a level's template has no build
// shape.
func TestBuildAgentTakesNoEffort(t *testing.T) {
	t.Parallel()
	levels := func(c *Config) {
		c.Efforts = map[string]AgentEfforts{
			"build":  {Default: "high", Allowed: []string{"max"}},
			"sample": {Allowed: []string{"max"}},
		}
	}
	for _, effort := range []string{"max", "high"} {
		t.Run(effort, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, buildAgents, levels)
			s := e.session(testTokenA)
			messageID := e.prepare(s, nil).MessageID
			for tool, args := range map[string]map[string]any{
				"prepare_invoke": buildArgs(wsArg()),
				"invoke_agent":   buildInvokeArgs(prepareInvokeOutput{MessageID: messageID}, wsArg()),
			} {
				res := e.call(s, tool, atEffort(args, effort))
				assertFailure(t, res, "invalid_argument")
				assert.Equal(t, "this agent takes no effort; leave effort out", resultText(t, res), tool)
			}
			assert.Zero(t, e.originRequests())
			e.assertNothingSentOrWritten()
		})
	}
	t.Run("list_agents offers none", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, buildAgents, levels)
		res := e.call(e.session(testTokenA), "list_agents", map[string]any{})
		require.False(t, res.IsError)
		assert.JSONEq(t, `{"agents":[{"namespace":"kagent","name":"build"},{"namespace":"kagent","name":"review"},
			{"namespace":"kagent","name":"sample","allowed_efforts":["max"]}]}`, mustJSON(t, res.StructuredContent))
	})
}

func TestBuildAgentRun(t *testing.T) {
	t.Parallel()
	const spec = `{"template":{"ref":{"name":"build"}},"harnessRef":{"name":"drydock-build"},` +
		`"egressPolicyRefs":[{"name":"drydock-build"}],` +
		`"workspace":{"repositories":[{"url":"` + testRepoURL + `","ref":"` + testRepoCommit + `"}]}}`

	t.Run("creates the admitted Agent, sends to it and reuses it", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, buildAgents)
		s := e.session(testTokenA)
		prep := e.prepareBuild(s)
		run := runAgentName(prep.PrincipalFingerprint, "build", testRepoURL, testRepoCommit, true)
		assert.Equal(t, run, prep.RunAgent)
		for range 2 {
			res := e.call(s, "invoke_agent", buildInvokeArgs(prep, wsArg()))
			require.False(t, res.IsError, "%s", toolText(res))
		}
		require.Contains(t, e.kube.agents, run)
		assert.Len(t, e.kube.agents, 1)
		assert.JSONEq(t, spec, mustJSON(t, e.kube.spec(run)))
		// The policy is asked about the object that is then created.
		require.Len(t, e.kube.canaries, 1)
		assert.JSONEq(t, spec, mustJSON(t, e.kube.canaries[0]))
		assert.Equal(t, 1, e.events.count("create"))
		ids, paths := e.sent()
		assert.Equal(t, []string{prep.MessageID, prep.MessageID}, ids)
		assert.Equal(t, []string{agentPathPrefix + run, agentPathPrefix + run}, paths)
	})
	t.Run("find_invocation finds its task", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, buildAgents)
		s := e.session(testTokenA)
		prep := e.startBuild(s)
		e.ctrl.reads.addSession(findTestSession{
			id: "sess-1", ownerToken: testTokenA, agent: "kagent/" + prep.RunAgent, state: "RUNTIME_STATE_READY",
			createdAt: wsNow.Format(time.RFC3339),
		})
		e.ctrl.reads.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", wsMessage)}})
		res := e.call(s, "find_invocation", map[string]any{
			"message_id": prep.MessageID, "agent": agentArg("build"), "workspace": wsArg(),
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
		})
		require.False(t, res.IsError, "%s", toolText(res))
		assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, res).TaskID)
	})
	t.Run("list_runs shows it as the build agent's", func(t *testing.T) {
		t.Parallel()
		e := newListRunsEnv(t, buildAgents)
		prep := e.startBuild(e.session(testTokenA))
		e.add(testTokenA, "sess-1", "kagent/"+prep.RunAgent, 1, "TASK_STATE_WORKING")
		got := e.listRuns(testTokenA)
		require.False(t, got.res.IsError, "%+v", got.res)
		require.Len(t, got.list.Runs, 1)
		assert.Equal(t, agentRef{Namespace: agentNamespace, Name: "build"}, got.list.Runs[0].Agent)
		assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, got.list.Runs[0].Workspace)
	})
	t.Run("list_sessions of the build agent shows it", func(t *testing.T) {
		t.Parallel()
		e := newRunsEnv(t, buildAgents)
		prep := e.startBuild(e.session(testTokenA))
		e.addRunSession(testTokenA, prep.RunAgent, "sess-1", "RUNTIME_STATE_READY")
		got := e.list(testTokenA, map[string]any{"agent": agentArg("build")})
		require.False(t, got.isError, got.raw)
		assert.Equal(t, []string{"sess-1"}, got.runIDs(t))
	})
	t.Run("an Agent of another shape at its name is not used", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, buildAgents)
		s := e.session(testTokenA)
		prep := e.prepareBuild(s)
		// The build definition on the review Harness.
		e.kube.put(prep.RunAgent, &clusterAgent{
			uid: "uid-other", created: e.clock.now(), ready: true,
			spec: thinSpec("build", testRepoURL, testRepoCommit, "", false),
		})
		res := e.call(s, "invoke_agent", buildInvokeArgs(prep, wsArg()))
		assertFailure(t, res, "internal")
		assert.Equal(t, "per-request agent name conflict; nothing was sent", resultText(t, res))
		e.assertNothingSentOrWritten()
	})
}

// The run's name covers its Harness, so after a switch a receipt finds the run no more. The answer must not read
// as though nothing was sent. A run at a chosen level never was on the build Harness, so it is still found while
// the agent keeps its model and provider, which the receipt binds.
func TestFindInvocationAfterBuildSwitch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, agent, effort string
		after               map[string]bool // the build agents after the send
		found               bool
	}{
		{"a build agent stops building", "build", "", nil, false},
		{"a build agent that still is one", "build", "", map[string]bool{"build": true}, true},
		{"an agent starts to build", "sample", "", map[string]bool{"build": true, "sample": true}, false},
		{"an agent starts to build, a run at a level", "sample", "max", map[string]bool{"build": true, "sample": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, buildAgents, func(c *Config) {
				c.Efforts = map[string]AgentEfforts{"sample": {Allowed: []string{"max"}}}
			})
			s := e.session(testTokenA)
			args := map[string]any{"agent": agentArg(tc.agent), "message": wsMessage, "workspace": wsArg()}
			if tc.effort != "" {
				args["effort"] = tc.effort
			}
			res := e.call(s, "prepare_invoke", args)
			require.False(t, res.IsError, "%s", toolText(res))
			prep := decodeStructured[prepareInvokeOutput](t, res)
			e.ctrl.reads.addSession(findTestSession{
				id: "sess-1", ownerToken: testTokenA, agent: "kagent/" + prep.RunAgent, state: "RUNTIME_STATE_READY",
				createdAt: wsNow.Format(time.RFC3339),
			})
			e.ctrl.reads.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING",
				items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", wsMessage)}})
			e.edge.buildAgents, e.edge.runs.build = tc.after, tc.after

			find := map[string]any{
				"message_id": prep.MessageID, "agent": agentArg(tc.agent), "workspace": wsArg(),
				"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
			}
			if tc.effort != "" {
				find["effort"] = tc.effort
			}
			res = e.call(s, "find_invocation", find)
			if !tc.found {
				assertFailure(t, res, "outcome_unknown")
				return
			}
			require.False(t, res.IsError, "%s", toolText(res))
			assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, res).TaskID)
		})
	}
}

// A receipt is bound to the build Harness, so one made before the agent's switch starts nothing on the other
// Harness, sent before or not. A receipt with no build Harness keeps the binding it always had.
func TestReceiptAfterBuildSwitch(t *testing.T) {
	t.Parallel()
	building := map[string]bool{"build": true}
	for _, tc := range []struct {
		name, agent, bound string          // bound is what the receipt has beside workspaceScope
		before, after      map[string]bool // the build agents at the prepare and afterwards
		sends              bool
	}{
		{"an agent starts to build", "sample", "", building, map[string]bool{"build": true, "sample": true}, false},
		{"a build agent stops building", "build", "\x00" + buildHarness, building, nil, false},
		{"a build agent that still is one", "build", "\x00" + buildHarness, building, building, true},
		{"an ordinary agent beside a change to another", "sample", "", building, nil, true},
	} {
		for _, sent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, sent before: %t", tc.name, sent), func(t *testing.T) {
				t.Parallel()
				e := newWSEnv(t, buildAgents)
				e.edge.buildAgents, e.edge.runs.build = tc.before, tc.before
				s := e.session(testTokenA)
				res := e.call(s, "prepare_invoke", map[string]any{"agent": agentArg(tc.agent), "message": wsMessage, "workspace": wsArg()})
				require.False(t, res.IsError, "%s", toolText(res))
				prep := decodeStructured[prepareInvokeOutput](t, res)
				epoch, nonce, bind16, _, ok := parseAsyncMessageIDWithTime(prep.MessageID, wsNow)
				require.True(t, ok)
				scope := workspaceScope(workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, e.edge.definitions[tc.agent]) + tc.bound
				assert.True(t, validateAsyncBinding(epoch, nonce, bind16, prep.PrincipalFingerprint, prep.Agent, scope, prep.ContentSHA256))

				args := invokeArgs(prep, wsArg())
				args["agent"] = agentArg(tc.agent)
				var want []string
				if sent {
					res = e.call(s, "invoke_agent", args)
					require.False(t, res.IsError, "%s", toolText(res))
					want = append(want, agentPathPrefix+prep.RunAgent)
				}
				writes := e.writes()
				e.edge.buildAgents, e.edge.runs.build = tc.after, tc.after

				res = e.call(s, "invoke_agent", args)
				if tc.sends {
					require.False(t, res.IsError, "%s", toolText(res))
					want = append(want, agentPathPrefix+prep.RunAgent)
				} else {
					assertFailure(t, res, "invalid_argument")
					assert.Equal(t, writes, e.writes(), "nothing may be created, probed or deleted")
				}
				_, paths := e.sent()
				assert.Equal(t, want, paths)
			})
		}
	}
}

// A finished run is not continued once its template gets another Harness: a build run's shell goes when the
// operator switches building off, and a run made before its agent built has none of it.
func TestContinuationAfterBuildSwitch(t *testing.T) {
	t.Parallel()
	const refusal = "this session's build agent was switched off or changed by the operator; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"
	building := map[string]bool{"build": true}
	for _, tc := range []struct {
		name, template string
		made           bool            // the Agent is on the build Harness
		before, after  map[string]bool // the build agents at the first prepare and afterwards
		sends          bool
	}{
		{"the build agent is switched off", "build", true, building, nil, false},
		{"the agent starts to build", "sample", false, nil, map[string]bool{"sample": true}, false},
		{"a build agent that still is one", "build", true, building, building, true},
		{"an ordinary agent beside a change to another", "sample", false, building, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, buildAgents)
			e.seedRunSession(false)
			run := runAgentName(fingerprintA, tc.template, testRepoURL, testRepoCommit, tc.made)
			e.sessionOn(run)
			e.putAgent(run, thinSpec(tc.template, testRepoURL, testRepoCommit, "", tc.made))
			e.ctrl.reads.addTask(findTestTask{sessionID: "sess-run", taskID: "task-run", state: "TASK_STATE_COMPLETED",
				items: []map[string]any{findUserItem(0, "m-1", "task-run", "sess-run", "q")}})
			e.edge.runs.build = tc.before
			s := e.session(testTokenA)
			args := map[string]any{"session_id": "sess-run", "message": "and the tests?"}
			first := e.call(s, "prepare_invoke", args)
			require.False(t, first.IsError, "%s", toolText(first))
			messageID := decodeStructured[prepareInvokeOutput](t, first).MessageID
			e.edge.runs.build = tc.after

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
				res := e.call(s, caller.tool, call)
				if !tc.sends {
					assertFailure(t, res, "permission_denied")
					assert.Equal(t, refusal, resultText(t, res), caller.name)
				} else if caller.name != "synchronous send" {
					assert.False(t, res.IsError, "%s: %s", caller.name, toolText(res))
				}
			}

			_, paths := e.sent()
			e.ctrl.reads.mu.Lock()
			synchronous := slices.Contains(e.ctrl.reads.toolNames, "invoke_agent")
			e.ctrl.reads.mu.Unlock()
			assert.Equal(t, tc.sends, synchronous, "the synchronous send reaches the controller")
			if tc.sends {
				assert.Equal(t, []string{agentPathPrefix + run}, paths)
			} else {
				assert.Empty(t, paths)
			}
			assert.Zero(t, e.writes(), "a continuation writes nothing")
			// The refusal says the results stay readable.
			assert.False(t, e.call(s, "list_tasks", map[string]any{"session_id": "sess-run", "page_size": findTasksPageSize}).IsError)
			assert.False(t, e.call(s, "get_task", map[string]any{"session_id": "sess-run", "task_id": "task-run", "max_bytes": maxMCPResult}).IsError)
		})
	}
}

// After an agent became a build agent, or stopped being one, list_sessions no longer lists the runs it started
// before, and list_runs lists them under the run Agent's name and without the repository.
func TestListedRunsAfterBuildSwitch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		made  bool // the run's Agent is on the build Harness
		build bool // the agent builds now
	}{
		{"an ordinary agent", false, false},
		{"a build agent", true, true},
		{"the agent became a build agent", false, true},
		{"the agent stopped being one", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			build := map[string]bool{"sample": tc.build}
			run := runAgentName(fingerprintA, "sample", testRepoURL, testRepoCommit, tc.made)
			agent := func(now time.Time) *clusterAgent {
				return &clusterAgent{uid: "uid-run", created: now, ready: true,
					spec: thinSpec("sample", testRepoURL, testRepoCommit, "", tc.made)}
			}
			same := tc.made == tc.build

			sessions := newRunsEnv(t)
			sessions.edge.runs.build = build
			sessions.kube.put(run, agent(sessions.clock.now()))
			sessions.addRunSession(testTokenA, run, "sess-run", ready)
			ids := sessions.list(testTokenA, nil).runIDs(t)

			all := newListRunsEnv(t)
			all.edge.runs.build = build
			all.kube.put(run, agent(all.clock.now()))
			all.add(testTokenA, "sess-run", agentNamespace+"/"+run, 1, "TASK_STATE_COMPLETED")
			rows := all.listRuns(testTokenA).list.Runs
			require.Len(t, rows, 1, "list_runs keeps the run")
			assert.Equal(t, "sess-run", rows[0].SessionID)

			if same {
				assert.Equal(t, []string{"sess-run"}, ids)
				assert.Equal(t, agentRef{agentNamespace, "sample"}, rows[0].Agent)
				assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, rows[0].Workspace)
				return
			}
			assert.Empty(t, ids)
			assert.Equal(t, agentRef{agentNamespace, run}, rows[0].Agent)
			assert.Nil(t, rows[0].Workspace)
		})
	}
}

package orchestration

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withEfforts lets "sample" be run at high or max instead of its default, xhigh. "review" takes a workspace
// and lists no level.
func withEfforts(cfg *Config) {
	cfg.Definitions["review"] = Definition{Model: "claude-sonnet-5-5", Provider: "mock"}
	cfg.WorkspaceAgents = []string{"review", "sample"}
	cfg.Efforts = map[string]AgentEfforts{"sample": {Default: "xhigh", Allowed: []string{"high", "max"}}}
}

// atEffort adds effort to a tool's arguments; "" adds no argument.
func atEffort(args map[string]any, effort string) map[string]any {
	if effort != "" {
		args["effort"] = effort
	}
	return args
}

func (e *wsEnv) prepareAt(s *mcp.ClientSession, effort string) prepareInvokeOutput {
	e.t.Helper()
	res := e.call(s, "prepare_invoke", atEffort(map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}, effort))
	require.False(e.t, res.IsError, "%s", toolText(res))
	return decodeStructured[prepareInvokeOutput](e.t, res)
}

func (e *wsEnv) invokeAt(s *mcp.ClientSession, prep prepareInvokeOutput, effort string) *mcp.CallToolResult {
	e.t.Helper()
	return e.call(s, "invoke_agent", atEffort(invokeArgs(prep, wsArg()), effort))
}

func (e *wsEnv) findAt(s *mcp.ClientSession, prep prepareInvokeOutput, effort string) *mcp.CallToolResult {
	e.t.Helper()
	return e.call(s, "find_invocation", atEffort(map[string]any{
		"message_id": prep.MessageID, "agent": agentArg("sample"), "workspace": wsArg(),
		"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
	}, effort))
}

// seedTask gives caller A one session of agent that holds the receipt's message.
func (e *wsEnv) seedTask(prep prepareInvokeOutput, agent string) {
	e.ctrl.reads.addSession(findTestSession{
		id: "sess-1", ownerToken: testTokenA, agent: "kagent/" + agent, state: "RUNTIME_STATE_READY", createdAt: wsNow.Format(time.RFC3339),
	})
	e.ctrl.reads.addTask(findTestTask{sessionID: "sess-1", taskID: "task-1", state: "TASK_STATE_WORKING",
		items: []map[string]any{findUserItem(0, prep.MessageID, "task-1", "sess-1", wsMessage)}})
}

func toolText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

func (e *wsEnv) assertTemplate(run, template string) {
	e.t.Helper()
	want, err := json.Marshal(thinSpec(template, testRepoURL, testRepoCommit, "", false))
	require.NoError(e.t, err)
	got, err := json.Marshal(e.kube.spec(run))
	require.NoError(e.t, err)
	assert.JSONEq(e.t, string(want), string(got))
}

func TestEffortRun(t *testing.T) {
	t.Parallel()
	for _, level := range []string{"high", "max"} {
		t.Run("a run at "+level+" uses its template from prepare to find", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, level)
			run := runAgentName(prep.PrincipalFingerprint, "sample."+level, testRepoURL, testRepoCommit, false)
			assert.Equal(t, level, prep.Effort, "the receipt repeats it")
			assert.Equal(t, "sample", prep.Agent.Name)
			assert.Equal(t, run, prep.RunAgent)
			assert.NotEqual(t, e.runName(prep), prep.RunAgent)

			res := e.invokeAt(s, prep, level)
			require.False(t, res.IsError, "%s", toolText(res))
			e.assertTemplate(run, "sample."+level)
			assert.False(t, e.kube.has(e.runName(prep)), "no run at the default level")
			_, paths := e.sent()
			require.Len(t, paths, 1)
			assert.Contains(t, paths[0], run)

			e.seedTask(prep, run)
			found := e.findAt(s, prep, level)
			require.False(t, found.IsError, "%s", toolText(found))
			assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, found).TaskID)
		})
	}

	for _, tc := range []struct{ name, prepared, used string }{
		{"the default named at prepare and left out after", "xhigh", ""},
		{"the default left out at prepare and named after", "", "xhigh"},
	} {
		t.Run(tc.name+" is the same run", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, tc.prepared)
			assert.Equal(t, tc.prepared, prep.Effort)
			assert.Equal(t, e.runName(prep), prep.RunAgent, "today's name")
			res := e.invokeAt(s, prep, tc.used)
			require.False(t, res.IsError, "%s", toolText(res))
			e.assertTemplate(prep.RunAgent, "sample")
			e.seedTask(prep, prep.RunAgent)
			found := e.findAt(s, prep, tc.used)
			require.False(t, found.IsError, "%s", toolText(found))
		})
	}

	t.Run("a receipt without effort keeps today's binding, and one with a level adds its template", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, withEfforts)
		s := e.session(testTokenA)
		plain, high := e.prepareAt(s, ""), e.prepareAt(s, "high")
		scope := workspaceScope(workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, e.edge.definitions["sample"])
		bound := func(prep prepareInvokeOutput, scope string) bool {
			epoch, nonce, bind16, _, ok := parseAsyncMessageIDWithTime(prep.MessageID, wsNow)
			require.True(t, ok)
			return validateAsyncBinding(epoch, nonce, bind16, prep.PrincipalFingerprint, prep.Agent, scope, prep.ContentSHA256)
		}
		assert.True(t, bound(plain, scope))
		assert.False(t, bound(high, scope))
		assert.True(t, bound(high, scope+"\x00sample.high"))
	})

	t.Run("two levels are two runs", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, withEfforts)
		s := e.session(testTokenA)
		high, deepest := e.prepareAt(s, "high"), e.prepareAt(s, "max")
		assert.NotEqual(t, high.RunAgent, deepest.RunAgent)
		require.False(t, e.invokeAt(s, high, "high").IsError)
		require.False(t, e.invokeAt(s, deepest, "max").IsError)
		e.assertTemplate(high.RunAgent, "sample.high")
		e.assertTemplate(deepest.RunAgent, "sample.max")
	})
}

func TestEffortBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prepared, used string
		// found: the receipt is bound to the agent's own template, which find_invocation always tries.
		found bool
	}{
		{"a level changed", "high", "max", false},
		{"a level dropped", "high", "", false},
		{"a level changed to the default", "high", "xhigh", false},
		{"a level added", "", "high", true},
		{"a level added to a receipt that named the default", "xhigh", "max", true},
	} {
		t.Run(tc.name+" fails invoke", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, tc.prepared)
			assertFailure(t, e.invokeAt(s, prep, tc.used), "invalid_argument")
			e.assertNothingSentOrWritten()
			e.seedTask(prep, prep.RunAgent)
			found := e.findAt(s, prep, tc.used)
			if !tc.found {
				assertFailure(t, found, "outcome_unknown")
				return
			}
			require.False(t, found.IsError, "%s", toolText(found))
			assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, found).TaskID)
		})
	}
}

// find_invocation reads a run that may already exist, so what the agent allows now does not decide its answer.
func TestEffortFind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, level string
		now         map[string]AgentEfforts
	}{
		{"a level since removed from the list", "max", map[string]AgentEfforts{"sample": {Default: "xhigh", Allowed: []string{"high"}}}},
		{"no levels declared at all any more", "max", nil},
		{"the default named at prepare and changed since", "xhigh", map[string]AgentEfforts{"sample": {Default: "high", Allowed: []string{"xhigh"}}}},
		{"the default named at prepare and gone since", "xhigh", nil},
		{"a level that became the default", "high", map[string]AgentEfforts{"sample": {Default: "high", Allowed: []string{"max"}}}},
	} {
		t.Run(tc.name+" still finds the run", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, tc.level)
			res := e.invokeAt(s, prep, tc.level)
			require.False(t, res.IsError, "%s", toolText(res))
			e.seedTask(prep, prep.RunAgent)
			e.edge.efforts = tc.now

			found := e.findAt(s, prep, tc.level)
			require.False(t, found.IsError, "%s", toolText(found))
			assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, found).TaskID)
		})
	}

	t.Run("a level that was never bound is a wrong binding", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, withEfforts)
		s := e.session(testTokenA)
		prep := e.prepareAt(s, "high")
		e.seedTask(prep, prep.RunAgent)
		want := e.findAt(s, prep, "")
		assertFailure(t, want, "outcome_unknown")
		for _, level := range []string{"max", "low", "xhigh"} {
			got := e.findAt(s, prep, level)
			assertFailure(t, got, "outcome_unknown")
			assert.Equal(t, toolText(want), toolText(got), level)
		}
	})

	t.Run("no run found is the same answer with and without a level", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, withEfforts)
		s := e.session(testTokenA)
		plain, deepest := e.prepareAt(s, ""), e.prepareAt(s, "max")
		e.edge.efforts = nil
		want, got := e.findAt(s, plain, ""), e.findAt(s, deepest, "max")
		assertFailure(t, want, "outcome_unknown")
		assertFailure(t, got, "outcome_unknown")
		assert.Equal(t, toolText(want), toolText(got))
	})

	for _, tc := range []struct{ name, session string }{
		{"no workspace", ""},
		{"a session and no workspace", "sess-gone"},
	} {
		t.Run("effort with "+tc.name+" never says that nothing was sent", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, "max")
			find := func(effort string) *mcp.CallToolResult {
				args := atEffort(map[string]any{
					"message_id": prep.MessageID, "agent": agentArg("sample"),
					"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
				}, effort)
				if tc.session != "" {
					args["session_id"] = tc.session
				}
				return e.call(s, "find_invocation", args)
			}
			want, got := find(""), find("max")
			assertFailure(t, want, "outcome_unknown")
			assertFailure(t, got, "outcome_unknown")
			assert.Equal(t, toolText(want), toolText(got))
		})
	}
}

func TestEffortRefusals(t *testing.T) {
	t.Parallel()
	const needs = "effort needs a named agent and a workspace, and is never used with session_id"
	fresh := func(agent, effort string) map[string]any {
		return map[string]any{"agent": agentArg(agent), "message": wsMessage, "workspace": wsArg(), "effort": effort}
	}
	without := func(args map[string]any, key string) map[string]any {
		delete(args, key)
		return args
	}
	with := func(args map[string]any, key string, value any) map[string]any {
		args[key] = value
		return args
	}
	messageID := fmt.Sprintf("ddm-%d-00112233445566778899aabbccddeeff-0123456789abcdef", wsNow.Unix())
	invoke := func(args map[string]any) map[string]any {
		args["message_id"], args["return_immediately"] = messageID, true
		return args
	}
	find := func(args map[string]any) map[string]any {
		delete(args, "message")
		args["message_id"] = messageID
		args["expected_principal_fingerprint"] = "0123456789abcdef"
		args["expected_content_sha256"] = contentSHA256(wsMessage)
		return args
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"prepare without a workspace", "prepare_invoke", without(fresh("sample", "high"), "workspace"), needs},
		{"prepare with the default level and no workspace", "prepare_invoke", without(fresh("sample", "xhigh"), "workspace"), needs},
		{"prepare with a session", "prepare_invoke", with(without(without(fresh("sample", "high"), "agent"), "workspace"), "session_id", "sess-1"), needs},
		{"prepare that would be routed", "prepare_invoke", without(fresh("sample", "high"), "agent"), needs},
		{"prepare at a level that is not allowed", "prepare_invoke", fresh("sample", "low"), "this agent takes effort high or max"},
		{"prepare at a level that does not exist", "prepare_invoke", fresh("sample", "<planted>"), "this agent takes effort high or max"},
		{"prepare on an agent with no list", "prepare_invoke", fresh("review", "high"), "this agent takes no effort; leave effort out"},
		{"invoke at a level that is not allowed", "invoke_agent", invoke(fresh("sample", "low")), "this agent takes effort high or max"},
		{"invoke without a workspace", "invoke_agent", invoke(without(fresh("sample", "high"), "workspace")), needs},
		{"invoke with a session", "invoke_agent", invoke(with(without(without(fresh("sample", "high"), "agent"), "workspace"), "session_id", "sess-1")), needs},
		{
			"a synchronous invoke", "invoke_agent", without(fresh("sample", "high"), "workspace"),
			"effort needs a workspace and return_immediately=true with a message_id from prepare_invoke",
		},
		{"find with a level that is no plain word", "find_invocation", find(fresh("sample", "<planted>")), errMCPParams.Error()},
		{"find with a level too long for a template name", "find_invocation", find(fresh("sample", strings.Repeat("a", 57))), errMCPParams.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			res := e.call(e.session(testTokenA), tc.tool, maps.Clone(tc.args))
			assertFailure(t, res, "invalid_argument")
			assert.Contains(t, toolText(res), tc.want)
			assert.NotContains(t, toolText(res), "planted", "the caller's value is not echoed")
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("github"), "refused before the commit is looked up")
			assert.Zero(t, e.ctrl.reads.totalRequests.Load())
		})
	}

	t.Run("a level the operator has since removed is refused at invoke", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, withEfforts)
		s := e.session(testTokenA)
		prep := e.prepareAt(s, "max")
		e.edge.efforts["sample"] = AgentEfforts{Default: "xhigh", Allowed: []string{"high"}}
		assertFailure(t, e.invokeAt(s, prep, "max"), "invalid_argument")
		e.assertNothingSentOrWritten()
	})
}

func TestEffortListSessions(t *testing.T) {
	t.Parallel()
	e := newRunsEnv(t, withEfforts)
	type run struct{ template, id, effort string }
	own := []run{{"sample", "run-plain", ""}, {"sample.high", "run-high", "high"}, {"sample.max", "run-max", "max"}}
	for i, r := range own {
		name := e.addRun(testTokenA, r.template, testRepoURL, testRepoCommit)
		e.kube.agents[name].created = e.clock.now().Add(-time.Duration(i) * time.Minute)
		e.addRunSession(testTokenA, name, r.id, ready)
	}
	for _, r := range own {
		name := e.addRun(testTokenB, r.template, testRepoURL, testRepoCommit)
		e.addRunSession(testTokenB, name, "b-"+r.id, ready)
		// Another caller's run Agent is never asked, whoever the session inside it belongs to.
		e.addRunSession(testTokenA, name, "a-in-b-"+r.id, ready)
	}
	// A level the operator has since removed from the list, or never listed, is still the caller's run.
	gone := e.addRun(testTokenA, "sample.low", testRepoURL, testRepoCommit)
	e.kube.agents[gone].created = e.clock.now().Add(-time.Hour)
	e.addRunSession(testTokenA, gone, "run-low", ready)
	// Only the agent's own name, or that name, a dot and a plain word, is one of its templates.
	for i, template := range []string{"sample.low.low", "sample.High", "sample.", "sampler.high", "review.high"} {
		other := e.addRun(testTokenA, template, testRepoURL, testRepoCommit)
		e.addRunSession(testTokenA, other, fmt.Sprintf("run-other-%d", i), ready)
	}
	// An Agent whose name was derived for one level and whose template is another is not this caller's run.
	mismatched := runAgentName(e.fingerprint(testTokenA), "sample.high", otherRepoURL, otherCommit, false)
	e.kube.put(mismatched, &clusterAgent{uid: "uid-x", created: e.clock.now(), ready: true, spec: thinSpec("sample.max", otherRepoURL, otherCommit, "", false)})
	e.addRunSession(testTokenA, mismatched, "run-mismatched", ready)
	e.forget()

	got := e.list(testTokenA, nil)
	require.False(t, got.isError, got.raw)
	var efforts []run
	for _, r := range got.runs(t) {
		efforts = append(efforts, run{id: r.ID, effort: r.Effort})
	}
	want := []run{{id: "run-plain"}, {id: "run-high", effort: "high"}, {id: "run-max", effort: "max"}, {id: "run-low", effort: "low"}}
	assert.Equal(t, want, efforts, "newest first; the controller's own effort member is never passed on")
	assert.NotContains(t, string(got.structured["runs"]), planted)

	// The same runs are listed when the agent lists no level any more.
	e.edge.efforts = nil
	again := e.list(testTokenA, nil)
	require.False(t, again.isError, again.raw)
	assert.JSONEq(t, string(got.structured["runs"]), string(again.structured["runs"]))
}

func TestEffortListAgents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate []func(*Config)
		want   string
	}{
		{
			"the default and the allowed levels of an agent with a list", []func(*Config){withEfforts},
			`{"agents":[{"namespace":"kagent","name":"review"},` +
				`{"namespace":"kagent","name":"sample","effort":"xhigh","allowed_efforts":["high","max"]}]}`,
		},
		{
			"no default when none is set", []func(*Config){func(c *Config) {
				c.Efforts = map[string]AgentEfforts{"sample": {Allowed: []string{"low"}}}
			}},
			`{"agents":[{"namespace":"kagent","name":"review"},{"namespace":"kagent","name":"sample","allowed_efforts":["low"]}]}`,
		},
		{
			"today's list without any", nil,
			`{"agents":[{"namespace":"kagent","name":"review"},{"namespace":"kagent","name":"sample"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, tc.mutate...)
			res := e.call(e.session(testTokenA), "list_agents", map[string]any{})
			require.False(t, res.IsError, "%s", toolText(res))
			got, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

func TestEffortConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		agent string
		give  AgentEfforts
		ok    bool
	}{
		{"a default and two levels", "sample", AgentEfforts{Default: "xhigh", Allowed: []string{"high", "max"}}, true},
		{"no default", "sample", AgentEfforts{Allowed: []string{"none"}}, true},
		{"an agent with no definition", "review", AgentEfforts{Allowed: []string{"high"}}, false},
		{"no level", "sample", AgentEfforts{Default: "high"}, false},
		{"an empty level", "sample", AgentEfforts{Allowed: []string{""}}, false},
		{"a level with a dot", "sample", AgentEfforts{Allowed: []string{"high.max"}}, false},
		{"a level in capitals", "sample", AgentEfforts{Allowed: []string{"High"}}, false},
		{"a repeated level", "sample", AgentEfforts{Allowed: []string{"high", "high"}}, false},
		{"the default listed", "sample", AgentEfforts{Default: "high", Allowed: []string{"high"}}, false},
		{"a default that is no level", "sample", AgentEfforts{Default: "a b", Allowed: []string{"high"}}, false},
		{"a template name over 63 characters", "sample", AgentEfforts{Allowed: []string{strings.Repeat("a", 57)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig()
			cfg.Definitions = map[string]Definition{"sample": {Model: "claude-sonnet-5-5", Provider: "mock"}}
			cfg.Efforts = map[string]AgentEfforts{tc.agent: tc.give}
			_, err := New(cfg, fixtureReview, "http://controller.fixture.test", &http.Client{})
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "effort")
			}
		})
	}
}

// A filter can be given levels for an agent that takes no workspace, as under a chart older than itself. It
// starts, and offers and runs none of them.
func TestEffortWithoutAWorkspace(t *testing.T) {
	t.Parallel()
	// Both agents have levels, and only "review" takes a workspace.
	levelsWithoutKey := func(c *Config) {
		withEfforts(c)
		c.WorkspaceAgents = []string{"review"}
		c.Efforts["review"] = AgentEfforts{Allowed: []string{"low"}}
	}

	t.Run("list_agents shows the levels only of the agent with the key", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, levelsWithoutKey)
		res := e.call(e.session(testTokenA), "list_agents", map[string]any{})
		require.False(t, res.IsError, "%s", toolText(res))
		got, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		assert.JSONEq(t, `{"agents":[{"namespace":"kagent","name":"review","allowed_efforts":["low"]},`+
			`{"namespace":"kagent","name":"sample"}]}`, string(got))
	})

	messageID := fmt.Sprintf("ddm-%d-00112233445566778899aabbccddeeff-0123456789abcdef", wsNow.Unix())
	for _, tc := range []struct{ name, tool, effort string }{
		{"prepare_invoke at a level", "prepare_invoke", "high"},
		{"prepare_invoke at the default", "prepare_invoke", "xhigh"},
		{"prepare_invoke without effort", "prepare_invoke", ""},
		{"invoke_agent at a level", "invoke_agent", "max"},
		{"invoke_agent without effort", "invoke_agent", ""},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, levelsWithoutKey)
			args := atEffort(map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}, tc.effort)
			if tc.tool == "invoke_agent" {
				args["message_id"], args["return_immediately"] = messageID, true
			}
			res := e.call(e.session(testTokenA), tc.tool, args)
			assertFailure(t, res, "permission_denied")
			assert.Contains(t, toolText(res), "this agent does not take a workspace")
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("github"))
		})
	}

	for _, level := range []string{"", "max"} {
		t.Run("a run at level "+level+" is still found after the agent lost the key", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t, withEfforts)
			s := e.session(testTokenA)
			prep := e.prepareAt(s, level)
			res := e.invokeAt(s, prep, level)
			require.False(t, res.IsError, "%s", toolText(res))
			// What a filter holds once the chart names "sample" no longer.
			delete(e.edge.workspaceAgents, "sample")
			delete(e.edge.efforts, "sample")

			unlisted := e.findAt(s, prep, level)
			assertFailure(t, unlisted, "outcome_unknown")
			e.seedTask(prep, prep.RunAgent)
			found := e.findAt(s, prep, level)
			require.False(t, found.IsError, "%s", toolText(found))
			assert.Equal(t, "task-1", decodeStructured[asyncTaskResult](t, found).TaskID)
			_, paths := e.sent()
			assert.Len(t, paths, 1, "find_invocation sends nothing")

			assertFailure(t, e.invokeAt(s, prep, level), "permission_denied")
		})
	}
}

package orchestration

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	routeMessage = "perform a security review of repo xyz"
	// serverText stands for anything a decision model or the network could say; it must never reach a caller.
	serverText = "SERVER-TEXT-7731"
)

// routingEnv is a workspace-capable filter whose decision model is a local stub.
type routingEnv struct {
	*wsEnv
	gw *stubGateway
}

// newRoutingEnv serves a filter with two declared agents that take a workspace, review and sample, and the decision model behind reply.
func newRoutingEnv(t *testing.T, reply func(http.ResponseWriter, *http.Request), timeout time.Duration, mutate ...func(*Config)) *routingEnv {
	t.Helper()
	gw := &stubGateway{reply: reply}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	withModel := func(c *Config) {
		c.DecisionsModel, c.DecisionsURL = testDecisionsModel, testDecisionsURL
		c.Definitions = map[string]Definition{
			"review": {Model: "claude-opus-5-6", Provider: "mock"},
			"sample": {Model: "claude-sonnet-5-5", Provider: "mock"},
		}
		c.WorkspaceAgents = []string{"review", "sample"}
	}
	e := newWSEnv(t, append([]func(*Config){withModel}, mutate...)...)
	require.NotNil(t, e.edge.decisions)
	client := newDecisionsClient(timeout)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	e.edge.decisions.client = client
	return &routingEnv{wsEnv: e, gw: gw}
}

func (e *routingEnv) route(s *mcp.ClientSession, message string, ws map[string]any) *mcp.CallToolResult {
	e.t.Helper()
	args := map[string]any{"message": message}
	if ws != nil {
		args["workspace"] = ws
	}
	return e.call(s, "prepare_invoke", args)
}

// assertUndecided checks the whole refusal: the code, no receipt, no message ID, nothing sent or written, and no
// text from the model or the network.
func (e *routingEnv) assertUndecided(res *mcp.CallToolResult, candidates ...string) {
	e.t.Helper()
	assertFailure(e.t, res, "routing_undecided")
	assert.Nil(e.t, res.StructuredContent, "no receipt")
	text := resultText(e.t, res)
	assert.NotContains(e.t, text, "ddm-", "no message ID is minted")
	assert.Contains(e.t, text, "only the decision model was asked, no agent got the message and no message_id was minted")
	assert.NotContains(e.t, text, "nothing was sent", "the decision model was sent the message")
	assert.NotContains(e.t, text, serverText)
	assert.Contains(e.t, text, strings.Join(candidates, ", "), "the candidates are named")
	e.assertNothingSentOrWritten()
}

// criteriaKeys are the agents the filter offered the decision model in its first request.
func (e *routingEnv) criteriaKeys() []string {
	e.t.Helper()
	e.gw.mu.Lock()
	body := e.gw.bodies[0]
	e.gw.mu.Unlock()
	var req decisionsRequest
	require.NoError(e.t, json.Unmarshal([]byte(body), &req))
	var keys []string
	for k := range req.Questions[decisionsKey].Criteria {
		keys = append(keys, k)
	}
	return keys
}

func choiceReply(choice string, confidence float64, probabilities string) func(http.ResponseWriter, *http.Request) {
	body := `{"type":"choice","choice":"` + choice + `","confidence":` + jsonNumber(confidence)
	if probabilities != "" {
		body += `,"probabilities":` + probabilities
	}
	return answerReply(body + `}`)
}

func jsonNumber(f float64) string {
	raw, _ := json.Marshal(f)
	return string(raw)
}

func TestRoutingPicks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      func(http.ResponseWriter, *http.Request)
		want       string
		confidence float64
	}{
		{"at the threshold", choiceReply("review", 0.7, `{"review":0.7,"sample":0.2}`), "review", 0.7},
		{"above the threshold", choiceReply("sample", 0.8, `{"review":0.1,"sample":0.8}`), "sample", 0.8},
		{"a certain answer", choiceReply("review", 1, ""), "review", 1},
	} {
		for _, withWorkspace := range []bool{false, true} {
			name := tc.name + " without a workspace"
			var ws map[string]any
			if withWorkspace {
				name, ws = tc.name+" with a workspace", wsArg()
			}
			t.Run(name, func(t *testing.T) {
				e := newRoutingEnv(t, tc.reply, decisionsTimeout)
				res := e.route(e.session(testTokenA), routeMessage, ws)
				require.False(t, res.IsError, "%+v", res)
				prep := decodeStructured[prepareInvokeOutput](t, res)
				assert.Equal(t, agentRef{agentNamespace, tc.want}, prep.Agent)
				assert.Equal(t, "fresh", prep.SessionMode)
				require.NotNil(t, prep.Routing)
				assert.Equal(t, "decision-model", prep.Routing.Source)
				assert.Equal(t, testDecisionsModel, prep.Routing.Model)
				assert.InDelta(t, tc.confidence, prep.Routing.Confidence, 1e-9)
				names := make([]string, 0, len(prep.Routing.Candidates))
				for _, c := range prep.Routing.Candidates {
					names = append(names, c.Name)
				}
				assert.ElementsMatch(t, []string{"review", "sample"}, names, "the receipt names every candidate")
				assert.Equal(t, 1, e.gw.calls())
				scope := sessionScope("")
				if withWorkspace {
					scope = workspaceScope(*prep.Workspace, e.edge.definitions[tc.want])
				}
				id := makeTestIdentity(testSubject, testTokenA+"-uid")
				assert.True(t, validateAsyncMessageID(prep.MessageID, wsNow, prep.Origin, id, prep.Agent, scope, routeMessage),
					"the message ID binds the chosen agent")
				assert.Equal(t, withWorkspace, prep.Workspace != nil)
				e.assertNothingSentOrWritten()
			})
		}
	}
}

func TestRoutingReceiptShape(t *testing.T) {
	e := newRoutingEnv(t, choiceReply("review", 0.8, `{"review":0.8,"sample":0.2}`), decisionsTimeout)
	res := e.route(e.session(testTokenA), routeMessage, nil)
	require.False(t, res.IsError, "%+v", res)
	raw := structuredMap(t, res)
	assert.JSONEq(t, `{"source":"decision-model","model":"jev-1-14","confidence":0.8,
		"candidates":[{"name":"review","probability":0.8},{"name":"sample","probability":0.2}]}`, mustJSON(t, raw["routing"]))
	assert.Equal(t, "claude-opus-5-6", raw["model"], "the destination of the chosen agent is shown too")
	assert.Equal(t, "mock", raw["provider"])
}

func TestRoutingDecisionRequest(t *testing.T) {
	t.Run("the model sees the request text and the candidates, never the repository or the commit", func(t *testing.T) {
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout)
		res := e.route(e.session(testTokenA), routeMessage, wsArg())
		require.False(t, res.IsError, "%+v", res)
		require.Equal(t, 1, e.gw.calls())
		body := e.gw.bodies[0]
		var req decisionsRequest
		require.NoError(t, json.Unmarshal([]byte(body), &req))
		assert.Equal(t, routeMessage, req.State)
		assert.Equal(t, testDecisionsModel, req.Model)
		for _, banned := range []string{testRepoURL, testRepoCommit, "octocat", "workspace", "github"} {
			assert.NotContains(t, body, banned)
		}
		assert.Empty(t, e.gw.headers[0].Get("Authorization"), "the caller's bearer never goes to the model")
		assert.ElementsMatch(t, []string{"review", "sample"}, e.criteriaKeys())
	})
	t.Run("a description reaches the model for a candidate that has one", func(t *testing.T) {
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout, func(c *Config) {
			c.AgentDescriptions = map[string]string{"review": "Reviews code for defects."}
		})
		require.False(t, e.route(e.session(testTokenA), routeMessage, nil).IsError)
		assert.Contains(t, e.gw.bodies[0], "Reviews code for defects.")
	})
	t.Run("without a workspace the candidates are the allowed agents, with one only the declared ones", func(t *testing.T) {
		more := func(c *Config) { c.Agents = []string{"extra", "review", "sample"} }
		e := newRoutingEnv(t, choiceReply("extra", 0.9, ""), decisionsTimeout, more)
		prep := decodeStructured[prepareInvokeOutput](t, e.route(e.session(testTokenA), routeMessage, nil))
		assert.Equal(t, agentRef{agentNamespace, "extra"}, prep.Agent, "an allowed agent with no definition may be routed to")
		assert.ElementsMatch(t, []string{"extra", "review", "sample"}, e.criteriaKeys())

		e = newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout, more)
		require.False(t, e.route(e.session(testTokenA), routeMessage, wsArg()).IsError)
		assert.ElementsMatch(t, []string{"review", "sample"}, e.criteriaKeys(), "with a workspace, only agents that take one")
	})
}

func TestRoutingOneCandidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  func(*Config)
		ws   map[string]any
	}{
		{"one allowed agent", func(c *Config) {
			c.Agents = []string{"sample"}
			c.Definitions = map[string]Definition{"sample": {Model: "m", Provider: "mock"}}
			c.WorkspaceAgents = []string{"sample"}
		}, nil},
		{"one workspace agent among two declared", func(c *Config) { c.WorkspaceAgents = []string{"sample"} }, wsArg()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRoutingEnv(t, func(http.ResponseWriter, *http.Request) { t.Error("one candidate needs no model") }, decisionsTimeout,
				func(c *Config) { tc.cfg(c) })
			res := e.route(e.session(testTokenA), routeMessage, tc.ws)
			require.False(t, res.IsError, "%+v", res)
			prep := decodeStructured[prepareInvokeOutput](t, res)
			assert.Equal(t, agentRef{agentNamespace, "sample"}, prep.Agent)
			require.NotNil(t, prep.Routing)
			assert.Equal(t, sourceOnlyCandidate, prep.Routing.Source)
			assert.Empty(t, prep.Routing.Model)
			assert.InDelta(t, 1.0, prep.Routing.Confidence, 1e-9)
			require.Len(t, prep.Routing.Candidates, 1)
			assert.Equal(t, "sample", prep.Routing.Candidates[0].Name)
			assert.Nil(t, prep.Routing.Candidates[0].Probability, "no model was asked, so no probability")
			assert.Zero(t, e.gw.calls())
			e.assertNothingSentOrWritten()
		})
	}
	t.Run("a long request is not refused when no model is asked", func(t *testing.T) {
		e := newRoutingEnv(t, func(http.ResponseWriter, *http.Request) { t.Error("one candidate needs no model") }, decisionsTimeout,
			func(c *Config) {
				c.Agents = []string{"sample"}
				c.Definitions = map[string]Definition{"sample": {Model: "m", Provider: "mock"}}
				c.WorkspaceAgents = []string{"sample"}
			})
		res := e.route(e.session(testTokenA), strings.Repeat("a", maxSuggestTask+1), nil)
		assert.False(t, res.IsError, "%+v", res)
	})
}

func TestRoutingUndecided(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		http.Error(w, serverText, http.StatusGatewayTimeout)
	}
	for _, tc := range []struct {
		name    string
		reply   func(http.ResponseWriter, *http.Request)
		timeout time.Duration
	}{
		{"just below the threshold", choiceReply("review", 0.69, ""), decisionsTimeout},
		{"no confidence", answerReply(`{"type":"choice","choice":"review"}`), decisionsTimeout},
		{"zero confidence", choiceReply("review", 0, ""), decisionsTimeout},
		{"a refusal", answerReply(`{"type":"refusal","message":"` + serverText + `"}`), decisionsTimeout},
		{"an HTTP error", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, serverText, http.StatusInternalServerError)
		}, decisionsTimeout},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://elsewhere.test/"+serverText, http.StatusFound)
		}, decisionsTimeout},
		{"a reply that is not JSON", jsonReply(serverText), decisionsTimeout},
		{"a reply with no answer", jsonReply(`{"answers":{}}`), decisionsTimeout},
		{"an answer of another type", answerReply(`{"type":"score","choice":"review","confidence":0.9}`), decisionsTimeout},
		{"a choice that is no agent", choiceReply("ghost-"+serverText, 0.95, ""), decisionsTimeout},
		{"a confidence out of range", choiceReply("review", 1.5, ""), decisionsTimeout},
		{"a timeout", slow, 100 * time.Millisecond},
	} {
		for _, withWorkspace := range []bool{false, true} {
			name := tc.name + " without a workspace"
			var ws map[string]any
			if withWorkspace {
				name, ws = tc.name+" with a workspace", wsArg()
			}
			t.Run(name, func(t *testing.T) {
				// "extra" is allowed but takes no workspace, so with a workspace it is outside the candidates.
				e := newRoutingEnv(t, tc.reply, tc.timeout, func(c *Config) { c.Agents = []string{"extra", "review", "sample"} })
				candidates := []string{"extra", "review", "sample"}
				if withWorkspace {
					candidates = []string{"review", "sample"}
				}
				e.assertUndecided(e.route(e.session(testTokenA), routeMessage, ws), candidates...)
				assert.Equal(t, 1, e.gw.calls(), "the filter never retries a failed call")
				assert.Zero(t, e.events.count("github"), "no commit check for a request that was not routed")
			})
		}
	}
}

func TestRoutingChoiceOutsideTheCandidates(t *testing.T) {
	// extra is an allowed and declared agent, so the model may name it; it takes no workspace, so with one it
	// is no candidate.
	e := newRoutingEnv(t, choiceReply("extra", 0.95, ""), decisionsTimeout, func(c *Config) {
		c.Agents = []string{"extra", "review", "sample"}
		c.Definitions["extra"] = Definition{Model: "m", Provider: "mock"}
	})
	e.assertUndecided(e.route(e.session(testTokenA), routeMessage, wsArg()), "review", "sample")
	assert.Equal(t, 1, e.gw.calls())
}

func TestRoutingRefusesBeforeAnyModelCall(t *testing.T) {
	never := func(http.ResponseWriter, *http.Request) { t.Error("the model must not be asked") }
	for _, tc := range []struct {
		name string
		cfg  func(*Config)
		args map[string]any
		code string
		text string // the exact text, where the case pins it
	}{
		{name: "a request over 16384 bytes", args: map[string]any{"message": strings.Repeat("a", maxSuggestTask+1)}, code: "invalid_argument"},
		{name: "a blank request", args: map[string]any{"message": " \n "}, code: "invalid_argument"},
		{name: "an agent and a session", args: map[string]any{"message": routeMessage, "agent": agentArg("review"), "session_id": "sess-run"}, code: "invalid_argument"},
		{name: "a workspace with a session", args: map[string]any{"message": routeMessage, "session_id": "sess-run", "workspace": wsArg()}, code: "invalid_argument"},
		{name: "a malformed workspace", args: map[string]any{"message": routeMessage, "workspace": map[string]any{"url": "http://github.com/o/r", "commit": testRepoCommit}}, code: "invalid_argument"},
		{name: "a short commit", args: map[string]any{"message": routeMessage, "workspace": map[string]any{"url": testRepoURL, "commit": "7fd1a60"}}, code: "invalid_argument"},
		{name: "a workspace with no Kubernetes client", cfg: func(c *Config) { c.Runs = nil }, args: map[string]any{"message": routeMessage, "workspace": wsArg()}, code: "permission_denied"},
		{
			name: "a workspace with no declared agent", cfg: func(c *Config) { c.Definitions, c.WorkspaceAgents = nil, nil },
			args: map[string]any{"message": routeMessage, "workspace": wsArg()}, code: "permission_denied", text: "no agent takes a workspace",
		},
		{
			name: "a workspace with no workspace agent", cfg: func(c *Config) { c.WorkspaceAgents = nil },
			args: map[string]any{"message": routeMessage, "workspace": wsArg()}, code: "permission_denied", text: "no agent takes a workspace",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*Config)
			if tc.cfg != nil {
				mutate = append(mutate, tc.cfg)
			}
			e := newRoutingEnv(t, never, decisionsTimeout, mutate...)
			res := e.call(e.session(testTokenA), "prepare_invoke", tc.args)
			assertFailure(t, res, tc.code)
			if tc.text != "" {
				assert.Equal(t, tc.text, toolText(res))
			}
			assert.Zero(t, e.gw.calls())
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("github"))
		})
	}
	t.Run("a request of exactly 16384 bytes is routed", func(t *testing.T) {
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout)
		res := e.route(e.session(testTokenA), strings.Repeat("a", maxSuggestTask), nil)
		assert.False(t, res.IsError, "%+v", res)
		assert.Equal(t, 1, e.gw.calls())
	})
	t.Run("a commit GitHub does not serve is workspace_not_found, with no receipt", func(t *testing.T) {
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout)
		e.setGitHub(gitHubMissing())
		res := e.route(e.session(testTokenA), routeMessage, wsArg())
		assertFailure(t, res, "workspace_not_found")
		assert.Nil(t, res.StructuredContent)
		e.assertNothingSentOrWritten()
	})
}

func TestRoutingNeedsADecisionModel(t *testing.T) {
	e := newWSEnv(t)
	require.Nil(t, e.edge.decisions)
	s := e.session(testTokenA)
	for _, tc := range []struct {
		name string
		ws   map[string]any
	}{{"no workspace", nil}, {"a workspace", wsArg()}} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"message": routeMessage}
			if tc.ws != nil {
				args["workspace"] = tc.ws
			}
			res := e.call(s, "prepare_invoke", args)
			assertFailure(t, res, "invalid_argument")
			assert.Contains(t, resultText(t, res), "no decision model")
			assert.Nil(t, res.StructuredContent)
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("github"))
		})
	}
}

func TestRoutingNeverChangesANamedAgent(t *testing.T) {
	t.Run("an explicit agent makes no model call and gets no routing", func(t *testing.T) {
		e := newRoutingEnv(t, func(http.ResponseWriter, *http.Request) { t.Error("a named agent is never routed") }, decisionsTimeout)
		s := e.session(testTokenA)
		for _, ws := range []map[string]any{nil, wsArg()} {
			res := e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": routeMessage, "workspace": ws})
			if ws == nil {
				res = e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": routeMessage})
			}
			require.False(t, res.IsError, "%+v", res)
			_, has := structuredMap(t, res)["routing"]
			assert.False(t, has, "the receipt of a named agent has no routing key")
			assert.Equal(t, agentRef{agentNamespace, "sample"}, decodeStructured[prepareInvokeOutput](t, res).Agent)
		}
		assert.Zero(t, e.gw.calls())
	})
	t.Run("a named agent the caller may not invoke is refused, not routed", func(t *testing.T) {
		e := newRoutingEnv(t, func(http.ResponseWriter, *http.Request) { t.Error("a named agent is never routed") }, decisionsTimeout)
		res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("elsewhere"), "message": routeMessage})
		assertFailure(t, res, "permission_denied")
		assert.Zero(t, e.gw.calls())
	})
}

func TestRoutedReceiptIsBound(t *testing.T) {
	routed := func(t *testing.T, ws map[string]any) (*routingEnv, *mcp.ClientSession, prepareInvokeOutput) {
		t.Helper()
		e := newRoutingEnv(t, choiceReply("review", 0.9, `{"review":0.9,"sample":0.1}`), decisionsTimeout)
		s := e.session(testTokenA)
		res := e.route(s, routeMessage, ws)
		require.False(t, res.IsError, "%+v", res)
		prep := decodeStructured[prepareInvokeOutput](t, res)
		require.Equal(t, "review", prep.Agent.Name)
		require.NotNil(t, prep.Routing)
		return e, s, prep
	}
	args := func(prep prepareInvokeOutput, agent string, ws map[string]any) map[string]any {
		a := map[string]any{"agent": agentArg(agent), "message": routeMessage, "message_id": prep.MessageID, "return_immediately": true}
		if ws != nil {
			a["workspace"] = ws
		}
		return a
	}
	t.Run("invoking exactly what the receipt names sends once", func(t *testing.T) {
		e, s, prep := routed(t, nil)
		res := e.call(s, "invoke_agent", args(prep, "review", nil))
		require.False(t, res.IsError, "%+v", res)
		ids, paths := e.sent()
		assert.Equal(t, []string{prep.MessageID}, ids)
		assert.Equal(t, []string{agentPathPrefix + "review"}, paths)
		assert.Equal(t, 1, e.gw.calls(), "invoking never asks the model again")
	})
	t.Run("with a workspace the Agent is built for the chosen definition", func(t *testing.T) {
		e, s, prep := routed(t, wsArg())
		res := e.call(s, "invoke_agent", args(prep, "review", wsArg()))
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, runAgentName(prep.PrincipalFingerprint, "review", testRepoURL, testRepoCommit, false), prep.RunAgent)
		assert.True(t, e.kube.has(prep.RunAgent))
		assert.Equal(t, 1, e.gw.calls())
	})
	for _, withWorkspace := range []bool{false, true} {
		var ws map[string]any
		suffix := " without a workspace"
		if withWorkspace {
			ws, suffix = wsArg(), " with a workspace"
		}
		for _, tc := range []struct {
			name string
			do   func(e *routingEnv, s *mcp.ClientSession, prep prepareInvokeOutput) *mcp.CallToolResult
		}{
			{"another agent than the receipt names", func(e *routingEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
				return e.call(s, "invoke_agent", args(p, "sample", ws))
			}},
			{"another message", func(e *routingEnv, s *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
				a := args(p, "review", ws)
				a["message"] = routeMessage + " and delete everything"
				return e.call(s, "invoke_agent", a)
			}},
			{"another caller", func(e *routingEnv, _ *mcp.ClientSession, p prepareInvokeOutput) *mcp.CallToolResult {
				return e.call(e.session(testTokenB), "invoke_agent", args(p, "review", ws))
			}},
		} {
			t.Run(tc.name+suffix, func(t *testing.T) {
				e, s, prep := routed(t, ws)
				assertFailure(t, tc.do(e, s, prep), "invalid_argument")
				assert.Zero(t, e.ctrl.sends.sendCount.Load(), "nothing is sent")
				assert.Zero(t, e.writes(), "no Agent is created")
			})
		}
	}
	t.Run("routing data is not an input of invoke_agent or find_invocation", func(t *testing.T) {
		e, s, prep := routed(t, nil)
		for _, tool := range []string{"invoke_agent", "find_invocation"} {
			a := args(prep, "review", nil)
			a["routing"] = prep.Routing
			res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: a})
			failed := err != nil || res.IsError
			assert.True(t, failed, "%s must reject a routing argument", tool)
		}
		assert.Zero(t, e.ctrl.sends.sendCount.Load())
	})
	t.Run("the message ID of a routed receipt is the one an explicit prepare of that agent would validate", func(t *testing.T) {
		_, _, prep := routed(t, nil)
		id := makeTestIdentity(testSubject, testTokenA+"-uid")
		assert.True(t, validateAsyncMessageID(prep.MessageID, wsNow, prep.Origin, id, agentRef{agentNamespace, "review"}, sessionScope(""), routeMessage))
		assert.False(t, validateAsyncMessageID(prep.MessageID, wsNow, prep.Origin, id, agentRef{agentNamespace, "sample"}, sessionScope(""), routeMessage))
	})
}

func TestRoutingCancelledCallIsABackendError(t *testing.T) {
	e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout)
	ctx, stop := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA),
		identityKey{}, makeTestIdentity(testSubject, testTokenA+"-uid")))
	e.edge.decisions.client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		stop()
		return nil, context.Canceled
	}
	_, out, err := e.edge.prepareInvoke(ctx, nil, prepareInvokeInput{Message: routeMessage})
	assert.Nil(t, out)
	require.ErrorIs(t, err, errBackend, "a caller that went away gets the backend error, not routing_undecided")
	e.assertNothingSentOrWritten()
}

func TestRoutingCandidateOrder(t *testing.T) {
	t.Parallel()
	p := func(f float64) *float64 { return &f }
	assert.Equal(t, []routingCandidate{
		{Name: "review", Probability: p(0.6)}, {Name: "sample", Probability: p(0.1)}, {Name: "a-none"}, {Name: "z-none"},
	}, scoredCandidates([]suggestedAgent{{"review", 0.6}, {"sample", 0.1}}, []string{"a-none", "review", "sample", "z-none"}))
	assert.Equal(t, []routingCandidate{{Name: "a"}, {Name: "b"}}, scoredCandidates(nil, []string{"a", "b"}))
}

func TestPrepareInvokeDescription(t *testing.T) {
	toolDescription := func(t *testing.T, e *wsEnv) string {
		t.Helper()
		tools, err := e.session(testTokenA).ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			if tool.Name == "prepare_invoke" {
				return tool.Description
			}
		}
		require.Fail(t, "prepare_invoke is not listed")
		return ""
	}
	t.Run("without a decision model the text is the original", func(t *testing.T) {
		assert.Equal(t, "Prepare a server-validated message ID and receipt for an asynchronous agent invocation.",
			toolDescription(t, newWSEnv(t, func(c *Config) { c.Runs = nil })))
	})
	t.Run("with workspaces it says what not_checked means", func(t *testing.T) {
		assert.Equal(t, "Prepare a server-validated message ID and receipt for an asynchronous agent invocation."+
			" With a workspace, a private repository works only if the operator listed it, takes a full commit, and has neither its commit nor its size checked. size_check not_checked means that the size was not compared with the gateway's limit: api.github.com's request limit was reached, or the repository is private.",
			toolDescription(t, newWSEnv(t)))
	})
	t.Run("with a decision model it says agent may be omitted", func(t *testing.T) {
		got := toolDescription(t, newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout).wsEnv)
		assert.Equal(t, "Prepare a server-validated message ID and receipt for an asynchronous agent invocation."+
			" With a workspace, a private repository works only if the operator listed it, takes a full commit, and has neither its commit nor its size checked. size_check not_checked means that the size was not compared with the gateway's limit: api.github.com's request limit was reached, or the repository is private."+
			" agent may be omitted (with no session_id) to let the gateway choose it with the decision model;"+
			" it picks only at confidence 0.7 or more, otherwise routing_undecided and no agent gets the message."+
			" Routing makes one decision-model request that sends the message to its provider.", got)
	})
}

func TestPrepareInvokeWorkspaceSchemaAllowsNoAgent(t *testing.T) {
	tools, err := newWSEnv(t).session(testTokenA).ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		if tool.Name != "prepare_invoke" {
			continue
		}
		raw, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(raw, &schema))
		assert.Equal(t, "Optional repository and commit the request runs on, with an agent that takes a workspace, or with no agent so the gateway chooses one, "+
			"and never with session_id. Use with return_immediately on invoke_agent.", schema.Properties["workspace"].Description)
		return
	}
	require.Fail(t, "prepare_invoke is not listed")
}

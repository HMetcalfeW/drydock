package orchestration

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	testDecisionsModel = "jev-1-14"
	testDecisionsURL   = "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions"
)

// stubGateway records what the filter sends to the decision model and answers with reply.
type stubGateway struct {
	mu      sync.Mutex
	headers []http.Header
	bodies  []string
	methods []string
	paths   []string
	reply   func(w http.ResponseWriter, r *http.Request)
}

func (s *stubGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.headers = append(s.headers, r.Header.Clone())
	s.bodies = append(s.bodies, string(body))
	s.methods = append(s.methods, r.Method)
	s.paths = append(s.paths, r.URL.Path)
	s.mu.Unlock()
	s.reply(w, r)
}

func (s *stubGateway) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func jsonReply(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func answerReply(answer string) func(http.ResponseWriter, *http.Request) {
	return jsonReply(`{"id":"x","model":"m","answers":{"agent":` + answer + `},"usage":{"input_tokens":1}}`)
}

// suggestFixture serves the filter with the decisions client dialed at a local stub, whatever the
// configured in-cluster host name. Any request that reaches the controller fails the test.
func suggestFixture(t *testing.T, agents []string, timeout time.Duration, gateway *stubGateway) *filter {
	t.Helper()
	srv := httptest.NewServer(gateway)
	t.Cleanup(srv.Close)
	cfg := fixtureConfig()
	cfg.Agents = agents
	cfg.DecisionsModel, cfg.DecisionsURL = testDecisionsModel, testDecisionsURL
	handler, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("suggest_agent must not reach the controller")
	})))
	require.NoError(t, err)
	h, ok := handler.(*filter)
	require.True(t, ok)
	require.NotNil(t, h.decisions)
	client := newDecisionsClient(timeout)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	h.decisions.client = client
	return h
}

func suggest(t *testing.T, session *mcp.ClientSession, task string) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "suggest_agent", Arguments: map[string]any{"task": task}})
	require.NoError(t, err)
	return result
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	return text.Text
}

func structuredJSON(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	raw, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	return string(raw)
}

func TestSuggestAgentResults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter, *http.Request)
		want  string
	}{
		{
			"probabilities sorted descending and foreign keys dropped",
			answerReply(`{"type":"choice","choice":"review","confidence":0.8,"probabilities":{"sample":0.2,"ghost":0.05,"review":0.7}}`),
			`{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"review","confidence":0.8,` +
				`"agents":[{"name":"review","probability":0.7},{"name":"sample","probability":0.2}]}`,
		},
		{
			"equal probabilities sort by name",
			answerReply(`{"type":"choice","choice":"sample","confidence":0.5,"probabilities":{"sample":0.5,"review":0.5}}`),
			`{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"sample","confidence":0.5,` +
				`"agents":[{"name":"review","probability":0.5},{"name":"sample","probability":0.5}]}`,
		},
		{
			"probabilities omitted",
			answerReply(`{"type":"choice","choice":"sample","confidence":0.75}`),
			`{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"sample","confidence":0.75}`,
		},
		{
			"only foreign probability keys",
			answerReply(`{"type":"choice","choice":"sample","probabilities":{"ghost":1}}`),
			`{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"sample"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := &stubGateway{reply: tc.reply}
			edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
			session := connectFixture(t, edge, testTokenA)
			result := suggest(t, session, "please review this patch")
			require.False(t, result.IsError, resultText(t, result))
			assert.JSONEq(t, tc.want, structuredJSON(t, result))
			assert.JSONEq(t, tc.want, resultText(t, result))
			assert.Equal(t, 1, gateway.calls())
		})
	}
}

func TestSuggestAgentRequestIsExact(t *testing.T) {
	gateway := &stubGateway{reply: answerReply(`{"type":"choice","choice":"review","confidence":0.9}`)}
	edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
	session := connectFixture(t, edge, testTokenA)
	task := "Review <this> & that\n\"quoted\""
	require.False(t, suggest(t, session, task).IsError)

	require.Equal(t, 1, gateway.calls())
	assert.Equal(t, http.MethodPost, gateway.methods[0])
	assert.Equal(t, "/v1/decisions", gateway.paths[0])
	want, err := json.Marshal(map[string]any{
		"model": testDecisionsModel,
		"state": task,
		"questions": map[string]any{"agent": map[string]any{
			"type":         "choice",
			"instructions": decisionsInstruction,
			"criteria":     map[string]string{"review": "review", "sample": "sample"},
		}},
	})
	require.NoError(t, err)
	assert.JSONEq(t, string(want), gateway.bodies[0])
	header := gateway.headers[0]
	assert.Equal(t, "application/json", header.Get("Content-Type"))
	for name, values := range header {
		assert.NotEqual(t, "Authorization", name)
		assert.NotEqual(t, "Cookie", name)
		for _, value := range values {
			assert.NotContains(t, value, testTokenA, "the caller bearer must never reach the inference gateway")
		}
	}
	assert.NotContains(t, gateway.bodies[0], testTokenA)
}

func TestSuggestAgentFailures(t *testing.T) {
	big := `{"answers":{"agent":{"type":"choice","choice":"review"}},"pad":"` + strings.Repeat("x", maxDecisionsReply) + `"}`
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter, *http.Request)
		want  string
	}{
		{"refusal", answerReply(`{"type":"refusal"}`), "the decision model declined to choose"},
		{"choice is not an allowed agent", answerReply(`{"type":"choice","choice":"ghost","confidence":1}`),
			"the decision model chose an agent that is not admitted"},
		{"empty choice", answerReply(`{"type":"choice","choice":""}`), "the decision model chose an agent that is not admitted"},
		{"wrong answer type", answerReply(`{"type":"noul","noul":0.9}`), "decision model returned an invalid response"},
		{"no agent answer", jsonReply(`{"answers":{}}`), "decision model returned an invalid response"},
		{"invalid JSON", jsonReply(`not json`), "decision model returned an invalid response"},
		{"confidence out of range", answerReply(`{"type":"choice","choice":"review","confidence":1.5}`), "decision model returned an invalid response"},
		{"probability out of range", answerReply(`{"type":"choice","choice":"review","probabilities":{"review":-0.1}}`), "decision model returned an invalid response"},
		{"response over 64 KiB", jsonReply(big), "decision model returned an invalid response"},
		{"HTTP 500", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"code":500,"message":"secret upstream detail"}}`)
		}, "decision model returned HTTP 500"},
		{"HTTP 400", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }, "decision model returned HTTP 400"},
		{"redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}, "decision model returned HTTP 307"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := &stubGateway{reply: tc.reply}
			edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
			session := connectFixture(t, edge, testTokenA)
			result := suggest(t, session, "do the thing")
			require.True(t, result.IsError)
			assert.Equal(t, tc.want, resultText(t, result))
			assert.NotContains(t, resultText(t, result), "secret upstream detail")
			assert.Nil(t, result.StructuredContent)
			assert.Equal(t, 1, gateway.calls(), "a failed call is never retried")
		})
	}
}

func TestSuggestAgentTimeout(t *testing.T) {
	release := make(chan struct{})
	gateway := &stubGateway{reply: func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}}
	edge := suggestFixture(t, []string{"review", "sample"}, 50*time.Millisecond, gateway)
	session := connectFixture(t, edge, testTokenA)
	t.Cleanup(func() { close(release) })
	result := suggest(t, session, "slow")
	require.True(t, result.IsError)
	assert.Equal(t, "decision model request failed", resultText(t, result))
	assert.Equal(t, 1, gateway.calls())
}

func TestSuggestAgentUnreachable(t *testing.T) {
	gateway := &stubGateway{reply: answerReply(`{"type":"choice","choice":"review"}`)}
	edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
	edge.decisions.client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, net.ErrClosed
	}
	session := connectFixture(t, edge, testTokenA)
	result := suggest(t, session, "anything")
	require.True(t, result.IsError)
	assert.Equal(t, "decision model request failed", resultText(t, result))
}

func TestSuggestAgentOnlyAllowedAgentSkipsModel(t *testing.T) {
	gateway := &stubGateway{reply: func(http.ResponseWriter, *http.Request) {}}
	edge := suggestFixture(t, []string{"review"}, time.Second, gateway)
	session := connectFixture(t, edge, testTokenA)
	result := suggest(t, session, "anything")
	require.False(t, result.IsError, resultText(t, result))
	assert.JSONEq(t, `{"advisory":true,"source":"only-allowed-agent","suggested":"review","confidence":1,"agents":[{"name":"review","probability":1}]}`,
		structuredJSON(t, result))
	assert.Equal(t, 0, gateway.calls())
}

func TestSuggestAgentNoAllowedAgents(t *testing.T) {
	gateway := &stubGateway{reply: func(http.ResponseWriter, *http.Request) {}}
	edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
	edge.agents = map[string]bool{}
	session := connectFixture(t, edge, testTokenA)
	result := suggest(t, session, "anything")
	require.True(t, result.IsError)
	assert.Equal(t, "no agents are admitted at this endpoint", resultText(t, result))
	assert.Equal(t, 0, gateway.calls())
}

func TestSuggestAgentTaskBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		task    string
		invalid bool
	}{
		{"empty", "", true},
		{"whitespace only", " \n\t", true},
		{"one byte", "x", false},
		{"at the limit", strings.Repeat("a", maxSuggestTask), false},
		{"over the limit", strings.Repeat("a", maxSuggestTask+1), true},
		{"multibyte over the limit by bytes", strings.Repeat("é", maxSuggestTask/2+1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := &stubGateway{reply: answerReply(`{"type":"choice","choice":"review"}`)}
			edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
			session := connectFixture(t, edge, testTokenA)
			result := suggest(t, session, tc.task)
			assert.Equal(t, tc.invalid, result.IsError)
			if tc.invalid {
				assert.Equal(t, errMCPParams.Error(), resultText(t, result))
				assert.Equal(t, 0, gateway.calls())
				return
			}
			assert.Equal(t, 1, gateway.calls())
		})
	}
}

func TestSuggestAgentRequiresIdentity(t *testing.T) {
	gateway := &stubGateway{reply: func(http.ResponseWriter, *http.Request) {}}
	edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
	_, out, err := edge.suggestAgent(t.Context(), nil, suggestInput{Task: "x"})
	require.ErrorIs(t, err, errBackend)
	assert.Nil(t, out)
	assert.Equal(t, 0, gateway.calls())
}

func TestSuggestAgentToolListing(t *testing.T) {
	list := func(t *testing.T, edge http.Handler) map[string]*mcp.Tool {
		t.Helper()
		tools, err := connectFixture(t, edge, testTokenA).ListTools(t.Context(), nil)
		require.NoError(t, err)
		byName := map[string]*mcp.Tool{}
		for _, tool := range tools.Tools {
			byName[tool.Name] = tool
		}
		return byName
	}
	t.Run("absent when unconfigured", func(t *testing.T) {
		edge := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) { t.Error("unexpected controller request") })
		tools := list(t, edge)
		assert.Len(t, tools, 9)
		assert.NotContains(t, tools, "suggest_agent")
		result, err := connectFixture(t, edge, testTokenA).CallTool(t.Context(), &mcp.CallToolParams{
			Name: "suggest_agent", Arguments: map[string]any{"task": "x"},
		})
		if err == nil {
			assert.True(t, result.IsError, "an unlisted tool must not run")
		}
	})
	t.Run("present when configured", func(t *testing.T) {
		edge := suggestFixture(t, []string{"review", "sample"}, time.Second, &stubGateway{reply: func(http.ResponseWriter, *http.Request) {}})
		tools := list(t, edge)
		assert.Len(t, tools, 10)
		tool := tools["suggest_agent"]
		require.NotNil(t, tool)
		require.NotNil(t, tool.Annotations)
		assert.True(t, tool.Annotations.ReadOnlyHint)
		assert.Contains(t, tool.Description, "prepare_invoke")
		assert.Contains(t, tool.Description, "never")
		assert.NotNil(t, tool.OutputSchema)
	})
}

func TestDecisionsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, model, url string
		ok               bool
	}{
		{"neither", "", "", true},
		{"both", testDecisionsModel, testDecisionsURL, true},
		{"service in another namespace", "m", "http://a.b.svc.cluster.local:8081/v1/decisions", true},
		{"model only", testDecisionsModel, "", false},
		{"URL only", "", testDecisionsURL, false},
		{"model not a DNS label: upper case", "Jev", testDecisionsURL, false},
		{"model not a DNS label: dot", "jev.1", testDecisionsURL, false},
		{"model not a DNS label: underscore", "jev_1", testDecisionsURL, false},
		{"model not a DNS label: leading dash", "-jev", testDecisionsURL, false},
		{"model too long", strings.Repeat("a", 64), testDecisionsURL, false},
		{"https scheme", testDecisionsModel, "https://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"no scheme", testDecisionsModel, "inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"host outside the cluster domain", testDecisionsModel, "http://inference-gateway.example.test:8081/v1/decisions", false},
		{"host with a look-alike suffix", testDecisionsModel, "http://inference-gateway.svc.cluster.local.example.test:8081/v1/decisions", false},
		{"bare cluster suffix", testDecisionsModel, "http://.svc.cluster.local:8081/v1/decisions", false},
		{"IP literal", testDecisionsModel, "http://192.0.2.1:8081/v1/decisions", false},
		{"upper-case host", testDecisionsModel, "http://Inference.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"no port", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local/v1/decisions", false},
		{"chat port", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1/decisions", false},
		{"other port", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:80/v1/decisions", false},
		{"no path", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081", false},
		{"root path", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081/", false},
		{"chat path", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/chat/completions", false},
		{"trailing slash", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions/", false},
		{"extra segment", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions/x", false},
		{"encoded path", testDecisionsModel, "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1%2Fdecisions", false},
		{"userinfo", testDecisionsModel, "http://user:pw@inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"empty userinfo", testDecisionsModel, "http://@inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"query", testDecisionsModel, testDecisionsURL + "?a=b", false},
		{"empty query", testDecisionsModel, testDecisionsURL + "?", false},
		{"fragment", testDecisionsModel, testDecisionsURL + "#f", false},
		{"empty fragment", testDecisionsModel, testDecisionsURL + "#", false},
		{"opaque", testDecisionsModel, "http:inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions", false},
		{"unparsable", testDecisionsModel, "http://[::1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig()
			cfg.DecisionsModel, cfg.DecisionsURL = tc.model, tc.url
			handler, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
			if !tc.ok {
				require.Error(t, err)
				assert.Nil(t, handler)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.model != "", handler.(*filter).decisions != nil)
		})
	}
}

func TestDecisionsClientIsIsolated(t *testing.T) {
	d, err := newDecisions(testDecisionsModel, testDecisionsURL)
	require.NoError(t, err)
	assert.Equal(t, decisionsTimeout, d.client.Timeout)
	assert.Equal(t, 20*time.Second, decisionsTimeout)
	assert.Nil(t, d.client.Jar)
	require.NotNil(t, d.client.CheckRedirect)
	require.ErrorIs(t, d.client.CheckRedirect(nil, nil), http.ErrUseLastResponse)
	transport, ok := d.client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
	assert.NotSame(t, http.DefaultTransport, d.client.Transport)
}

func TestAgentDescriptionsConfiguration(t *testing.T) {
	agents := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "agent-" + strconv.Itoa(i)
		}
		return out
	}
	many := func(n int) map[string]string {
		out := map[string]string{}
		for _, name := range agents(n) {
			out[name] = "does " + name
		}
		return out
	}
	for _, tc := range []struct {
		name         string
		agents       []string
		descriptions map[string]string
		wantErr      string
	}{
		{"unset", nil, nil, ""},
		{"empty", nil, map[string]string{}, ""},
		{"valid", nil, map[string]string{"review": "Reviews a patch.", "sample": "A sample agent."}, ""},
		{"a subset of the allowed agents", nil, map[string]string{"review": "Reviews a patch."}, ""},
		{"multibyte text", nil, map[string]string{"review": "Revisão de código ✓"}, ""},
		{"exactly 256 ASCII characters", nil, map[string]string{"review": strings.Repeat("a", 256)}, ""},
		{"256 multibyte characters (512 bytes)", nil, map[string]string{"review": strings.Repeat("é", 256)}, ""},
		{"31 entries", agents(31), many(31), ""},
		{"32 entries", agents(32), many(32), "too many agent descriptions"},
		{"unknown agent", nil, map[string]string{"ghost": "Not allowed."}, `"ghost"`},
		{"empty description", nil, map[string]string{"review": ""}, `"review"`},
		{"257 ASCII characters", nil, map[string]string{"review": strings.Repeat("a", 257)}, `"review"`},
		{"257 multibyte characters", nil, map[string]string{"review": strings.Repeat("é", 257)}, `"review"`},
		{"invalid UTF-8", nil, map[string]string{"review": "bad \xff byte"}, `"review"`},
		{"newline", nil, map[string]string{"review": "two\nlines"}, `"review"`},
		{"carriage return", nil, map[string]string{"review": "two\rlines"}, `"review"`},
		{"tab", nil, map[string]string{"review": "a\tb"}, `"review"`},
		{"NUL", nil, map[string]string{"review": "a\x00b"}, `"review"`},
		{"DEL", nil, map[string]string{"review": "a\x7fb"}, `"review"`},
		{"C1 control", nil, map[string]string{"review": "a\u0085b"}, `"review"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig()
			if tc.agents != nil {
				cfg.Agents = tc.agents
			}
			cfg.AgentDescriptions = tc.descriptions
			handler, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, handler)
				return
			}
			require.NoError(t, err)
			assert.Len(t, handler.(*filter).descriptions, len(tc.descriptions))
		})
	}
}

func TestSuggestAgentCriteriaUseDescriptions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		descriptions map[string]string
		want         map[string]string
	}{
		{"none", nil, map[string]string{"review": "review", "sample": "sample"}},
		{"all", map[string]string{"review": "Reviews code.", "sample": "A sample."}, map[string]string{"review": "Reviews code.", "sample": "A sample."}},
		{"some", map[string]string{"review": "Reviews code."}, map[string]string{"review": "Reviews code.", "sample": "sample"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateway := &stubGateway{reply: answerReply(`{"type":"choice","choice":"review"}`)}
			edge := suggestFixture(t, []string{"review", "sample"}, time.Second, gateway)
			edge.descriptions = tc.descriptions
			session := connectFixture(t, edge, testTokenA)
			require.False(t, suggest(t, session, "task").IsError)
			require.Equal(t, 1, gateway.calls())
			want, err := json.Marshal(map[string]any{
				"model": testDecisionsModel, "state": "task",
				"questions": map[string]any{"agent": map[string]any{
					"type": "choice", "instructions": decisionsInstruction, "criteria": tc.want,
				}},
			})
			require.NoError(t, err)
			assert.JSONEq(t, string(want), gateway.bodies[0])
		})
	}
}

func TestCloseIdleConnections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		decisions bool
	}{
		{"decision model configured closes the idle connection", true},
		{"no decision model is a no-op", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			states := map[net.Conn]http.ConnState{}
			stateOf := func(c net.Conn) http.ConnState {
				mu.Lock()
				defer mu.Unlock()
				return states[c]
			}
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{}")
			}))
			var conn atomic.Value
			srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
				mu.Lock()
				states[c] = s
				mu.Unlock()
				conn.Store(c)
			}
			srv.Start()
			t.Cleanup(srv.Close)

			cfg := fixtureConfig()
			if tc.decisions {
				cfg.DecisionsModel, cfg.DecisionsURL = testDecisionsModel, testDecisionsURL
			}
			handler, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
			require.NoError(t, err)
			h, ok := handler.(*filter)
			require.True(t, ok)

			if !tc.decisions {
				require.Nil(t, h.decisions)
				assert.NotPanics(t, h.CloseIdleConnections)
				assert.NotPanics(t, h.CloseIdleConnections)
				return
			}
			h.decisions.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, testDecisionsURL, strings.NewReader("{}"))
			require.NoError(t, err)
			resp, err := h.decisions.client.Do(req)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			c, ok := conn.Load().(net.Conn)
			require.True(t, ok)
			require.Eventually(t, func() bool { return stateOf(c) == http.StateIdle }, 5*time.Second, 5*time.Millisecond,
				"the keep-alive connection must be idle before cleanup")

			h.CloseIdleConnections()
			assert.Eventually(t, func() bool { return stateOf(c) == http.StateClosed }, 5*time.Second, 5*time.Millisecond,
				"cleanup must close the decisions client's idle connection")
			assert.NotPanics(t, h.CloseIdleConnections)
		})
	}
}

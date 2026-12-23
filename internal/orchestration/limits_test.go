package orchestration

import (
	"cmp"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// The default page of a result, as the cases that change nothing count it.
const defaultMCPMax = 128 << 10

func limitedConfig(l Limits) Config {
	cfg := fixtureConfig()
	cfg.Limits = l
	return cfg
}

func TestNewLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		limits  Limits
		refused string
	}{
		{"none given", Limits{}, ""},
		{"every low end", Limits{MaxRuns: 4, RunStartMinutes: 1, RunMaxAgeHours: 1, RoutingConfidence: 0.1, ResultPageKiB: 32, ListRuns: 1, MaxCalls: 4}, ""},
		{"every high end", Limits{MaxRuns: 200, RunStartMinutes: 30, RunMaxAgeHours: 24, RoutingConfidence: 1, ResultPageKiB: 1024, ListRuns: 50, MaxCalls: 400}, ""},
		{"too few runs", Limits{MaxRuns: 3}, "DRYDOCK_MAX_RUNS"},
		{"too many runs", Limits{MaxRuns: 201}, "DRYDOCK_MAX_RUNS"},
		{"a negative start time", Limits{RunStartMinutes: -1}, "DRYDOCK_RUN_START_MINUTES"},
		{"too long a start time", Limits{RunStartMinutes: 31}, "DRYDOCK_RUN_START_MINUTES"},
		{"a negative age", Limits{RunMaxAgeHours: -1}, "DRYDOCK_RUN_MAX_AGE_HOURS"},
		{"an age past a day", Limits{RunMaxAgeHours: 25}, "DRYDOCK_RUN_MAX_AGE_HOURS"},
		{"too low a confidence", Limits{RoutingConfidence: 0.09}, "DRYDOCK_ROUTING_CONFIDENCE"},
		{"a confidence above 1", Limits{RoutingConfidence: 1.01}, "DRYDOCK_ROUTING_CONFIDENCE"},
		{"a confidence that is no number", Limits{RoutingConfidence: math.NaN()}, "DRYDOCK_ROUTING_CONFIDENCE"},
		{"too small a page", Limits{ResultPageKiB: 31}, "DRYDOCK_RESULT_PAGE_KIB"},
		{"too large a page", Limits{ResultPageKiB: 1025}, "DRYDOCK_RESULT_PAGE_KIB"},
		{"a negative row limit", Limits{ListRuns: -1}, "DRYDOCK_LIST_RUNS"},
		{"too many rows", Limits{ListRuns: 51}, "DRYDOCK_LIST_RUNS"},
		{"too few calls", Limits{MaxCalls: 3}, "DRYDOCK_MAX_CALLS"},
		{"too many calls", Limits{MaxCalls: 401}, "DRYDOCK_MAX_CALLS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, err := New(limitedConfig(tc.limits), fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
			if tc.refused != "" {
				assert.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, cmp.Or(tc.limits.MaxCalls, 48), cap(h.(*filter).calls))
		})
	}
}

// The filter's defaults and ranges are the chart's.
func TestLimitsMatchChart(t *testing.T) {
	t.Parallel()
	chartValues, err := os.ReadFile("../../charts/drydock/values.yaml")
	require.NoError(t, err)
	chartSchema, err := os.ReadFile("../../charts/drydock/values.schema.json")
	require.NoError(t, err)
	var values struct {
		Orchestration map[string]any `json:"orchestration"`
	}
	require.NoError(t, yaml.Unmarshal(chartValues, &values))
	type bounds struct{ Minimum, Maximum float64 }
	var schema struct {
		Properties struct {
			Orchestration struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"orchestration"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(chartSchema, &schema))

	for _, tc := range []struct {
		key            string
		def, low, high float64
	}{
		{"maxRuns", defaultMaxRuns, minMaxRuns, maxMaxRuns},
		{"runStartMinutes", defaultRunStartMinutes, minRunStartMinutes, maxRunStartMinutes},
		{"runMaxAgeHours", defaultRunMaxAgeHours, minRunMaxAgeHours, maxRunMaxAgeHours},
		{"routingConfidence", defaultRoutingConfidence, minRoutingConfidence, maxRoutingConfidence},
		{"resultPageKiB", defaultResultPageKiB, float64(minResultPageKiB), float64(maxResultPageKiB)},
		{"listRuns", defaultListRuns, minListRuns, maxListRuns},
		{"maxCalls", defaultMaxCalls, minMaxCalls, maxMaxCalls},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			assert.InDelta(t, tc.def, values.Orchestration[tc.key], 0)
			var got bounds
			require.NoError(t, json.Unmarshal(schema.Properties.Orchestration.Properties[tc.key], &got))
			assert.Equal(t, bounds{tc.low, tc.high}, got)
		})
	}
}

// An Agent that is still starting is never old: the longest grace ends before the shortest age.
func TestLongestGraceIsBelowShortestAge(t *testing.T) {
	t.Parallel()
	longest := Limits{RunStartMinutes: maxRunStartMinutes}.sweepRules().grace
	shortest := Limits{RunMaxAgeHours: minRunMaxAgeHours}.sweepRules().maxAge
	assert.Less(t, longest, shortest)
}

// The quota leaves maxRuns objects for per-request Agents, and the sweep's high water is under it by a
// quarter of them, rounded up.
func TestSweepHighWaterMatchesQuota(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../charts/drydock/templates/security/quota.yaml")
	require.NoError(t, err)
	assert.Contains(t, string(data), "add (len .Values.agents) 4 (.Values.orchestration.maxRuns | default "+strconv.Itoa(defaultMaxRuns)+")",
		"the quota changed: revisit sweepRules")
	for _, tc := range []struct{ maxRuns, highWater int }{{4, 3}, {5, 3}, {8, 6}, {20, 15}, {21, 15}, {200, 150}} {
		t.Run(strconv.Itoa(tc.maxRuns), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.highWater, Limits{MaxRuns: tc.maxRuns}.sweepRules().highWater)
		})
	}
}

func TestSweepPlanFollowsLimits(t *testing.T) {
	t.Parallel()
	limits := Limits{MaxRuns: 4, RunStartMinutes: 10, RunMaxAgeHours: 2}
	rules := NewSweeper(nil, limits, nil).rules
	require.Equal(t, sweepRules{grace: 11 * time.Minute, maxAge: 2 * time.Hour, highWater: 3}, rules)

	four := func(age time.Duration) []agentState {
		var agents []agentState
		for n := 1; n <= 4; n++ {
			agents = append(agents, sweepAgent(n, age+time.Duration(n)*time.Second, true))
		}
		return agents
	}
	for _, tc := range []struct {
		name   string
		agents []agentState
		want   []string
	}{
		{"not ready under the longer grace stays", []agentState{sweepAgent(1, 11*time.Minute-time.Second, false)}, nil},
		{"not ready at the longer grace goes", []agentState{sweepAgent(1, 11*time.Minute, false)}, []string{ruleNotReady}},
		{"ready a second under two hours stays", []agentState{sweepAgent(1, 2*time.Hour-time.Second, true)}, nil},
		{"ready at two hours goes", []agentState{sweepAgent(1, 2*time.Hour, true)}, []string{ruleOld}},
		{"the oldest of four goes", four(time.Hour), []string{rulePressure}},
		{"four under the grace stay", four(time.Minute), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			for _, r := range sweepPlan(sweepNow, tc.agents, rules) {
				got = append(got, r.Rule)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestStartDeadline(t *testing.T) {
	t.Parallel()
	t.Run("New gives it to the request path", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t, func(c *Config) { c.Limits.RunStartMinutes = 12 })
		assert.Equal(t, 12*time.Minute, e.edge.runs.readyDeadline)
	})
	for _, tc := range []struct {
		name    string
		minutes int
		age     time.Duration
		text    string
		deleted bool
	}{
		{"well under the longest", 30, time.Minute, "", false},
		{"at one minute", 1, time.Minute, "not ready 1 minute after", true},
		{"six minutes of thirty", 30, 6 * time.Minute, "", false},
		{"at thirty minutes", 30, 30 * time.Minute, "not ready 30 minutes after", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			e.runs.readyDeadline = Limits{RunStartMinutes: tc.minutes}.startDeadline()
			e.cluster.set(e.thinAgent(tc.age, false))
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			require.NoError(t, err)
			require.NotNil(t, failure)
			if !tc.deleted {
				assert.Equal(t, failPreparing, failure)
				assert.Zero(t, e.events.count("delete"))
				return
			}
			assert.Equal(t, "workspace_failed", failure.Code)
			assert.Contains(t, failure.Text, tc.text)
			assert.Equal(t, 1, e.events.count("delete"))
		})
	}
}

func TestRoutingFollowsConfidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		threshold, confidence float64
		picks                 bool
	}{
		{"just under a higher threshold", 0.9, 0.89, false},
		{"at a higher threshold", 0.9, 0.9, true},
		{"just under a lower threshold", 0.2, 0.19, false},
		{"at a lower threshold", 0.2, 0.2, true},
		{"the highest threshold refuses all but certainty", 1, 0.99, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newRoutingEnv(t, choiceReply("review", tc.confidence, ""), decisionsTimeout,
				func(c *Config) { c.Limits.RoutingConfidence = tc.threshold })
			res := e.route(e.session(testTokenA), routeMessage, nil)
			if !tc.picks {
				e.assertUndecided(res, "review", "sample")
				return
			}
			require.False(t, res.IsError, "%+v", res)
			assert.Equal(t, "review", decodeStructured[prepareInvokeOutput](t, res).Agent.Name)
		})
	}
	t.Run("the description states it", func(t *testing.T) {
		t.Parallel()
		e := newRoutingEnv(t, choiceReply("review", 0.9, ""), decisionsTimeout,
			func(c *Config) { c.Limits.RoutingConfidence = 0.85 })
		tools, err := e.session(testTokenA).ListTools(t.Context(), nil)
		require.NoError(t, err)
		var description string
		for _, tool := range tools.Tools {
			if tool.Name == "prepare_invoke" {
				description = tool.Description
			}
		}
		assert.Contains(t, description, "it picks only at confidence 0.85 or more,")
	})
}

func TestResultPageFollowsLimit(t *testing.T) {
	t.Parallel()
	const page = 64 << 10
	connect := func(t *testing.T, upstream *summaryFake) *mcp.ClientSession {
		t.Helper()
		edge, err := New(limitedConfig(Limits{ResultPageKiB: page >> 10}), fixtureReview,
			"http://controller.fixture.test", recordingClient(upstream.ctrl))
		require.NoError(t, err)
		return connectFixture(t, edge, testTokenA)
	}
	for _, tc := range []struct {
		name  string
		extra map[string]any
		want  int
	}{
		{"get_task without max_bytes", nil, page},
		{"get_task with the caller's own, under the least default page", map[string]any{"max_bytes": 4096}, 4096},
		{"get_task with the caller's own, larger", map[string]any{"max_bytes": 200_000}, 200_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t, summaryTurn("TASK_STATE_COMPLETED", nil))
			f.items = []map[string]any{findAgentItem(0, "done")}
			result := getTaskWith(t, connect(t, f), tc.extra)
			require.False(t, result.IsError, "%v", result.Content)
			require.Len(t, f.upstream(), 2, "the session's owner, then the task")
			assert.Equal(t, `get_task {"session_id":"session-a","task_id":"task-a","max_bytes":`+strconv.Itoa(tc.want)+`}`, f.upstream()[1])
		})
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want int
	}{
		{"list_tasks without max_bytes", map[string]any{"session_id": "session-a"}, page},
		{"list_tasks with the caller's own", map[string]any{"session_id": "session-a", "max_bytes": 200_000}, 200_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSummaryFake(t)
			asked := make(chan int, 1)
			f.ctrl.onListTasks = func(w http.ResponseWriter, _ *http.Request, req rpcRequest, _ string, args json.RawMessage) bool {
				var input taskListInput
				require.NoError(t, json.Unmarshal(args, &input))
				asked <- input.MaxBytes
				writeResult(w, req.ID, map[string]any{"content": []any{}, "structuredContent": map[string]any{"tasks": []any{}}})
				return true
			}
			result, err := connect(t, f).CallTool(t.Context(), &mcp.CallToolParams{Name: "list_tasks", Arguments: tc.args})
			require.NoError(t, err)
			require.False(t, result.IsError, "%v", result.Content)
			assert.Equal(t, tc.want, <-asked)
		})
	}
	t.Run("a summary is cut to it", func(t *testing.T) {
		t.Parallel()
		reply := strings.Repeat("finding <\"x\">\n", 40_000)
		f := newSummaryFake(t, summaryTurn("TASK_STATE_COMPLETED", map[string]any{"reply": reply}))
		assertCut(t, getTaskWith(t, connect(t, f), summaryArgs), reply, 0, page)
	})
	// Reconciliation keeps its own size whatever the operator's default page is. The fake's list_tasks asserts it.
	t.Run("find_invocation's scan does not follow it", func(t *testing.T) {
		t.Parallel()
		ctrl := newFindTestController(t)
		h, err := New(limitedConfig(Limits{ResultPageKiB: minResultPageKiB}), fixtureReview,
			"http://controller.fixture.test", contextAwareClient(ctrl))
		require.NoError(t, err)
		session := connectFixture(t, h, testTokenA)
		prepared, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare_invoke", Arguments: map[string]any{
			"agent": map[string]any{"namespace": agentNamespace, "name": "review"}, "message": "scan",
		}})
		require.NoError(t, err)
		require.False(t, prepared.IsError)
		prep := decodeStructured[prepareInvokeOutput](t, prepared)
		ctrl.addSession(findTestSession{id: "session-a", ownerToken: testTokenA, agent: "kagent/review"})
		ctrl.addTask(findTestTask{
			sessionID: "session-a", taskID: "task-a", state: "TASK_STATE_WORKING",
			items: []map[string]any{findUserItem(0, prep.MessageID, "task-a", "session-a", "scan")},
		})
		found, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "find_invocation", Arguments: map[string]any{
			"message_id": prep.MessageID, "agent": map[string]any{"namespace": agentNamespace, "name": "review"},
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
		}})
		require.NoError(t, err)
		require.False(t, found.IsError, "%v", found.Content)
		assert.Equal(t, "task", decodeStructured[asyncTaskResult](t, found).Kind)
		assert.NotEmpty(t, ctrl.listTasksSessions)
	})
}

// The largest page_size with no max_bytes must be accepted at every default page an operator may set. kagent
// v1.1.0 refuses a list_tasks whose budget gives each task under 256 bytes: the formula is the one that
// test/gatewayreview/history_test.go mirrors.
func TestLeastResultPageHoldsTheLargestPage(t *testing.T) {
	t.Parallel()
	const (
		envelope, slack, minTaskShare = 128, 128, 256
		hint                          = "Tasks were clipped to fit max_bytes; call get_task for full content."
	)
	budget := minResultPageKiB<<10 - envelope - len(hint) - slack
	assert.GreaterOrEqual(t, budget/maxPageSize, minTaskShare)
}

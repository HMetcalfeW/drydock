//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

const (
	// decisionsPort is the gateway's decisions listener; chat models are never attached to it.
	decisionsPort = 8081
	chatPort      = 8080
	decisionsPath = "/v1/decisions"
)

// decisionsQuestion is one question of a decisions request, in OpenRouter's wire format.
type decisionsQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

// choiceBody is a decisions request with one choice question named "pick".
func choiceBody(t testing.TB, model, state string, criteria map[string]string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{
		"model": model,
		"state": state,
		"questions": map[string]decisionsQuestion{
			"pick": {Type: "choice", Instructions: "Choose the option the state names.", Criteria: criteria},
		},
	})
}

// decisionsReply is the part of a decisions answer the tests read.
type decisionsReply struct {
	ID       string `json:"id"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Answers  map[string]struct {
		Type          string             `json:"type"`
		Choice        string             `json:"choice"`
		Confidence    float64            `json:"confidence"`
		Probabilities map[string]float64 `json:"probabilities"`
	} `json:"answers"`
}

func postDecisions(t testing.TB, port int, body []byte) (int, string) {
	t.Helper()
	return httpDo(t, http.MethodPost, serviceURLAt("inference-gateway", port, decisionsPath), body)
}

// chatOn posts one chat completion to the gateway's listener on port.
func chatOn(t testing.TB, port int, model string) (int, string) {
	t.Helper()
	req := map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "say hello"}}}
	return httpDo(t, http.MethodPost, serviceURLAt("inference-gateway", port, "/v1/chat/completions"), mustJSON(t, req))
}

// mockChoiceWinner is the mock's rule for a choice question: the first option, in sorted order, that
// the state text mentions, else the first option. It is how a test makes the answer depend on the request.
func mockChoiceWinner(options []string, state string) string {
	sorted := slices.Sorted(slices.Values(options))
	for _, opt := range sorted {
		if strings.Contains(state, opt) {
			return opt
		}
	}
	return sorted[0]
}

func TestMockChoiceWinner(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		options []string
		state   string
		want    string
	}{
		{"the option the state names", []string{"charlie", "alpha", "bravo"}, "route this to charlie", "charlie"},
		{"the first sorted of two mentioned", []string{"bravo", "alpha"}, "alpha or bravo", "alpha"},
		{"none mentioned falls back to the first sorted", []string{"bravo", "alpha"}, "nothing", "alpha"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, mockChoiceWinner(tc.options, tc.state))
		})
	}
}

// TestDecisionModelServesOnlyOnItsListener proves, against the mock profile, that the decision model answers
// POST /v1/decisions on the gateway's decisions listener (8081) and nowhere else: chat models are not on
// that listener, the decision model is not on the chat listener, and it refuses chat. Every refusal must
// leave the mock's counters where they were, so nothing reached it.
func TestDecisionModelServesOnlyOnItsListener(t *testing.T) {
	failDiag(t)
	decisionModel := mockDecisionModel(t)
	waitModelsAccepted(t, decisionModel)
	criteria := map[string]string{"alpha": "the first option", "bravo": "the second option", "charlie": "the third option"}
	state := "route this to charlie"
	body := choiceBody(t, decisionModel, state, criteria)

	// profile.sh does not wait for the decision model to be Accepted, and the data plane picks it up slightly
	// later still, so the first 200 is polled for.
	eventually(t, 3*time.Minute, 2*time.Second, "the gateway serves the decision model on 8081", func() (bool, string) {
		status, reply := postDecisions(t, decisionsPort, body)
		return status == http.StatusOK, fmt.Sprintf("%d %s", status, reply)
	})

	t.Run("a decisions request on 8081 returns the mock's winner", func(t *testing.T) {
		beforeChat, before := readDecisionStats(t)
		status, reply := postDecisions(t, decisionsPort, body)
		require.Equal(t, http.StatusOK, status, reply)
		var got decisionsReply
		require.NoError(t, json.Unmarshal([]byte(reply), &got), reply)
		assert.Equal(t, decisionModel, got.Model, "the mock echoes the model it received")
		answer, ok := got.Answers["pick"]
		require.True(t, ok, "an answer for the question: %s", reply)
		assert.Equal(t, "choice", answer.Type)
		assert.Equal(t, mockChoiceWinner([]string{"alpha", "bravo", "charlie"}, state), answer.Choice)
		assert.Equal(t, "charlie", answer.Choice, "the winner is the option the state names, not the first sorted")
		assert.InDelta(t, 0.8, answer.Confidence, 1e-9)
		assert.InDelta(t, 0.8, answer.Probabilities["charlie"], 1e-9)
		assert.InDelta(t, 0.1, answer.Probabilities["alpha"], 1e-6)

		afterChat, after := readDecisionStats(t)
		assert.Equal(t, before.Requests+1, after.Requests, "decisions.requests")
		assert.Equal(t, before.ViaGateway+1, after.ViaGateway, "decisions.via_gateway: the request went through the gateway")
		assert.Equal(t, before.Models[decisionModel]+1, after.Models[decisionModel], "decisions.models[%s]", decisionModel)
		assert.Equal(t, before.Rejected, after.Rejected, "decisions.rejected")
		assert.Equal(t, beforeChat, afterChat, "the chat counters must not move")
	})

	t.Run("a chat request on 8081 is not found", func(t *testing.T) {
		for _, model := range models {
			beforeChat, before := readDecisionStats(t)
			status, reply := chatOn(t, decisionsPort, model)
			assert.Equal(t, http.StatusNotFound, status, "%s: %s", model, reply)
			assert.Contains(t, reply, "model_not_found", model)
			afterChat, after := readDecisionStats(t)
			assert.Equal(t, beforeChat, afterChat, "%s: the mock's chat counters must not move", model)
			assert.Equal(t, before, after, "%s: the mock's decisions counters must not move", model)
		}
	})

	t.Run("a decisions request on 8080 is not found", func(t *testing.T) {
		beforeChat, before := readDecisionStats(t)
		status, reply := postDecisions(t, chatPort, body)
		assert.Equal(t, http.StatusNotFound, status, reply)
		assert.NotContains(t, reply, `"answers"`)
		afterChat, after := readDecisionStats(t)
		assert.Equal(t, beforeChat, afterChat, "the mock's chat counters must not move")
		assert.Equal(t, before, after, "the mock's decisions counters must not move")
	})

	t.Run("a chat request to the decision model is refused", func(t *testing.T) {
		for _, port := range []int{decisionsPort, chatPort} {
			t.Run(fmt.Sprintf("port %d", port), func(t *testing.T) {
				beforeChat, before := readDecisionStats(t)
				status, reply := chatOn(t, port, decisionModel)
				assert.GreaterOrEqual(t, status, http.StatusBadRequest, reply)
				assert.Less(t, status, http.StatusInternalServerError, "a refusal, not a gateway failure: %s", reply)
				afterChat, after := readDecisionStats(t)
				assert.Equal(t, beforeChat, afterChat, "the mock's chat counters must not move")
				assert.Equal(t, before, after, "the mock's decisions counters must not move")
			})
		}
	})

	t.Run("a refusal answer passes through unchanged", func(t *testing.T) { testRefusalPassesThrough(t, decisionModel) })

	t.Run("a malformed decisions body is refused", func(t *testing.T) { testMalformedDecisions(t, decisionModel) })
}

// testRefusalPassesThrough sends two questions, one carrying the mock's refusal marker, and requires the gateway
// to return the mock's answers as they are: the marked one exactly {"type":"refusal"}, the other a normal choice.
func testRefusalPassesThrough(t *testing.T, decisionModel string) {
	t.Helper()
	criteria := map[string]string{"alpha": "the first option", "bravo": "the second option", "charlie": "the third option"}
	state := "route this to charlie"
	body := mustJSON(t, map[string]any{
		"model": decisionModel,
		"state": state,
		"questions": map[string]decisionsQuestion{
			"refused": {Type: "choice", Instructions: "DRYDOCK-MOCK-REFUSE: decline to answer.", Criteria: criteria},
			"pick":    {Type: "choice", Instructions: "Choose the option the state names.", Criteria: criteria},
		},
	})
	beforeChat, before := readDecisionStats(t)
	status, reply := postDecisions(t, decisionsPort, body)
	require.Equal(t, http.StatusOK, status, reply)
	var raw struct {
		Answers map[string]json.RawMessage `json:"answers"`
	}
	require.NoError(t, json.Unmarshal([]byte(reply), &raw), reply)
	require.Contains(t, raw.Answers, "refused", reply)
	assert.JSONEq(t, `{"type":"refusal"}`, string(raw.Answers["refused"]), "the refusal reaches the caller unchanged")
	var got decisionsReply
	require.NoError(t, json.Unmarshal([]byte(reply), &got), reply)
	pick, ok := got.Answers["pick"]
	require.True(t, ok, "an answer for the other question: %s", reply)
	assert.Equal(t, "choice", pick.Type)
	assert.Equal(t, mockChoiceWinner([]string{"alpha", "bravo", "charlie"}, state), pick.Choice)

	afterChat, after := readDecisionStats(t)
	assert.Equal(t, before.Requests+1, after.Requests, "decisions.requests")
	assert.Equal(t, before.Rejected, after.Rejected, "decisions.rejected")
	assert.Equal(t, beforeChat, afterChat, "the chat counters must not move")
}

// testMalformedDecisions sends bodies the mock's validation refuses. The gateway may parse the request first
// and refuse it itself, or pass it on for the mock to refuse with OpenRouter's error body; either is a 4xx
// with no answer, and the counters must agree with whichever happened: the mock's rejected count rises
// by one exactly when the mock's own error body came back, and nothing else of the mock moves.
func testMalformedDecisions(t *testing.T, decisionModel string) {
	t.Helper()
	cases := []struct{ name, body string }{
		{"not JSON", `{"model":`},
		{"no questions", `{"model":"` + decisionModel + `","state":"x","questions":{}}`},
		{"an unknown question type", `{"model":"` + decisionModel + `","state":"x","questions":{"q":{"type":"ranking"}}}`},
		{"a choice with one option", `{"model":"` + decisionModel + `","state":"x","questions":{"q":{"type":"choice","criteria":{"only":"one"}}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeChat, before := readDecisionStats(t)
			status, reply := postDecisions(t, decisionsPort, []byte(tc.body))
			afterChat, after := readDecisionStats(t)
			t.Logf("malformed decisions body %q: %d %s", tc.name, status, reply)

			assert.GreaterOrEqual(t, status, http.StatusBadRequest, reply)
			assert.Less(t, status, http.StatusInternalServerError, reply)
			assert.NotContains(t, reply, `"answers"`)
			assert.Equal(t, beforeChat, afterChat, "the mock's chat counters must not move")
			assert.Equal(t, before.Requests, after.Requests, "no malformed body is an accepted request")
			assert.Equal(t, before.Models, after.Models, "no malformed body is counted against a model")
			switch after.Rejected - before.Rejected {
			case 0:
				t.Logf("refused by the gateway before the mock")
			case 1:
				var mockErr struct {
					Error struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(reply), &mockErr), "the mock's error body: %s", reply)
				assert.Equal(t, http.StatusBadRequest, mockErr.Error.Code)
				assert.Equal(t, http.StatusBadRequest, status)
				assert.NotEmpty(t, mockErr.Error.Message)
				t.Logf("refused by the mock, through the gateway")
			default:
				assert.Failf(t, "decisions.rejected", "moved by %d for one request", after.Rejected-before.Rejected)
			}
		})
	}
}

// TestRenderedDecisionObjects checks the cluster against the chart's description of a decision model: no
// ModelConfig, an AgentgatewayModel that attaches to the decisions listener only and serves decisions only,
// the listener on the Gateway and the port on the Service. It reads the objects the mock profile left.
func TestRenderedDecisionObjects(t *testing.T) {
	failDiag(t)
	decisionModel := mockDecisionModel(t)
	t.Run("the AgentgatewayModel", func(t *testing.T) {
		model := "agentgatewaymodel/" + decisionModel
		assert.Equal(t, "Custom", jsonPath(t, nsInference, model, "{.spec.provider}"))
		assert.Equal(t, "Decisions", jsonPath(t, nsInference, model, "{.spec.custom.formats[0].type}"))
		assert.Equal(t, "decisions", jsonPath(t, nsInference, model, "{.spec.parentRefs[0].sectionName}"))
		assert.Equal(t, mockBaseURL, jsonPath(t, nsInference, model, "{.spec.baseURL}"))
		assert.Contains(t, jsonPath(t, nsInference, model, "{.spec.policies.authorization.policy.matchExpressions[0]}"),
			`request.path == "/v1/decisions"`)
	})
	t.Run("no ModelConfig exists for it", func(t *testing.T) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+decisionModel)
		assert.NotEqual(t, 0, res.code, "an agent cannot use a decision model")
		assert.Contains(t, res.stderr, "NotFound")
	})
	t.Run("the run guard accepts what the cluster holds", func(t *testing.T) {
		live, err := e2eguard.LiveModelsIn([]byte(kubectl(t, "-n", nsInference, "get", "agentgatewaymodel", "-o", "json")))
		require.NoError(t, err)
		assert.Empty(t, live, "the mock profile holds no live model")
	})
}

// suggestReply is the structured result of suggest_agent.
type suggestReply struct {
	Advisory   bool     `json:"advisory"`
	Source     string   `json:"source"`
	Model      string   `json:"model"`
	Suggested  string   `json:"suggested"`
	Confidence *float64 `json:"confidence"`
	Agents     []struct {
		Name        string  `json:"name"`
		Probability float64 `json:"probability"`
	} `json:"agents"`
}

// testSuggestAgent calls suggest_agent through the orchestration gateway: the filter asks the decision model
// through the inference gateway's decisions listener, which the NetworkPolicy opens to the filter alone, so
// a pass proves the whole path. The task names one admitted agent, and the mock answers with the first
// sorted agent the task names, so the winner is known; with one admitted agent the filter answers alone and
// the mock must not be called. Tasks the filter refuses must not reach the mock either.
func testSuggestAgent(ctx context.Context, t *testing.T, s *mcp.ClientSession, orch orchestrationRelease) {
	t.Helper()
	allowed := slices.Sorted(slices.Values(orch.callableAgents()))
	require.NotEmpty(t, allowed, "the orchestration gateway admits at least one agent")
	task := "please hand this to " + allowed[len(allowed)-1]
	want := mockChoiceWinner(allowed, task)

	beforeChat, before := readDecisionStats(t)
	got := callStructured[suggestReply](ctx, t, s, "suggest_agent", map[string]any{"task": task})
	afterChat, after := readDecisionStats(t)
	assert.True(t, got.Advisory)
	assert.Equal(t, want, got.Suggested)
	assert.Equal(t, beforeChat, afterChat, "the mock's chat counters must not move")
	require.NotNil(t, got.Confidence)

	if len(allowed) == 1 {
		assert.Equal(t, "only-allowed-agent", got.Source)
		assert.InDelta(t, 1.0, *got.Confidence, 1e-9)
		assert.Equal(t, before, after, "with one admitted agent the decision model must not be called")
	} else {
		assert.Equal(t, "decision-model", got.Source)
		assert.Equal(t, orch.DecisionModel, got.Model)
		assert.InDelta(t, 0.8, *got.Confidence, 1e-9, "the mock's winner confidence")
		require.Len(t, got.Agents, len(allowed), "the mock gives every admitted agent a probability")
		assert.Equal(t, want, got.Agents[0].Name, "highest probability first")
		assert.InDelta(t, 0.8, got.Agents[0].Probability, 1e-9)
		names := make([]string, 0, len(got.Agents))
		for i, a := range got.Agents {
			names = append(names, a.Name)
			if i > 0 {
				assert.LessOrEqual(t, a.Probability, got.Agents[i-1].Probability, "sorted by probability, highest first")
			}
		}
		assert.ElementsMatch(t, allowed, names, "only admitted agents are offered")
		assert.Equal(t, before.Requests+1, after.Requests, "decisions.requests")
		assert.Equal(t, before.ViaGateway+1, after.ViaGateway, "decisions.via_gateway: the filter reached the mock through the gateway")
		assert.Equal(t, before.Models[orch.DecisionModel]+1, after.Models[orch.DecisionModel], "decisions.models[%s]", orch.DecisionModel)
		assert.Equal(t, before.Rejected, after.Rejected, "decisions.rejected")
	}

	// The filter refuses a task it cannot send, as a tool error, before any call to the decision model.
	refused := []struct{ name, task string }{
		{"empty", ""},
		{"blank", " \n\t "},
		{"over 16384 bytes", strings.Repeat("a", 16385)},
	}
	for _, tc := range refused {
		t.Run("a "+tc.name+" task is a tool error", func(t *testing.T) {
			_, beforeRefused := readDecisionStats(t)
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "suggest_agent", Arguments: map[string]any{"task": tc.task}})
			require.NoError(t, err, "a refused task is a tool error, not a protocol error")
			assert.True(t, res.IsError)
			code, _ := res.Meta["kagent.dev/error-code"].(string)
			assert.Equal(t, "invalid_argument", code)
			_, afterRefused := readDecisionStats(t)
			assert.Equal(t, beforeRefused, afterRefused, "the decision model must not be called")
		})
	}
}

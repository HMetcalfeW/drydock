package gatewayreview

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

// The hosted CI fixture (hack/orchestration-kind.sh) installs the mock profile, whose decision model answers
// every choice question deterministically: the first option, in sorted order, that the task text mentions
// (else the first option) wins with probability 0.8 and confidence 0.8, and the other options share the rest.
const (
	hostedDecisionModel   = "jev-1-14"
	suggestWinnerValue    = 0.8
	suggestMaxTask        = 16384
	suggestDecisionsURL   = "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions"
	hostedSuggestTask     = "Please triage the incoming bug report."
	hostedSuggestedAgent  = "triage"
	invalidArgumentCode   = "invalid_argument"
	suggestToolName       = "suggest_agent"
	probabilityComparison = 1e-9
)

// hostedAllowedAgents are the agents the CI gateway admits (the allowedAgents of the overlay that
// hack/orchestration-kind.sh installs), which are the options suggest_agent offers the decision model.
var hostedAllowedAgents = []string{
	"review", "triage", "sample", "security-review", "security-verify", "security-audit-max", "e2e-claude-sonnet-5-5", "e2e-claude-haiku-5-5",
}

// baseToolNames are the nine tools every orchestration gateway lists; suggest_agent is the tenth, listed
// only when the cluster has a decision model, which the mock profile always does.
var baseToolNames = []string{"list_agents", "prepare_invoke", "invoke_agent", "find_invocation", "get_task", "list_sessions", "list_tasks", "list_runs", "cancel_task"}

// suggestion is the structured result of suggest_agent.
type suggestion struct {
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

func near(got, want float64) bool { return math.Abs(got-want) <= probabilityComparison }

// validateSuggestion checks a decision-model result against what the mock must answer for a task that
// names wantSuggested alone among allowed: an advisory result from wantModel that suggests wantSuggested with
// the mock's confidence, with every admitted agent listed once, highest probability first, and only
// admitted agents.
func validateSuggestion(got suggestion, allowed []string, wantSuggested, wantModel string) error {
	switch {
	case !got.Advisory:
		return errors.New("suggestion is not marked advisory")
	case got.Source != "decision-model":
		return fmt.Errorf("suggestion source is %q, not decision-model", got.Source)
	case got.Model != wantModel:
		return fmt.Errorf("suggestion model is %q, not %q", got.Model, wantModel)
	case got.Suggested != wantSuggested:
		return fmt.Errorf("suggested agent is %q, not %q", got.Suggested, wantSuggested)
	case got.Confidence == nil || !near(*got.Confidence, suggestWinnerValue):
		return errors.New("suggestion confidence is not the mock's winner confidence")
	case len(got.Agents) != len(allowed):
		return fmt.Errorf("suggestion lists %d agents, not the %d admitted", len(got.Agents), len(allowed))
	case got.Agents[0].Name != wantSuggested || !near(got.Agents[0].Probability, suggestWinnerValue):
		return errors.New("the first listed agent is not the suggested one at the winner probability")
	}
	seen := map[string]bool{}
	for i, agent := range got.Agents {
		switch {
		case !slices.Contains(allowed, agent.Name):
			return fmt.Errorf("suggestion lists %q, which is not an admitted agent", agent.Name)
		case seen[agent.Name]:
			return fmt.Errorf("suggestion lists %q twice", agent.Name)
		case agent.Probability < 0 || agent.Probability > 1 || math.IsNaN(agent.Probability):
			return fmt.Errorf("probability of %q is outside [0, 1]", agent.Name)
		case i > 0 && agent.Probability > got.Agents[i-1].Probability:
			return errors.New("suggestion agents are not sorted by probability, highest first")
		}
		seen[agent.Name] = true
	}
	return nil
}

func (g gateway) listMCPTools(ctx context.Context) ([]*mcp.Tool, error) {
	session, err := g.connectMCP(ctx)
	if err != nil {
		return nil, errors.New("MCP gateway initialization failed")
	}
	defer func() { _ = session.Close() }()
	listed, err := session.ListTools(ctx, nil)
	if err != nil || listed == nil {
		return nil, errors.New("MCP tools/list request failed")
	}
	return listed.Tools, nil
}

// requireToolList requires the gateway's tools to be exactly want, with suggest_agent read-only and
// described as advisory when it is listed.
func requireToolList(tools []*mcp.Tool, want []string) error {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
		if tool.Name != suggestToolName {
			continue
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			return errors.New("suggest_agent is not annotated read-only")
		}
		if !strings.Contains(tool.Description, "Advisory only") {
			return errors.New("suggest_agent is not described as advisory")
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, slices.Sorted(slices.Values(want))) {
		return fmt.Errorf("tools/list returned %d tools, which are not the expected %d", len(names), len(want))
	}
	return nil
}

// verifySuggestAgent runs against the hosted CI gateway, whose cluster has the mock profile's decision model:
// both callers see the tenth tool and get the mock's winner for a task that names one admitted agent, and a
// task the filter cannot send is a tool error. It reports no response body and no bearer.
func (a acceptance) verifySuggestAgent(ctx context.Context) error {
	want := append(slices.Clone(baseToolNames), suggestToolName)
	for _, caller := range []struct {
		label string
		g     gateway
	}{{"owner", a.owner}, {"other", a.other}} {
		tools, err := caller.g.listMCPTools(ctx)
		if err != nil {
			return fmt.Errorf("%s tools/list: %w", caller.label, err)
		}
		if err := requireToolList(tools, want); err != nil {
			return fmt.Errorf("%s tools/list: %w", caller.label, err)
		}
		var got suggestion
		if _, err := caller.g.callMCPTool(ctx, suggestToolName, map[string]any{"task": hostedSuggestTask}, &got); err != nil {
			return fmt.Errorf("%s suggest_agent: %w", caller.label, err)
		}
		if err := validateSuggestion(got, hostedAllowedAgents, hostedSuggestedAgent, hostedDecisionModel); err != nil {
			return fmt.Errorf("%s suggest_agent: %w", caller.label, err)
		}
	}
	for _, task := range refusedSuggestTasks() {
		if err := requireMCPToolErrorCode(ctx, a.owner, suggestToolName, map[string]any{"task": task.text}, invalidArgumentCode); err != nil {
			return fmt.Errorf("a %s task: %w", task.name, err)
		}
	}
	return nil
}

type refusedTask struct{ name, text string }

// refusedSuggestTasks are the tasks suggest_agent refuses before it asks the model: empty, blank and one byte
// over the 16384-byte limit.
func refusedSuggestTasks() []refusedTask {
	return []refusedTask{
		{"empty", ""},
		{"blank", " \n\t "},
		{"oversized", strings.Repeat("a", suggestMaxTask+1)},
	}
}

func TestValidateSuggestionUnit(t *testing.T) {
	t.Parallel()
	good := func() suggestion {
		one, rest := suggestWinnerValue, 0.05
		s := suggestion{Advisory: true, Source: "decision-model", Model: hostedDecisionModel, Suggested: "triage", Confidence: &one}
		s.Agents = append(s.Agents, struct {
			Name        string  `json:"name"`
			Probability float64 `json:"probability"`
		}{"triage", suggestWinnerValue})
		for _, name := range slices.Sorted(slices.Values(hostedAllowedAgents)) {
			if name != "triage" {
				s.Agents = append(s.Agents, struct {
					Name        string  `json:"name"`
					Probability float64 `json:"probability"`
				}{name, rest})
			}
		}
		return s
	}
	cases := []struct {
		name   string
		mutate func(*suggestion)
		want   string
	}{
		{"the mock's answer", func(*suggestion) {}, ""},
		{"not advisory", func(s *suggestion) { s.Advisory = false }, "not marked advisory"},
		{"a model-less source", func(s *suggestion) { s.Source = "only-allowed-agent" }, "not decision-model"},
		{"another model", func(s *suggestion) { s.Model = "other" }, "suggestion model"},
		{"another winner", func(s *suggestion) { s.Suggested = "review" }, "suggested agent"},
		{"no confidence", func(s *suggestion) { s.Confidence = nil }, "confidence"},
		{"a different confidence", func(s *suggestion) { c := 0.5; s.Confidence = &c }, "confidence"},
		{"a missing agent", func(s *suggestion) { s.Agents = s.Agents[:len(s.Agents)-1] }, fmt.Sprintf("lists %d agents, not the %d admitted", len(hostedAllowedAgents)-1, len(hostedAllowedAgents))},
		{"no agents", func(s *suggestion) { s.Agents = nil }, "lists 0 agents"},
		{"the winner not first", func(s *suggestion) { s.Agents[0], s.Agents[1] = s.Agents[1], s.Agents[0] }, "first listed agent"},
		{"an agent that is not admitted", func(s *suggestion) { s.Agents[2].Name = "stranger" }, "not an admitted agent"},
		{"a repeated agent", func(s *suggestion) { s.Agents[2].Name = s.Agents[1].Name }, "twice"},
		{"a probability above one", func(s *suggestion) { s.Agents[2].Probability = 1.5 }, "outside"},
		{"not sorted", func(s *suggestion) { s.Agents[2].Probability = 0.06 }, "not sorted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := good()
			tc.mutate(&s)
			err := validateSuggestion(s, hostedAllowedAgents, "triage", hostedDecisionModel)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestSuggestTaskNamesOneAgentUnit keeps the hosted task honest: the mock's winner is the first sorted
// admitted agent the task mentions, so the task must mention triage and no other admitted agent.
func TestSuggestTaskNamesOneAgentUnit(t *testing.T) {
	t.Parallel()
	for _, name := range hostedAllowedAgents {
		assert.Equal(t, name == hostedSuggestedAgent, strings.Contains(hostedSuggestTask, name), "agent %s", name)
	}
	for _, task := range refusedSuggestTasks() {
		t.Run(task.name, func(t *testing.T) {
			t.Parallel()
			assert.True(t, strings.TrimSpace(task.text) == "" || len(task.text) > suggestMaxTask)
		})
	}
}

// unitFilter is the real orchestration filter with a synthetic controller and no network: the caller's token
// is the fixture owner's or the other caller's.
func unitFilter(t *testing.T, cfg orchestration.Config) (owner, other gateway) {
	t.Helper()
	const ownerSubject = "system:serviceaccount:kagent:review-owner"
	const otherSubject = "system:serviceaccount:kagent:review-other"
	controller := &fixture{t: t, output: mockReply, controller: true}
	cfg.Hostname, cfg.PublicPort, cfg.Audience = "localhost", 18443, orchestration.Audience
	cfg.Subjects = []string{ownerSubject, otherSubject}
	filter, err := orchestration.New(cfg, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
		var identity orchestration.Identity
		switch bearer {
		case fixtureOwner:
			identity.User.Username, identity.User.UID = ownerSubject, "a"
		case fixtureOther:
			identity.User.Username, identity.User.UID = otherSubject, "b"
		default:
			return identity, nil
		}
		identity.Authenticated, identity.Audiences = true, []string{aud}
		return identity, nil
	}, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
	require.NoError(t, err)
	edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		response.Header().Set(edgeHeader, "agentgateway")
		filter.ServeHTTP(response, req)
		return response.Result(), nil
	})
	return gateway{origin: fixtureURL, http: gatewayClient(edge, fixtureURL, fixtureOwner, fixtureRun)},
		gateway{origin: fixtureURL, http: gatewayClient(edge, fixtureURL, fixtureOther, fixtureRun)}
}

// TestSuggestToolListFixture runs the real filter in memory: suggest_agent is the tenth tool exactly when
// the filter is given a decision model, for either caller, and without one it is neither listed nor callable.
func TestSuggestToolListFixture(t *testing.T) {
	t.Parallel()
	base := orchestration.Config{Agents: []string{"review", "sample"}}
	with := base
	with.DecisionsModel, with.DecisionsURL = hostedDecisionModel, suggestDecisionsURL

	t.Run("with a decision model", func(t *testing.T) {
		t.Parallel()
		owner, other := unitFilter(t, with)
		for label, g := range map[string]gateway{"owner": owner, "other": other} {
			tools, err := g.listMCPTools(t.Context())
			require.NoError(t, err, label)
			require.NoError(t, requireToolList(tools, append(slices.Clone(baseToolNames), suggestToolName)), label)
		}
	})

	t.Run("without a decision model", func(t *testing.T) {
		t.Parallel()
		owner, other := unitFilter(t, base)
		for label, g := range map[string]gateway{"owner": owner, "other": other} {
			tools, err := g.listMCPTools(t.Context())
			require.NoError(t, err, label)
			require.NoError(t, requireToolList(tools, baseToolNames), label)
			_, err = g.callMCPToolRaw(t.Context(), suggestToolName, map[string]any{"task": hostedSuggestTask})
			assert.Error(t, err, "%s: suggest_agent is not callable when it is not listed", label)
		}
	})

	t.Run("the tool list check refuses a wrong list", func(t *testing.T) {
		t.Parallel()
		owner, _ := unitFilter(t, with)
		tools, err := owner.listMCPTools(t.Context())
		require.NoError(t, err)
		require.Error(t, requireToolList(tools, baseToolNames), "ten tools are not the nine")
		require.Error(t, requireToolList(tools[:len(tools)-1], append(slices.Clone(baseToolNames), suggestToolName)))
	})
}

// TestSuggestInputFixture runs the real filter in memory with a decision model URL that no test calls: a task
// the filter refuses is a tool error with the invalid_argument code before any call, and a filter that admits
// one agent answers without calling the model.
func TestSuggestInputFixture(t *testing.T) {
	t.Parallel()
	t.Run("refused tasks are tool errors", func(t *testing.T) {
		t.Parallel()
		owner, _ := unitFilter(t, orchestration.Config{
			Agents: []string{"review", "sample"}, DecisionsModel: hostedDecisionModel, DecisionsURL: suggestDecisionsURL,
		})
		for _, task := range refusedSuggestTasks() {
			t.Run(task.name, func(t *testing.T) {
				require.NoError(t, requireMCPToolErrorCode(t.Context(), owner, suggestToolName, map[string]any{"task": task.text}, invalidArgumentCode))
			})
		}
	})

	t.Run("one admitted agent is answered without the model", func(t *testing.T) {
		t.Parallel()
		owner, _ := unitFilter(t, orchestration.Config{
			Agents: []string{"review"}, DecisionsModel: hostedDecisionModel, DecisionsURL: suggestDecisionsURL,
		})
		var got suggestion
		_, err := owner.callMCPTool(t.Context(), suggestToolName, map[string]any{"task": hostedSuggestTask}, &got)
		require.NoError(t, err)
		assert.True(t, got.Advisory)
		assert.Equal(t, "only-allowed-agent", got.Source)
		assert.Equal(t, "review", got.Suggested)
		require.Len(t, got.Agents, 1)
		assert.InDelta(t, 1.0, got.Agents[0].Probability, probabilityComparison)
		assert.Error(t, validateSuggestion(got, []string{"review"}, "review", hostedDecisionModel), "it is not a decision-model result")
	})
}

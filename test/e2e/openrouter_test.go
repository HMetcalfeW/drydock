//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	openrouterSecret = "openrouter-api-key" //nolint:gosec // a Secret name, not a credential
	// openrouterMarker is the one Authorization value the mock's OpenRouter route accepts. It marks a
	// request as bound for the mock; it is not a credential and opens nothing.
	openrouterMarker = "drydock-mock-only"
	// openrouterReady is the line hack/profile.sh openrouter ends with.
	openrouterReady = "profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored"
	// openrouterBaseURL is where the fixture points the provider: the mock's base path, which the gateway
	// appends the chat path to.
	openrouterBaseURL   = mockRoot + "/api/v1"
	openrouterMockRoute = "/api/v1/chat/completions"
	// securityReviewAgent is the persona charts/drydock/personas/security-review.yaml adds. Its own binding is
	// a Claude name every selection serves; the OpenRouter run rebinds it to an OpenRouter model of the example
	// with a later file, installs it by hand and removes it before leaving the profile.
	securityReviewAgent = "security-review"
	// securityReviewResource names that Agent the way kubectl takes it.
	securityReviewResource = "agent.api.kagent.dev/" + securityReviewAgent
	// maxAgent is the persona that runs at level max, on a model of the example. The run installs it by hand and
	// removes it before leaving the profile.
	maxAgent = "security-audit-max"
	// auditAgent is the persona whose own level is xhigh and that allows a caller max for a repository run. The
	// run installs it by hand, admits it at the private gateway and removes both before leaving the profile.
	auditAgent = "security-audit"
)

// profileValues is the part of a values file the fixture reads: a profile, the example deployment, the mock-endpoint
// overlay and the persona files.
type profileValues struct {
	Providers map[string]struct {
		Type      string `json:"type"`
		SecretRef struct {
			Name string `json:"name"`
		} `json:"secretRef"`
		Hosts    []string          `json:"hosts"`
		ModelIDs map[string]string `json:"modelIds"`
		BaseURL  string            `json:"baseURL"`
	} `json:"providers"`
	Models map[string]struct {
		Provider        string `json:"provider"`
		API             string `json:"api"`
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"models"`
	Orchestration struct {
		DecisionModel string `json:"decisionModel"`
	} `json:"orchestration"`
	Agents map[string]struct {
		Models []struct {
			Use             string `json:"use"`
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"models"`
	} `json:"agents"`
}

func readProfileValues(t testing.TB, path string) (profileValues, []byte) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // paths the test chooses: repository fixtures or its own temp copy
	require.NoError(t, err)
	var v profileValues
	require.NoError(t, yaml.Unmarshal(data, &v), path)
	return v, data
}

// openrouterFixture is what the suite learns from the tracked wiring, the example deployment and the overlay, so
// the test follows those files instead of repeating their aliases, slugs, hosts and levels.
type openrouterFixture struct {
	exampleDeployment // hosts, slugs, aliases, decision, sample and efforts, read from examples/openrouter-deployment.yaml
	// valuesPath is DRYDOCK_VALUES for a run: a copy of the example, ":", then a copy of the overlay that
	// points the provider at the mock. The overlay is last so it wins, and the copies sit outside the repository.
	valuesPath  string
	provider    string // the routing object as the mock records it
	reviewModel string // the OpenRouter model security-review is rebound to
}

// effort is the level the example gives model, empty when it gives none.
func (fx openrouterFixture) effort(model string) string { return fx.efforts[model] }

// loadOpenRouterFixture reads the profile's wiring, the example deployment and the overlay that points its
// provider at the mock, and writes copies of the example and the overlay to a temp directory.
func loadOpenRouterFixture(t testing.TB) openrouterFixture {
	t.Helper()
	root := repoRoot(t)
	profile, _ := readProfileValues(t, overlayPath(t, "openrouter"))
	wiring, ok := profile.Providers["openrouter"]
	require.True(t, ok, "the profile declares providers.openrouter")
	require.Equal(t, "openrouter", wiring.Type)
	require.Equal(t, openrouterSecret, wiring.SecretRef.Name, "the restore deletes this Secret")
	ex := loadExampleDeployment(t)

	overlay, overlayData := readProfileValues(t, filepath.Join(root, "charts", "testdata", "overlay", "openrouter-mock-endpoint.yaml"))
	require.Equal(t, openrouterBaseURL, overlay.Providers["openrouter"].BaseURL,
		"the fixture must point at the mock, never at OpenRouter")
	dir := t.TempDir()
	require.NotContains(t, dir, ":", "DRYDOCK_VALUES splits on a colon")
	require.NotContains(t, dir, ",", "the script refuses a comma in a values path")
	exampleCopy := filepath.Join(dir, "openrouter-deployment.yaml")
	overlayCopy := filepath.Join(dir, "openrouter-mock-endpoint.yaml")
	require.NoError(t, os.WriteFile(exampleCopy, ex.data, 0o600))
	require.NoError(t, os.WriteFile(overlayCopy, overlayData, 0o600))

	routing := map[string]any{"only": ex.hosts, "allow_fallbacks": true, "data_collection": "deny", "zdr": true}
	return openrouterFixture{
		exampleDeployment: ex, valuesPath: exampleCopy + ":" + overlayCopy,
		provider: string(mustJSON(t, routing)), reviewModel: ex.rebindTarget(t),
	}
}

func profileScript(t testing.TB) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "hack", "profile.sh")
}

// openrouterEnv is the environment for profile.sh openrouter: the host's own key and values path are
// dropped, so nothing real can reach the cluster from this suite. valuesPath is the fixture's DRYDOCK_VALUES (a
// list). Every selection that names openrouter needs a deployment file, or the script exits 2. An empty key
// leaves OPENROUTER_API_KEY unset.
func openrouterEnv(t testing.TB, valuesPath, key string) []string {
	t.Helper()
	env := append(cmdEnv(t, "OPENROUTER_API_KEY", "DRYDOCK_VALUES", "DRYDOCK_LIVE"), "DRYDOCK_VALUES="+valuesPath)
	if key != "" {
		env = append(env, "OPENROUTER_API_KEY="+key)
	}
	return env
}

// TestOpenRouterProfileThroughMock proves, against the in-cluster mock and never OpenRouter, that the
// openrouter profile sends every request to its models through agentgateway to the mock's OpenRouter
// route with the fixed model slug and routing object and with the keys it neutralises gone, that the
// ordinary route and the Claude models are untouched, that the levels the example sets are installed and
// reach the model, that the security-audit-max persona's requests, and no others, arrive with level max,
// that the security-review persona, rebound to an OpenRouter model, installs, answers
// through that route and can be removed by hand, and that switching to the mock
// profile removes the models and returns sample. Steps run in order; each depends on the state the one
// before left.
func TestOpenRouterProfileThroughMock(t *testing.T) {
	onlyInCI(t, "on a workstation the profile reads the key from the keyring, so this run would raise a keychain prompt and could install the real key")
	baseline(t)
	fx := loadOpenRouterFixture(t)
	restoreAfterProfile(t, openrouterSecret, true)
	// Registered after the restore, so on a failure the diagnostics run first and show the failed state.
	failDiag(t)

	t.Run("a missing key refuses the profile", func(t *testing.T) { testOpenRouterNeedsKey(t, fx) })
	installOpenRouter(t, fx)

	t.Run("models and the sample agent are on the right providers", func(t *testing.T) { testOpenRouterObjects(t, fx) })
	t.Run("chat completions are governed", func(t *testing.T) { testOpenRouterChat(t, fx) })
	t.Run("decisions are governed", func(t *testing.T) { testOpenRouterDecisions(t, fx) })
	t.Run("other inbound formats are refused", func(t *testing.T) { testOpenRouterOtherFormats(t, fx) })
	t.Run("a Claude model stays on the ordinary route", testOpenRouterClaudeControl)
	t.Run("an unknown model is refused", testOpenRouterUnknownModel)
	t.Run("a call to the mock without the key is refused", func(t *testing.T) { testOpenRouterUnauthorised(t, fx) })
	t.Run("a task on sample runs through OpenRouter's route", func(t *testing.T) { testOpenRouterTask(t, fx) })
	t.Run("security-review answers through OpenRouter's route and is removed", func(t *testing.T) { testOpenRouterSecurityReview(t, fx) })
	t.Run("security-audit-max reaches its model at level max and is removed", func(t *testing.T) { testOpenRouterMaxEffort(t, fx) })
	t.Run("a repository run of security-audit at the chosen level max reaches its model", func(t *testing.T) { testOpenRouterChosenMaxEffort(t, fx) })
	t.Run("no request reached another mock path", testOpenRouterNoOtherPaths)
	t.Run("switching to the mock profile removes the OpenRouter models", func(t *testing.T) { testOpenRouterSwitchAway(t, fx) })
}

func testOpenRouterNeedsKey(t *testing.T, fx openrouterFixture) {
	t.Helper()
	_, revision := releaseStatus(t)
	before := generations(t, nsInference, modelResources("agentgatewaymodel"))
	res := runProfile(t, 2*time.Minute, openrouterEnv(t, fx.valuesPath, ""), "openrouter")
	assert.Positive(t, res.code, "profile.sh openrouter must fail without a key\n%s", res.combined())
	assert.Contains(t, res.combined(), "OPENROUTER_API_KEY")
	_, after := releaseStatus(t)
	assert.Equal(t, revision, after, "a refused profile must not add a release revision")
	assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "models must not change")
}

// installOpenRouter runs hack/profile.sh openrouter with the example as its deployment file and waits until the
// gateway serves sample's model through the mock.
func installOpenRouter(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runProfile(t, 12*time.Minute, openrouterEnv(t, fx.valuesPath, openrouterMarker), "openrouter")
	require.Equal(t, 0, res.code, "profile.sh openrouter failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), openrouterReady)
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, append(slices.Clone(fx.aliases), fx.decision)...)
	slug := fx.slugs[fx.sample]
	eventually(t, 2*time.Minute, 2*time.Second, "gateway serves "+fx.sample+" through the mock's OpenRouter route", func() (bool, string) {
		status, body := chat(t, fx.sample, false)
		return status == http.StatusOK && strings.Contains(body, slug), fmt.Sprintf("%d %s", status, body)
	})
}

func testOpenRouterObjects(t *testing.T, fx openrouterFixture) {
	t.Helper()
	for _, alias := range fx.aliases {
		assert.Equal(t, "Openrouter", jsonPath(t, nsInference, "agentgatewaymodel/"+alias, "{.spec.provider}"), "model %s", alias)
		assert.Equal(t, openrouterBaseURL, jsonPath(t, nsInference, "agentgatewaymodel/"+alias, "{.spec.baseURL}"), "model %s", alias)
		assert.Equal(t, "OpenAI "+alias, jsonPath(t, nsKagent, "modelconfig/"+alias, `{.spec.provider}{" "}{.spec.model}`), "ModelConfig %s", alias)
	}
	// The decision model is a Custom model on the decisions listener, with no ModelConfig: an agent cannot use it.
	decision := "agentgatewaymodel/" + fx.decision
	assert.Equal(t, "Custom", jsonPath(t, nsInference, decision, "{.spec.provider}"), "decision model")
	assert.Equal(t, openrouterBaseURL, jsonPath(t, nsInference, decision, "{.spec.baseURL}"), "decision model")
	assert.Equal(t, "decisions", jsonPath(t, nsInference, decision, "{.spec.parentRefs[0].sectionName}"), "decision model")
	assert.Equal(t, openrouterSecret, jsonPath(t, nsInference, decision, "{.spec.policies.auth.secretRef.name}"), "decision model")
	gone := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+fx.decision)
	assert.NotEqual(t, 0, gone.code, "the decision model has no ModelConfig")
	for _, m := range models {
		assert.Equal(t, "OpenAI", jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.provider}"), "model %s", m)
	}
	// What profile.sh installed carries the levels the example sets: every OpenRouter alias and each Claude name
	// reads back the example's level, empty where it has none. Opus's level comes from the example alone (the
	// chart's defaults give none, see TestReasoningEffortReachesTheModel), so this is where it is installed.
	for _, name := range append(slices.Clone(fx.aliases), models...) {
		assertInstalledEffort(t, name, fx.effort(name))
	}
	assertModelsPointAtMock(t)
	assert.Equal(t, fx.sample, sampleModelConfig(t), "the example moves sample")
	assert.Equal(t, "2 15s [429,503,529]", jsonPath(t, nsInference, policyResource,
		"{.spec.traffic.retry.attempts} {.spec.traffic.retry.backoff} {.spec.traffic.retry.codes}"), "the example's retry")
}

// orChat is one chat completions request to an OpenRouter model.
type orChat struct {
	alias   string
	stream  bool
	tools   bool
	hostile bool   // the body also carries what a caller must not be able to set
	effort  string // reasoning_effort sent in the body; empty sends none
}

func (c orChat) name() string {
	kind := "clean"
	switch {
	case c.hostile:
		kind = "hostile"
	case c.effort != "":
		kind = "effort-" + c.effort
	case c.tools:
		kind = "tools"
	}
	mode := "json"
	if c.stream {
		mode = "sse"
	}
	return kind + "/" + c.alias + "/" + mode
}

// hostileFields are the keys a caller must not be able to use to steer OpenRouter: a different routing
// object, a model list, a routing mode, plugins and a preset.
func hostileFields() map[string]any {
	return map[string]any{
		"provider": map[string]any{
			"order": []string{"evil-host"}, "allow_fallbacks": false, "data_collection": "allow", "zdr": false,
		},
		"models":  []string{"evil/expensive"},
		"route":   "fallback",
		"plugins": []map[string]string{{"id": "web"}},
		"preset":  "evil",
	}
}

func (c orChat) body(t testing.TB) []byte {
	t.Helper()
	req := map[string]any{
		"model":    c.alias,
		"messages": []map[string]string{{"role": "user", "content": "say hello"}},
	}
	if c.stream {
		req["stream"] = true
		req["stream_options"] = map[string]bool{"include_usage": true}
	}
	if c.tools {
		req["tools"] = []map[string]any{{"type": "function", "function": map[string]any{
			"name": "get_time", "description": "Return the time.", "parameters": map[string]any{"type": "object", "properties": map[string]any{}},
		}}}
		req["tool_choice"] = "auto"
	}
	if c.effort != "" {
		req["reasoning_effort"] = c.effort
	}
	if c.hostile {
		maps.Copy(req, hostileFields())
	}
	return mustJSON(t, req)
}

// assertGoverned checks that exactly one request arrived at the mock's chat path since before, with the
// key, the slug, the fixed routing object and none of the keys the gateway neutralises.
func (fx openrouterFixture) assertGoverned(t testing.TB, alias string, before, after openrouterStats) {
	t.Helper()
	slug := fx.slugs[alias]
	require.Equal(t, before.Arrivals+1, after.Arrivals, "arrivals must rise by one (the base path plus the chat path)")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.Equal(t, before.Rejected, after.Rejected, "rejected: the Secret's value must arrive as the Bearer key")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, before.Models[slug]+1, after.Models[slug], "models[%s]", slug)
	require.NotNil(t, after.Last, "the mock recorded the request")
	assert.Equal(t, slug, after.Last.Model, "last.model must be the slug, not the alias")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Empty(t, after.Last.Forbidden, "last.forbidden: no caller value for models, plugins, preset or route may arrive")
}

// runChat sends one chat completion and checks that it arrives at the mock's OpenRouter route governed
// (right path, key, slug and routing object, no caller-set models, plugins, preset or route), that the
// JSON or SSE reply comes back parsed, and that the ordinary route sees nothing. neutral collects the
// neutralised keys a hostile request still carried, as JSON null or an empty array. The mock answers
// 400 to "plugins": null, as OpenRouter does, so a chart that sends it fails the status check below.
func (fx openrouterFixture) runChat(t *testing.T, c orChat, neutral map[string]bool) {
	t.Helper()
	beforeChat, before := readOpenRouter(t)
	status, body := httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), c.body(t))
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after %s: %s", c.name(), after.Raw)
	if c.hostile && after.Last != nil {
		for _, k := range after.Last.ForbiddenNeutral {
			neutral[k] = true
		}
	}

	require.Equal(t, http.StatusOK, status, body)
	fx.assertGoverned(t, c.alias, before, after)
	wantJSON, wantStreamed := before.JSON+1, before.Streamed
	if c.stream {
		wantJSON, wantStreamed = before.JSON, before.Streamed+1
	}
	assert.Equal(t, wantJSON, after.JSON, "openrouter.json")
	assert.Equal(t, wantStreamed, after.Streamed, "openrouter.streamed")
	assert.Equal(t, c.stream, after.Last.Streamed, "last.streamed")
	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
	assert.Equal(t, fmt.Sprintf(markerFmt, fx.slugs[c.alias]), chatContent(t, body, c.stream), "the reply names the slug")
	if c.tools {
		assert.True(t, after.Last.Tools, "last.tools: tools must pass through")
	}
	assert.Equal(t, c.effort, after.Last.ReasoningEffort, "last.reasoning_effort: what the request carried must arrive, and nothing else")
	assert.Empty(t, after.Last.Reasoning, "last.reasoning: the gateway adds the reasoning object to a .max model alone")
}

// testOpenRouterChat sends a clean request for every alias, then tools and a hostile body, each in JSON
// and as SSE. It logs once what the gateway left in the neutralised keys.
func testOpenRouterChat(t *testing.T, fx openrouterFixture) {
	t.Helper()
	var cases []orChat
	for _, alias := range fx.aliases {
		cases = append(cases, orChat{alias: alias})
	}
	cases = append(cases,
		orChat{alias: fx.sample, stream: true},
		orChat{alias: fx.sample, tools: true}, orChat{alias: fx.sample, tools: true, stream: true},
		orChat{alias: fx.sample, effort: "medium"}, orChat{alias: fx.sample, effort: "medium", stream: true})
	hostile := []orChat{{alias: fx.sample, hostile: true}, {alias: fx.sample, hostile: true, stream: true}}

	neutral := map[string]bool{}
	for _, c := range append(cases, hostile...) {
		t.Run(c.name(), func(t *testing.T) { fx.runChat(t, c, neutral) })
	}
	if len(neutral) == 0 {
		t.Log("openrouter wire shape: neutral keys absent")
		return
	}
	t.Logf("openrouter wire shape: neutral keys sent: %s", strings.Join(slices.Sorted(maps.Keys(neutral)), ","))
}

// decisionsRequest is a decisions request to the decision model with one choice question; hostile adds what a
// caller must not be able to set, as hostileFields does for a chat request.
func (fx openrouterFixture) decisionsRequest(t testing.TB, state string, hostile bool) []byte {
	t.Helper()
	req := map[string]any{
		"model": fx.decision,
		"state": state,
		"questions": map[string]decisionsQuestion{"pick": {
			Type: "choice", Instructions: "Choose the option the state names.",
			Criteria: map[string]string{"alpha": "the first option", "bravo": "the second option", "charlie": "the third option"},
		}},
	}
	if hostile {
		maps.Copy(req, hostileFields())
	}
	return mustJSON(t, req)
}

// testOpenRouterDecisions proves, against the mock and never OpenRouter, that a decisions request to the
// decision model leaves the gateway on the decisions listener for the mock's /api/v1/decisions with the key,
// the model slug and the fixed routing object, and with nothing a caller set for models, route, plugins or
// preset; that the reply comes back unchanged; and that the other routes see nothing. A request that carries
// its own routing keys must arrive with the fixed ones, as a chat request does.
func testOpenRouterDecisions(t *testing.T, fx openrouterFixture) {
	t.Helper()
	const state = "route this to charlie"

	// The data plane picks the decision model up slightly after it reports Accepted, so the first 200 is polled for.
	eventually(t, 3*time.Minute, 2*time.Second, "the gateway serves "+fx.decision+" through the mock's OpenRouter route", func() (bool, string) {
		status, body := postDecisions(t, decisionsPort, fx.decisionsRequest(t, state, false))
		return status == http.StatusOK, fmt.Sprintf("%d %s", status, body)
	})

	t.Run("a call to the mock's decisions route without the key is refused", func(t *testing.T) {
		beforeChat, before := readOpenRouter(t)
		res := send(t, http.MethodPost, serviceURL("mock-llm", "/api/v1/decisions"), "",
			map[string]string{"Content-Type": "application/json"}, string(fx.decisionsRequest(t, state, false)))
		assert.Equal(t, http.StatusUnauthorized, res.status, res.body)
		afterChat, after := readOpenRouter(t)
		assert.Equal(t, before.Arrivals+1, after.Arrivals, "arrivals")
		assert.Equal(t, before.Rejected+1, after.Rejected, "rejected")
		assert.Equal(t, before.Decisions, after.Decisions, "decisions: an unsigned call is not an accepted one")
		assert.False(t, after.AuthMatched, "auth_matched")
		assert.Equal(t, beforeChat, afterChat, "the ordinary route must not be reached")
	})

	neutral := map[string]bool{}
	for _, hostile := range []bool{false, true} {
		name := "clean"
		if hostile {
			name = "hostile"
		}
		t.Run(name, func(t *testing.T) { fx.runDecisions(t, state, hostile, neutral) })
	}
	if len(neutral) == 0 {
		t.Log("openrouter decisions wire shape: neutral keys absent")
	} else {
		t.Logf("openrouter decisions wire shape: neutral keys sent: %s", strings.Join(slices.Sorted(maps.Keys(neutral)), ","))
	}

	t.Run("the decision model is on the decisions listener only", func(t *testing.T) {
		beforeChat, before := readOpenRouter(t)
		beforeMock, beforeDecisions := readDecisionStats(t)
		status, body := postDecisions(t, chatPort, fx.decisionsRequest(t, state, false))
		assert.Equal(t, http.StatusNotFound, status, "decisions on 8080: %s", body)
		for _, port := range []int{decisionsPort, chatPort} {
			status, body = chatOn(t, port, fx.decision)
			assert.GreaterOrEqual(t, status, http.StatusBadRequest, "chat to the decision model on %d: %s", port, body)
			assert.Less(t, status, http.StatusInternalServerError, "chat to the decision model on %d: %s", port, body)
		}
		afterChat, after := readOpenRouter(t)
		afterMock, afterDecisions := readDecisionStats(t)
		assert.Equal(t, before, after, "the OpenRouter route must not be reached")
		assert.Equal(t, beforeChat, afterChat, "the ordinary route must not be reached")
		assert.Equal(t, beforeMock, afterMock, "the mock's chat counters must not move")
		assert.Equal(t, beforeDecisions, afterDecisions, "the mock's /v1/decisions must not be reached")
	})
}

// runDecisions sends one decisions request and checks that it arrived at the mock's OpenRouter decisions
// route governed (key, slug, fixed routing object, nothing the caller set for the keys the gateway
// neutralises), that the reply came back whole, and that no other mock route saw it. neutral collects the
// neutralised keys that arrived as JSON null or an empty array.
func (fx openrouterFixture) runDecisions(t *testing.T, state string, hostile bool, neutral map[string]bool) {
	t.Helper()
	slug := fx.slugs[fx.decision]
	beforeChat, before := readOpenRouter(t)
	_, beforeDecisions := readDecisionStats(t)
	status, body := postDecisions(t, decisionsPort, fx.decisionsRequest(t, state, hostile))
	afterChat, after := readOpenRouter(t)
	_, afterDecisions := readDecisionStats(t)
	t.Logf("openrouter stats after the decisions request: %s", after.Raw)
	if after.Last != nil {
		for _, k := range after.Last.ForbiddenNeutral {
			neutral[k] = true
		}
	}

	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, before.Arrivals+1, after.Arrivals, "arrivals must rise by one (the base path plus /decisions)")
	assert.Equal(t, before.Decisions+1, after.Decisions, "openrouter.decisions")
	assert.Equal(t, before.Rejected, after.Rejected, "rejected: the Secret's value must arrive as the Bearer key")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.Equal(t, before.JSON, after.JSON, "json: a decisions request is not a chat completion")
	assert.Equal(t, before.Streamed, after.Streamed, "streamed")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, before.Models[slug]+1, after.Models[slug], "models[%s]", slug)
	require.NotNil(t, after.Last, "the mock recorded the request")
	assert.Equal(t, slug, after.Last.Model, "last.model must be the slug, not the alias")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Contains(t, after.Last.Provider, `"only":[`, "last.provider restricts the hosts")
	assert.Contains(t, after.Last.Provider, `"`+fx.decisionHost+`"`, "last.provider admits the decision model's host")
	assert.Contains(t, after.Last.Provider, `"zdr":true`)
	assert.Contains(t, after.Last.Provider, `"data_collection":"deny"`)
	assert.Empty(t, after.Last.Forbidden, "last.forbidden: no caller value for models, plugins, preset or route may arrive")
	assert.Subset(t, []string{"models", "plugins", "preset", "route"}, after.Last.ForbiddenNeutral, "last.forbidden_neutral")
	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
	assert.Equal(t, beforeDecisions, afterDecisions, "the mock's unauthenticated /v1/decisions must not be reached")

	var got decisionsReply
	require.NoError(t, json.Unmarshal([]byte(body), &got), body)
	assert.Equal(t, slug, got.Model, "the reply names the slug the mock received")
	assert.Equal(t, "charlie", got.Answers["pick"].Choice, "the winner is the option the state names")
}

// inboundFormat is a client format other than chat completions that the gateway also accepts.
type inboundFormat struct {
	name    string
	path    string
	headers map[string]string
	body    map[string]any
}

func inboundFormats() []inboundFormat {
	return []inboundFormat{
		{
			name:    "messages",
			path:    "/v1/messages",
			headers: map[string]string{"Content-Type": "application/json", "Anthropic-Version": "2023-06-01"},
			body:    map[string]any{"max_tokens": 16, "messages": []map[string]string{{"role": "user", "content": "say hello"}}},
		},
		{
			name:    "responses",
			path:    "/v1/responses",
			headers: map[string]string{"Content-Type": "application/json"},
			body:    map[string]any{"input": "say hello"},
		},
	}
}

func (f inboundFormat) send(t testing.TB, alias string, stream, hostile bool) httpResult {
	t.Helper()
	req := maps.Clone(f.body)
	req["model"] = alias
	if stream {
		req["stream"] = true
	}
	if hostile {
		maps.Copy(req, hostileFields())
	}
	return send(t, http.MethodPost, serviceURL("inference-gateway", f.path), "", f.headers, string(mustJSON(t, req)))
}

// runOtherFormat sends a request in another client format and requires the gateway to refuse it before
// dispatch: a status that is not 2xx, no arrival at the mock (so no other path either), no reply counted,
// and nothing on the ordinary route. The status is logged and not pinned, because which one the
// gateway answers is not a promise the chart makes.
func runOtherFormat(t *testing.T, alias string, f inboundFormat, stream, hostile bool) {
	t.Helper()
	beforeChat, before := readOpenRouter(t)
	res := f.send(t, alias, stream, hostile)
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter %s: refused with status %d: %s", t.Name(), res.status, res.body)
	t.Logf("openrouter stats after %s: %s", t.Name(), after.Raw)

	assert.False(t, res.status >= 200 && res.status < 300, "status %d: the gateway must refuse this format: %s", res.status, res.body)
	assert.Equal(t, before.Arrivals, after.Arrivals, "arrivals: the request must not reach the mock")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths: the gateway must not forward this format to another path")
	assert.Equal(t, before.JSON, after.JSON, "json")
	assert.Equal(t, before.Streamed, after.Streamed, "streamed")
	assert.Equal(t, before.Models, after.Models, "models")
	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
}

// testOpenRouterOtherFormats sends the other client formats the gateway accepts, Anthropic Messages and
// OpenAI Responses, clean and hostile, as JSON and as SSE. An OpenRouter model admits only a chat
// completion, so every one of them must be refused at the gateway.
func testOpenRouterOtherFormats(t *testing.T, fx openrouterFixture) {
	t.Helper()
	for _, f := range inboundFormats() {
		for _, hostile := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("%s/hostile=%t/stream=%t", f.name, hostile, stream)
				t.Run(name, func(t *testing.T) { runOtherFormat(t, fx.sample, f, stream, hostile) })
			}
		}
	}
}

// testOpenRouterClaudeControl checks the route isolation in the other direction: a Claude name still
// reaches only the ordinary route, and the OpenRouter route sees nothing.
func testOpenRouterClaudeControl(t *testing.T) {
	beforeChat, before := readOpenRouter(t)
	status, body := chat(t, opusModel, false)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, fmt.Sprintf(markerFmt, opusModel), chatContent(t, body, false))
	afterChat, after := readOpenRouter(t)
	assert.Equal(t, beforeChat.ChatCompletions+1, afterChat.ChatCompletions, "chat_completions")
	assert.Equal(t, beforeChat.ViaGateway+1, afterChat.ViaGateway, "via_gateway")
	assert.Equal(t, before, after, "the OpenRouter route must not be touched")
}

func testOpenRouterUnknownModel(t *testing.T) {
	beforeChat, before := readOpenRouter(t)
	status, body := chat(t, "claude-opus-4", false)
	assert.Equal(t, http.StatusNotFound, status, body)
	assert.Contains(t, body, "model_not_found")
	afterChat, after := readOpenRouter(t)
	assert.Equal(t, beforeChat, afterChat, "the ordinary route must not be reached")
	assert.Equal(t, before, after, "the OpenRouter route must not be reached")
}

// testOpenRouterUnauthorised sends a request straight to the mock's OpenRouter route with no
// Authorization header. The API server's proxy removes an Authorization header from what it forwards
// (see testUnsigned), so a wrong one cannot be sent this way; the mock's own tests cover that shape.
func testOpenRouterUnauthorised(t *testing.T, fx openrouterFixture) {
	t.Helper()
	beforeChat, before := readOpenRouter(t)
	res := send(t, http.MethodPost, serviceURL("mock-llm", openrouterMockRoute), "",
		map[string]string{"Content-Type": "application/json"},
		`{"model":"unsigned","messages":[{"role":"user","content":"x"}]}`)
	assert.Equal(t, http.StatusUnauthorized, res.status, res.body)
	afterChat, after := readOpenRouter(t)
	assert.Equal(t, before.Arrivals+1, after.Arrivals, "arrivals")
	assert.Equal(t, before.Rejected+1, after.Rejected, "rejected")
	assert.Equal(t, before.JSON, after.JSON, "json")
	assert.Equal(t, before.Streamed, after.Streamed, "streamed")
	assert.False(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, beforeChat, afterChat, "the ordinary route must not be reached")

	// One request with the gateway's key sets auth_matched again, so what follows reads a true value.
	status, body := chat(t, fx.sample, false)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, fx.slugs[fx.sample])
	_, again := readOpenRouter(t)
	assert.True(t, again.AuthMatched, "auth_matched after a request through the gateway")
}

// testOpenRouterTask runs the whole path: kagent harness, ModelConfig, gateway, routing object, mock.
// The harness's own request must be governed like any other, whatever tools it sends.
func testOpenRouterTask(t *testing.T, fx openrouterFixture) {
	t.Helper()
	// The level must be installed before the arrival check below can say a hop lost it.
	requireInstalledEffort(t, fx.sample, fx.effort(fx.sample))
	beforeChat, before := readOpenRouter(t)
	res := runTask(t, "sample", "say hello through openrouter")
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, fx.slugs[fx.sample]))
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after the sample turn: %s", after.Raw)
	require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
	// The turn may send more than one request, and only the last is recorded in full; every one of them
	// must have gone out with the slug, so the slug's counter must account for all the arrivals.
	slug := fx.slugs[fx.sample]
	assert.Equal(t, after.Arrivals-before.Arrivals, after.Models[slug]-before.Models[slug],
		"every request of the turn must carry the slug %s", slug)
	assert.Equal(t, before.Rejected, after.Rejected, "rejected")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, beforeChat.ChatCompletions, afterChat.ChatCompletions, "chat_completions must not move")
	require.NotNil(t, after.Last, "the mock recorded the harness's request")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Empty(t, after.Last.Forbidden, "last.forbidden")
	assert.Equal(t, fx.effort(fx.sample), after.Last.ReasoningEffort,
		"last.reasoning_effort: the harness's request must carry the level the example sets for %s (none when it sets none): kagent, the gateway or the route lost it", fx.sample)
	t.Logf("the harness's own request: last.tools=%t", after.Last.Tools)
}

// testOpenRouterSecurityReview installs the security-review persona by hand on top of the openrouter run's
// release, rebound to an OpenRouter model of the example (the persona's own binding is a Claude name, which the
// mock serves under every selection), sends the agent one task through the orchestration gateway, then removes
// it with the hand-run removal command. The test means to prove a review that runs on an OpenRouter model ends at
// the OpenRouter route with that model's slug and level. A profile run would drop the agent anyway (it is in no
// file of the run), so the removal is not needed before the switch; it is kept as the check that the command
// still works. Whatever fails, a cleanup removes the agent, so the state the switch-away step starts from is
// the same.
func testOpenRouterSecurityReview(t *testing.T, fx openrouterFixture) {
	t.Helper()
	own := personaModels(t, securityReviewAgent)
	require.NotContains(t, own, fx.reviewModel, "the persona's own binding differs from the rebinding, or the rebinding proves nothing")
	require.Subset(t, models, own, "the persona's own binding is one of the Claude names that every selection serves")
	require.Contains(t, fx.slugs, fx.reviewModel, "the example declares the model the persona is rebound to")
	removeSecurityReviewAfter(t)
	installSecurityReview(t, fx)
	runSecurityReviewTask(t, fx)
	removeSecurityReview(t)
}

// testOpenRouterMaxEffort installs the security-audit-max persona by hand on top of the openrouter run's
// release. Its level, max, is one kagent's ModelConfig does not have, so the gateway model "<model>.max" sets
// it: the agent's ModelConfig names that model and states no level, a request to it arrives at the mock's
// OpenRouter route governed as any other with reasoning.effort max, whatever the caller sent, the model itself
// still carries none, and the agent's own task arrives at max. A cleanup removes the agent, and its gateway
// model with it.
func testOpenRouterMaxEffort(t *testing.T, fx openrouterFixture) {
	t.Helper()
	model, level, config := personaModelConfig(t, maxAgent)
	require.Equal(t, "max", level, "the persona states level max")
	require.Equal(t, model+".max", config)
	require.Contains(t, fx.aliases, model, "the example declares the persona's model")
	slug := fx.slugs[model]
	// The .max model goes to the same slug, which assertGoverned reads by the model name a request carries.
	fx.slugs = maps.Clone(fx.slugs)
	fx.slugs[config] = slug

	remove := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "--set", "agents." + maxAgent + "=null"}, installFlags()...)
	t.Cleanup(func() {
		if has, err := releaseValuesHaveAgent(t, maxAgent); err == nil && !has {
			return
		}
		if res := run(t, 5*time.Minute, "helm", remove...); res.code != 0 {
			t.Errorf("removing the %s agent failed (exit %d), so it stays in the release until the next profile run:\n%s",
				maxAgent, res.code, res.combined())
		}
	})
	helm(t, append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", personaPath(t, maxAgent)}, installFlags()...)...)
	waitAgentReady(t, maxAgent)

	assert.Equal(t, "kagent-default "+config, agentHarnessAndModel(t, maxAgent))
	assert.Equal(t, "OpenAI "+config+" "+inferenceGatewayURL, jsonPath(t, nsKagent, "modelconfig/"+config,
		`{.spec.provider}{" "}{.spec.model}{" "}{.spec.openAI.baseUrl}`), "its ModelConfig names the .max model")
	requireInstalledEffort(t, config, "")
	assert.Equal(t, "Openrouter "+openrouterBaseURL+" "+openrouterSecret, jsonPath(t, nsInference, "agentgatewaymodel/"+config,
		`{.spec.provider}{" "}{.spec.baseURL}{" "}{.spec.policies.auth.secretRef.name}`), "the .max model is the model's own route")
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, config)
	eventually(t, 2*time.Minute, 2*time.Second, "the gateway serves "+config, func() (bool, string) {
		status, body := chat(t, config, false)
		return status == http.StatusOK && strings.Contains(body, slug), fmt.Sprintf("%d %s", status, body)
	})

	send := func(t *testing.T, alias string, extra map[string]any) openrouterLast {
		t.Helper()
		req := map[string]any{"model": alias, "messages": []map[string]string{{"role": "user", "content": "say hello"}}}
		maps.Copy(req, extra)
		beforeChat, before := readOpenRouter(t)
		status, body := httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), mustJSON(t, req))
		require.Equal(t, http.StatusOK, status, body)
		afterChat, after := readOpenRouter(t)
		fx.assertGoverned(t, alias, before, after)
		assert.Equal(t, beforeChat, afterChat, "the ordinary route sees nothing")
		return *after.Last
	}
	t.Run("a request to the .max model", func(t *testing.T) {
		last := send(t, config, nil)
		assert.Equal(t, "max", last.Reasoning, "last.reasoning")
		assert.Empty(t, last.ReasoningEffort, "last.reasoning_effort")
	})
	t.Run("a caller cannot lower it", func(t *testing.T) {
		assert.Equal(t, "max", send(t, config, map[string]any{"reasoning": map[string]any{"effort": "low"}}).Reasoning, "last.reasoning")
	})
	t.Run("the model itself carries no reasoning object", func(t *testing.T) {
		assert.Empty(t, send(t, model, nil).Reasoning, "last.reasoning")
	})

	t.Run("a task of the agent", func(t *testing.T) {
		_, before := readOpenRouter(t)
		tools := readToolCounts(t)
		res := runTask(t, maxAgent, "say hello at the deepest level")
		require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
		assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, slug))
		_, after := readOpenRouter(t)
		t.Logf("openrouter stats after the %s turn: %s", maxAgent, after.Raw)
		require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
		require.NotNil(t, after.Last, "the mock recorded the harness's request")
		assert.Equal(t, slug, after.Last.Model, "last.model")
		assert.Equal(t, "max", after.Last.Reasoning, "last.reasoning: the agent's own request carries level max")
		assert.Empty(t, after.Last.ReasoningEffort, "last.reasoning_effort: the ModelConfig states no level")
		assertNoShell(t, maxAgent, tools, readToolCounts(t))
	})
}

// assertNoShell requires that the requests between two readings of the mock's tool counts, those of a task of
// agent, offered the harness's file tools, which proves the mock saw the tool list, and no bash.
func assertNoShell(t testing.TB, agent string, before, after map[string]int) {
	t.Helper()
	assert.Greater(t, after["read_file"], before["read_file"], "the model request of %s must carry the harness's file tools", agent)
	assert.Equal(t, before["bash"], after["bash"], "the model request of %s must not carry bash", agent)
}

// testOpenRouterChosenMaxEffort installs security-audit by hand on top of the openrouter run's release, admits
// it at the private orchestration gateway and runs it on a repository at effort max, one of the levels its
// values allow. The run's Agent references the template "security-audit.max", whose ModelConfig names the
// gateway model "<model>.max", so the request arrives at the mock's OpenRouter route with reasoning.effort max.
// A cleanup removes the agent and puts the gateway's list of agents back.
func testOpenRouterChosenMaxEffort(t *testing.T, fx openrouterFixture) {
	t.Helper()
	require.NotEmpty(t, os.Getenv(ciFixtureEnv), "the CI orchestration fixture is required")
	model, level, _ := personaModelConfig(t, auditAgent)
	require.Equal(t, "xhigh", level, "the persona's own level")
	config := model + ".max"
	require.Contains(t, fx.aliases, model, "the example declares the persona's model")
	slug := fx.slugs[model]

	admitted := readOrchestrationRelease(t).AllowedAgents
	require.NotContains(t, admitted, auditAgent, "the cleanup puts this list back")
	admit := func(agents []string) string {
		path := filepath.Join(t.TempDir(), "allowed-agents.yaml")
		data := mustJSON(t, map[string]any{"orchestration": map[string]any{"allowedAgents": agents}})
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	remove := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", admit(admitted), "--set", "agents." + auditAgent + "=null"}, installFlags()...)
	t.Cleanup(func() {
		if res := run(t, 5*time.Minute, "helm", remove...); res.code != 0 {
			t.Errorf("removing the %s agent failed (exit %d), so it stays in the release until the next profile run:\n%s",
				auditAgent, res.code, res.combined())
			return
		}
		waitFilterRollout(t)
	})
	helm(t, append([]string{
		"upgrade", release, chartPath(t), "--reset-then-reuse-values",
		"-f", personaPath(t, auditAgent), "-f", admit(append(slices.Clone(admitted), auditAgent)),
	}, installFlags()...)...)
	waitFilterRollout(t)
	waitAgentReady(t, auditAgent)
	waitModelsAccepted(t, config)

	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	waitListedEfforts(ctx, t, c, auditAgent, "high", "max")
	const message = "audit this repository at the deepest level"
	ws := pinnedWorkspace()
	receipt := decodeSuccess[workspaceReceipt](t, c.call(ctx, "prepare_invoke", map[string]any{
		"agent": agentArgOf(auditAgent), "message": message, "workspace": ws, "effort": "max",
	}))
	assert.Equal(t, "max", receipt.Effort)
	takeRunAgent(t, receipt.RunAgent)

	_, before := readOpenRouter(t)
	tools := readToolCounts(t)
	task, _ := c.invoke(ctx, invokeArgs(receipt, message, ws))
	spec, _ := readRunAgent(t, receipt.RunAgent)
	assert.Equal(t, thinWorkspaceSpec(auditAgent+".max", ws), spec)
	assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, slug))
	_, after := readOpenRouter(t)

	require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
	require.NotNil(t, after.Last, "the mock recorded the harness's request")
	assert.Equal(t, slug, after.Last.Model, "last.model")
	assert.Equal(t, "max", after.Last.Reasoning, "last.reasoning: the chosen level")
	assert.Empty(t, after.Last.ReasoningEffort, "last.reasoning_effort: the ModelConfig states no level")
	assertNoShell(t, auditAgent, tools, readToolCounts(t))
}

// removeSecurityReviewArgs is the hand-run removal command, with the suite's flags.
func removeSecurityReviewArgs(t testing.TB) []string {
	t.Helper()
	args := []string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "--set", "agents." + securityReviewAgent + "=null"}
	return append(args, installFlags()...)
}

// releaseValuesHaveAgent reports whether the release's user-supplied values name the agent under agents.
// It never fails the test, so a cleanup can call it.
func releaseValuesHaveAgent(t testing.TB, name string) (bool, error) {
	t.Helper()
	res := run(t, 2*time.Minute, "helm", "get", "values", release, "-n", nsInference, "-o", "json")
	if res.code != 0 {
		return false, fmt.Errorf("helm get values failed (exit %d): %s", res.code, res.combined())
	}
	var vals struct {
		Agents map[string]json.RawMessage `json:"agents"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &vals); err != nil {
		return false, fmt.Errorf("helm get values: %w", err)
	}
	_, ok := vals.Agents[name]
	return ok, nil
}

// removeSecurityReviewAfter registers the cleanup that removes the agent when the step ended without doing
// so. A repeat of the removal is refused, so it acts only while the release values still name the agent
// (or cannot be read, when removing is the safer guess).
func removeSecurityReviewAfter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if has, err := releaseValuesHaveAgent(t, securityReviewAgent); err == nil && !has {
			return
		}
		if res := run(t, 5*time.Minute, "helm", removeSecurityReviewArgs(t)...); res.code != 0 {
			t.Errorf("removing the %s agent after the step failed (exit %d), so it stays in the release until the next profile run:\n%s",
				securityReviewAgent, res.code, res.combined())
		}
	})
}

func waitAgentReady(t testing.TB, name string) {
	t.Helper()
	res := run(t, 11*time.Minute, "kubectl", "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m", "agent.api.kagent.dev/"+name)
	require.Equal(t, 0, res.code, "agent %s did not become ready\nstdout: %s\nstderr: %s", name, res.stdout, res.stderr)
}

// installSecurityReview applies the persona on top of the release's values with a later file that rebinds it to
// the fixture's review model, and requires the agent to be Ready on that OpenRouter model's ModelConfig with every
// model still safe to call.
func installSecurityReview(t *testing.T, fx openrouterFixture) {
	t.Helper()
	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
		"-f", personaPath(t, securityReviewAgent), "-f", rebindFile(t, securityReviewAgent, fx.reviewModel)}, installFlags()...)
	helm(t, args...)
	waitAgentReady(t, securityReviewAgent)

	assert.Equal(t, "kagent-default "+fx.reviewModel, agentHarnessAndModel(t, securityReviewAgent), "the agent runs on the OpenRouter model")
	assert.Equal(t, "OpenAI "+fx.reviewModel+" "+inferenceGatewayURL, jsonPath(t, nsKagent, "modelconfig/"+fx.reviewModel,
		`{.spec.provider}{" "}{.spec.model}{" "}{.spec.openAI.baseUrl}`), "its ModelConfig must use the in-cluster inference gateway")
	require.NoError(t, requireNoLiveModels())
}

// runSecurityReviewTask sends the agent one diff through the orchestration gateway and requires the request
// to end at the mock's OpenRouter route with the pinned slug and the fixed routing object, and never at
// the ordinary route or at the model sample runs on.
func runSecurityReviewTask(t *testing.T, fx openrouterFixture) {
	t.Helper()
	slug := fx.slugs[fx.reviewModel]
	require.NotEqual(t, fx.slugs[fx.sample], slug, "the two models must have their own counters for this check to mean anything")

	// The level must be installed before the arrival check below can say a hop lost it.
	requireInstalledEffort(t, fx.reviewModel, fx.effort(fx.reviewModel))
	beforeChat, before := readOpenRouter(t)
	res := runTask(t, securityReviewAgent, syntheticDiff)
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.stdout, fmt.Sprintf(markerFmt, slug))
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after the security-review turn: %s", after.Raw)

	require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
	assert.Equal(t, after.Arrivals-before.Arrivals, after.Models[slug]-before.Models[slug],
		"every request of the turn must carry the slug %s", slug)
	assert.Equal(t, before.Models[fx.slugs[fx.sample]], after.Models[fx.slugs[fx.sample]], "the sample model's counter must not move")
	assert.Equal(t, before.Rejected, after.Rejected, "rejected")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
	require.NotNil(t, after.Last, "the mock recorded the harness's request")
	assert.Equal(t, slug, after.Last.Model, "last.model must be the slug, not the alias")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Empty(t, after.Last.Forbidden, "last.forbidden")
	assert.Equal(t, fx.effort(fx.reviewModel), after.Last.ReasoningEffort,
		"last.reasoning_effort: the security-review agent's request on %s must carry the level the example sets for it (none when it sets none): kagent, the gateway or the route lost it", fx.reviewModel)
}

// removeSecurityReview runs the hand-run removal and requires of it that the first run succeeds and deletes
// the agent, its manifest entry and its value, and only those, and that a repeat is refused by the schema and
// adds no release revision.
func removeSecurityReview(t *testing.T) {
	t.Helper()
	has, err := releaseValuesHaveAgent(t, securityReviewAgent)
	require.NoError(t, err)
	require.True(t, has, "precondition: the release values name the agent")
	before := agentsInManifest(t)
	require.Contains(t, before, securityReviewAgent, "precondition: the release manifest holds the agent")
	_, revision := releaseStatus(t)

	helm(t, removeSecurityReviewArgs(t)...)

	status, removed := releaseStatus(t)
	assert.Equal(t, "deployed", status)
	assert.Equal(t, revision+1, removed, "the removal adds one release revision")
	eventually(t, 2*time.Minute, 2*time.Second, "the Agent is deleted from the cluster", func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", securityReviewResource)
		return res.code != 0 && strings.Contains(res.stderr, "NotFound"), res.combined()
	})
	eventually(t, 2*time.Minute, 2*time.Second, "the AgentTemplate is deleted from the cluster", func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "agenttemplate.api.kagent.dev/"+securityReviewAgent)
		return res.code != 0 && strings.Contains(res.stderr, "NotFound"), res.combined()
	})
	after := agentsInManifest(t)
	assert.NotContains(t, after, securityReviewAgent, "the release manifest must not hold the agent")
	assert.ElementsMatch(t, slices.DeleteFunc(slices.Clone(before), func(n string) bool { return n == securityReviewAgent }), after,
		"the removal must delete that agent and no other")
	has, err = releaseValuesHaveAgent(t, securityReviewAgent)
	require.NoError(t, err)
	assert.False(t, has, "the release values must not name the agent")

	res := run(t, 5*time.Minute, "helm", removeSecurityReviewArgs(t)...)
	assert.NotEqual(t, 0, res.code, "a repeat of the removal must be refused\n%s", res.combined())
	assert.Contains(t, res.combined(), "/agents/"+securityReviewAgent, "the refusal names the agent")
	assert.Contains(t, res.combined(), "got null, want object", "the schema refuses a null agent")
	status, repeated := releaseStatus(t)
	assert.Equal(t, "deployed", status)
	assert.Equal(t, removed, repeated, "a refused repeat must not add a release revision")
}

func agentsInManifest(t testing.TB) []string {
	t.Helper()
	return namesOfKind(parseManifest(t, helm(t, "get", "manifest", release, "-n", nsInference)), "Agent")
}

func testOpenRouterNoOtherPaths(t *testing.T) {
	_, after := readOpenRouter(t)
	assert.Zero(t, after.OtherPaths, "other_paths: nothing may reach the mock under /api/v1/ but the chat path")
}

// testOpenRouterSwitchAway runs profile.sh mock after the openrouter profile and requires the
// OpenRouter models, and nothing else, to be gone, Opus's level with them, and sample to be back. The script has
// no removal code: the release is replaced by the values of this run's files, and nothing in them declares an
// OpenRouter model, so none is left. What leaves is read from the example and mock.yaml: the chat models, and the
// decision model only if mock.yaml does not declare it too. It runs with no OpenRouter key and no file of its own
// (only the CI fixture's personas): leaving the profile must not need either.
func testOpenRouterSwitchAway(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runProfile(t, 8*time.Minute, cmdEnv(t, "OPENROUTER_API_KEY", valuesEnv, "DRYDOCK_LIVE"), "mock")
	require.Equal(t, 0, res.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	leaving := fx.leavingForMock(t)
	assertRemoved(t, res.combined(), "models", leaving...)
	// No agent left: the chart's own sample is rendered again and the personas are in the run's files.
	assertNoneRemoved(t, res.combined(), "agents")
	vals := userValues(t)
	for _, alias := range fx.aliases {
		assert.NotContains(t, vals, alias, "the release's values must not declare %s", alias)
	}
	assertNoCredentialedProviders(t)
	assert.Empty(t, policyNames(t), "the example's retry left with the file")

	// The mock's decision model is served from the mock. When it is the example's too, it stays and is repointed
	// instead of removed.
	decision := mockDecisionModel(t)
	withDecision := append(slices.Clone(models), decision)
	assert.ElementsMatch(t, withDecision, kubectlNames(t, nsInference, "agentgatewaymodel"), "AgentgatewayModels in the cluster")
	released := parseManifest(t, helm(t, "get", "manifest", release, "-n", nsInference))
	assert.ElementsMatch(t, withDecision, namesOfKind(released, "AgentgatewayModel"), "AgentgatewayModels in the release")
	assert.ElementsMatch(t, releaseModelConfigs(t, models), namesOfKind(released, "ModelConfig"), "ModelConfigs in the release")
	for _, alias := range fx.aliases {
		gone := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+alias)
		assert.NotEqual(t, 0, gone.code, "ModelConfig %s must be removed", alias)
		assert.Contains(t, gone.stderr, "NotFound", "ModelConfig %s", alias)
	}
	assert.Equal(t, opusModel, sampleModelConfig(t), "sample must be back on its own model")
	for _, m := range models {
		assertInstalledEffort(t, m, "") // the chart's defaults hold no level; the example's, Opus's included, left with it
	}
	decisionResource := "agentgatewaymodel/" + decision
	assert.Equal(t, mockBaseURL, jsonPath(t, nsInference, decisionResource, "{.spec.baseURL}"), "the decision model must be on the mock")
	assert.Empty(t, jsonPath(t, nsInference, decisionResource, "{.spec.policies.auth.secretRef.name}"), "the decision model must not read the OpenRouter Secret")
	// A persona on a Claude name is in the files of the run (the CI fixture's), so it survives the switch.
	assert.Equal(t, "security-verify", jsonPath(t, nsKagent, "agent.api.kagent.dev/security-verify", "{.metadata.name}"),
		"security-verify must survive the switch")
	removed := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", securityReviewResource)
	assert.NotEqual(t, 0, removed.code, "security-review must stay removed\n%s", removed.combined())
	assert.Contains(t, removed.stderr, "NotFound", "security-review must stay removed: a get that fails for another reason is not a removal")

	waitGatewayMock(t)
	require.NoError(t, requireNoLiveModels())
	eventually(t, 2*time.Minute, 2*time.Second, "a removed model is no longer routed", func() (bool, string) {
		status, body := chat(t, fx.sample, false)
		return status == http.StatusNotFound && strings.Contains(body, "model_not_found"), fmt.Sprintf("%d %s", status, body)
	})
}

func kubectlNames(t testing.TB, namespace, resource string) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", namespace, "get", resource, "-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
}

func namesOfKind(objs []chartObject, kind string) []string {
	var out []string
	for _, o := range objs {
		if o.Kind == kind {
			out = append(out, o.Metadata.Name)
		}
	}
	return out
}

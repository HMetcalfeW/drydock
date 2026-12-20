//go:build e2e

package e2e

import (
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
	// sampleAlias is the model the profile moves the sample agent onto.
	sampleAlias = "deepseek-v4-1-flash"
	// securityReviewAgent is the persona charts/drydock/personas/security-review.yaml adds, and
	// securityReviewModel the OpenRouter model it runs on. The overlay is refused under every profile that
	// does not declare that model, so this suite installs it here and removes it before leaving the profile.
	securityReviewAgent = "security-review"
	securityReviewModel = "deepseek-v4-pro"
	// securityReviewResource names that Agent the way kubectl takes it.
	securityReviewResource = "agent.api.kagent.dev/" + securityReviewAgent
)

// profileValues is the part of a values file the fixture reads: the profile and its mock-endpoint overlay.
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
		Provider string `json:"provider"`
		API      string `json:"api"`
	} `json:"models"`
	Orchestration struct {
		DecisionModel string `json:"decisionModel"`
	} `json:"orchestration"`
	Agents map[string]struct {
		Models []struct {
			Use string `json:"use"`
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

// openrouterFixture is what the suite learns from the tracked profile and overlay, so the test follows
// the profile instead of repeating its aliases, slugs and hosts.
type openrouterFixture struct {
	valuesPath string            // a copy of the overlay outside the repository, which profile.sh insists on
	aliases    []string          // the OpenRouter chat models, sorted
	decision   string            // the decision model, which is on OpenRouter too but is not a chat model
	slugs      map[string]string // drydock model name -> OpenRouter model slug, the decision model included
	provider   string            // the routing object as the mock records it
}

// loadOpenRouterFixture reads the profile and the overlay that points its provider at the mock, and
// writes a copy of the overlay to a temp directory.
func loadOpenRouterFixture(t testing.TB) openrouterFixture {
	t.Helper()
	root := repoRoot(t)
	profile, _ := readProfileValues(t, filepath.Join(root, "charts", "drydock", "profiles", "openrouter.yaml"))
	p, ok := profile.Providers["openrouter"]
	require.True(t, ok, "the profile declares providers.openrouter")
	require.Equal(t, "openrouter", p.Type)
	require.Equal(t, openrouterSecret, p.SecretRef.Name, "the restore deletes this Secret")
	require.NotEmpty(t, p.Hosts)
	require.Contains(t, p.ModelIDs, sampleAlias)
	decision := profile.Orchestration.DecisionModel
	require.NotEmpty(t, decision, "the profile names a decision model")
	require.Equal(t, "decisions", profile.Models[decision].API, "the decision model is api: decisions")
	require.Contains(t, p.ModelIDs, decision, "the decision model has a slug")
	require.Contains(t, p.Hosts, "typesafe", "the routing object must admit the decision model's host")
	var aliases []string
	for _, a := range slices.Sorted(maps.Keys(p.ModelIDs)) {
		assert.Equal(t, "openrouter", profile.Models[a].Provider, "profile model %s", a)
		if a != decision {
			aliases = append(aliases, a)
		}
	}
	for _, m := range models {
		assert.Equal(t, "mock", profile.Models[m].Provider, "the profile pins %s to the mock", m)
	}
	sample := profile.Agents["sample"]
	require.NotEmpty(t, sample.Models, "the profile moves sample")
	require.Equal(t, sampleAlias, sample.Models[0].Use)

	overlay, data := readProfileValues(t, filepath.Join(root, "charts", "testdata", "overlay", "openrouter-mock-endpoint.yaml"))
	require.Equal(t, openrouterBaseURL, overlay.Providers["openrouter"].BaseURL,
		"the fixture must point at the mock, never at OpenRouter")
	dst := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(dst, data, 0o600))

	routing := map[string]any{"only": p.Hosts, "allow_fallbacks": false, "data_collection": "deny", "zdr": true}
	return openrouterFixture{valuesPath: dst, aliases: aliases, decision: decision, slugs: p.ModelIDs, provider: string(mustJSON(t, routing))}
}

func profileScript(t testing.TB) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "hack", "profile.sh")
}

// openrouterEnv is the environment for profile.sh openrouter: the host's own key and values path are
// dropped, so nothing real can reach the cluster from this suite. An empty key leaves it unset.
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
// ordinary route and the Claude models are untouched, that the security-review persona installs, answers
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
	t.Run("other inbound formats are refused", testOpenRouterOtherFormats)
	t.Run("a Claude model stays on the ordinary route", testOpenRouterClaudeControl)
	t.Run("an unknown model is refused", testOpenRouterUnknownModel)
	t.Run("a call to the mock without the key is refused", func(t *testing.T) { testOpenRouterUnauthorised(t, fx) })
	t.Run("a task on sample runs through OpenRouter's route", func(t *testing.T) { testOpenRouterTask(t, fx) })
	t.Run("security-review answers through OpenRouter's route and is removed", func(t *testing.T) { testOpenRouterSecurityReview(t, fx) })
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

// installOpenRouter runs hack/profile.sh openrouter and waits until the gateway serves sampleAlias
// through the mock.
func installOpenRouter(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runProfile(t, 12*time.Minute, openrouterEnv(t, fx.valuesPath, openrouterMarker), "openrouter")
	require.Equal(t, 0, res.code, "profile.sh openrouter failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), openrouterReady)
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, append(slices.Clone(fx.aliases), fx.decision)...)
	slug := fx.slugs[sampleAlias]
	eventually(t, 2*time.Minute, 2*time.Second, "gateway serves "+sampleAlias+" through the mock's OpenRouter route", func() (bool, string) {
		status, body := chat(t, sampleAlias, false)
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
	// What profile.sh installed carries the shipped levels: every OpenRouter alias and each Claude name
	// reads back the table's level, empty where the table has none.
	for _, name := range append(slices.Clone(fx.aliases), models...) {
		assertInstalledEffort(t, name)
	}
	assertModelsPointAtMock(t)
	assert.Equal(t, sampleAlias, sampleModelConfig(t), "the profile moves sample")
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
			"order": []string{"evil-host"}, "allow_fallbacks": true, "data_collection": "allow", "zdr": false,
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
		orChat{alias: sampleAlias, stream: true},
		orChat{alias: sampleAlias, tools: true}, orChat{alias: sampleAlias, tools: true, stream: true},
		orChat{alias: sampleAlias, effort: "medium"}, orChat{alias: sampleAlias, effort: "medium", stream: true})
	hostile := []orChat{{alias: sampleAlias, hostile: true}, {alias: sampleAlias, hostile: true, stream: true}}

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
	assert.Contains(t, after.Last.Provider, `"typesafe"`, "last.provider admits the decision model's host")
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
func runOtherFormat(t *testing.T, f inboundFormat, stream, hostile bool) {
	t.Helper()
	beforeChat, before := readOpenRouter(t)
	res := f.send(t, sampleAlias, stream, hostile)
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
func testOpenRouterOtherFormats(t *testing.T) {
	t.Helper()
	for _, f := range inboundFormats() {
		for _, hostile := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("%s/hostile=%t/stream=%t", f.name, hostile, stream)
				t.Run(name, func(t *testing.T) { runOtherFormat(t, f, stream, hostile) })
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
	status, body := chat(t, sampleAlias, false)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, fx.slugs[sampleAlias])
	_, again := readOpenRouter(t)
	assert.True(t, again.AuthMatched, "auth_matched after a request through the gateway")
}

// testOpenRouterTask runs the whole path: kagent harness, ModelConfig, gateway, routing object, mock.
// The harness's own request must be governed like any other, whatever tools it sends.
func testOpenRouterTask(t *testing.T, fx openrouterFixture) {
	t.Helper()
	// The level must be installed before the arrival check below can say a hop lost it.
	requireInstalledEffort(t, sampleAlias)
	beforeChat, before := readOpenRouter(t)
	res := runTask(t, "sample", "say hello through openrouter")
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, fx.slugs[sampleAlias]))
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after the sample turn: %s", after.Raw)
	require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
	// The turn may send more than one request, and only the last is recorded in full; every one of them
	// must have gone out with the slug, so the slug's counter must account for all the arrivals.
	slug := fx.slugs[sampleAlias]
	assert.Equal(t, after.Arrivals-before.Arrivals, after.Models[slug]-before.Models[slug],
		"every request of the turn must carry the slug %s", slug)
	assert.Equal(t, before.Rejected, after.Rejected, "rejected")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, beforeChat.ChatCompletions, afterChat.ChatCompletions, "chat_completions must not move")
	require.NotNil(t, after.Last, "the mock recorded the harness's request")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Empty(t, after.Last.Forbidden, "last.forbidden")
	assert.Equal(t, shippedEfforts[sampleAlias], after.Last.ReasoningEffort,
		"last.reasoning_effort: the harness's request must carry the level the profile ships for %s (none when the table has none): kagent, the gateway or the route lost it", sampleAlias)
	t.Logf("the harness's own request: last.tools=%t", after.Last.Tools)
}

// testOpenRouterSecurityReview installs the security-review overlay by hand on top of the openrouter
// profile's release, sends the agent one task through the orchestration gateway, then removes it with the
// hand-run removal command. A profile run would drop the agent anyway (it is in no file of the run), so the
// removal is not needed before the switch; it is kept as the check that the command still works. Whatever
// fails, a cleanup removes the agent, so the state the switch-away step starts from is the same.
func testOpenRouterSecurityReview(t *testing.T, fx openrouterFixture) {
	t.Helper()
	require.Contains(t, fx.slugs, securityReviewModel, "the profile declares the model security-review uses")
	removeSecurityReviewAfter(t)
	installSecurityReview(t)
	runSecurityReviewTask(t, fx)
	removeSecurityReview(t)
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

// installSecurityReview applies the overlay on top of the release's values, as the document does, and
// requires the agent to be Ready on the OpenRouter model's ModelConfig with every model still safe to call.
func installSecurityReview(t *testing.T) {
	t.Helper()
	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", personaPath(t, securityReviewAgent)}, installFlags()...)
	helm(t, args...)
	waitAgentReady(t, securityReviewAgent)

	assert.Equal(t, "kagent-default "+securityReviewModel, agentHarnessAndModel(t, securityReviewAgent), "the agent runs on the OpenRouter model")
	assert.Equal(t, "OpenAI "+securityReviewModel+" "+inferenceGatewayURL, jsonPath(t, nsKagent, "modelconfig/"+securityReviewModel,
		`{.spec.provider}{" "}{.spec.model}{" "}{.spec.openAI.baseUrl}`), "its ModelConfig must use the in-cluster inference gateway")
	require.NoError(t, requireNoLiveModels())
}

// runSecurityReviewTask sends the agent one diff through the orchestration gateway and requires the request
// to end at the mock's OpenRouter route with the pinned slug and the fixed routing object, and never at
// the ordinary route or at the model sample runs on.
func runSecurityReviewTask(t *testing.T, fx openrouterFixture) {
	t.Helper()
	slug := fx.slugs[securityReviewModel]
	require.NotEqual(t, fx.slugs[sampleAlias], slug, "the two models must have their own counters for this check to mean anything")

	// The level must be installed before the arrival check below can say a hop lost it.
	requireInstalledEffort(t, securityReviewModel)
	beforeChat, before := readOpenRouter(t)
	res := runTask(t, securityReviewAgent, syntheticDiff)
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.stdout, fmt.Sprintf(markerFmt, slug))
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after the security-review turn: %s", after.Raw)

	require.GreaterOrEqual(t, after.Arrivals, before.Arrivals+1, "the turn must reach the OpenRouter route")
	assert.Equal(t, after.Arrivals-before.Arrivals, after.Models[slug]-before.Models[slug],
		"every request of the turn must carry the slug %s", slug)
	assert.Equal(t, before.Models[fx.slugs[sampleAlias]], after.Models[fx.slugs[sampleAlias]], "the sample model's counter must not move")
	assert.Equal(t, before.Rejected, after.Rejected, "rejected")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths")
	assert.True(t, after.AuthMatched, "auth_matched")
	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
	require.NotNil(t, after.Last, "the mock recorded the harness's request")
	assert.Equal(t, slug, after.Last.Model, "last.model must be the slug, not the alias")
	assert.Equal(t, fx.provider, after.Last.Provider, "last.provider must be the fixed routing object")
	assert.Empty(t, after.Last.Forbidden, "last.forbidden")
	assert.Equal(t, shippedEfforts[securityReviewModel], after.Last.ReasoningEffort,
		"last.reasoning_effort: the security-review agent's request on %s must carry the level the profile ships for it (none when the table has none): kagent, the gateway or the route lost it", securityReviewModel)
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
// OpenRouter models, and nothing else, to be gone and sample to be back. The script has no removal code: the
// release is replaced by the values of this run's files, and nothing in them declares an OpenRouter model, so
// none is left. It runs with no OpenRouter key and no file of its own (only the CI fixture's personas):
// leaving the profile must not need either.
func testOpenRouterSwitchAway(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runProfile(t, 8*time.Minute, cmdEnv(t, "OPENROUTER_API_KEY", valuesEnv, "DRYDOCK_LIVE"), "mock")
	require.Equal(t, 0, res.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assertRemoved(t, res.combined(), "models", fx.aliases...)
	// No agent left: sample is declared again and the personas are in the run's files.
	assertNoneRemoved(t, res.combined(), "agents")
	vals := userValues(t)
	for _, alias := range fx.aliases {
		assert.NotContains(t, vals, alias, "the release's values must not declare %s", alias)
	}
	assertNoCredentialedProviders(t)

	// The decision model stays: the mock profile repoints it to the mock instead of removing it.
	withDecision := append(slices.Clone(models), fx.decision)
	assert.ElementsMatch(t, withDecision, kubectlNames(t, nsInference, "agentgatewaymodel"), "AgentgatewayModels in the cluster")
	released := parseManifest(t, helm(t, "get", "manifest", release, "-n", nsInference))
	assert.ElementsMatch(t, withDecision, namesOfKind(released, "AgentgatewayModel"), "AgentgatewayModels in the release")
	assert.ElementsMatch(t, models, namesOfKind(released, "ModelConfig"), "ModelConfigs in the release")
	for _, alias := range fx.aliases {
		gone := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+alias)
		assert.NotEqual(t, 0, gone.code, "ModelConfig %s must be removed", alias)
		assert.Contains(t, gone.stderr, "NotFound", "ModelConfig %s", alias)
	}
	assert.Equal(t, opusModel, sampleModelConfig(t), "sample must be back on its own model")
	decision := "agentgatewaymodel/" + fx.decision
	assert.Equal(t, mockBaseURL, jsonPath(t, nsInference, decision, "{.spec.baseURL}"), "the decision model must be on the mock")
	assert.Empty(t, jsonPath(t, nsInference, decision, "{.spec.policies.auth.secretRef.name}"), "the decision model must not read the OpenRouter Secret")
	// A persona on a Claude name is in the files of the run (the CI fixture's), so it survives the switch.
	assert.Equal(t, "security-verify", jsonPath(t, nsKagent, "agent.api.kagent.dev/security-verify", "{.metadata.name}"),
		"security-verify must survive the switch")
	removed := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", securityReviewResource)
	assert.NotEqual(t, 0, removed.code, "security-review must stay removed\n%s", removed.combined())
	assert.Contains(t, removed.stderr, "NotFound", "security-review must stay removed: a get that fails for another reason is not a removal")

	waitGatewayMock(t)
	require.NoError(t, requireNoLiveModels())
	eventually(t, 2*time.Minute, 2*time.Second, "a removed model is no longer routed", func() (bool, string) {
		status, body := chat(t, sampleAlias, false)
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

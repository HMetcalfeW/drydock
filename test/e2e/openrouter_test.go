//go:build e2e

package e2e

import (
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
	} `json:"models"`
	Agents map[string]struct {
		Models []struct {
			Use string `json:"use"`
		} `json:"models"`
	} `json:"agents"`
}

func readProfileValues(t testing.TB, path string) (profileValues, []byte) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // fixed path in the repository
	require.NoError(t, err)
	var v profileValues
	require.NoError(t, yaml.Unmarshal(data, &v), path)
	return v, data
}

// openrouterFixture is what the suite learns from the tracked profile and overlay, so the test follows
// the profile instead of repeating its aliases, slugs and hosts.
type openrouterFixture struct {
	valuesPath string            // a copy of the overlay outside the repository, which profile.sh insists on
	aliases    []string          // the OpenRouter models, sorted
	slugs      map[string]string // drydock model name -> OpenRouter model slug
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
	aliases := slices.Sorted(maps.Keys(p.ModelIDs))
	for _, a := range aliases {
		assert.Equal(t, "openrouter", profile.Models[a].Provider, "profile model %s", a)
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
	return openrouterFixture{valuesPath: dst, aliases: aliases, slugs: p.ModelIDs, provider: string(mustJSON(t, routing))}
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
// ordinary route and the Claude models are untouched, and that switching to the mock profile removes the
// models and returns sample. Steps run in order; each depends on the state the one before left.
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
	t.Run("other inbound formats are governed or refused", func(t *testing.T) { testOpenRouterOtherFormats(t, fx) })
	t.Run("a Claude model stays on the ordinary route", testOpenRouterClaudeControl)
	t.Run("an unknown model is refused", testOpenRouterUnknownModel)
	t.Run("a call to the mock without the key is refused", func(t *testing.T) { testOpenRouterUnauthorised(t, fx) })
	t.Run("a task on sample runs through OpenRouter's route", func(t *testing.T) { testOpenRouterTask(t, fx) })
	t.Run("no request reached another mock path", testOpenRouterNoOtherPaths)
	t.Run("switching to the mock profile removes the OpenRouter models", func(t *testing.T) { testOpenRouterSwitchAway(t, fx) })
}

func testOpenRouterNeedsKey(t *testing.T, fx openrouterFixture) {
	t.Helper()
	_, revision := releaseStatus(t)
	before := generations(t, nsInference, modelResources("agentgatewaymodel"))
	res := runIn(t, 2*time.Minute, openrouterEnv(t, fx.valuesPath, ""), "", profileScript(t), "openrouter")
	assert.Positive(t, res.code, "profile.sh openrouter must fail without a key\n%s", res.combined())
	assert.Contains(t, res.combined(), "OPENROUTER_API_KEY")
	_, after := releaseStatus(t)
	assert.Equal(t, revision, after, "a refused profile must not add a release revision")
	assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "models must not change")
}

// installOpenRouter runs hack/profile.sh openrouter and waits until the gateway serves the first
// OpenRouter model through the mock.
func installOpenRouter(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runIn(t, 12*time.Minute, openrouterEnv(t, fx.valuesPath, openrouterMarker), "", profileScript(t), "openrouter")
	require.Equal(t, 0, res.code, "profile.sh openrouter failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), openrouterReady)
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, fx.aliases...)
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
	for _, m := range models {
		assert.Equal(t, "OpenAI", jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.provider}"), "model %s", m)
	}
	assertModelsPointAtMock(t)
	assert.Equal(t, sampleAlias, sampleModelConfig(t), "the profile moves sample")
}

// orChat is one chat completions request to an OpenRouter model.
type orChat struct {
	alias   string
	stream  bool
	tools   bool
	hostile bool // the body also carries what a caller must not be able to set
}

func (c orChat) name() string {
	kind := "clean"
	switch {
	case c.hostile:
		kind = "hostile"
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
		orChat{alias: sampleAlias, tools: true}, orChat{alias: sampleAlias, tools: true, stream: true})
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

// runOtherFormat sends a request in another client format and requires one of two outcomes: the gateway
// refuses it before dispatch (a status other than 200 and no arrival), or the arrival is governed. The
// outcome is logged either way, because it decides whether these formats can be used with OpenRouter.
func (fx openrouterFixture) runOtherFormat(t *testing.T, f inboundFormat, stream, hostile bool) {
	t.Helper()
	beforeChat, before := readOpenRouter(t)
	res := f.send(t, sampleAlias, stream, hostile)
	afterChat, after := readOpenRouter(t)
	t.Logf("openrouter stats after %s: %s", t.Name(), after.Raw)

	assert.Equal(t, beforeChat, afterChat, "chat_completions, via_gateway and models must not move: the ordinary route sees nothing")
	assert.Equal(t, before.OtherPaths, after.OtherPaths, "other_paths: the gateway must not forward this format to another path")
	switch after.Arrivals - before.Arrivals {
	case 0:
		assert.NotEqual(t, http.StatusOK, res.status, "a 200 with no arrival at the mock: %s", res.body)
		t.Logf("openrouter %s: refused before dispatch (status %d): %s", t.Name(), res.status, res.body)
	case 1:
		fx.assertGoverned(t, sampleAlias, before, after)
		t.Logf("openrouter %s: governed arrival (status %d)", t.Name(), res.status)
	default:
		assert.Failf(t, "unexpected arrivals", "%d arrivals for one request (status %d): %s", after.Arrivals-before.Arrivals, res.status, res.body)
	}
}

// testOpenRouterOtherFormats sends the other client formats the gateway accepts, Anthropic Messages and
// OpenAI Responses, clean and hostile, as JSON and as SSE. Each must be refused before dispatch or reach
// the mock governed, never ungoverned.
func testOpenRouterOtherFormats(t *testing.T, fx openrouterFixture) {
	t.Helper()
	for _, f := range inboundFormats() {
		for _, hostile := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("%s/hostile=%t/stream=%t", f.name, hostile, stream)
				t.Run(name, func(t *testing.T) { fx.runOtherFormat(t, f, stream, hostile) })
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
	t.Logf("the harness's own request: last.tools=%t", after.Last.Tools)
}

func testOpenRouterNoOtherPaths(t *testing.T) {
	_, after := readOpenRouter(t)
	assert.Zero(t, after.OtherPaths, "other_paths: nothing may reach the mock under /api/v1/ but the chat path")
}

// testOpenRouterSwitchAway runs profile.sh mock after the openrouter profile and requires the
// OpenRouter models, and nothing else, to be gone and sample to be back. It runs with no OpenRouter key:
// leaving the profile must not need one.
func testOpenRouterSwitchAway(t *testing.T, fx openrouterFixture) {
	t.Helper()
	res := runIn(t, 8*time.Minute, cmdEnv(t, "OPENROUTER_API_KEY", "DRYDOCK_VALUES", "DRYDOCK_LIVE"), "", profileScript(t), "mock")
	require.Equal(t, 0, res.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.True(t, hasLineNamingAll(res.combined(), fx.aliases), "one log line must name every removed model: %v\n%s", fx.aliases, res.combined())

	assert.ElementsMatch(t, models, kubectlNames(t, nsInference, "agentgatewaymodel"), "AgentgatewayModels in the cluster")
	released := parseManifest(t, helm(t, "get", "manifest", release, "-n", nsInference))
	assert.ElementsMatch(t, models, namesOfKind(released, "AgentgatewayModel"), "AgentgatewayModels in the release")
	assert.ElementsMatch(t, models, namesOfKind(released, "ModelConfig"), "ModelConfigs in the release")
	for _, alias := range fx.aliases {
		gone := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+alias)
		assert.NotEqual(t, 0, gone.code, "ModelConfig %s must be removed", alias)
		assert.Contains(t, gone.stderr, "NotFound", "ModelConfig %s", alias)
	}
	assert.Equal(t, opusModel, sampleModelConfig(t), "sample must be back on its own model")

	waitGatewayMock(t)
	require.NoError(t, requireNoLiveModels())
	eventually(t, 2*time.Minute, 2*time.Second, "a removed model is no longer routed", func() (bool, string) {
		status, body := chat(t, sampleAlias, false)
		return status == http.StatusNotFound && strings.Contains(body, "model_not_found"), fmt.Sprintf("%d %s", status, body)
	})
}

// hasLineNamingAll reports whether one line of out holds every name.
func hasLineNamingAll(out string, names []string) bool {
	for _, line := range strings.Split(out, "\n") {
		if !slices.ContainsFunc(names, func(n string) bool { return !strings.Contains(line, n) }) {
			return true
		}
	}
	return false
}

// kubectlNames lists the names of a namespace's resources of one kind.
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

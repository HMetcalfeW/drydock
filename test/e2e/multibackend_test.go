//go:build e2e

package e2e

import (
	"fmt"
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
	// combinedSelection is what hack/profile.sh is given: the Claude backend Bedrock plus the additive
	// backend OpenRouter. It is the one combination whose two credentialed providers can both point at the
	// in-cluster mock: the schema gives an anthropic provider no baseURL, and e2eguard refuses to run with
	// an Anthropic model installed.
	combinedSelection = "bedrock,openrouter"
	// combinedReady is the line hack/profile.sh bedrock,openrouter ends with.
	combinedReady = "profile bedrock,openrouter ready; requests to the Claude models are billed to the AWS account " +
		"whose credentials you supplied and requests to the OpenRouter models to the OpenRouter account whose key you stored"
	sonnetModel = "claude-sonnet-5-5"
	haikuModel  = "claude-haiku-5-5"
	// unknownModel is a name no profile serves.
	unknownModel = "claude-opus-4"
)

// claudeBackends is where each Claude name lives under the combination: Opus and Sonnet on Bedrock, signed
// with the Secret bedrock-credentials, and Haiku on the mock, which the bedrock fixture leaves there so that
// the mock stays deployed. None of them may name the OpenRouter Secret.
var claudeBackends = []struct{ model, provider, baseURL, awsSecret string }{
	{opusModel, "Bedrock", mockRoot, bedrockSecret},
	{sonnetModel, "Bedrock", mockRoot, bedrockSecret},
	{haikuModel, "OpenAI", mockBaseURL, ""},
}

// combinedFixture is what the test learns from the tracked overlays and the example deployment.
type combinedFixture struct {
	valuesPath string            // the private values file: the example and both mock-endpoint overlays in one file
	bedrock    bedrockFixture    // the bedrock-only overlay, the private file of the run that leaves the combination
	openrouter openrouterFixture // the example's OpenRouter models, slugs, levels and routing object
}

// loadCombinedFixture reads the example deployment and both mock-endpoint overlays, requires the overlays to
// point at the mock and writes their union to a temp directory outside the repository, as profile.sh insists on.
// Under bedrock,openrouter that one private file is the deployment file, so it carries the example's OpenRouter
// data (hosts, slugs, models, levels, the decision model and sample's move) beside the Bedrock fixture.
func loadCombinedFixture(t testing.TB) combinedFixture {
	t.Helper()
	overlays := filepath.Join(repoRoot(t), "charts", "testdata", "overlay")
	fx := combinedFixture{
		bedrock:    loadBedrockFixture(t),
		openrouter: loadOpenRouterFixture(t),
		valuesPath: mergeOverlays(t, filepath.Join(overlays, "bedrock-mock-endpoint.yaml"), examplePath(t),
			filepath.Join(overlays, "openrouter-mock-endpoint.yaml")),
	}
	merged, _ := readProfileValues(t, fx.valuesPath)
	require.Equal(t, mockRoot, merged.Providers["bedrock"].BaseURL, "the fixture must point Bedrock at the mock, never at AWS")
	require.Equal(t, openrouterBaseURL, merged.Providers["openrouter"].BaseURL,
		"the fixture must point OpenRouter at the mock, never at OpenRouter")
	for _, m := range models {
		require.NotEmpty(t, merged.Providers["bedrock"].ModelIDs[m], "fixture ID for %s", m)
	}
	require.Equal(t, "mock", merged.Models[haikuModel].Provider, "Haiku stays on the mock, so the mock stays deployed")
	require.Equal(t, fx.openrouter.sample, merged.Agents["sample"].Models[0].Use, "the file carries the example's move of sample")
	return fx
}

// mergeOverlays reads each YAML file, merges the maps (a key two files both set to a value is a conflict,
// not a silent override, so the result is the union of the files) and writes the result to a new 0600
// file in a temp directory.
func mergeOverlays(t testing.TB, paths ...string) string {
	t.Helper()
	merged := map[string]any{}
	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // fixed paths in the repository
		require.NoError(t, err)
		var doc map[string]any
		require.NoError(t, yaml.Unmarshal(data, &doc), p)
		mergeMaps(t, p, merged, doc)
	}
	out, err := yaml.Marshal(merged)
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(dst, out, 0o600))
	return dst
}

func mergeMaps(t testing.TB, from string, dst, src map[string]any) {
	t.Helper()
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			if cur, isMap := dst[k].(map[string]any); isMap {
				mergeMaps(t, from, cur, sub)
				continue
			}
		}
		require.NotContains(t, dst, k, "%s sets %q, which an overlay before it also sets", from, k)
		dst[k] = v
	}
}

// combinedEnv is the environment for profile.sh bedrock,openrouter and for the bedrock run that leaves it.
// The host's own AWS variables, OPENROUTER_API_KEY and ANTHROPIC_API_KEY are dropped, so nothing real can
// reach the cluster from this suite. A nil c leaves the AWS variables unset; an empty key leaves
// OPENROUTER_API_KEY unset.
func combinedEnv(t testing.TB, valuesPath string, c *awsCreds, openrouterKey string) []string {
	t.Helper()
	env := slices.DeleteFunc(awsEnv(t, valuesPath, c), func(kv string) bool {
		return strings.HasPrefix(kv, "OPENROUTER_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_API_KEY=")
	})
	if openrouterKey != "" {
		env = append(env, "OPENROUTER_API_KEY="+openrouterKey)
	}
	return env
}

// assertNoValues requires that no credential value of the run appears in a script's output. It counts
// instead of using NotContains, which would print the value it found.
func assertNoValues(t testing.TB, out string, c awsCreds, openrouterKey string) {
	t.Helper()
	for label, v := range map[string]string{
		"the AWS access key ID": c.accessKeyID, "the AWS secret key": c.secretKey,
		"the AWS session token": c.sessionToken, "the OpenRouter key": openrouterKey,
	} {
		assert.Zero(t, strings.Count(out, v), "the output must not hold %s", label)
	}
}

func secretExists(t testing.TB, name string) bool {
	t.Helper()
	return run(t, time.Minute, "kubectl", "-n", nsInference, "get", "secret/"+name, "-o", "name").code == 0
}

// secretKeys lists the data keys of a Secret, never its values.
func secretKeys(t testing.TB, name string) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", nsInference, "get", "secret/"+name,
		"-o", "go-template={{range $k, $v := .data}}{{$k}} {{end}}"))
}

// backendStats is one reading of the mock's three routes: the ordinary chat route, Bedrock's and OpenRouter's.
type backendStats struct {
	chat       mockStats
	bedrock    bedrockStats
	openrouter openrouterStats
}

func readBackends(t testing.TB) backendStats {
	t.Helper()
	chat, br := readBedrock(t)
	_, orStats := readOpenRouter(t)
	return backendStats{chat: chat, bedrock: br, openrouter: orStats}
}

// TestCombinedProfileThroughMock proves, against the in-cluster mock and never AWS or OpenRouter, that
// hack/profile.sh bedrock,openrouter serves both backends in one install: each backend's requests arrive
// at its own mock route with its own credential and no other, a Claude name never reaches the OpenRouter
// route and an OpenRouter name never reaches the Bedrock route, a task on sample completes through Bedrock
// beside the OpenRouter models, and applying bedrock alone afterwards removes the OpenRouter models and
// leaves the Claude names where they were. Steps run in order; each depends on the state the one before left.
func TestCombinedProfileThroughMock(t *testing.T) {
	onlyInCI(t, "on a workstation bedrock,openrouter assumes the invoke role in AWS; CI gives it generated credentials and the mock")
	baseline(t)
	fx := loadCombinedFixture(t)
	creds := newAWSCreds(t)
	// Registered before the restore, so it runs after it: the models that name the Secret are gone by then.
	t.Cleanup(func() {
		if res := run(t, 2*time.Minute, "kubectl", "-n", nsInference, "delete", "--ignore-not-found",
			"secret/"+openrouterSecret); res.code != 0 {
			t.Errorf("deleting the Secret failed (exit %d):\n%s", res.code, res.combined())
		}
	})
	restoreAfterProfile(t, bedrockSecret, true)
	// Registered after the restore, so on a failure the diagnostics run first and show the failed state.
	failDiag(t)

	t.Run("a missing credential refuses the combination", func(t *testing.T) { testCombinedRefusals(t, fx, creds) })
	installCombined(t, fx, creds)
	start := readBackends(t)

	t.Run("models, Secrets and the sample agent are on the right backends", func(t *testing.T) { testCombinedObjects(t, fx) })
	t.Run("no credential crosses backends", func(t *testing.T) { testCombinedRoutes(t, fx, creds) })
	t.Run("a task on sample runs through Bedrock beside the OpenRouter models", func(t *testing.T) { testCombinedTask(t, fx) })
	t.Run("no request reached another mock path", func(t *testing.T) {
		assert.Equal(t, start.openrouter.OtherPaths, readBackends(t).openrouter.OtherPaths,
			"other_paths: nothing may reach the mock under /api/v1/ but the chat path")
	})
	t.Run("applying bedrock alone removes the OpenRouter models", func(t *testing.T) { testCombinedSwitchToBedrock(t, fx, creds) })
}

// testCombinedRefusals runs the combination with one backend's credential missing. Each run must exit 2
// naming what is missing, print no value, and change nothing: no release revision, no model, no Secret.
func testCombinedRefusals(t *testing.T, fx combinedFixture, creds awsCreds) {
	t.Helper()
	tests := []struct {
		name  string
		creds *awsCreds
		key   string
		names string // what the refusal must name
	}{
		{"AWS credentials without OPENROUTER_API_KEY", &creds, "", "OPENROUTER_API_KEY"},
		{"OPENROUTER_API_KEY without the AWS credentials", nil, openrouterMarker, "AWS_ACCESS_KEY_ID"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, revision := releaseStatus(t)
			before := generations(t, nsInference, modelResources("agentgatewaymodel"))
			res := runProfile(t, 2*time.Minute, combinedEnv(t, fx.valuesPath, tc.creds, tc.key), combinedSelection)
			assert.Equal(t, 2, res.code, "profile.sh %s must refuse\n%s", combinedSelection, res.combined())
			assert.Contains(t, res.combined(), tc.names)
			assertNoValues(t, res.combined(), creds, openrouterMarker)
			_, after := releaseStatus(t)
			assert.Equal(t, revision, after, "a refused profile must not add a release revision")
			assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "models must not change")
			for _, s := range []string{bedrockSecret, openrouterSecret} {
				assert.False(t, secretExists(t, s), "a refused run must not create the Secret %s", s)
			}
		})
	}
}

// installCombined runs hack/profile.sh bedrock,openrouter with synthetic AWS credentials and the mock-only
// OpenRouter key, and waits until the gateway serves a Claude model through Bedrock and an OpenRouter model
// through OpenRouter's route, both at the mock. profile.sh waits for the mock only when the mock is the
// Claude backend, so the mock is waited for here.
func installCombined(t *testing.T, fx combinedFixture, creds awsCreds) {
	t.Helper()
	res := runProfile(t, 12*time.Minute, combinedEnv(t, fx.valuesPath, &creds, openrouterMarker), combinedSelection)
	require.Equal(t, 0, res.code, "profile.sh %s failed\nstdout: %s\nstderr: %s", combinedSelection, res.stdout, res.stderr)
	assert.Contains(t, res.combined(), combinedReady)
	assertNoValues(t, res.combined(), creds, openrouterMarker)
	kubectl(t, "-n", nsInference, "rollout", "status", "deployment/mock-llm", "--timeout=300s")
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, fx.openrouter.aliases...)
	eventually(t, 2*time.Minute, 2*time.Second, "gateway signs for the mock on the Messages route ("+routeHint+")", func() (bool, string) {
		status, body := chat(t, opusModel, false)
		return status == http.StatusOK && strings.Contains(body, fx.bedrock.ids[opusModel]), fmt.Sprintf("%d %s", status, body)
	})
	eventually(t, 2*time.Minute, 2*time.Second, "gateway serves "+fx.openrouter.sample+" through the mock's OpenRouter route", func() (bool, string) {
		status, body := chat(t, fx.openrouter.sample, false)
		return status == http.StatusOK && strings.Contains(body, fx.openrouter.slugs[fx.openrouter.sample]), fmt.Sprintf("%d %s", status, body)
	})
}

// assertClaudeBackends requires each Claude name to be on its backend and to name no Secret but its own.
func assertClaudeBackends(t testing.TB) {
	t.Helper()
	for _, c := range claudeBackends {
		res := "agentgatewaymodel/" + c.model
		assert.Equal(t, c.provider, jsonPath(t, nsInference, res, "{.spec.provider}"), "model %s", c.model)
		assert.Equal(t, c.baseURL, jsonPath(t, nsInference, res, "{.spec.baseURL}"), "model %s", c.model)
		assert.Equal(t, c.awsSecret, jsonPath(t, nsInference, res, "{.spec.policies.auth.aws.secretRef.name}"), "model %s: AWS Secret", c.model)
		assert.Empty(t, jsonPath(t, nsInference, res, "{.spec.policies.auth.secretRef.name}"), "model %s must not name an API-key Secret", c.model)
	}
}

// testCombinedObjects checks the objects the install produced: exactly the Claude names, the OpenRouter chat
// models and the decision model, each on its own provider and Secret, both Secrets holding only their own
// keys, and sample on the model the example gives it. The example declares the decision model and bedrock.yaml
// says nothing of it, so the combination keeps it.
func testCombinedObjects(t *testing.T, fx combinedFixture) {
	t.Helper()
	want := append(append(slices.Clone(models), fx.openrouter.aliases...), fx.openrouter.decision)
	assert.ElementsMatch(t, want, kubectlNames(t, nsInference, "agentgatewaymodel"), "AgentgatewayModels in the cluster")
	decision := "agentgatewaymodel/" + fx.openrouter.decision
	assert.Equal(t, "Custom", jsonPath(t, nsInference, decision, "{.spec.provider}"), "decision model")
	assert.Equal(t, openrouterBaseURL, jsonPath(t, nsInference, decision, "{.spec.baseURL}"), "decision model")
	assert.Equal(t, "decisions", jsonPath(t, nsInference, decision, "{.spec.parentRefs[0].sectionName}"), "decision model")
	assert.Equal(t, openrouterSecret, jsonPath(t, nsInference, decision, "{.spec.policies.auth.secretRef.name}"), "decision model")
	noConfig := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+fx.openrouter.decision)
	assert.NotEqual(t, 0, noConfig.code, "the decision model has no ModelConfig")
	assertClaudeBackends(t)
	for _, alias := range fx.openrouter.aliases {
		res := "agentgatewaymodel/" + alias
		assert.Equal(t, "Openrouter", jsonPath(t, nsInference, res, "{.spec.provider}"), "model %s", alias)
		assert.Equal(t, openrouterBaseURL, jsonPath(t, nsInference, res, "{.spec.baseURL}"), "model %s", alias)
		assert.Equal(t, openrouterSecret, jsonPath(t, nsInference, res, "{.spec.policies.auth.secretRef.name}"), "model %s: API-key Secret", alias)
		assert.Empty(t, jsonPath(t, nsInference, res, "{.spec.policies.auth.aws.secretRef.name}"), "model %s must not name the AWS Secret", alias)
		assert.Equal(t, "OpenAI "+alias, jsonPath(t, nsKagent, "modelconfig/"+alias, `{.spec.provider}{" "}{.spec.model}`), "ModelConfig %s", alias)
	}
	assert.ElementsMatch(t, []string{"accessKey", "secretKey", "sessionToken"}, secretKeys(t, bedrockSecret), "keys of %s", bedrockSecret)
	assert.ElementsMatch(t, []string{"Authorization"}, secretKeys(t, openrouterSecret), "keys of %s", openrouterSecret)
	assert.Equal(t, fx.openrouter.sample, sampleModelConfig(t), "the example moves sample, and the Claude backend's file does not move it back")
	assertInstalledEffort(t, opusModel, fx.openrouter.effort(opusModel))
}

// route is the mock route a model's requests must arrive at.
type route string

const (
	viaBedrock    route = "bedrock"
	viaOpenRouter route = "openrouter"
	viaOrdinary   route = "ordinary"
)

type routeCase struct {
	model string
	route route
}

func (fx combinedFixture) routeCases() []routeCase {
	cases := []routeCase{{opusModel, viaBedrock}, {sonnetModel, viaBedrock}, {haikuModel, viaOrdinary}}
	for _, alias := range fx.openrouter.aliases {
		cases = append(cases, routeCase{alias, viaOpenRouter})
	}
	return cases
}

// testCombinedRoutes sends one chat to every Claude name and OpenRouter model and requires each to arrive
// at its own route alone, with its own credential, and the others to see nothing. A Claude name that
// reached the OpenRouter route, or an OpenRouter name that reached Bedrock's or the ordinary one, would
// move a counter the case pins.
func testCombinedRoutes(t *testing.T, fx combinedFixture, creds awsCreds) {
	t.Helper()
	for _, c := range fx.routeCases() {
		t.Run(string(c.route)+"/"+c.model, func(t *testing.T) { fx.runRoute(t, c, creds) })
	}
	t.Run("an unknown model reaches no route", func(t *testing.T) {
		before := readBackends(t)
		status, body := chat(t, unknownModel, false)
		assert.Equal(t, http.StatusNotFound, status, body)
		assert.Contains(t, body, "model_not_found")
		assert.Equal(t, before, readBackends(t), "no route may be reached")
	})
}

// runRoute sends one chat and checks where it arrived. A route that took the request counted it and
// recorded its credential; the other two routes must read the same as before.
func (fx combinedFixture) runRoute(t *testing.T, c routeCase, creds awsCreds) {
	t.Helper()
	before := readBackends(t)
	status, body := chat(t, c.model, false)
	after := readBackends(t)
	require.Equal(t, http.StatusOK, status, body)
	switch c.route {
	case viaBedrock:
		fx.assertBedrockOnly(t, c.model, creds, before, after, body)
	case viaOpenRouter:
		fx.assertOpenRouterOnly(t, c.model, before, after, body)
	case viaOrdinary:
		assertOrdinaryOnly(t, c.model, before, after, body)
	}
}

func (fx combinedFixture) assertBedrockOnly(t testing.TB, model string, creds awsCreds, before, after backendStats, body string) {
	t.Helper()
	upstream := fx.bedrock.ids[model]
	require.Equal(t, before.bedrock.Messages+1, after.bedrock.Messages, "bedrock.messages: %s", routeHint)
	assert.Equal(t, before.bedrock.Models[upstream]+1, after.bedrock.Models[upstream], "bedrock.models must hold the rewritten ID %s", upstream)
	assert.Equal(t, before.bedrock.Rejected, after.bedrock.Rejected, "bedrock.rejected")
	assert.Contains(t, chatContent(t, body, false), fmt.Sprintf(markerFmt, upstream), "the reply names the upstream ID")
	require.NotNil(t, after.bedrock.Last, "the mock recorded the credential scope")
	assert.Equal(t, fx.bedrock.region, after.bedrock.Last.Region)
	assert.Equal(t, bedrockService, after.bedrock.Last.Service)
	assert.Equal(t, sha256Hex(creds.accessKeyID), after.bedrock.Last.AccessKeySHA256, "signed with the run's access key")
	assert.Equal(t, sha256Hex(creds.sessionToken), after.bedrock.Last.SessionTokenSHA256, "signed with the run's session token")
	assert.Equal(t, before.chat, after.chat, "the ordinary route must not be touched")
	assert.Equal(t, before.openrouter, after.openrouter, "the OpenRouter route must not be touched")
}

func (fx combinedFixture) assertOpenRouterOnly(t testing.TB, alias string, before, after backendStats, body string) {
	t.Helper()
	fx.openrouter.assertGoverned(t, alias, before.openrouter, after.openrouter)
	assert.Equal(t, fmt.Sprintf(markerFmt, fx.openrouter.slugs[alias]), chatContent(t, body, false), "the reply names the slug")
	assert.Equal(t, before.bedrock, after.bedrock, "the Bedrock route must not be touched")
	assert.Equal(t, before.chat, after.chat, "chat_completions, via_gateway and models must not move: the ordinary route sees neither OpenRouter name")
}

func assertOrdinaryOnly(t testing.TB, model string, before, after backendStats, body string) {
	t.Helper()
	assert.Equal(t, before.chat.ChatCompletions+1, after.chat.ChatCompletions, "chat_completions")
	assert.Equal(t, before.chat.ViaGateway+1, after.chat.ViaGateway, "via_gateway")
	assert.Equal(t, before.chat.Models[model]+1, after.chat.Models[model], "models[%s]", model)
	assert.Equal(t, fmt.Sprintf(markerFmt, model), chatContent(t, body, false), "the reply names the model")
	assert.Equal(t, before.bedrock, after.bedrock, "the Bedrock route must not be touched")
	assert.Equal(t, before.openrouter, after.openrouter, "the OpenRouter route must not be touched")
}

// testCombinedTask runs the whole path for the sample agent, which the example moves onto an OpenRouter model:
// kagent harness, ModelConfig, gateway, routing object, mock's OpenRouter route, with the Bedrock models
// installed beside it and untouched. (A task through Bedrock has its own proof in TestBedrockProfileThroughMock;
// here the Claude names are proven by their routes in testCombinedRoutes.)
func testCombinedTask(t *testing.T, fx combinedFixture) {
	t.Helper()
	slug := fx.openrouter.slugs[fx.openrouter.sample]
	before := readBackends(t)
	res := runTask(t, "sample", "say hello through openrouter beside bedrock")
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, slug))
	after := readBackends(t)
	require.GreaterOrEqual(t, after.openrouter.Arrivals, before.openrouter.Arrivals+1, "the turn must reach the OpenRouter route")
	assert.Equal(t, after.openrouter.Arrivals-before.openrouter.Arrivals, after.openrouter.Models[slug]-before.openrouter.Models[slug],
		"every request of the turn must carry the slug %s", slug)
	assert.Equal(t, before.bedrock, after.bedrock, "a task on an OpenRouter model must not touch Bedrock's route")
	assert.Equal(t, before.chat.ChatCompletions, after.chat.ChatCompletions, "chat_completions must not move")
	assert.NotContains(t, readLimits(t), slug,
		"an OpenRouter model has no default limit, so the turn's last request must carry no max_tokens")
}

// testCombinedSwitchToBedrock applies bedrock alone after the combination, with no OpenRouter key and the
// bedrock-only fixture as the private file (the combined file names providers.openrouter without its type,
// which a run that does not select openrouter must not be given). The OpenRouter models and the decision
// model, and nothing else, must leave the cluster and the release, and Opus's level with them; the Claude names
// stay on Bedrock, sample is back on Opus (nothing in the bedrock run's files moves it) and the OpenRouter Secret
// stays, since a switch removes models and never Secrets.
func testCombinedSwitchToBedrock(t *testing.T, fx combinedFixture, creds awsCreds) {
	t.Helper()
	res := runProfile(t, 8*time.Minute, combinedEnv(t, fx.bedrock.valuesPath, &creds, ""), "bedrock")
	require.Equal(t, 0, res.code, "profile.sh bedrock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), profileReady)
	removed := append(slices.Clone(fx.openrouter.aliases), fx.openrouter.decision)
	assertRemoved(t, res.combined(), "models", removed...)
	// No agent left: the chart's own sample is rendered again.
	assertNoneRemoved(t, res.combined(), "agents")
	vals := userValues(t)
	for _, name := range removed {
		assert.NotContains(t, vals, name, "the release's values must not declare %s", name)
	}
	assert.NotContains(t, vals, "openrouter", "the bedrock run's files declare no OpenRouter provider")

	assert.ElementsMatch(t, models, kubectlNames(t, nsInference, "agentgatewaymodel"), "AgentgatewayModels in the cluster")
	released := parseManifest(t, helm(t, "get", "manifest", release, "-n", nsInference))
	assert.ElementsMatch(t, models, namesOfKind(released, "AgentgatewayModel"), "AgentgatewayModels in the release")
	assert.ElementsMatch(t, releaseModelConfigs(t, models), namesOfKind(released, "ModelConfig"), "ModelConfigs in the release")
	for _, alias := range fx.openrouter.aliases {
		gone := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "modelconfig.api.kagent.dev/"+alias)
		assert.NotEqual(t, 0, gone.code, "ModelConfig %s must be removed", alias)
		assert.Contains(t, gone.stderr, "NotFound", "ModelConfig %s", alias)
	}
	assertClaudeBackends(t)
	assert.Equal(t, opusModel, sampleModelConfig(t), "sample must be back on its own model")
	for _, m := range models {
		assertInstalledEffort(t, m, "") // the bedrock run's files set no level; the example's left with it
	}
	for _, s := range []string{bedrockSecret, openrouterSecret} {
		assert.True(t, secretExists(t, s), "a switch removes models, never the Secret %s", s)
	}

	waitModelsAccepted(t)
	require.NoError(t, requireNoLiveModels())
	assertRemovedModelsUnrouted(t, fx)
	fx.runRoute(t, routeCase{opusModel, viaBedrock}, creds)
}

// assertRemovedModelsUnrouted waits until the gateway has dropped every OpenRouter model, since the data
// plane picks up the change slightly after the resources are gone, then requires one more request to each
// to be refused as an unknown model with no route reached.
func assertRemovedModelsUnrouted(t *testing.T, fx combinedFixture) {
	t.Helper()
	for _, alias := range fx.openrouter.aliases {
		eventually(t, 2*time.Minute, 2*time.Second, "removed model "+alias+" is no longer routed", func() (bool, string) {
			status, body := chat(t, alias, false)
			return status == http.StatusNotFound && strings.Contains(body, "model_not_found"), fmt.Sprintf("%d %s", status, body)
		})
	}
	before := readBackends(t)
	for _, alias := range fx.openrouter.aliases {
		status, body := chat(t, alias, false)
		assert.Equal(t, http.StatusNotFound, status, "model %s: %s", alias, body)
		assert.Contains(t, body, "model_not_found", "model %s", alias)
	}
	assert.Equal(t, before, readBackends(t), "a removed model must reach no route")
}

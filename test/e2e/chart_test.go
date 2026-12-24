//go:build e2e

package e2e

import (
	"bytes"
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

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
	"github.com/HMetcalfeW/drydock/internal/outputschema"
)

const (
	release = "drydock"
	// testImage is the digest-pinned subscription image the admission test renders with. Nothing
	// pulls it: the apply is a server-side dry run.
	testImage = "registry.test:5000/drydock/claude-subscription@sha256:" +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// admitted is what kubectl appends to an object a server-side dry run accepted.
	admitted = "serverside-applied (server dry run)"
)

// chartObject is the part of a rendered document that names it.
type chartObject struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

// identity is "kind/namespace/name", the key the object sets are compared by.
func (o chartObject) identity() string {
	return fmt.Sprintf("%s/%s/%s", o.Kind, o.Metadata.Namespace, o.Metadata.Name)
}

// resource is how kubectl prints the object: "kind.group/name", with no group for the core API.
func (o chartObject) resource() string {
	group := ""
	if g, _, ok := strings.Cut(o.APIVersion, "/"); ok {
		group = "." + g
	}
	return strings.ToLower(o.Kind) + group + "/" + o.Metadata.Name
}

func parseManifest(t testing.TB, manifest string) []chartObject {
	t.Helper()
	var out []chartObject
	for _, doc := range strings.Split(manifest, "\n---") {
		var obj chartObject
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj), doc)
		if obj.Kind != "" {
			out = append(out, obj)
		}
	}
	return out
}

func identities(objs []chartObject) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.identity())
	}
	slices.Sort(out)
	return out
}

func chartPath(t testing.TB) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "charts", "drydock")
}

func overlayPath(t testing.TB, profile string) string {
	t.Helper()
	return filepath.Join(chartPath(t), "profiles", profile+".yaml")
}

func personaPath(t testing.TB, name string) string {
	t.Helper()
	return filepath.Join(chartPath(t), "personas", name+".yaml")
}

// orchestrationFixtureFlags keeps the orchestration gateway through mock release resets: the private
// CI gateway and personas when DRYDOCK_E2E_ORCHESTRATION_VALUES names their values, else the local
// gateway make up installed, with the values the release had when the suite first looked. The CI
// personas are the ones hack/orchestration-kind.sh installs; security-review is not among them, because
// that script does not install it (the OpenRouter run installs it by hand, rebound to an OpenRouter model).
func orchestrationFixtureFlags(t testing.TB) []string {
	t.Helper()
	if overlay := os.Getenv(ciFixtureEnv); overlay != "" {
		flags := []string{"-f", overlay}
		for _, name := range ciPersonas {
			flags = append(flags, "-f", personaPath(t, name))
		}
		return flags
	}
	vals, err := localOrchestrationValues()
	require.NoError(t, err)
	if vals == nil {
		return nil
	}
	file := filepath.Join(t.TempDir(), "orchestration.json")
	require.NoError(t, os.WriteFile(file, vals, 0o600))
	return []string{"-f", file}
}

func resetMockValues(t testing.TB) []string {
	t.Helper()
	args := []string{"upgrade", release, chartPath(t), "--reset-values", "-f", overlayPath(t, "mock")}
	args = append(args, orchestrationFixtureFlags(t)...)
	return append(args, installFlags()...)
}

// installFlags are the flags hack/profile.sh passes to helm upgrade, minus --install and the values
// flags.
func installFlags() []string {
	return []string{"--namespace", nsInference, "--server-side=true", "--force-conflicts"}
}

func releaseStatus(t testing.TB) (status string, revision int) {
	t.Helper()
	var st struct {
		Version int `json:"version"`
		Info    struct {
			Status string `json:"status"`
		} `json:"info"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "status", release, "-n", nsInference, "-o", "json")), &st))
	return st.Info.Status, st.Version
}

// TestChartAdmits renders the chart for each case and has the API server admit every object in a
// server-side dry run. This is the CRD-schema check kubeconform cannot do (it skips those kinds). The
// security personas get a case under each profile CI cannot install them under (anthropic) and two with
// both together (openrouter with the example deployment, pointed at the mock as the OpenRouter test installs
// it): one with security-review on its own binding and one rebound to an OpenRouter model of the example.
func TestChartAdmits(t *testing.T) {
	failDiag(t)
	securityVerify := []string{"-f", personaPath(t, "security-verify")}
	overlays := filepath.Join(repoRoot(t), "charts", "testdata", "overlay")
	// The OpenRouter run's files: the wiring, the example deployment, then the overlay that points the provider at
	// the mock (last, so it wins).
	openrouterFiles := []string{
		"-f", overlayPath(t, "openrouter"),
		"-f", examplePath(t),
		"-f", filepath.Join(overlays, "openrouter-mock-endpoint.yaml"),
	}
	rebound := rebindFile(t, securityReviewAgent, loadExampleDeployment(t).rebindTarget(t))
	tests := []struct {
		name string
		args []string
	}{
		{"mock", nil},
		// The mock profile adds the decision model: a Custom AgentgatewayModel on the decisions listener.
		{"mock profile", []string{"-f", overlayPath(t, "mock")}},
		// Orchestration with a decision model adds the filter's decisions settings and the 8081 ingress rule.
		{"mock profile with orchestration", []string{"-f", overlayPath(t, "mock"), "-f",
			filepath.Join(repoRoot(t), "charts", "testdata", "overlay", "orchestration.yaml")}},
		{"anthropic", []string{"-f", overlayPath(t, "anthropic")}},
		{"mock with subscription", []string{"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + testImage}},
		{"mock with security-verify", securityVerify},
		{"anthropic with security-verify", append([]string{"-f", overlayPath(t, "anthropic")}, securityVerify...)},
		{"openrouter with both security personas", append(slices.Clone(openrouterFiles),
			"-f", personaPath(t, "security-review"),
			"-f", personaPath(t, "security-verify"))},
		{"openrouter with security-review rebound to an OpenRouter model", append(slices.Clone(openrouterFiles),
			"-f", personaPath(t, "security-review"), "-f", rebound,
			"-f", personaPath(t, "security-verify"))},
		// Level max adds a gateway model that sets the reasoning object, and a ModelConfig that names it.
		{"openrouter with both audit personas", append(slices.Clone(openrouterFiles),
			"-f", personaPath(t, "security-audit"),
			"-f", personaPath(t, "security-audit-max"))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := generations(t, nsInference, modelResources("agentgatewaymodel"))
			args := append([]string{"template", release, chartPath(t), "--namespace", nsInference}, tc.args...)
			manifest := helm(t, args...)
			want := parseManifest(t, manifest)
			require.NotEmpty(t, want)

			res := runIn(t, 2*time.Minute, cmdEnv(t), manifest,
				"kubectl", "apply", "--server-side", "--force-conflicts", "--dry-run=server", "-f", "-")
			require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			for _, o := range want {
				assert.Contains(t, res.stdout, o.resource()+" "+admitted, "object %s", o.identity())
			}
			assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "a dry run must change nothing")
		})
	}

	t.Run("mock with outputSchemaJSON", func(t *testing.T) {
		const (
			admitAgent = "e2e-schema-admit"
			schemaJSON = `{
				"$defs": {
					"entry": {
						"additionalProperties": false,
						"properties": {
							"code": {"enum": [0, 1, 2, 100, 1000000], "type": "integer"},
							"note": {"type": "string"},
							"score": {"const": 1.5, "type": "number"}
						},
						"required": ["code", "note", "score"],
						"type": "object"
					}
				},
				"additionalProperties": false,
				"properties": {
					"entries": {
						"items": {"$ref": "#/$defs/entry"},
						"type": "array"
					},
					"meta": {
						"additionalProperties": false,
						"properties": {
							"ok": {"type": "boolean"},
							"summary": {"type": "string"}
						},
						"required": ["ok", "summary"],
						"type": "object"
					}
				},
				"required": ["entries", "meta"],
				"type": "object"
			}`
		)
		_, err := outputschema.Compile([]byte(schemaJSON))
		require.NoError(t, err)

		schemaBytes, err := os.ReadFile(filepath.Join(chartPath(t), "values.schema.json"))
		require.NoError(t, err)
		valuesSchema, err := outputschema.CompileValuesSchema(schemaBytes)
		require.NoError(t, err)

		baseValuesBytes, err := os.ReadFile(filepath.Join(chartPath(t), "values.yaml"))
		require.NoError(t, err)
		var merged map[string]any
		require.NoError(t, yaml.Unmarshal(baseValuesBytes, &merged))
		agentVal := map[string]any{
			"description":        "Server-side admission check for outputSchema.",
			"harness":            "kagent",
			"models":             []any{map[string]any{"use": "claude-haiku-5-5"}},
			"outputSchemaJSON":   schemaJSON,
			"outputSchemaStrict": true,
			"prompt":             map[string]any{"text": "Return structured output."},
		}
		agentsMap, ok := merged["agents"].(map[string]any)
		require.True(t, ok)
		agentsMap[admitAgent] = agentVal
		mergedJSON, err := json.Marshal(merged)
		require.NoError(t, err)
		require.NoError(t, outputschema.ValidateJSON(valuesSchema, mergedJSON))

		overlayBytes, err := yaml.Marshal(map[string]any{
			"agents": map[string]any{admitAgent: agentVal},
		})
		require.NoError(t, err)
		overlayFile := filepath.Join(t.TempDir(), "output-schema-overlay.yaml")
		require.NoError(t, os.WriteFile(overlayFile, overlayBytes, 0o600))

		before := generations(t, nsInference, modelResources("agentgatewaymodel"))
		manifest := helm(t, "template", release, chartPath(t), "--namespace", nsInference, "-f", overlayFile)

		res := runIn(t, 2*time.Minute, cmdEnv(t), manifest,
			"kubectl", "apply", "--server-side", "--force-conflicts", "--dry-run=server", "-o", "json", "-f", "-")
		require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)

		var envelope struct {
			Kind  string            `json:"kind"`
			Items []json.RawMessage `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.stdout), &envelope))
		items := envelope.Items
		if envelope.Kind != "List" {
			items = []json.RawMessage{json.RawMessage(res.stdout)}
		}

		type admittedObject struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				OutputSchema       json.RawMessage `json:"outputSchema"`
				OutputSchemaStrict *bool           `json:"outputSchemaStrict"`
				Template           struct {
					Ref struct {
						Name string `json:"name"`
					} `json:"ref"`
				} `json:"template"`
			} `json:"spec"`
		}
		find := func(kind string) *admittedObject {
			for _, rawItem := range items {
				var candidate admittedObject
				require.NoError(t, json.Unmarshal(rawItem, &candidate))
				if candidate.Kind == kind && candidate.Metadata.Name == admitAgent {
					return &candidate
				}
			}
			return nil
		}
		agent := find("Agent")
		require.NotNil(t, agent, "dry-run response must include Agent/%s", admitAgent)
		assert.Equal(t, admitAgent, agent.Spec.Template.Ref.Name, "the Agent must reference its AgentTemplate")
		found := find("AgentTemplate")
		require.NotNil(t, found, "dry-run response must include AgentTemplate/%s", admitAgent)
		require.NotNil(t, found.Spec.OutputSchemaStrict)
		assert.True(t, *found.Spec.OutputSchemaStrict)
		require.NotEmpty(t, found.Spec.OutputSchema)

		eq, err := outputschema.EqualJSON([]byte(schemaJSON), found.Spec.OutputSchema)
		require.NoError(t, err)
		assert.True(t, eq, "server-admitted outputSchema must match input JSON verbatim")

		assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "a dry run must change nothing")
	})

	t.Run("a rejected object is reported", func(t *testing.T) {
		bad := "apiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayModel\nmetadata:\n  name: e2e-bad\n  namespace: " +
			nsInference + "\nspec:\n  baseURL: http://example.test\n"
		res := runIn(t, time.Minute, cmdEnv(t), bad,
			"kubectl", "apply", "--server-side", "--dry-run=server", "-f", "-")
		assert.NotEqual(t, 0, res.code, "a baseURL without a provider breaks the CRD's own rule and must be refused")
	})
}

// TestReleaseOwnsResources checks that Helm owns the mock release's objects and that the schema
// refuses to switch a NetworkPolicy off.
func TestReleaseOwnsResources(t *testing.T) {
	failDiag(t)
	status, revision := releaseStatus(t)
	assert.Equal(t, "deployed", status)

	manifest := helm(t, "get", "manifest", release, "-n", nsInference)
	got := parseManifest(t, manifest)
	assert.Equal(t, identities(expectedMockResources(t)), identities(got), "the release holds the expected mock resources")

	t.Run("each object carries Helm's ownership metadata", func(t *testing.T) {
		res := runIn(t, 2*time.Minute, cmdEnv(t), manifest, "kubectl", "get", "-f", "-", "-o", "json")
		require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
		var list struct {
			Items []chartObject `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.stdout), &list))
		assert.Len(t, list.Items, len(got))
		for _, o := range list.Items {
			assert.Equal(t, release, o.Metadata.Annotations["meta.helm.sh/release-name"], "object %s", o.identity())
		}
	})

	t.Run("security stays on and a refused upgrade changes nothing", func(t *testing.T) {
		args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
			"--set", "networkPolicies.enabled=false"}, installFlags()...)
		res := run(t, 5*time.Minute, "helm", args...)
		assert.NotEqual(t, 0, res.code, "the schema must reject networkPolicies.enabled")
		assert.Contains(t, res.combined(), "networkPolicies")
		_, after := releaseStatus(t)
		assert.Equal(t, revision, after, "a failed upgrade must not add a revision")
	})
}

func expectedMockResources(t testing.TB) []chartObject {
	t.Helper()
	if fixture := orchestrationFixtureFlags(t); len(fixture) != 0 {
		args := []string{"template", release, chartPath(t), "--namespace", nsInference, "-f", overlayPath(t, "mock")}
		return parseManifest(t, helm(t, append(args, fixture...)...))
	}
	golden, err := os.ReadFile(filepath.Join(repoRoot(t), "charts", "testdata", "golden", "mock.yaml"))
	require.NoError(t, err)
	return parseManifest(t, string(golden))
}

// TestProfileAppliesOnlyWhatIsDeclared checks that hack/profile.sh applies the values of its own files and
// not the values the release already held: what a hand-run helm upgrade added (a provider, an inference
// setting, an agent) is gone after the next profile run, while the orchestration gateway the sibling script
// installed stays and the profile's models keep their providers. Orchestration and subscription are the two
// keys the script carries (see TestProfileKeepsSubscription).
func TestProfileAppliesOnlyWhatIsDeclared(t *testing.T) {
	failDiag(t)
	baseline(t)
	t.Cleanup(func() { helm(t, resetMockValues(t)...) })

	const handAgent = "e2e-hand-added"
	// Each case is one change made by hand on top of the release's values. The check says how it must look
	// after the profile run: gone from the release's own values.
	tests := []struct {
		name  string
		set   []string
		check func(t *testing.T)
	}{
		{"an extra provider", []string{"--set", "providers.e2e-unused.type=mock"}, func(t *testing.T) {
			t.Helper()
			assert.NotContains(t, userValues(t), "e2e-unused", "a provider no file declares must go")
		}},
		{"an inference setting", []string{"--set", "inference.timeouts.request=10m"}, func(t *testing.T) {
			t.Helper()
			assert.NotContains(t, releaseValueKeys(t), "inference", "a setting no file declares must go")
		}},
		{"an agent", []string{
			"--set", "agents." + handAgent + ".harness=kagent",
			"--set", "agents." + handAgent + ".models[0].use=" + haikuModel,
			"--set-string", "agents." + handAgent + ".prompt.text=Say hello."}, func(t *testing.T) {
			t.Helper()
			requireAgentGone(t, handAgent)
			assert.NotContains(t, agentsInManifest(t), handAgent, "the release manifest must not hold the agent")
		}},
	}

	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", overlayPath(t, "mock")}, installFlags()...)
	for _, tc := range tests {
		args = append(args, tc.set...)
	}
	helm(t, args...)
	require.True(t, agentExists(t, handAgent), "the setup upgrade installed the agent")
	require.Contains(t, userValues(t), "e2e-unused", "the setup upgrade stored the extra provider")
	require.Contains(t, releaseValueKeys(t), "inference", "the setup upgrade stored the inference setting")
	orchestration := releaseValueKeys(t)["orchestration"]
	if ciFixtureActive() {
		require.NotEmpty(t, orchestration, "the CI fixture installed the orchestration gateway")
	}

	res := runProfile(t, 6*time.Minute, mockEnv(t), "mock")
	require.Equal(t, 0, res.code, res.combined())
	assertRemoved(t, res.combined(), "agents", handAgent)
	assertNoneRemoved(t, res.combined(), "models")

	for _, tc := range tests {
		t.Run(tc.name, tc.check)
	}
	t.Run("orchestration stays", func(t *testing.T) {
		assert.JSONEq(t, string(orchestration), string(releaseValueKeys(t)["orchestration"]), "the carry keeps the orchestration values")
	})
	t.Run("the three models stay on the mock", func(t *testing.T) {
		// mock.yaml leaves the Claude names to the chart's defaults, so only the computed values name their provider.
		providers := computedProviders(t)
		for _, m := range models {
			assert.Equal(t, "mock", providers[m], "model %s", m)
		}
	})
	t.Run("the CI fixture's personas stay", func(t *testing.T) {
		if !ciFixtureActive() {
			t.Skip("the personas are installed by hack/orchestration-kind.sh, which only CI runs")
		}
		for _, name := range ciPersonas {
			assert.True(t, agentExists(t, name), "persona %s is in the files of the run", name)
		}
	})
	assertKagentUnchanged(t)
}

// agentCard asks the gateway for agent's A2A card as kagent/drydock-orchestrator.
func agentCard(t *testing.T, agent string) gatewayReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client := gatewayMCPClient(t, orchestratorHeaders(t))
	return gatewayRequest(ctx, t, client, http.MethodGet, "/agents/kagent/"+agent+gatewayCardSuffix,
		map[string]string{"A2A-Version": "1.0"}, "")
}

// TestProfileDeploymentFileDeclaresAnAgent checks that a deployment file under the mock profile adds an
// agent and that the next run without the file removes it: an agent is in the files of the run or it is not
// installed. An agent renders as an AgentTemplate (model, prompt) and a thin Agent that references it.
// A declared agent is callable through the gateway without a list of names, and only while it is declared.
func TestProfileDeploymentFileDeclaresAnAgent(t *testing.T) {
	failDiag(t)
	baseline(t)
	const (
		name  = "e2e-declared"
		model = haikuModel
	)
	t.Cleanup(func() {
		if res := runProfile(t, 6*time.Minute, mockEnv(t), "mock"); res.code != 0 {
			t.Errorf("returning to the plain mock profile failed (exit %d):\n%s", res.code, res.combined())
		}
	})

	doc, err := yaml.Marshal(map[string]any{"agents": map[string]any{name: map[string]any{
		"description": "Declared by a deployment file.",
		"harness":     "kagent",
		"models":      []any{map[string]any{"use": model}},
		"prompt":      map[string]any{"text": "Say hello."},
	}}})
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "deployment.yaml")
	require.NoError(t, os.WriteFile(file, doc, 0o600))

	const notRouted = "the gateway answered HTTP 404"

	t.Run("a file under mock adds the agent", func(t *testing.T) {
		res := runProfile(t, 6*time.Minute, append(mockEnv(t), valuesEnv+"="+file), "mock")
		require.Equal(t, 0, res.code, res.combined())
		assertNoneRemoved(t, res.combined(), "agents")
		assert.Equal(t, "kagent-default "+model, agentHarnessAndModel(t, name), "the thin Agent references the template, which names the model")
		assert.Equal(t, name, jsonPath(t, nsKagent, "agenttemplate.api.kagent.dev/"+name, "{.metadata.name}"), "the AgentTemplate")
		assert.Equal(t, "Say hello.", jsonPath(t, nsKagent, "agenttemplate.api.kagent.dev/"+name, "{.spec.systemPrompt}"))
		assert.Contains(t, agentsInManifest(t), name, "the release manifest holds the agent")
		has, err := releaseValuesHaveAgent(t, name)
		require.NoError(t, err)
		assert.True(t, has, "the release values name the agent")

		kubectl(t, "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m", "agent/"+name)
		waitFilterRollout(t)
		var task cmdResult
		// The gateway may take a moment to program the route. A 404 starts no run, so only that is tried again.
		eventually(t, 2*time.Minute, 5*time.Second, "the gateway routes the declared agent", func() (bool, string) {
			task = runTask(t, name, "say hello")
			return !strings.Contains(task.stderr, notRouted), task.combined()
		})
		require.Equal(t, 0, task.code, task.combined())
		assert.Contains(t, task.stdout, fmt.Sprintf(markerFmt, model), "the mock's reply")

		card := agentCard(t, name)
		require.Equal(t, http.StatusOK, card.status, "the control for the removal: the card is served: %s", card.body)
		require.Equal(t, []string{"agentgateway"}, card.edge)
	})
	// An edit of the prompt moves no generation of the Agent, so the Ready from before it stays until kagent has
	// compiled the change. The script's own wait has to see the new revision: runProfile waits for sample only,
	// which this edit leaves alone, and nothing here waits before the state is read.
	t.Run("a run with an edited prompt ends on the new revision", func(t *testing.T) {
		const prompt = "Say hello again."
		edited := filepath.Join(t.TempDir(), "deployment.yaml")
		require.NoError(t, os.WriteFile(edited, bytes.Replace(doc, []byte("Say hello."), []byte(prompt), 1), 0o600))
		before, err := agentState(t, name)
		require.NoError(t, err)
		require.True(t, before.Exists, "the agent of the run before")

		res := runProfile(t, 6*time.Minute, append(mockEnv(t), valuesEnv+"="+edited), "mock")
		require.Equal(t, 0, res.code, res.combined())
		now, err := agentState(t, name)
		require.NoError(t, err)
		assert.Empty(t, e2eguard.AgentNotReady(before, now), "Ready on what this run installed when the script returns")
		assert.Equal(t, prompt, jsonPath(t, nsKagent, "agenttemplate.api.kagent.dev/"+name, "{.spec.systemPrompt}"), "the edit was applied")
	})
	t.Run("a run without the file removes it", func(t *testing.T) {
		res := runProfile(t, 6*time.Minute, mockEnv(t), "mock")
		require.Equal(t, 0, res.code, res.combined())
		assertRemoved(t, res.combined(), "agents", name)
		requireAgentGone(t, name)
		assert.NotContains(t, agentsInManifest(t), name, "the release manifest must not hold the agent")
		has, err := releaseValuesHaveAgent(t, name)
		require.NoError(t, err)
		assert.False(t, has, "the release values must not name the agent")

		waitFilterRollout(t)
		// The filter also answers 404 for an agent it does not know: only a reply without the edge marker shows
		// that the route no longer has the agent's path.
		var card gatewayReply
		eventually(t, 2*time.Minute, 5*time.Second, "the gateway stops routing the removed agent", func() (bool, string) {
			card = agentCard(t, name)
			return card.status == http.StatusNotFound && len(card.edge) == 0, fmt.Sprintf("status %d, edge %v", card.status, card.edge)
		})
		requireNotRouted(t, "the removed agent's card", card)

		task := runTask(t, name, "say hello")
		assert.NotEqual(t, 0, task.code, "the same call is refused")
		assert.Contains(t, task.stderr, notRouted)
		assert.NotContains(t, task.stdout, fmt.Sprintf(markerFmt, model))
	})
	assertKagentUnchanged(t)
}

// TestProfileRefusesBeforeChanging checks that hack/profile.sh refuses a deployment file it cannot apply
// before it touches the namespace, a Secret or the release: no new revision, no model changed.
func TestProfileRefusesBeforeChanging(t *testing.T) {
	failDiag(t)
	baseline(t)
	overlays := filepath.Join(repoRoot(t), "charts", "testdata", "overlay")
	// The openrouter profile's wiring, the example deployment and the mock-endpoint overlay as one deployment
	// file: under mock it serves models through a provider type the selection does not name. They are tracked
	// files of this repository, merged into a copy in a temp directory.
	openrouterUnderMock := mergeOverlays(t, overlayPath(t, "openrouter"), examplePath(t),
		filepath.Join(overlays, "openrouter-mock-endpoint.yaml"))
	schemaRefused := filepath.Join(t.TempDir(), "refused.yaml")
	require.NoError(t, os.WriteFile(schemaRefused, []byte("networkPolicies:\n  enabled: false\n"), 0o600))

	tests := []struct {
		name string
		file string
		code int
		says string
	}{
		{"a provider type the selection does not name", openrouterUnderMock, 2,
			"serve models through provider type openrouter, which the selection mock does not name"},
		{"values the chart's schema refuses", schemaRefused, 1, "the values of this run were refused; nothing was changed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, revision := releaseStatus(t)
			before := generations(t, nsInference, modelResources("agentgatewaymodel"))
			res := runProfile(t, 2*time.Minute, append(mockEnv(t), valuesEnv+"="+tc.file), "mock")
			assert.Equal(t, tc.code, res.code, res.combined())
			assert.Contains(t, res.combined(), tc.says)
			assert.Contains(t, res.combined(), "nothing was changed")
			_, after := releaseStatus(t)
			assert.Equal(t, revision, after, "a refused run must not add a release revision")
			assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "models must not change")
			assertKagentUnchanged(t)
		})
	}
}

// agentExists reports whether the Agent and its AgentTemplate are both in the cluster.
func agentExists(t testing.TB, name string) bool {
	t.Helper()
	for _, resource := range []string{"agent.api.kagent.dev/", "agenttemplate.api.kagent.dev/"} {
		if run(t, time.Minute, "kubectl", "-n", nsKagent, "get", resource+name).code != 0 {
			return false
		}
	}
	return true
}

// requireAgentGone waits until the Agent and its AgentTemplate are deleted from the cluster, each by a
// NotFound (a get that fails for another reason is not a removal).
func requireAgentGone(t testing.TB, name string) {
	t.Helper()
	for _, resource := range []string{"agent.api.kagent.dev/", "agenttemplate.api.kagent.dev/"} {
		eventually(t, 2*time.Minute, 2*time.Second, resource+name+" is deleted", func() (bool, string) {
			got := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", resource+name)
			return got.code != 0 && strings.Contains(got.stderr, "NotFound"), got.combined()
		})
	}
}

// releaseValueKeys returns the release's own values by top-level key.
func releaseValueKeys(t testing.TB) map[string]json.RawMessage {
	t.Helper()
	var vals map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "-o", "json")), &vals))
	return vals
}

// TestProfileKeepsSubscription is the other half of that check: subscription mode, enabled by one upgrade
// (what hack/subscription-image.sh does), survives hack/profile.sh, which carries the subscription key from
// the release into the new values. The fixed test digest names an image nothing pulls; the objects only
// have to exist.
func TestProfileKeepsSubscription(t *testing.T) {
	failDiag(t)
	baseline(t)
	resetValues := func() {
		helm(t, resetMockValues(t)...)
	}
	t.Cleanup(resetValues)

	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
		"--set", "subscription.enabled=true", "--set-string", "subscription.image=" + testImage}, installFlags()...)
	helm(t, args...)
	enabled, image := subscriptionValues(t)
	require.True(t, enabled, "the setup upgrade enabled subscription mode")
	require.Equal(t, testImage, image)

	res := runProfile(t, 6*time.Minute, mockEnv(t), "mock")
	require.Equal(t, 0, res.code, res.combined())

	enabled, image = subscriptionValues(t)
	assert.True(t, enabled, "profile.sh must not switch subscription mode off")
	assert.Equal(t, testImage, image, "profile.sh must keep the image")
	assert.Equal(t, testImage, jsonPath(t, nsKagent, "harness.api.kagent.dev/claude-subscription", "{.spec.workload.image}"))
	assertKagentUnchanged(t)

	resetValues()
	enabled, image = subscriptionValues(t)
	assert.False(t, enabled, "a reset turns subscription mode off")
	assert.Empty(t, image)
	assert.Empty(t, jsonPath(t, nsKagent, "harness.api.kagent.dev/claude-subscription", "{.metadata.name}"), "the Harness is pruned")
}

func subscriptionValues(t testing.TB) (enabled bool, image string) {
	t.Helper()
	var vals struct {
		Subscription struct {
			Enabled bool   `json:"enabled"`
			Image   string `json:"image"`
		} `json:"subscription"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "-o", "json")), &vals))
	return vals.Subscription.Enabled, vals.Subscription.Image
}

// computedProviders returns the provider of every model in the release's computed values: the chart's defaults
// with the user-supplied values over them.
func computedProviders(t testing.TB) map[string]string {
	t.Helper()
	var vals struct {
		Models map[string]struct {
			Provider string `json:"provider"`
		} `json:"models"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "--all", "-o", "json")), &vals))
	out := map[string]string{}
	for name, m := range vals.Models {
		out[name] = m.Provider
	}
	return out
}

// userValues returns the release's user-supplied values, without the chart's defaults, flattened to provider and model names:
// "name" -> provider for models, "name" -> "" for providers.
func userValues(t testing.TB) map[string]string {
	t.Helper()
	var vals struct {
		Providers map[string]any `json:"providers"`
		Models    map[string]struct {
			Provider string `json:"provider"`
		} `json:"models"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "-o", "json")), &vals))
	out := map[string]string{}
	for name := range vals.Providers {
		out[name] = ""
	}
	for name, m := range vals.Models {
		out[name] = m.Provider
	}
	return out
}

// TestProfileEnv checks the one helper every profile run goes through, with no cluster call: while the CI
// fixture is active the run's DRYDOCK_VALUES leads with one merged copy of the fixture's personas, outside
// every work tree and a path the script accepts, followed by the run's own list; with the fixture inactive
// the run's own list passes through unchanged.
func TestProfileEnv(t *testing.T) {
	const own = "/own/values.yaml"
	tests := []struct {
		name    string
		fixture bool
		env     []string
		own     string // what the list must end with, after the personas file when the fixture is active
	}{
		{"fixture and an own file", true, []string{"A=1", valuesEnv + "=" + own, "B=2"}, own},
		{"fixture and no own file", true, []string{"A=1"}, ""},
		{"no fixture and an own file", false, []string{valuesEnv + "=" + own}, own},
		{"no fixture and no own file", false, []string{"A=1"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fixture {
				t.Setenv(ciFixtureEnv, "/ci/orchestration.yaml")
			} else {
				t.Setenv(ciFixtureEnv, "")
			}
			got := profileEnv(t, tc.env)

			var lists []string
			for _, kv := range got {
				if v, ok := strings.CutPrefix(kv, valuesEnv+"="); ok {
					lists = append(lists, v)
				}
			}
			assert.Subset(t, got, slices.DeleteFunc(slices.Clone(tc.env), func(kv string) bool { return strings.HasPrefix(kv, valuesEnv+"=") }),
				"the other variables pass through")
			switch {
			case !tc.fixture && tc.own == "":
				assert.Empty(t, lists, "nothing to declare leaves the variable unset")
			case !tc.fixture:
				assert.Equal(t, []string{tc.own}, lists, "the run's own list passes through")
			default:
				require.Len(t, lists, 1, "exactly one DRYDOCK_VALUES")
				files := strings.Split(lists[0], ":")
				if tc.own == "" {
					require.Len(t, files, 1)
				} else {
					require.Len(t, files, 2)
					assert.Equal(t, tc.own, files[1], "the run's own file comes last, so it wins a conflict")
				}
				assertPersonaFile(t, files[0])
			}
		})
	}
}

// assertPersonaFile requires that file is the merged personas of the CI fixture and a path the script takes.
func assertPersonaFile(t *testing.T, file string) {
	t.Helper()
	assert.True(t, filepath.IsAbs(file), "absolute")
	assert.NotContains(t, file, ",")
	for _, part := range strings.Split(file, "/") {
		assert.NotContains(t, []string{".", ".."}, part, "no . or .. component")
	}
	info, err := os.Lstat(file)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "a regular file, not a link")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	root := repoRoot(t)
	assert.False(t, strings.HasPrefix(file, root+string(filepath.Separator)), "outside the repository's work tree")

	data, err := os.ReadFile(file) //nolint:gosec // the file the helper just wrote under t.TempDir()
	require.NoError(t, err)
	var doc struct {
		Agents map[string]json.RawMessage `json:"agents"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	assert.ElementsMatch(t, ciPersonas, slices.Collect(maps.Keys(doc.Agents)), "the three personas, and not security-review")
}

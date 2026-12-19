//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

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

// parseManifest splits multi-document YAML into the objects it holds.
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

// personaPath is the overlay that adds one persona agent.
func personaPath(t testing.TB, name string) string {
	t.Helper()
	return filepath.Join(chartPath(t), "personas", name+".yaml")
}

// orchestrationFixtureFlags keeps the orchestration gateway through mock release resets: the private
// CI gateway and personas when DRYDOCK_E2E_ORCHESTRATION_VALUES names their values, else the local
// gateway make up installed, with the values the release had when the suite first looked. The CI
// personas are the ones hack/orchestration-kind.sh installs; security-review is not among them, because
// its model is not on the mock profile.
func orchestrationFixtureFlags(t testing.TB) []string {
	t.Helper()
	if overlay := os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES"); overlay != "" {
		return []string{"-f", overlay,
			"-f", personaPath(t, "review"),
			"-f", personaPath(t, "triage"),
			"-f", personaPath(t, "security-verify")}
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

// installFlags are the flags hack/profile.sh passes, minus the values flags.
func installFlags() []string {
	return []string{"--namespace", nsInference, "--server-side=true", "--force-conflicts"}
}

// releaseStatus returns the release's status and revision from `helm status`.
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

// TestChartAdmits renders the chart for several cases and has the API server admit every object in a
// server-side dry run. This is the CRD-schema check kubeconform cannot do (it skips those kinds). The
// security personas get a case under each profile CI cannot install them under (anthropic) and one with
// both together (openrouter, pointed at the mock as the OpenRouter test installs it).
func TestChartAdmits(t *testing.T) {
	failDiag(t)
	securityVerify := []string{"-f", personaPath(t, "security-verify")}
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
		{"openrouter with both security personas", []string{
			"-f", overlayPath(t, "openrouter"),
			"-f", filepath.Join(repoRoot(t), "charts", "testdata", "overlay", "openrouter-mock-endpoint.yaml"),
			"-f", personaPath(t, "security-review"),
			"-f", personaPath(t, "security-verify")}},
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

		type admittedAgent struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Inline struct {
						OutputSchema       json.RawMessage `json:"outputSchema"`
						OutputSchemaStrict *bool           `json:"outputSchemaStrict"`
					} `json:"inline"`
				} `json:"template"`
			} `json:"spec"`
		}
		var found *admittedAgent
		for _, rawItem := range items {
			var candidate admittedAgent
			require.NoError(t, json.Unmarshal(rawItem, &candidate))
			if candidate.Kind == "Agent" && candidate.Metadata.Name == admitAgent {
				found = &candidate
				break
			}
		}
		require.NotNil(t, found, "dry-run response must include Agent/%s", admitAgent)
		require.NotNil(t, found.Spec.Template.Inline.OutputSchemaStrict)
		assert.True(t, *found.Spec.Template.Inline.OutputSchemaStrict)
		require.NotEmpty(t, found.Spec.Template.Inline.OutputSchema)

		eq, err := outputschema.EqualJSON([]byte(schemaJSON), found.Spec.Template.Inline.OutputSchema)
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

// TestProfileKeepsOtherValues checks that profile.sh resets neither the values another caller set
// nor the profile. A declared provider that no model uses renders nothing, so the cluster is unchanged.
func TestProfileKeepsOtherValues(t *testing.T) {
	failDiag(t)
	baseline(t)
	resetValues := func() {
		helm(t, resetMockValues(t)...)
	}
	t.Cleanup(resetValues)

	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
		"-f", overlayPath(t, "mock"), "--set", "providers.e2e-unused.type=mock"}, installFlags()...)
	helm(t, args...)
	assert.Contains(t, userValues(t), "e2e-unused", "the setup upgrade stored the extra provider")

	res := run(t, 6*time.Minute, filepath.Join(repoRoot(t), "hack", "profile.sh"), "mock")
	require.Equal(t, 0, res.code, res.combined())

	vals := userValues(t)
	assert.Contains(t, vals, "e2e-unused", "profile.sh must keep values it does not own")
	for _, m := range models {
		assert.Equal(t, "mock", vals[m], "model %s keeps its profile", m)
	}
	assertKagentUnchanged(t)

	resetValues()
	assert.NotContains(t, userValues(t), "e2e-unused", "a reset drops the extra provider")
}

// TestProfileKeepsSubscription is the other half of that check: subscription mode, enabled by one upgrade
// (what hack/subscription-image.sh does), survives hack/profile.sh. The fixed test digest names an
// image nothing pulls; the objects only have to exist.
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

	res := run(t, 6*time.Minute, filepath.Join(repoRoot(t), "hack", "profile.sh"), "mock")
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

// subscriptionValues returns the release's user-supplied subscription values.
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

// userValues returns the release's user-supplied values flattened to provider and model names:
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

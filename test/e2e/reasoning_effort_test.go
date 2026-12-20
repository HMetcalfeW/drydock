//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	// effortModel is the test's own mock model; its ModelConfig carries reasoningEffort: high, whatever
	// the chart ships, so the three hops are proven with a level the test chose. No Claude ModelConfig is
	// touched, so the suite's "generations never change" assertions hold. The chart's own defaults are
	// the last subtest and TestAgentTaskPerModelConfig.
	effortModel = "e2e-effort-high"
	// effortAgent is an agent name the orchestration filter already admits (hack/task.sh reaches an
	// agent only through it). TestAgentTaskPerModelConfig applies a fixture under the same name later;
	// this test deletes its own and waits, so nothing carries over.
	effortAgent = "e2e-claude-sonnet-5-5"
	// effortProbe is the Claude name the direct gateway probes use, with a different value ("low"), so
	// the two hops leave different evidence in the mock.
	effortProbe = "claude-sonnet-5-5"
	// effortHighValue is what the ModelConfig carries and effortProbeValue what the direct probes send.
	effortHighValue  = "high"
	effortProbeValue = "low"
)

// effortCRDFile is the committed kagent CRD schema; its enum is the list the API server enforces.
var effortCRDFile = filepath.Join("install", "crd-schemas", "api.kagent.dev", "modelconfig_v1alpha3.json")

// crdReasoningEfforts returns kagent's reasoningEffort enum from the committed CRD schema.
func crdReasoningEfforts(t testing.TB) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), effortCRDFile)) //nolint:gosec // a tracked repository file at a fixed path
	require.NoError(t, err)
	var crd struct {
		Properties struct {
			Spec struct {
				Properties struct {
					OpenAI struct {
						Properties struct {
							ReasoningEffort struct {
								Enum []string `json:"enum"`
							} `json:"reasoningEffort"`
						} `json:"properties"`
					} `json:"openAI"`
				} `json:"properties"`
			} `json:"spec"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &crd))
	enum := crd.Properties.Spec.Properties.OpenAI.Properties.ReasoningEffort.Enum
	require.Contains(t, enum, effortHighValue, "the CRD's reasoningEffort enum must be found in %s", effortCRDFile)
	return enum
}

// deleteEffortObjects removes the four objects the test applies, the Agent first and waiting, so kagent
// never holds an Agent whose ModelConfig is gone. It returns one message per failed delete.
func deleteEffortObjects(t testing.TB) []string {
	t.Helper()
	steps := []struct {
		namespace string
		resources []string
	}{
		{nsKagent, []string{"agent.api.kagent.dev/" + effortAgent}},
		{nsKagent, []string{"agenttemplate.api.kagent.dev/" + effortAgent}},
		{nsKagent, []string{"modelconfig.api.kagent.dev/" + effortModel}},
		{nsInference, []string{"agentgatewaymodel/" + effortModel}},
	}
	var failed []string
	for _, s := range steps {
		args := append([]string{"-n", s.namespace, "delete", "--ignore-not-found", "--wait=true"}, s.resources...)
		if res := run(t, 2*time.Minute, "kubectl", args...); res.code != 0 {
			failed = append(failed, fmt.Sprintf("deleting %s failed (exit %d):\n%s", strings.Join(s.resources, " "), res.code, res.combined()))
		}
	}
	return failed
}

// effortChat posts one chat completion to the gateway, with reasoning_effort when effort is not empty.
func effortChat(t testing.TB, model, effort string, stream bool) (int, string) {
	t.Helper()
	req := map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "say hello"}},
	}
	if effort != "" {
		req["reasoning_effort"] = effort
	}
	if stream {
		req["stream"] = true
		req["stream_options"] = map[string]bool{"include_usage": true}
	}
	return httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), mustJSON(t, req))
}

// effortWithValue returns the ModelConfig document with spec.openAI.reasoningEffort set to value.
func effortWithValue(t testing.TB, modelConfigDoc, value string) string {
	t.Helper()
	var obj map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(modelConfigDoc), &obj), modelConfigDoc)
	spec, ok := obj["spec"].(map[string]any)
	require.True(t, ok, "spec of the rendered ModelConfig")
	openAI, ok := spec["openAI"].(map[string]any)
	require.True(t, ok, "spec.openAI of the rendered ModelConfig")
	openAI["reasoningEffort"] = value
	out, err := yaml.Marshal(obj)
	require.NoError(t, err)
	return string(out)
}

// probeEvidence is what the gateway subtest's effort-carrying probes showed about the gateway hop alone.
// The zero value is "no verdict": the probe stopped (a failed precondition) before the mock's record of
// the field was compared.
type probeEvidence int

const (
	probeUnknown probeEvidence = iota
	probeForwarded
	probeDropped
)

// combineEvidence folds the evidence of probes into one: a drop in any probe is a drop; otherwise every probe
// must have shown the field arriving, and a probe with no verdict, or no probe at all, leaves the whole unknown.
func combineEvidence(probes ...probeEvidence) probeEvidence {
	if len(probes) == 0 {
		return probeUnknown
	}
	out := probeForwarded
	for _, p := range probes {
		switch p {
		case probeDropped:
			return probeDropped
		case probeUnknown:
			out = probeUnknown
		}
	}
	return out
}

// effortHop says which hop dropped the field when the kagent subtest fails, from the recorded results of
// the two subtests before it. The gateway verdict comes from the effort evidence alone, so an unrelated
// failure in the gateway subtest (a marker, a counter) never reads as the gateway dropping the field.
func effortHop(admissionOK bool, gateway probeEvidence) string {
	switch {
	case !admissionOK:
		return "the admission subtest failed too: the API server did not keep the field, or did not enforce the list read from install/crd-schemas; a CRD in the cluster that differs from install/crd-schemas is the likely cause, not a certain one"
	case gateway == probeDropped:
		return "in the direct gateway probe the mock did not record reasoning_effort as expected, so the gateway hop dropped it there; nothing is yet known about kagent"
	case gateway == probeUnknown:
		return "the direct gateway probe did not get far enough to tell whether the gateway forwards reasoning_effort; nothing is known about the gateway or kagent"
	default:
		return "the direct gateway probe, a plain single-message request, reached the mock with reasoning_effort, but the task's request did not arrive with it: the hop is kagent, its harness, or the gateway for kagent's request shape (tools, a system prompt); kagent may carry the level in another field"
	}
}

// TestReasoningEffortReachesTheModel proves that models.<n>.reasoningEffort, rendered into a kagent
// ModelConfig, reaches the model request, and which hop is to blame when it does not. It renders the
// chart with its own overlay, applies three of the rendered documents (ModelConfig, AgentgatewayModel,
// Agent) and deletes them afterwards, leaving the release, its values and the three Claude ModelConfigs
// alone. The subtests run in order: admission, gateway, kagent, then the chart's shipped default on
// claude-opus-5-5 (no overlay), which reuses the hop verdict of the first three when it fails.
func TestReasoningEffortReachesTheModel(t *testing.T) {
	// Register the delete cleanup BEFORE failDiag so LIFO order runs hack/diag.sh while the failing
	// objects still exist in the cluster.
	t.Cleanup(func() {
		for _, msg := range deleteEffortObjects(t) {
			t.Errorf("%s", msg)
		}
		eventually(t, 2*time.Minute, 2*time.Second, "the gateway stops serving "+effortModel, func() (bool, string) {
			status, body := chat(t, effortModel, false)
			return status == http.StatusNotFound && strings.Contains(body, "model_not_found"), fmt.Sprintf("%d %s", status, body)
		})
	})
	failDiag(t)
	baseline(t)

	overlayBytes, err := yaml.Marshal(map[string]any{
		"models": map[string]any{
			effortModel: map[string]any{"provider": "mock", "reasoningEffort": effortHighValue},
		},
		"agents": map[string]any{
			effortAgent: map[string]any{
				"description": "Reasoning effort E2E agent.",
				"harness":     "kagent",
				"models":      []any{map[string]any{"use": effortModel}},
				"prompt":      map[string]any{"text": "You are a helpful assistant."},
			},
		},
	})
	require.NoError(t, err)
	overlayFile := filepath.Join(t.TempDir(), "reasoning-effort.yaml")
	require.NoError(t, os.WriteFile(overlayFile, overlayBytes, 0o600))

	manifest := helm(t, "template", release, chartPath(t), "--namespace", nsInference, "-f", overlayFile)
	modelConfigDoc := extractManifestDoc(t, manifest, "ModelConfig", effortModel)
	gatewayModelDoc := extractManifestDoc(t, manifest, "AgentgatewayModel", effortModel)
	templateDoc := extractManifestDoc(t, manifest, "AgentTemplate", effortAgent)
	agentDoc := extractManifestDoc(t, manifest, "Agent", effortAgent)
	require.Contains(t, modelConfigDoc, fmt.Sprintf("reasoningEffort: %q", effortHighValue), "the chart must render the value into the ModelConfig")

	// Remove leftovers of an earlier run so kubectl wait cannot be satisfied by a stale object.
	require.Empty(t, deleteEffortObjects(t), "pre-delete of the test objects failed")

	applyRes := runIn(t, 2*time.Minute, cmdEnv(t), strings.Join([]string{modelConfigDoc, gatewayModelDoc, templateDoc, agentDoc}, "---\n"),
		"kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
	require.Equal(t, 0, applyRes.code, "stdout: %s\nstderr: %s", applyRes.stdout, applyRes.stderr)

	waitModelsAccepted(t, effortModel)
	eventually(t, 3*time.Minute, 2*time.Second, "the gateway serves "+effortModel, func() (bool, string) {
		status, body := chat(t, effortModel, false)
		return status == http.StatusOK && strings.Contains(body, fmt.Sprintf(markerFmt, effortModel)), fmt.Sprintf("%d %s", status, body)
	})
	waitRes := run(t, 11*time.Minute, "kubectl", "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m", "agent/"+effortAgent)
	require.Equal(t, 0, waitRes.code, "agent %s did not become Ready\nstdout: %s\nstderr: %s", effortAgent, waitRes.stdout, waitRes.stderr)

	admissionOK := t.Run("the API server keeps the field and enforces kagent's list", func(t *testing.T) {
		assert.Equal(t, effortHighValue, jsonPath(t, nsKagent, "modelconfig.api.kagent.dev/"+effortModel, "{.spec.openAI.reasoningEffort}"),
			"the applied ModelConfig must read back the value the chart rendered")

		dryRun := func(value string) cmdResult {
			return runIn(t, 2*time.Minute, cmdEnv(t), effortWithValue(t, modelConfigDoc, value),
				"kubectl", "apply", "--server-side", "--force-conflicts", "--dry-run=server", "-f", "-")
		}
		for _, value := range crdReasoningEfforts(t) {
			t.Run("admits "+value, func(t *testing.T) {
				res := dryRun(value)
				assert.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			})
		}
		t.Run("refuses turbo", func(t *testing.T) {
			res := dryRun("turbo")
			assert.NotEqual(t, 0, res.code, "a value outside kagent's list must be refused\nstdout: %s", res.stdout)
			assert.Contains(t, res.stderr, "reasoningEffort", "the refusal must name the field")
		})
		assert.Equal(t, effortHighValue, jsonPath(t, nsKagent, "modelconfig.api.kagent.dev/"+effortModel, "{.spec.openAI.reasoningEffort}"),
			"a dry run must change nothing")
	})

	// gateway is set from the effort evidence of each probe alone: the other assertions of the subtest
	// still fail it, but do not decide which hop the kagent subtest blames.
	var probes []probeEvidence
	t.Run("the gateway forwards reasoning_effort", func(t *testing.T) {
		want := effortLast{Model: effortProbe, Effort: effortProbeValue}
		for _, stream := range []bool{false, true} {
			mode := "json"
			if stream {
				mode = "sse"
			}
			probes = append(probes, probeUnknown)
			idx := len(probes) - 1
			t.Run(mode, func(t *testing.T) {
				before, beforeEffort := readEffort(t)
				status, body := effortChat(t, effortProbe, effortProbeValue, stream)
				require.Equal(t, http.StatusOK, status, body)
				assert.Equal(t, fmt.Sprintf(markerFmt, effortProbe), chatContent(t, body, stream))
				after, afterEffort := readEffort(t)
				probes[idx] = probeForwarded
				if afterEffort.Requests != beforeEffort.Requests+1 || afterEffort.Last != want {
					probes[idx] = probeDropped
				}
				assert.Equal(t, before.Models[effortProbe]+1, after.Models[effortProbe], "model counter")
				assert.Equal(t, before.ViaGateway+1, after.ViaGateway, "via_gateway")
				assert.Equal(t, beforeEffort.Requests+1, afterEffort.Requests,
					"reasoning_effort.requests must rise by one: the gateway must forward the field to the mock")
				assert.Equal(t, want, afterEffort.Last, "reasoning_effort.last")
				assertOtherModelsUnmoved(t, before, after, effortProbe)
			})
		}
		t.Run("a request without the field leaves the section as it was", func(t *testing.T) {
			before, beforeEffort := readEffort(t)
			status, body := effortChat(t, effortProbe, "", false)
			require.Equal(t, http.StatusOK, status, body)
			after, afterEffort := readEffort(t)
			assert.Equal(t, before.Models[effortProbe]+1, after.Models[effortProbe], "model counter")
			assert.Equal(t, beforeEffort, afterEffort, "reasoning_effort must not move")
		})
	})

	t.Run("kagent sends the ModelConfig's value", func(t *testing.T) {
		hop := effortHop(admissionOK, combineEvidence(probes...))
		before, beforeEffort := readEffort(t)
		res := runTask(t, effortAgent, "say hello")
		require.Equal(t, 0, res.code, "task failed (%s)\nstdout: %s\nstderr: %s", hop, res.stdout, res.stderr)
		assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, effortModel))
		after, afterEffort := readEffort(t)

		k := after.Models[effortModel] - before.Models[effortModel]
		require.GreaterOrEqual(t, k, 1, "the turn must reach the mock through the gateway as model %s", effortModel)
		got := afterEffort.Requests - beforeEffort.Requests
		assert.Equal(t, k, got,
			"every one of the turn's %d requests must carry reasoning_effort, but %d did; %s", k, got, hop)
		assert.Equal(t, effortLast{Model: effortModel, Effort: effortHighValue}, afterEffort.Last,
			"reasoning_effort.last must be the agent's model and the ModelConfig's value; %s", hop)
		assertOtherModelsUnmoved(t, before, after, effortModel)
		assert.Equal(t, 0, after.ChatCompletions-after.ViaGateway, "every request must carry the gateway header")
	})

	// The chart's own default, with no overlay: the installed claude-opus-5-5 ModelConfig carries the level
	// shippedEfforts holds, and a sample task (which runs on it under the mock profile) sends it.
	t.Run("the chart's default on claude-opus-5-5 reaches the model", func(t *testing.T) {
		want := shippedEfforts[opusModel]
		require.NotEmpty(t, want, "shippedEfforts must hold a level for %s", opusModel)
		require.Equal(t, opusModel, sampleModelConfig(t), "sample must run on %s for this proof", opusModel)
		requireInstalledEffort(t, opusModel)
		// From here the level is installed, so a request that lacks it was lost on the way.
		hop := effortHop(admissionOK, combineEvidence(probes...))

		before, beforeEffort := readEffort(t)
		res := runTask(t, "sample", "say hello")
		require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
		assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, opusModel))
		after, afterEffort := readEffort(t)

		k := after.Models[opusModel] - before.Models[opusModel]
		require.GreaterOrEqual(t, k, 1, "the turn must reach the mock through the gateway as model %s", opusModel)
		got := afterEffort.Requests - beforeEffort.Requests
		assert.Equal(t, k, got,
			"every one of the turn's %d requests on %s must carry reasoning_effort %q, but %d did; %s",
			k, opusModel, want, got, hop)
		assert.Equal(t, effortLast{Model: opusModel, Effort: want}, afterEffort.Last,
			"reasoning_effort.last must be the chart's default for %s; %s", opusModel, hop)
		assertOtherModelsUnmoved(t, before, after, opusModel)
	})

	assertKagentUnchanged(t)
}

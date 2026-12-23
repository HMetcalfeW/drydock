//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	taskTimeout = 6 * time.Minute
	failTimeout = 5 * time.Minute
)

var (
	baselineOnce sync.Once
	baselineGens map[string]string
)

// baseline records the generation of the sample agent and the three ModelConfigs before any test
// changes the inference profile; "agents never change" is asserted against it.
func baseline(t testing.TB) map[string]string {
	t.Helper()
	baselineOnce.Do(func() { baselineGens = generations(t, nsKagent, kagentResources()) })
	return baselineGens
}

// rebaselineSample re-records the generations of agent/sample and agenttemplate/sample only, for a test whose
// profile moved the agent onto another model and back (each move raises the template's, and the Agent's moves
// with it). The ModelConfig entries keep the original baseline, so a ModelConfig that changed is still caught.
// The suite runs its tests one at a time.
func rebaselineSample(t testing.TB) {
	t.Helper()
	for _, sample := range []string{"agent.api.kagent.dev/sample", "agenttemplate.api.kagent.dev/sample"} {
		baseline(t)[sample] = generation(t, nsKagent, sample)
	}
}

// rebaselineExampleLevels re-records the generation of each Claude ModelConfig the OpenRouter example gives a
// level (Opus's): a run with the example sets it and the plain run after removes it, so its generation rose by two
// with its spec back where it was. The rest keep the original baseline, so a ModelConfig that changed otherwise
// is still caught. The suite runs its tests one at a time.
func rebaselineExampleLevels(t testing.TB) {
	t.Helper()
	ex := loadExampleDeployment(t)
	for _, m := range models {
		if ex.efforts[m] != "" {
			resource := "modelconfig.api.kagent.dev/" + m
			baseline(t)[resource] = generation(t, nsKagent, resource)
		}
	}
}

// sampleSpecs are the specs of agent/sample and agenttemplate/sample, for a test that changes them and must put
// them back before it calls rebaselineSample.
func sampleSpecs(t testing.TB) map[string]string {
	t.Helper()
	specs := map[string]string{}
	for _, r := range []string{"agent.api.kagent.dev/sample", "agenttemplate.api.kagent.dev/sample"} {
		specs[r] = jsonPath(t, nsKagent, r, "{.spec}")
	}
	return specs
}

func assertSampleSpecs(t testing.TB, want map[string]string) {
	t.Helper()
	got := sampleSpecs(t)
	for r, spec := range want {
		assert.JSONEq(t, spec, got[r], "the spec of %s must be back to what it was", r)
	}
}

func assertKagentUnchanged(t testing.TB) {
	t.Helper()
	assert.Equal(t, baseline(t), generations(t, nsKagent, kagentResources()), "Agent and ModelConfig generations must not change")
}

// runTask runs hack/task.sh through the same entry point users run.
func runTask(t testing.TB, agent, prompt string) cmdResult {
	t.Helper()
	return run(t, taskTimeout, filepath.Join(repoRoot(t), "hack", "task.sh"), "--agent", agent, prompt)
}

func applyDir(t testing.TB, dir string) {
	t.Helper()
	// --force-conflicts: Helm owns the fields a fixture overwrites (the models' baseURL).
	kubectl(t, "apply", "--server-side", "--force-conflicts", "-f", filepath.Join(repoRoot(t), dir))
}

func TestAgentTaskPerModelConfig(t *testing.T) {
	failDiag(t)
	baseline(t)
	applyDir(t, "test/e2e/testdata/agents")
	t.Cleanup(func() {
		run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found",
			"agent/e2e-claude-sonnet-5-5", "agent/e2e-claude-haiku-5-5")
	})
	kubectl(t, "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m",
		"agent/e2e-claude-sonnet-5-5", "agent/e2e-claude-haiku-5-5")

	cases := []struct{ agent, model string }{
		{"sample", "claude-opus-5-6"},
		{"e2e-claude-sonnet-5-5", "claude-sonnet-5-5"},
		{"e2e-claude-haiku-5-5", "claude-haiku-5-5"},
	}
	for _, tc := range cases {
		t.Run(tc.agent, func(t *testing.T) {
			// The default stack sets no level on any model: the chart's defaults hold none (the OpenRouter example
			// is the only file that sets one, and TestOpenRouterProfileThroughMock proves those).
			requireInstalledEffort(t, tc.model, "")
			before, beforeEffort := readEffort(t)
			res := runTask(t, tc.agent, "say hello")
			require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, tc.model))
			after, afterEffort := readEffort(t)
			assert.GreaterOrEqual(t, after.Models[tc.model], before.Models[tc.model]+1, "model counter")
			assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1, "via_gateway")
			// Counted from before: a self-hosted model's requests carry no such header, and that test runs earlier.
			assert.Equal(t, after.ChatCompletions-before.ChatCompletions, after.ViaGateway-before.ViaGateway,
				"every request must carry the gateway header")
			assertOtherModelsUnmoved(t, before, after, tc.model)
			assert.Equal(t, beforeEffort, afterEffort,
				"%s has no reasoning effort under the default stack, so no request of the task may carry one", tc.model)
			assert.Equal(t, claudeMaxTokens, readLimits(t)[tc.model],
				"max_tokens of the last request for %s: the ModelConfig, kagent or the gateway lost the model's limit", tc.model)
		})
	}
}

// breakInference points every model at dead-llm, a Service with no endpoints, and returns once the gateway
// has stopped serving the mock. It registers the cleanups that remove the Service, put the mock profile back
// and wait until the gateway serves the mock again (cleanups run last-registered first).
func breakInference(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { waitGatewayMock(t) })
	restoreMockProfile(t)
	t.Cleanup(func() {
		run(t, 2*time.Minute, "kubectl", "-n", nsInference, "delete", "--ignore-not-found", "service/dead-llm")
	})
	applyDir(t, "test/e2e/testdata/dead")
	waitModelsAccepted(t)
	eventually(t, 2*time.Minute, 2*time.Second, "gateway stops serving the mock", func() (bool, string) {
		status, body := chat(t, models[0], false)
		return status != 200, fmt.Sprintf("%d %s", status, body)
	})
}

func TestDeadBackendFailsTask(t *testing.T) {
	failDiag(t)
	baseline(t)
	before := readStats(t)
	breakInference(t)

	start := time.Now()
	res := runTask(t, "sample", "say hello")
	elapsed := time.Since(start)
	t.Logf("dead-backend task ended in %s with exit %d", elapsed.Round(time.Second), res.code)
	assert.NotEqual(t, 0, res.code, "the task must fail")
	assert.Contains(t, res.combined(), "TASK_STATE_FAILED")
	assert.Less(t, elapsed, failTimeout)
	assert.Equal(t, before, readStats(t), "the mock must not be reached")
	assertKagentUnchanged(t)
}

func TestProfileSwapRestores(t *testing.T) {
	failDiag(t)
	baseline(t)
	res := runProfile(t, 6*time.Minute, mockEnv(t), "mock")
	require.Equal(t, 0, res.code, res.combined())
	waitGatewayMock(t)
	// The dead-backend fixture rewrote spec.baseURL; the chart is the source of truth and puts it back.
	assertModelsPointAtMock(t)

	before := readStats(t)
	task := runTask(t, "sample", "say hello")
	require.Equal(t, 0, task.code, "task failed\nstdout: %s\nstderr: %s", task.stdout, task.stderr)
	assert.Contains(t, task.combined(), fmt.Sprintf(markerFmt, "claude-opus-5-6"))
	after := readStats(t)
	assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1)
	assertKagentUnchanged(t)
}

// onlyInCI skips a test away from CI (Linux with GITHUB_ACTIONS=true), the one place the scripts read a secret
// from the environment. On a workstation they read the keyring instead, and the bedrock profile assumes the AWS role.
func onlyInCI(t *testing.T, why string) {
	t.Helper()
	if runtime.GOOS != "linux" || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("runs only in CI (Linux with GITHUB_ACTIONS=true): " + why)
	}
}

func TestProfileAnthropicNeedsKey(t *testing.T) {
	onlyInCI(t, "on a workstation the key comes from the keyring, so this run would raise a keychain prompt and could install the real key")
	failDiag(t)
	before := generations(t, nsInference, modelResources("agentgatewaymodel"))
	res := runProfile(t, time.Minute, cmdEnv(t, "ANTHROPIC_API_KEY", valuesEnv, "DRYDOCK_LIVE"), "anthropic")
	assert.NotEqual(t, 0, res.code, "profile.sh anthropic must fail without a key")
	assert.Contains(t, res.combined(), "ANTHROPIC_API_KEY")
	assert.Equal(t, before, generations(t, nsInference, modelResources("agentgatewaymodel")), "live models must not change")
}

func TestHostKubeconfigUntouched(t *testing.T) {
	require.NoError(t, verifyHostKubeconfigUnchanged())
}

//go:build e2e

package e2e

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/mockllm"
)

// readToolCounts returns the mock's per-name count of chat requests that offered a tool to the model.
// The mock leaves the "tools" object out until the first request that carries one.
func readToolCounts(t testing.TB) map[string]int {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		Tools map[string]int `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	if doc.Tools == nil {
		doc.Tools = map[string]int{}
	}
	return doc.Tools
}

// TestPersonaModelRequestHasNoShell sends one task to each persona whose model is on the mock profile and
// reads, from the mock's /stats, which tools the agent offered its model. kagent's harness adds its built-in
// tools to every agent whatever the Agent spec says; install/values/kagent.yaml turns bash off for the whole
// cluster (config.runtimeDefaults.builtinTools.disableBash). The file tools stay, so read_file proves the
// mock saw the tool list at all and bash is the one that must not be there. Without that value the harness
// sends bash too, the bash count moves by one per request and this test fails.
func TestPersonaModelRequestHasNoShell(t *testing.T) {
	fixture := os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES")
	if fixture == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("set DRYDOCK_E2E_ORCHESTRATION_VALUES for an isolated mock kind fixture")
	}
	require.NotEmpty(t, fixture, "the CI orchestration fixture is required")
	failDiag(t)
	requireLoopbackGateway(t)
	assertPersonasHaveNoShell(t)
	assert.Zero(t, readToolCounts(t)["bash"], "no model request since the mock started may have carried bash")
}

func requireLoopbackGateway(t *testing.T) {
	t.Helper()
	endpoint, err := url.Parse(orchestrationOrigin(t))
	require.NoError(t, err)
	host := endpoint.Hostname()
	require.True(t, host == "localhost" || net.ParseIP(host).IsLoopback(),
		"use a loopback HTTPS tunnel to the isolated mock kind gateway")
}

// assertPersonasHaveNoShell sends the two tasks and compares the mock's counts before and after each.
func assertPersonasHaveNoShell(t *testing.T) {
	t.Helper()
	tests := []struct {
		agent   string
		model   string
		message string
	}{
		{agent: "triage", model: "claude-haiku-5-5", message: triageTicket},
		{agent: "security-verify", model: "claude-opus-5-6", message: securityVerifyMessage},
	}
	for _, tc := range tests {
		t.Run(tc.agent, func(t *testing.T) {
			require.Equal(t, "kagent-default "+tc.model, agentHarnessAndModel(t, tc.agent), "install the chart's %s persona", tc.agent)

			before := readToolCounts(t)
			res := runTask(t, tc.agent, tc.message)
			require.Zero(t, res.code, "%s task failed: %s", tc.agent, res.stderr)
			after := readToolCounts(t)

			assert.Greater(t, after["read_file"], before["read_file"],
				"the model request of %s must carry the harness's file tools", tc.agent)
			assert.Equal(t, before["bash"], after["bash"],
				"the model request of %s must not carry bash: set config.runtimeDefaults.builtinTools.disableBash in install/values/kagent.yaml", tc.agent)
			assert.Empty(t, mockllm.MemoryToolNames(after),
				"the model request of %s must not carry a memory tool: kagent memory is off for every drydock agent", tc.agent)
			assert.Zero(t, after["other"],
				"a tool name went to the mock's overflow bucket (the distinct-name cap, a name over 128 bytes, an entry past the 256th, or a tool named other), so the absence of a memory tool proves nothing")
		})
	}
}

// TestNoHarnessHasMemory lists every Harness in the cluster and requires that none sets spec.kagent.memory.
// With memory on, kagent offers the model save_memory and load_memory and appends stored memories to the
// system instruction through preload_memory, which is never offered as a function, so the tool-name check
// above cannot see it. drydock keeps memory off for every agent.
func TestNoHarnessHasMemory(t *testing.T) {
	list := kubectl(t, "get", "harnesses.api.kagent.dev", "--all-namespaces", "-o", "json")
	names, err := mockllm.HarnessNames([]byte(list))
	require.NoError(t, err)
	require.Contains(t, names, "kagent-default", "the list must hold a harness named kagent-default: %s", list)
	withMemory, err := mockllm.HarnessesWithMemory([]byte(list))
	require.NoError(t, err)
	for _, name := range withMemory {
		assert.Fail(t, "harness sets spec.kagent.memory", "harness %s: kagent memory must stay off for every drydock agent", name)
	}
}

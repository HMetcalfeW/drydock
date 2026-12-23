//go:build e2e

package e2e

import (
	"fmt"
	"maps"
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
	// converseModel has an ID without "anthropic.claude", which the gateway sends to Converse.
	converseModel   = "converse-nova"
	converseModelID = "amazon.nova-example-v1:0"
	// converseProfile is Claude behind an application inference profile. Its ID holds a slash, which the
	// gateway escapes in the path it signs, and the name the chart adds to the gateway's model catalog.
	converseProfile   = "converse-profile"
	converseProfileID = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/claude-opus-5-6"
	// converseSonnetID puts claude-sonnet-5-5 behind such a profile too. As in AWS, its ID names no model, so
	// the chart has only the drydock name to go by when it adds the ID to that catalog.
	converseSonnetID = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"
	// converseHint is the failure message for a request that did not reach the mock's Converse route.
	converseHint = "gateway did not use Converse for an ID without anthropic.claude; see bedrock.rs is_anthropic_model"
)

// withConverse adds two models on Converse, and moves claude-sonnet-5-5 there, in a second private file, so the
// fixture the chart tests share stays as it is. DRYDOCK_VALUES takes both paths.
func (fx bedrockFixture) withConverse(t testing.TB) bedrockFixture {
	t.Helper()
	ids := map[string]string{converseModel: converseModelID, converseProfile: converseProfileID}
	served := map[string]any{}
	for name := range ids {
		served[name] = map[string]any{"provider": "bedrock"}
	}
	// The chart gives only the Claude names a limit; testConverseTask needs one to follow through Converse.
	served[converseModel] = map[string]any{"provider": "bedrock", "maxOutputTokens": claudeMaxTokens}
	ids[sonnetModel] = converseSonnetID
	data, err := yaml.Marshal(map[string]any{
		"providers": map[string]any{"bedrock": map[string]any{"modelIds": ids}},
		"models":    served,
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "converse.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	all := maps.Clone(fx.ids)
	maps.Copy(all, ids)
	return bedrockFixture{valuesPath: fx.valuesPath + ":" + path, region: fx.region, ids: all}
}

// testConverseThinking checks how a reasoning_effort reaches Converse. For an ID the gateway's catalog tags, it
// is adaptive thinking, as on the Messages route. For any other it is a token budget, and the gateway's own
// default of 4096 maxTokens leaves no room for the budget of level high, so the request is refused. The mock
// takes the smaller budget of medium for any ID, which real Bedrock does not (docs/bedrock.md).
func testConverseThinking(t *testing.T) {
	for _, model := range []string{converseProfile, sonnetModel} {
		eventually(t, 2*time.Minute, 2*time.Second,
			"reasoning_effort high reaches Converse as adaptive thinking for "+model+"; see drydock.modelCatalog",
			func() (bool, string) {
				_, before := readBedrock(t)
				status, body := effortChat(t, model, "high", false)
				_, after := readBedrock(t)
				last := after.Last
				ok := status == http.StatusOK && after.Converse == before.Converse+1 && last != nil &&
					last.Thinking == "adaptive" && last.Effort == "high" && !last.BudgetTokens
				return ok, fmt.Sprintf("status %d, last %+v, %s", status, last, body)
			})
	}

	status, body := effortChat(t, converseModel, "medium", false)
	require.Equal(t, http.StatusOK, status, body)
	_, before := readBedrock(t)
	require.NotNil(t, before.Last)
	assert.Equal(t, "enabled", before.Last.Thinking)
	assert.True(t, before.Last.BudgetTokens, "an ID the catalog does not tag gets a token budget")

	for _, stream := range []bool{false, true} {
		status, body = effortChat(t, converseModel, "high", stream)
		assert.Equal(t, http.StatusBadRequest, status, "stream=%t: %s", stream, body)
		assert.Contains(t, body, "budget_tokens", "stream=%t: the client is told why", stream)
	}
	_, after := readBedrock(t)
	assert.Equal(t, before.Converse, after.Converse, "no model answered")
}

// applyConverseAgent makes an agent on a Converse model, which lasts until t ends. It takes a name that the
// fixture's allowedAgents admits and the release does not declare.
func applyConverseAgent(t *testing.T) {
	t.Helper()
	remove := func() cmdResult {
		return run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=true",
			"agent.api.kagent.dev/"+undeclaredAgent)
	}
	t.Cleanup(func() {
		if res := remove(); res.code != 0 {
			t.Errorf("deleting agent %s failed (exit %d):\n%s", undeclaredAgent, res.code, res.combined())
		}
	})
	// A leftover of an earlier run must not satisfy kubectl wait.
	require.Equal(t, 0, remove().code, "pre-delete of agent %s", undeclaredAgent)

	manifest := string(mustJSON(t, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": undeclaredAgent, "namespace": nsKagent},
		"spec": map[string]any{
			"template": map[string]any{"inline": map[string]any{
				"modelConfig":  map[string]any{"name": converseModel},
				"systemPrompt": "You are a helpful assistant.",
			}},
			"harnessRef": map[string]any{"name": "kagent-default"},
		},
	}))
	applied := runIn(t, 2*time.Minute, cmdEnv(t), manifest, "kubectl", "apply", "--server-side", "-f", "-")
	require.Equal(t, 0, applied.code, applied.combined())
	kubectl(t, "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=10m", "agent/"+undeclaredAgent)
}

// testConverseTask runs that agent: its request has a system prompt and tools, which a plain chat does not.
func testConverseTask(t *testing.T) {
	beforeChat, before := readBedrock(t)
	res := runTask(t, undeclaredAgent, "say hello through converse")
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, converseModelID))
	afterChat, after := readBedrock(t)
	assert.GreaterOrEqual(t, after.Converse, before.Converse+1, "bedrock.converse: %s", converseHint)
	assert.Equal(t, before.Messages, after.Messages, "bedrock.messages must not move")
	assert.Equal(t, before.Rejected, after.Rejected, "bedrock.rejected")
	assert.Equal(t, beforeChat.ChatCompletions, afterChat.ChatCompletions, "chat_completions must not move")
	assert.Equal(t, claudeMaxTokens, readLimits(t)[converseModelID],
		"inferenceConfig.maxTokens of the last Converse request: the model's limit, not the gateway's 4096")
}

// usesConverse says where the gateway sends the IDs of this test. Its full rule has more routes: an ID with
// openai or grok in it, or one its catalog tags with another API, does not go to Converse either.
func usesConverse(upstreamID string) bool { return !strings.Contains(upstreamID, "anthropic.claude") }

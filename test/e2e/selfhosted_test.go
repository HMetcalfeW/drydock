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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The self-hosted fixture's names. Both providers point at the in-cluster mock's /v1 path, which stands in for a
// server the operator runs. Each upstream name is used by no other test, so the mock's counters for it are this
// test's alone.
const (
	selfHostedKeyless         = "local-coder"
	selfHostedKeyed           = "local-reviewer"
	selfHostedAbsent          = "local-absent"
	selfHostedKeylessUpstream = "example/coder-synthetic:7b"
	selfHostedKeyedUpstream   = "example/reviewer-synthetic:30b"
	selfHostedAbsentUpstream  = "example/absent-synthetic:1b"
	selfHostedControlModel    = "example/control-synthetic"
	selfHostedKeyRef          = "drydock-e2e-selfhosted-key"
	selfHostedAbsentRef       = "drydock-e2e-selfhosted-absent"
	// selfHostedMarker is the value the test stores, which the mock counts as "marker". It is not a credential.
	selfHostedMarker = "drydock-mock-only"
	// selfHostedCallerBearer is what a caller sends of its own. No server may see it.
	selfHostedCallerBearer = "not-from-the-gateway"
)

// selfHostedValues is the run's deployment file: a provider with no key and one with a key from a Secret, each
// over plain http to the mock with its own upstream name, and sample on the keyless model. With absent it adds a
// model of its own whose key Secret does not exist.
func selfHostedValues(absent bool) map[string]any {
	providers, models := map[string]any{}, map[string]any{}
	add := func(provider, model, upstream, secret string) {
		p := map[string]any{
			"type": "selfhosted", "baseURL": mockBaseURL, "allowPlainHTTP": true,
			"modelIds": map[string]any{model: upstream},
		}
		if secret != "" {
			p["secretRef"] = map[string]any{"name": secret}
		}
		providers[provider] = p
		models[model] = map[string]any{"provider": provider}
	}
	add("local", selfHostedKeyless, selfHostedKeylessUpstream, "")
	add("local-keyed", selfHostedKeyed, selfHostedKeyedUpstream, selfHostedKeyRef)
	if absent {
		add("local-absent", selfHostedAbsent, selfHostedAbsentUpstream, selfHostedAbsentRef)
	}
	return map[string]any{
		"providers": providers,
		"models":    models,
		"agents":    map[string]any{"sample": map[string]any{"models": []any{map[string]any{"use": selfHostedKeyless}}}},
	}
}

// writeSelfHostedValues writes selfHostedValues as a private file outside the repository. JSON is YAML.
func writeSelfHostedValues(t *testing.T, absent bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "selfhosted.yaml")
	require.NotContains(t, path, ":", "DRYDOCK_VALUES splits on a colon")
	require.NotContains(t, path, ",", "Helm splits -f on a comma")
	require.NoError(t, os.WriteFile(path, mustJSON(t, selfHostedValues(absent)), 0o600))
	return path
}

// runSelfHostedProfile applies the mock profile with the deployment file. The selection names no self-hosted
// backend: every selection takes a self-hosted provider from a deployment file.
func runSelfHostedProfile(t *testing.T, timeout time.Duration, valuesPath string) cmdResult {
	t.Helper()
	return runProfile(t, timeout, append(cmdEnv(t, valuesEnv, "DRYDOCK_LIVE"), valuesEnv+"="+valuesPath), "mock")
}

// restoreAfterSelfHosted puts the mock release back and requires sample back as it was. Call it before the first
// change. sample moved to another model and back, so its generations are recorded again for the later tests, and
// the filter, whose definitions name sample's model, is waited for.
func restoreAfterSelfHosted(t *testing.T) {
	t.Helper()
	baseline(t)
	samples := sampleSpecs(t)
	// Registered first, so it runs after the release no longer names the Secret.
	t.Cleanup(func() {
		kubectl(t, "-n", nsInference, "delete", "secret", selfHostedKeyRef, "--ignore-not-found")
	})
	t.Cleanup(func() {
		res := runProfile(t, 8*time.Minute, mockEnv(t), "mock")
		assert.Equal(t, 0, res.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
		waitGatewayMock(t)
		assertModelsPointAtMock(t)
		waitFilterRollout(t)
		assertSampleSpecs(t, samples)
		rebaselineSample(t)
		assertKagentUnchanged(t)
	})
}

type authorizationCounts struct {
	Marker int `json:"marker"`
	Other  int `json:"other"`
}

// selfHostedStats is the mock's chat counters and, for each upstream model a request with an Authorization header
// named, whether the header was the marker or something else.
type selfHostedStats struct {
	mockStats
	Authorization map[string]authorizationCounts `json:"authorization"`
}

func readSelfHostedStats(t testing.TB) selfHostedStats {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var s selfHostedStats
	require.NoError(t, json.Unmarshal([]byte(body), &s), body)
	if s.Models == nil {
		s.Models = map[string]int{}
	}
	return s
}

// selfHostedChat posts one chat completion with a single user message to the gateway, through the API server.
func selfHostedChat(t testing.TB, model, message string, extra map[string]any) (int, string) {
	t.Helper()
	req := map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": message}}}
	maps.Copy(req, extra)
	return httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), mustJSON(t, req))
}

// TestSelfHostedModelThroughMock applies the mock profile with a deployment file that declares self-hosted models,
// sends them requests and a task of sample, and applies the profile without the file again. The mock is the
// server, so no run leaves the cluster.
func TestSelfHostedModelThroughMock(t *testing.T) {
	onlyInCI(t, "applies the mock profile with self-hosted models and creates their key Secret")
	require.NotEmpty(t, os.Getenv(ciFixtureEnv), "the CI orchestration fixture is required")
	// Both files are written here: a subtest's temp directory takes its name, which may hold a comma.
	values, withAbsent := writeSelfHostedValues(t, false), writeSelfHostedValues(t, true)

	restoreAfterSelfHosted(t)
	failDiag(t)

	secret := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: " + selfHostedKeyRef + "\n  namespace: " + nsInference +
		"\nstringData:\n  Authorization: " + selfHostedMarker + "\n"
	res := runIn(t, time.Minute, cmdEnv(t), secret, "kubectl", "apply", "--server-side", "-f", "-")
	require.Equal(t, 0, res.code, "creating the key Secret failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)

	res = runSelfHostedProfile(t, 12*time.Minute, values)
	require.Equal(t, 0, res.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), "the self-hosted endpoint was not called")
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, selfHostedKeyless, selfHostedKeyed)
	served := map[string]string{selfHostedKeyless: selfHostedKeylessUpstream, selfHostedKeyed: selfHostedKeyedUpstream}
	for model, upstream := range served {
		eventually(t, 2*time.Minute, 2*time.Second, "the gateway serves "+model, func() (bool, string) {
			status, body := chat(t, model, false)
			return status == http.StatusOK && strings.Contains(body, upstream), fmt.Sprintf("%d %s", status, body)
		})
	}

	t.Run("answers arrive under the upstream name", func(t *testing.T) {
		for model, upstream := range served {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t", model, stream), func(t *testing.T) {
					before := readSelfHostedStats(t)
					status, body := chat(t, model, stream)
					require.Equal(t, http.StatusOK, status, body)
					assert.Equal(t, fmt.Sprintf(markerFmt, upstream), chatContent(t, body, stream))
					after := readSelfHostedStats(t)
					assert.Equal(t, before.Models[upstream]+1, after.Models[upstream], "models[%s]", upstream)
					assert.NotContains(t, after.Models, model, "the server must never see the drydock name")
					if stream {
						assert.Equal(t, before.Streamed+1, after.Streamed, "streamed")
					}
				})
			}
		}
	})

	t.Run("a tool call returns", func(t *testing.T) {
		// The mock answers the script with one call of its first step, which the request must offer.
		script := mockScript(t, []mockScriptStep{{Call: "lookup_release", Args: map[string]any{"name": "drydock"}}}, nil)
		status, body := selfHostedChat(t, selfHostedKeyless, script, map[string]any{"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":       "lookup_release",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
			},
		}}})
		require.Equal(t, http.StatusOK, status, body)
		var reply struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					ToolCalls []struct {
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &reply), body)
		require.Len(t, reply.Choices, 1, body)
		assert.Equal(t, "tool_calls", reply.Choices[0].FinishReason, body)
		require.Len(t, reply.Choices[0].Message.ToolCalls, 1, body)
		call := reply.Choices[0].Message.ToolCalls[0].Function
		assert.Equal(t, "lookup_release", call.Name)
		assert.JSONEq(t, `{"name":"drydock"}`, call.Arguments)
	})

	t.Run("reasoning_effort arrives", func(t *testing.T) {
		_, before := readEffort(t)
		status, body := selfHostedChat(t, selfHostedKeyed, "say hello", map[string]any{"reasoning_effort": "low"})
		require.Equal(t, http.StatusOK, status, body)
		_, after := readEffort(t)
		assert.Equal(t, before.Requests+1, after.Requests, "reasoning_effort.requests")
		assert.Equal(t, effortLast{Model: selfHostedKeyedUpstream, Effort: "low"}, after.Last)
	})

	t.Run("a caller's Authorization never reaches the server", testSelfHostedAuthorization)

	// The models admit a chat completion only. Without that rule the gateway translates these formats and sends
	// them on.
	t.Run("other model paths are refused", func(t *testing.T) {
		for model := range served {
			for _, f := range inboundFormats() {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/stream=%t", model, f.name, stream), func(t *testing.T) {
						before := readSelfHostedStats(t)
						got := f.send(t, model, stream, false)
						assert.Equal(t, http.StatusForbidden, got.status, got.body)
						assert.Contains(t, got.body, "model_authorization_denied")
						assert.Equal(t, before, readSelfHostedStats(t), "the request must not reach the mock")
					})
				}
			}
		}
	})

	t.Run("the server's refusals reach the caller with their status", func(t *testing.T) {
		// The mock injects 429 and 503 itself; it has no 400 fault, and answers a marker that asks for one with a
		// 400 of its own. No retry is set, so each request arrives once.
		for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				before := readSelfHostedStats(t).Models[selfHostedKeyedUpstream]
				got, body := selfHostedChat(t, selfHostedKeyed, statusFault(status, 3), nil)
				assert.Equal(t, status, got, body)
				assert.Equal(t, before+1, readSelfHostedStats(t).Models[selfHostedKeyedUpstream], "the refusal is the server's")
			})
		}
	})

	t.Run("sample answers a task and prepare_invoke shows the provider", func(t *testing.T) {
		assert.Equal(t, "kagent-default "+selfHostedKeyless, agentHarnessAndModel(t, "sample"))
		waitAgentReady(t, "sample")
		waitFilterRollout(t)

		before := readSelfHostedStats(t)
		task := runTask(t, "sample", "say hello through a self-hosted model")
		require.Equal(t, 0, task.code, "task failed\nstdout: %s\nstderr: %s", task.stdout, task.stderr)
		assert.Contains(t, task.combined(), fmt.Sprintf(markerFmt, selfHostedKeylessUpstream))
		after := readSelfHostedStats(t)
		assert.GreaterOrEqual(t, after.Models[selfHostedKeylessUpstream], before.Models[selfHostedKeylessUpstream]+1,
			"the task's model call reaches the mock")
		assert.NotContains(t, after.Authorization, selfHostedKeylessUpstream, "the harness's own header must not arrive")

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		receipt := newGatewayCaller(t).prepareCall(ctx, map[string]any{"agent": agentArgOf("sample"), "message": "say hello"})
		assert.Equal(t, selfHostedKeyless, receipt.Model)
		assert.Equal(t, "selfhosted", receipt.Provider)
	})

	// The Secret is looked up before anything is changed, so the release and its models stay as the first apply
	// left them.
	t.Run("a key Secret that does not exist is refused with nothing changed", func(t *testing.T) {
		require.Empty(t, kubectl(t, "-n", nsInference, "get", "secret", selfHostedAbsentRef, "--ignore-not-found", "-o", "name"))
		_, revision := releaseStatus(t)
		got := runSelfHostedProfile(t, 8*time.Minute, withAbsent)
		assert.Equal(t, 2, got.code, "stdout: %s\nstderr: %s", got.stdout, got.stderr)
		assert.Contains(t, got.combined(), "error: the Secret "+selfHostedAbsentRef+
			", which a selfhosted provider names, does not exist in namespace "+nsInference)
		assert.Contains(t, got.combined(), "nothing was changed")
		_, after := releaseStatus(t)
		assert.Equal(t, revision, after, "a refused profile must not add a release revision")
		assert.Empty(t, kubectl(t, "-n", nsInference, "get", "agentgatewaymodel", selfHostedAbsent, "--ignore-not-found", "-o", "name"))
	})

	t.Run("applying mock with no file removes the models", func(t *testing.T) {
		got := runProfile(t, 8*time.Minute, mockEnv(t), "mock")
		require.Equal(t, 0, got.code, "profile.sh mock failed\nstdout: %s\nstderr: %s", got.stdout, got.stderr)
		assertRemoved(t, got.combined(), "models", selfHostedKeyed, selfHostedKeyless)
		assertNoneRemoved(t, got.combined(), "agents")
		for _, model := range []string{selfHostedKeyless, selfHostedKeyed} {
			assert.Empty(t, kubectl(t, "-n", nsInference, "get", "agentgatewaymodel", model, "--ignore-not-found", "-o", "name"))
			assert.Empty(t, kubectl(t, "-n", nsKagent, "get", "modelconfig", model, "--ignore-not-found", "-o", "name"))
		}
		for model := range served {
			eventually(t, 2*time.Minute, 2*time.Second, "the gateway no longer serves "+model, func() (bool, string) {
				status, body := chat(t, model, false)
				return status == http.StatusNotFound && strings.Contains(body, "model_not_found"), fmt.Sprintf("%d %s", status, body)
			})
		}
	})
}

// testSelfHostedAuthorization sends each model a request that carries the caller's own Authorization header. The
// API server's proxy removes that header, so the requests go through port-forwards.
func testSelfHostedAuthorization(t *testing.T) {
	forward := func(service string) string { return startPortForward(t, nsInference, "svc/"+service, 8080) }
	gateway, mock := forward("inference-gateway"), forward("mock-llm")
	ask := func(t *testing.T, base, model string) {
		t.Helper()
		got := send(t, http.MethodPost, base+"/v1/chat/completions", selfHostedCallerBearer,
			map[string]string{"Content-Type": "application/json"}, string(mustJSON(t, map[string]any{
				"model": model, "messages": []map[string]string{{"role": "user", "content": "say hello"}},
			})))
		require.Equal(t, http.StatusOK, got.status, got.body)
	}

	// Without this, a forward that dropped the header would pass the keyless case.
	require.True(t, t.Run("control: straight to the mock the header is counted", func(t *testing.T) {
		before := readSelfHostedStats(t).Authorization[selfHostedControlModel].Other
		ask(t, mock, selfHostedControlModel)
		assert.Equal(t, before+1, readSelfHostedStats(t).Authorization[selfHostedControlModel].Other)
	}))

	t.Run("no key: no header arrives", func(t *testing.T) {
		before := readSelfHostedStats(t)
		ask(t, gateway, selfHostedKeyless)
		after := readSelfHostedStats(t)
		assert.Equal(t, before.Models[selfHostedKeylessUpstream]+1, after.Models[selfHostedKeylessUpstream])
		assert.NotContains(t, after.Authorization, selfHostedKeylessUpstream)
	})

	t.Run("with a key: only the Secret's value arrives", func(t *testing.T) {
		before := readSelfHostedStats(t).Authorization[selfHostedKeyedUpstream]
		ask(t, gateway, selfHostedKeyed)
		after := readSelfHostedStats(t).Authorization[selfHostedKeyedUpstream]
		assert.Equal(t, before.Marker+1, after.Marker, "marker")
		assert.Zero(t, after.Other, "other: no request to this model may carry anything else")
	})
}

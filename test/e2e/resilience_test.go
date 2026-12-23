//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// policyName is the AgentgatewayPolicy the chart renders for the inference.timeouts and
	// inference.retry values.
	policyName = "inference-gateway"
	// policyResource is how kubectl prints it.
	policyResource = "agentgatewaypolicy.agentgateway.dev/" + policyName
	// faultMarker starts every fault the mock injects (internal/mockllm).
	faultMarker = "DRYDOCK-MOCK-FAULT"
	// requestTimeout is timeouts.request in charts/testdata/overlay/resilience.yaml.
	requestTimeout = 2 * time.Second
	// recommendedBackoff is inference.retry.backoff in charts/testdata/overlay/rate-limit.yaml, the setting
	// docs/resilience.md recommends.
	recommendedBackoff = 15 * time.Second
	// celProbe is a policy name the dry run uses, so it can never collide with the rendered one.
	celProbe = "e2e-cel-check"
)

// faultReply is what one request carrying a fault marker came back with.
type faultReply struct {
	status  int
	body    string
	elapsed time.Duration
	// calls is how many chat completions the mock counted for this one request.
	calls int
}

// faultChat posts one chat completion whose last message is the marker and reports the status, how
// long the gateway took and how many requests reached the mock. A retry shows as calls of 2.
func faultChat(t testing.TB, marker string) faultReply {
	t.Helper()
	before := readStats(t)
	req := map[string]any{
		"model":    models[0],
		"messages": []map[string]string{{"role": "user", "content": marker}},
	}
	start := time.Now()
	status, body := httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), mustJSON(t, req))
	elapsed := time.Since(start)
	return faultReply{status: status, body: body, elapsed: elapsed, calls: readStats(t).ChatCompletions - before.ChatCompletions}
}

func statusFault(status, until int) string {
	return fmt.Sprintf("%s status=%d until=%d", faultMarker, status, until)
}

func delayFault(seconds int) string {
	return fmt.Sprintf("%s delay=%ds", faultMarker, seconds)
}

func policyNames(t testing.TB) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", nsInference, "get", "agentgatewaypolicy", "-o", "name"))
}

// conditionGroup is one entry of a policy's status.ancestors (or status.parents, which some CRD
// versions use): the conditions the controller wrote for one object the policy attaches to.
type conditionGroup struct {
	Conditions []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	} `json:"conditions"`
}

func (g conditionGroup) isTrue(condType string) bool {
	for _, c := range g.Conditions {
		if c.Type == condType {
			return c.Status == "True"
		}
	}
	return false
}

// policyAttached reports whether the rendered policy is Accepted and Attached in status.ancestors (or
// status.parents, which some CRD versions use).
func policyAttached(t testing.TB) (bool, string) {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", nsInference, "get", policyResource, "-o", "json")
	if res.code != 0 {
		return false, strings.TrimSpace(res.stderr)
	}
	var doc struct {
		Status struct {
			Ancestors []conditionGroup `json:"ancestors"`
			Parents   []conditionGroup `json:"parents"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &doc); err != nil {
		return false, err.Error()
	}
	groups := append([]conditionGroup{}, doc.Status.Ancestors...)
	groups = append(groups, doc.Status.Parents...)
	for _, g := range groups {
		if g.isTrue("Accepted") && g.isTrue("Attached") {
			return true, ""
		}
	}
	return false, fmt.Sprintf("%d status entries, none Accepted and Attached", len(groups))
}

// restoreReleaseAfter registers a cleanup that puts the mock release back whatever the test did, so
// a failure cannot leave the policy installed for later tests. Call it before the first change.
func restoreReleaseAfter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if res := run(t, 5*time.Minute, "helm", resetMockValues(t)...); res.code != 0 {
			t.Errorf("resetting the release values failed (exit %d):\n%s", res.code, res.combined())
		}
		waitGatewayMock(t)
		assert.Empty(t, policyNames(t), "no AgentgatewayPolicy may be left behind")
		assertModelsPointAtMock(t)
	})
}

// resilienceFixture is the overlay that turns the opt-in policy on: request 2s, responseIdle 30s,
// one retry after 100ms, codes 429, 503 and 529.
func resilienceFixture(t testing.TB) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), "charts", "testdata", "overlay", "resilience.yaml")
	require.FileExists(t, path)
	return path
}

// TestInferenceResilience proves on a live gateway that the opt-in inference policy retries and times
// out as documented, and that it is off by default. The subtests are ordered: each builds on the one
// before. The mock counts every request it receives, so a delta of 1 is one call and 2 is one retry.
func TestInferenceResilience(t *testing.T) {
	baseline(t)
	// Cleanups run last in, first out. The restore goes in first, before any change to the release, so it
	// runs last: failDiag, registered after it, dumps the cluster while the policy is still installed.
	restoreReleaseAfter(t)
	failDiag(t)

	t.Run("default install has no policy", func(t *testing.T) {
		assert.Empty(t, policyNames(t))
	})

	t.Run("a listed code is not retried by default", func(t *testing.T) {
		r := faultChat(t, statusFault(http.StatusServiceUnavailable, 1))
		t.Logf("status %d", r.status)
		assert.NotEqual(t, http.StatusOK, r.status, "the marker and its status must pass through the gateway: %s", r.body)
		assert.Equal(t, 1, r.calls, "no policy means no hidden retry")
	})

	modelsBefore := generations(t, nsInference, modelResources("agentgatewaymodel"))

	require.True(t, t.Run("turn the policy on", func(t *testing.T) {
		helm(t, append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
			"-f", resilienceFixture(t)}, installFlags()...)...)
		assert.Equal(t, []string{policyResource}, policyNames(t))
		eventually(t, 2*time.Minute, 2*time.Second, "policy Accepted and Attached", func() (bool, string) {
			return policyAttached(t)
		})
	}), "the policy must be installed before the retry steps mean anything")

	t.Run("a listed code is retried once", func(t *testing.T) {
		var got faultReply
		// The data plane picks the policy up slightly after its status turns Accepted, so early
		// probes still see no retry. Only the first success is judged below.
		eventually(t, 2*time.Minute, 2*time.Second, "503 is retried and then answered", func() (bool, string) {
			got = faultChat(t, statusFault(http.StatusServiceUnavailable, 1))
			return got.status == http.StatusOK && got.calls == 2, fmt.Sprintf("status %d, %d calls", got.status, got.calls)
		})
		assert.Equal(t, http.StatusOK, got.status, got.body)
		assert.Equal(t, 2, got.calls, "one first call and one retry")
	})

	t.Run("the retry cap holds", func(t *testing.T) {
		r := faultChat(t, statusFault(http.StatusServiceUnavailable, 3))
		assert.NotEqual(t, http.StatusOK, r.status, r.body)
		assert.Equal(t, 2, r.calls, "attempts is 1, so a third call must not happen")
	})

	t.Run("an unlisted code is not retried", func(t *testing.T) {
		r := faultChat(t, statusFault(http.StatusInternalServerError, 1))
		assert.NotEqual(t, http.StatusOK, r.status, r.body)
		assert.Equal(t, 1, r.calls, "500 is not in codes")
	})

	t.Run("the request timeout answers 504 and is not retried", func(t *testing.T) {
		const mockDelay = 5
		before := readStats(t)
		r := faultChat(t, delayFault(mockDelay))
		assert.Equal(t, http.StatusGatewayTimeout, r.status, r.body)
		assert.Less(t, r.elapsed, mockDelay*time.Second, "the gateway must give up after %s, not wait for the mock", requestTimeout)
		// A retry would reach the mock within the backoff; wait past the mock's own delay to be sure none comes.
		time.Sleep((mockDelay + 1) * time.Second)
		assert.Equal(t, 1, readStats(t).ChatCompletions-before.ChatCompletions, "a timeout is never retried")
	})

	t.Run("ordinary traffic still works", func(t *testing.T) {
		for _, model := range models {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t", model, stream), func(t *testing.T) {
					status, body := chat(t, model, stream)
					require.Equal(t, http.StatusOK, status, body)
					assert.Equal(t, fmt.Sprintf(markerFmt, model), chatContent(t, body, stream))
				})
			}
		}
	})

	t.Run("the policy changed no model", func(t *testing.T) {
		assert.Equal(t, modelsBefore, generations(t, nsInference, modelResources("agentgatewaymodel")))
		assertKagentUnchanged(t)
	})

	t.Run("an empty timeouts block is refused by the API server", func(t *testing.T) {
		policy := func(timeouts string) string {
			return "apiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayPolicy\nmetadata:\n  name: " + celProbe +
				"\n  namespace: " + nsInference + "\nspec:\n  targetRefs:\n    - group: gateway.networking.k8s.io\n" +
				"      kind: Gateway\n      name: inference-gateway\n  traffic:\n    timeouts: " + timeouts + "\n"
		}
		dryRun := func(manifest string) cmdResult {
			return runIn(t, time.Minute, cmdEnv(t), manifest,
				"kubectl", "apply", "--server-side", "--dry-run=server", "-f", "-")
		}

		// The control proves the manifest is otherwise valid, so the refusal below is the empty block.
		ok := dryRun(policy(`{request: "10s"}`))
		require.Equal(t, 0, ok.code, "control must be admitted\nstdout: %s\nstderr: %s", ok.stdout, ok.stderr)
		assert.Contains(t, ok.stdout, "agentgatewaypolicy.agentgateway.dev/"+celProbe+" "+admitted)

		bad := dryRun(policy("{}"))
		assert.NotEqual(t, 0, bad.code, "traffic.timeouts: {} must be refused\nstdout: %s", bad.stdout)
		assert.Contains(t, bad.combined(), "timeouts")
		assert.Equal(t, []string{policyResource}, policyNames(t), "a dry run must persist nothing")
	})

	t.Run("turning it off the documented way removes the policy", func(t *testing.T) {
		helm(t, append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
			"--set", "inference=null"}, installFlags()...)...)
		eventually(t, 2*time.Minute, 2*time.Second, "policy deleted", func() (bool, string) {
			names := policyNames(t)
			return len(names) == 0, strings.Join(names, ",")
		})
		var got faultReply
		eventually(t, 2*time.Minute, 2*time.Second, "gateway stops retrying", func() (bool, string) {
			got = faultChat(t, statusFault(http.StatusServiceUnavailable, 1))
			return got.status != http.StatusOK && got.calls == 1, fmt.Sprintf("status %d, %d calls", got.status, got.calls)
		})
		assert.NotEqual(t, http.StatusOK, got.status, got.body)
		assert.Equal(t, 1, got.calls, "back to no hidden retry")
		assert.Equal(t, modelsBefore, generations(t, nsInference, modelResources("agentgatewaymodel")))
	})
}

// retryAfterFault is statusFault whose refusals carry Retry-After: seconds. The mock takes it for 429 and 503.
func retryAfterFault(status, until, seconds int) string {
	return fmt.Sprintf("%s retry-after=%d", statusFault(status, until), seconds)
}

// midstreamFault makes the mock break a streamed answer off after its first chunk.
const midstreamFault = faultMarker + " midstream"

// directFault posts one chat completion for model whose last message is the marker, and returns the
// gateway's answer, headers included, and how many requests for that model reached the mock.
func directFault(t testing.TB, model, marker string) (httpResult, int) {
	t.Helper()
	before := readStats(t).Models[model]
	res := send(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), "",
		map[string]string{"Content-Type": "application/json"}, string(mustJSON(t, map[string]any{
			"model":    model,
			"messages": []map[string]string{{"role": "user", "content": marker}},
		})))
	return res, readStats(t).Models[model] - before
}

// brokenStream posts one streamed chat completion that the mock breaks off, and returns the status and
// whatever arrived. The read may end in an error, which is the point, so it is logged and not required.
func brokenStream(t testing.TB, model string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"),
		strings.NewReader(string(mustJSON(t, map[string]any{
			"model": model, "stream": true,
			"messages": []map[string]string{{"role": "user", "content": midstreamFault}},
		}))))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	t.Logf("the broken stream ended with %v after %d bytes", err, len(body))
	return resp.StatusCode, string(body)
}

// sentTask is how one message to the sample agent ended.
type sentTask struct {
	state   string
	elapsed time.Duration
}

// sendTask sends message to the sample agent in a new session through the orchestration gateway and waits for
// the task to end. It sends once: nothing here resends.
func sendTask(t *testing.T, message string) sentTask {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), failTimeout)
	defer cancel()
	caller := newGatewayCaller(t)
	start := time.Now()
	res := caller.call(ctx, "invoke_agent", map[string]any{"agent": agentArgOf("sample"), "message": message})
	elapsed := time.Since(start)
	session := decodeAs[taskHandle](t, res).SessionID
	require.NotEmpty(t, session, "%q", toolText(res))
	tasks := decodeSuccess[struct {
		Tasks []struct {
			State string `json:"state"`
		} `json:"tasks"`
	}](t, caller.call(ctx, "list_tasks", map[string]any{"session_id": session})).Tasks
	require.Len(t, tasks, 1, "one message, one task")
	t.Logf("%q ended %s after %s", message, tasks[0].State, elapsed.Round(time.Second))
	return sentTask{state: tasks[0].State, elapsed: elapsed}
}

// installPolicy upgrades the release with the given value flags and waits until the policy is attached.
func installPolicy(t *testing.T, values ...string) {
	t.Helper()
	args := append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values"}, values...)
	helm(t, append(args, installFlags()...)...)
	assert.Equal(t, []string{policyResource}, policyNames(t))
	eventually(t, 2*time.Minute, 2*time.Second, "policy Accepted and Attached", func() (bool, string) {
		return policyAttached(t)
	})
}

// waitFault waits until the gateway answers marker with this many calls to the mock, which shows that the data
// plane runs the policy just installed. A 500 probe answers at once under either setting used here.
func waitFault(t *testing.T, marker string, calls int) {
	t.Helper()
	eventually(t, 2*time.Minute, 2*time.Second, "the gateway picks the policy up", func() (bool, string) {
		got := faultChat(t, marker)
		return got.calls == calls, fmt.Sprintf("status %d, %d calls, want %d", got.status, got.calls, calls)
	})
}

// TestRefusedModelCalls proves on the live path (actor, egress, gateway, mock) what happens to an agent task
// when the provider refuses a model call: the harness alone tries three times and honours Retry-After, the
// recommended retry carries a task over two refusals, the tries are bounded, and nothing is retried once an
// answer has begun. TestOrchestratorLabelsRefusedModelCall pins the three tries themselves, with no policy. The
// steps are ordered by the policy they need: none, a short backoff, then the recommended one.
func TestRefusedModelCalls(t *testing.T) {
	baseline(t)
	restoreReleaseAfter(t)
	failDiag(t)
	require.Empty(t, policyNames(t))
	agentModel, directModel := models[0], models[2]
	rateLimit := filepath.Join(repoRoot(t), "charts", "testdata", "overlay", "rate-limit.yaml")

	t.Run("Retry-After passes the gateway with no policy", func(t *testing.T) {
		res, calls := directFault(t, directModel, retryAfterFault(http.StatusTooManyRequests, 1, 7))
		assert.Equal(t, http.StatusTooManyRequests, res.status, res.body)
		assert.Equal(t, "7", res.header.Get("Retry-After"))
		assert.Equal(t, 1, calls)
	})

	t.Run("the harness waits as long as Retry-After says", func(t *testing.T) {
		before := settledStats(t)
		got := sendTask(t, retryAfterFault(http.StatusTooManyRequests, 1, 5))
		assert.Equal(t, "TASK_STATE_FAILED", got.state)
		// Two waits of 5 seconds, against about 1.5 seconds in total with no header.
		assert.GreaterOrEqual(t, got.elapsed, 9*time.Second)
		assert.Equal(t, 3, modelCalls(before, settledStats(t)))
	})

	require.True(t, t.Run("turn on two retries with a short backoff", func(t *testing.T) {
		installPolicy(t, "-f", rateLimit, "--set", "inference.retry.backoff=100ms",
			"--set", "inference.retry.codes={429,500,503,529}")
		waitFault(t, statusFault(http.StatusInternalServerError, 2), 3)
	}))

	t.Run("Retry-After is still on the last refusal after the retries", func(t *testing.T) {
		res, calls := directFault(t, directModel, retryAfterFault(http.StatusTooManyRequests, 3, 7))
		assert.Equal(t, http.StatusTooManyRequests, res.status, res.body)
		assert.Equal(t, "7", res.header.Get("Retry-After"))
		assert.Equal(t, 3, calls, "one call and two retries")
	})

	t.Run("a refusal that lasts ends the task after nine calls", func(t *testing.T) {
		before := settledStats(t)
		got := sendTask(t, statusFault(http.StatusTooManyRequests, 3))
		assert.Equal(t, "TASK_STATE_FAILED", got.state)
		assert.Equal(t, 9, modelCalls(before, readStats(t)), "three tries of the harness, three of the gateway in each")
		time.Sleep(10 * time.Second)
		assert.Equal(t, 9, modelCalls(before, readStats(t)), "nothing is sent after the task has failed")
	})

	require.True(t, t.Run("turn on the recommended retry", func(t *testing.T) {
		installPolicy(t, "-f", rateLimit)
		// 500 is not in the recommended codes, so one call means the short policy is gone.
		waitFault(t, statusFault(http.StatusInternalServerError, 1), 1)
	}))

	// The cases of this group run at once. The two tasks share one counter: each completes only after at
	// least three and two calls, so five in total means exactly that many each.
	before := settledStats(t)
	require.True(t, t.Run("refusals before any output are waited out", func(t *testing.T) {
		t.Run("two 429s", func(t *testing.T) {
			t.Parallel()
			got := sendTask(t, statusFault(http.StatusTooManyRequests, 2))
			assert.Equal(t, "TASK_STATE_COMPLETED", got.state)
			assert.GreaterOrEqual(t, got.elapsed, 2*recommendedBackoff)
		})
		t.Run("one 503", func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, "TASK_STATE_COMPLETED", sendTask(t, statusFault(http.StatusServiceUnavailable, 1)).state)
		})
		t.Run("a direct stream broken off is not retried", func(t *testing.T) {
			t.Parallel()
			start := readStats(t).Models[directModel]
			status, body := brokenStream(t, directModel)
			assert.Equal(t, http.StatusOK, status, body)
			assert.NotContains(t, body, "[DONE]", "the answer must not look complete")
			assert.Equal(t, 1, readStats(t).Models[directModel]-start)
		})
	}))
	after := settledStats(t)
	assert.Equal(t, 5, after.Models[agentModel]-before.Models[agentModel], "three calls for the 429s and two for the 503")

	t.Run("a task whose answer breaks off is not retried", func(t *testing.T) {
		before := settledStats(t)
		got := sendTask(t, midstreamFault)
		assert.Equal(t, "TASK_STATE_FAILED", got.state)
		assert.Equal(t, 1, modelCalls(before, settledStats(t)))
	})
}

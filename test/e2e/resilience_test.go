//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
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

// policyNames lists the AgentgatewayPolicy objects in the inference namespace.
func policyNames(t testing.TB) []string {
	t.Helper()
	return strings.Fields(kubectl(t, "-n", nsInference, "get", "agentgatewaypolicy", "-o", "name"))
}

// conditionGroup is one entry of a policy's status.ancestors (or parents): the conditions the
// controller wrote for one object the policy attaches to.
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

// policyAttached reports whether the rendered policy is Accepted and Attached for a target. The
// object is read as JSON and both status.ancestors and status.parents are accepted, since the exact
// field depends on the CRD version.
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

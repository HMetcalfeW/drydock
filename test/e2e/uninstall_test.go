//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// uninstallEnv opts in to TestControllerPolicySurvivesChartUninstall, which destroys the release.
	// hack/orchestration-kind.sh sets it in shard cluster, whose cluster is deleted next.
	uninstallEnv = "DRYDOCK_E2E_UNINSTALL"

	// basePolicy is the deny-all policy make install applies; chartPolicy is the chart's, which adds the peers.
	basePolicy  = "networkpolicy/kagent-controller-base"
	chartPolicy = "networkpolicy/kagent-controller"

	// uninstallOutsideProbe and uninstallFilterProbe are this test's own probe pods.
	uninstallOutsideProbe = "drydock-e2e-uprobe"
	uninstallFilterProbe  = "drydock-e2e-uprobe-filter"

	// uninstallWatch is how long the controller is probed once the chart's policy is gone, a round about every
	// uninstallPause: the dataplane applies a deletion some time after the API server has it.
	uninstallWatch = 30 * time.Second
	uninstallPause = 3 * time.Second

	controllerSelector = "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller"
)

var controllerLabels = map[string]string{"app.kubernetes.io/name": "kagent", "app.kubernetes.io/component": "controller"}

// assertBasePolicy checks the object make install leaves in place. Its checks are assertions, so that on a
// cluster without it the test still goes on to report what reaches the controller.
func assertBasePolicy(t *testing.T) {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "--ignore-not-found", "-o", "json", basePolicy)
	require.Zero(t, res.code, res.combined())
	if !assert.NotEmpty(t, strings.TrimSpace(res.stdout), "%s must exist in namespace %s", basePolicy, nsKagent) {
		return
	}
	var policy struct {
		Metadata struct {
			CreationTimestamp time.Time `json:"creationTimestamp"`
		} `json:"metadata"`
		Spec struct {
			PodSelector struct {
				MatchLabels      map[string]string `json:"matchLabels"`
				MatchExpressions []any             `json:"matchExpressions"`
			} `json:"podSelector"`
			PolicyTypes []string `json:"policyTypes"`
			Ingress     []any    `json:"ingress"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &policy))
	assert.Equal(t, controllerLabels, policy.Spec.PodSelector.MatchLabels, "%s selects the controller", basePolicy)
	assert.Empty(t, policy.Spec.PodSelector.MatchExpressions, "%s selects the controller by its labels alone", basePolicy)
	assert.Equal(t, []string{"Ingress"}, policy.Spec.PolicyTypes, "%s restricts ingress only", basePolicy)
	assert.Empty(t, policy.Spec.Ingress, "%s admits no peer: peers belong in the chart's policy", basePolicy)

	selected := make([]string, 0, len(policy.Spec.PodSelector.MatchLabels))
	for k, v := range policy.Spec.PodSelector.MatchLabels {
		selected = append(selected, k+"="+v)
	}
	pods := kubectl(t, "-n", nsKagent, "get", "pods", "-l", strings.Join(selected, ","),
		"--field-selector=status.phase=Running", "-o", "name")
	assert.Contains(t, pods, "pod/kagent-controller-", "%s must select the running controller pod", basePolicy)

	installed, err := time.Parse(time.RFC3339, jsonValue(t, nsKagent, "deploy/kagent-controller", "{.metadata.creationTimestamp}"))
	require.NoError(t, err)
	assert.False(t, policy.Metadata.CreationTimestamp.After(installed),
		"%s (created %s) must be applied before kagent's controller (created %s)", basePolicy, policy.Metadata.CreationTimestamp, installed)
}

// objectExists reports whether resource, a kind/name in kagent, exists.
func objectExists(t testing.TB, resource string) bool {
	t.Helper()
	return strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "--ignore-not-found", "-o", "name", resource)) != ""
}

// TestControllerPolicySurvivesChartUninstall checks that the kagent controller keeps an ingress NetworkPolicy
// when the drydock release, which holds the policy that admits its peers, is uninstalled while kagent runs.
// Before the uninstall a pod labelled as the orchestration filter reaches 8083, which proves the probe reports
// an open port; after it neither that pod nor a pod in default does. It runs only where DRYDOCK_E2E_UNINSTALL
// is true, and nothing is restored afterwards.
func TestControllerPolicySurvivesChartUninstall(t *testing.T) {
	if os.Getenv(uninstallEnv) != "true" {
		t.Skipf("set %s=true to run it: it uninstalls the drydock release, which `make profile` and then "+
			"`make orchestration` restore", uninstallEnv)
	}
	failDiag(t)
	assertBasePolicy(t)

	require.True(t, readOrchestrationRelease(t).Enabled,
		"the release must have orchestration enabled: its filter peer is the positive control")
	image := jsonValue(t, nsKagent, "deploy/kagent-postgresql", "{.spec.template.spec.containers[0].image}")
	startProbePod(t, "default", uninstallOutsideProbe, image, nil)
	startProbePod(t, nsKagent, uninstallFilterProbe, image, map[string]string{filterLabel: filterLabelValue})

	apiIP := jsonValue(t, "default", "svc/kubernetes", "{.spec.clusterIP}")
	svcIP := jsonValue(t, nsKagent, "svc/kagent-controller", "{.spec.clusterIP}")
	podIP := strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "pods", "-l", controllerSelector,
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].status.podIP}"))
	require.NotEmpty(t, svcIP)
	require.NotEmpty(t, podIP)

	const api, bySvc, byPod = "control:api", "controller by Service address", "controller by pod address"
	probes := []probeTarget{
		{key: api, host: apiIP, port: 443},
		{key: bySvc, host: svcIP, port: 8083},
		{key: byPod, host: podIP, port: 8083},
	}
	round := func(label string) (outside, filter map[string]bool) {
		t.Helper()
		outside = probeConnectBatchFrom(t, "default", uninstallOutsideProbe, probes)
		filter = probeConnectBatchFrom(t, nsKagent, uninstallFilterProbe, probes)
		for _, from := range []struct {
			name      string
			reachable map[string]bool
		}{{"default", outside}, {"the filter-labelled pod", filter}} {
			t.Logf("probe %s, from %s, reachable: API Service=%t, controller by Service=%t, by pod=%t",
				label, from.name, from.reachable[api], from.reachable[bySvc], from.reachable[byPod])
		}
		return outside, filter
	}

	// The positive control is retried: the dataplane may not have seen the new probe pod's address yet.
	var outside map[string]bool
	eventually(t, 30*time.Second, 2*time.Second, "the filter-labelled pod reaches the controller before the uninstall",
		func() (bool, string) {
			var filter map[string]bool
			outside, filter = round("before the uninstall")
			return filter[api] && filter[bySvc] && filter[byPod], fmt.Sprint(filter)
		})
	require.True(t, outside[api], "control: the probe in default must reach the Kubernetes API Service")
	assert.False(t, outside[bySvc], "before the uninstall: %s must be blocked from default", bySvc)
	assert.False(t, outside[byPod], "before the uninstall: %s must be blocked from default", byPod)

	start := time.Now()
	res := run(t, 5*time.Minute, "helm", "uninstall", release, "-n", nsInference, "--timeout", "5m")
	t.Logf("helm uninstall ended after %s with exit %d\n%s", time.Since(start).Round(time.Second), res.code, res.combined())
	require.Zero(t, res.code, "helm uninstall")
	eventually(t, 2*time.Minute, time.Second, chartPolicy+" is gone", func() (bool, string) {
		return !objectExists(t, chartPolicy), "it still exists"
	})
	gone := time.Now()
	t.Logf("%s was gone %s after helm uninstall started", chartPolicy, gone.Sub(start).Round(time.Second))
	assert.True(t, objectExists(t, basePolicy), "%s must survive the uninstall", basePolicy)

	// A port-forward bypasses NetworkPolicy, so an answer here makes a blocked probe the policy's doing.
	base := startPortForward(t, nsKagent, "svc/kagent-controller", 8083)
	answer := send(t, http.MethodPost, base+"/mcp", "", mcpHeaders, mcpInitialize)
	assert.Equal(t, http.StatusUnauthorized, answer.status, "the controller must still listen: %s", answer.body)

	for n := 1; ; n++ {
		age := time.Since(gone)
		label := fmt.Sprintf("round %d, %s after the chart's policy was gone", n, age.Round(time.Second))
		outside, filter := round(label)
		assert.True(t, outside[api], "%s: the probe in default must reach the Kubernetes API Service", label)
		assert.False(t, outside[bySvc], "%s: %s must be blocked from default", label, bySvc)
		assert.False(t, outside[byPod], "%s: %s must be blocked from default", label, byPod)
		assert.True(t, filter[api], "%s: the filter-labelled pod must reach the Kubernetes API Service", label)
		if age >= uninstallWatch {
			assert.False(t, filter[bySvc], "%s: %s must be blocked from the filter-labelled pod", label, bySvc)
			assert.False(t, filter[byPod], "%s: %s must be blocked from the filter-labelled pod", label, byPod)
			return
		}
		time.Sleep(uninstallPause)
	}
}

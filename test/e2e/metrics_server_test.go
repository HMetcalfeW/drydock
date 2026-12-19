//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nsKubeSystem       = "kube-system"
	metricsAPIService  = "apiservice/v1beta1.metrics.k8s.io"
	metricsAPIPath     = "/apis/metrics.k8s.io/v1beta1"
	metricsServerImage = "registry.k8s.io/metrics-server/metrics-server"
	kubeletInsecureTLS = "--kubelet-insecure-tls"
	metricsCPURequest  = "25m"
)

// metricsDeployment is the part of deployment/metrics-server the pin checks read.
type metricsDeployment struct {
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Name      string   `json:"name"`
					Image     string   `json:"image"`
					Args      []string `json:"args"`
					Resources struct {
						Requests map[string]string `json:"requests"`
					} `json:"resources"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// podMetricsList is the metrics.k8s.io/v1beta1 PodMetricsList an HPA reads.
type podMetricsList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Containers []struct {
			Name  string            `json:"name"`
			Usage map[string]string `json:"usage"`
		} `json:"containers"`
	} `json:"items"`
}

// metricsServerPins returns the pinned image reference from install/versions.env, failing with a
// clear message when a pin is missing.
func metricsServerPins(t testing.TB) string {
	t.Helper()
	pins := readVersionsEnv(t)
	version := pins["METRICS_SERVER_VERSION"]
	digest := pins["METRICS_SERVER_IMAGE_DIGEST"]
	require.NotEmpty(t, version, "METRICS_SERVER_VERSION is missing from install/versions.env")
	require.NotEmpty(t, digest, "METRICS_SERVER_IMAGE_DIGEST is missing from install/versions.env")
	return metricsServerImage + ":v" + version + "@" + digest
}

// servedPodMetrics reports whether the pod metrics list holds a container with a CPU and a memory usage.
func servedPodMetrics(body string) (bool, string) {
	var list podMetricsList
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		return false, "not JSON: " + err.Error()
	}
	for _, item := range list.Items {
		for _, c := range item.Containers {
			if c.Usage["cpu"] != "" && c.Usage["memory"] != "" {
				return true, ""
			}
		}
	}
	return false, "no container with cpu and memory usage in " + body
}

func TestMetricsServer(t *testing.T) {
	failDiag(t)

	wantImage := metricsServerPins(t)

	t.Run("APIService is Available", func(t *testing.T) {
		eventually(t, 2*time.Minute, 2*time.Second, metricsAPIService+" Available", func() (bool, string) {
			res := run(t, time.Minute, "kubectl", "get", metricsAPIService,
				"-o", "jsonpath={.status.conditions[?(@.type=='Available')].status}")
			if res.code != 0 {
				return false, res.combined()
			}
			got := strings.TrimSpace(res.stdout)
			return got == "True", "Available=" + got
		})
	})

	t.Run("pinned image, kubelet flag and CPU request", func(t *testing.T) {
		var deploy metricsDeployment
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKubeSystem, "get", "deployment/metrics-server", "-o", "json")), &deploy))
		require.Len(t, deploy.Spec.Template.Spec.Containers, 1, "metrics-server must have one container")
		c := deploy.Spec.Template.Spec.Containers[0]
		assert.Equal(t, wantImage, c.Image, "image must be the tag and digest pinned in install/versions.env")
		flags := 0
		for _, arg := range c.Args {
			if arg == kubeletInsecureTLS {
				flags++
			}
		}
		assert.Equal(t, 1, flags, "%s must appear exactly once in %v", kubeletInsecureTLS, c.Args)
		assert.Equal(t, metricsCPURequest, c.Resources.Requests["cpu"], "cpu request")
	})

	t.Run("pod meets PSA restricted", func(t *testing.T) {
		pods := runningPods(t, nsKubeSystem, "k8s-app=metrics-server")
		for _, pod := range pods {
			name := pod.Metadata.Name
			assert.False(t, pod.Spec.HostNetwork, "pod %s hostNetwork", name)
			assert.False(t, pod.Spec.HostPID, "pod %s hostPID", name)
			assert.False(t, pod.Spec.HostIPC, "pod %s hostIPC", name)
			for _, c := range pod.Spec.InitContainers {
				assertPSARestrictedContainer(t, name, c)
			}
			require.Len(t, pod.Spec.Containers, 1, "pod %s expected one container", name)
			// Upstream sets the fields on the container, not the pod, which satisfies the standard.
			assertPSARestrictedContainer(t, name, pod.Spec.Containers[0])
		}
		assertPSADryRunClean(t, nsKubeSystem, pods)
	})

	t.Run("metrics are served", func(t *testing.T) {
		eventually(t, 3*time.Minute, 5*time.Second, "kubectl top nodes and the pod metrics API return data", func() (bool, string) {
			top := run(t, time.Minute, "kubectl", "top", "nodes", "--no-headers")
			if top.code != 0 {
				return false, "top nodes: " + top.combined()
			}
			if strings.TrimSpace(top.stdout) == "" {
				return false, "top nodes printed no line"
			}
			raw := run(t, time.Minute, "kubectl", "get", "--raw", metricsAPIPath+"/namespaces/"+nsKubeSystem+"/pods")
			if raw.code != 0 {
				return false, "raw pod metrics: " + raw.combined()
			}
			return servedPodMetrics(raw.stdout)
		})
	})

	t.Run("gateway caller identity cannot read metrics", func(t *testing.T) {
		user := "--as=system:serviceaccount:" + nsKagent + ":drydock-orchestrator"
		// The groups a real token for this ServiceAccount carries, as hack/orchestration-kind.sh passes them.
		groups := []string{"--as-group=system:authenticated", "--as-group=system:serviceaccounts",
			"--as-group=system:serviceaccounts:" + nsKagent}
		cases := []struct {
			name string
			args []string
		}{
			{"get pods.metrics.k8s.io in kagent", []string{"-n", nsKagent, "auth", "can-i", "get", "pods.metrics.k8s.io"}},
			{"list nodes.metrics.k8s.io", []string{"auth", "can-i", "list", "nodes.metrics.k8s.io"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				args := append(append(tc.args, user), groups...)
				res := run(t, time.Minute, "kubectl", args...)
				assert.Equal(t, "no", strings.TrimSpace(res.stdout), res.combined())
			})
		}
	})
}

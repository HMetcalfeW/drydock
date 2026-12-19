//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nsAgentgateway      = "agentgateway-system"
	deployerClusterRole = "agentgateway-agentgateway-system-deployer"
	deployerRoleBinding = "agentgateway-write-role-agentgateway-system"
)

type e2eCapabilities struct {
	Add  []string `json:"add"`
	Drop []string `json:"drop"`
}

type e2eSeccompProfile struct {
	Type string `json:"type"`
}

type e2eSecurityContext struct {
	AllowPrivilegeEscalation *bool              `json:"allowPrivilegeEscalation"`
	Privileged               *bool              `json:"privileged"`
	ReadOnlyRootFilesystem   *bool              `json:"readOnlyRootFilesystem"`
	RunAsNonRoot             *bool              `json:"runAsNonRoot"`
	RunAsUser                *int64             `json:"runAsUser"`
	SeccompProfile           *e2eSeccompProfile `json:"seccompProfile"`
	Capabilities             *e2eCapabilities   `json:"capabilities"`
}

type e2ePodSecurityContext struct {
	RunAsNonRoot   *bool              `json:"runAsNonRoot"`
	RunAsUser      *int64             `json:"runAsUser"`
	SeccompProfile *e2eSeccompProfile `json:"seccompProfile"`
}

type e2eContainer struct {
	Name            string              `json:"name"`
	Image           string              `json:"image"`
	ImagePullPolicy string              `json:"imagePullPolicy"`
	SecurityContext *e2eSecurityContext `json:"securityContext"`
}

type e2ePodCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type e2ePod struct {
	Metadata struct {
		Name              string `json:"name"`
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		ServiceAccountName string                 `json:"serviceAccountName"`
		HostNetwork        bool                   `json:"hostNetwork"`
		HostPID            bool                   `json:"hostPID"`
		HostIPC            bool                   `json:"hostIPC"`
		SecurityContext    *e2ePodSecurityContext `json:"securityContext"`
		InitContainers     []e2eContainer         `json:"initContainers"`
		Containers         []e2eContainer         `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase      string            `json:"phase"`
		Conditions []e2ePodCondition `json:"conditions"`
	} `json:"status"`
}

type e2ePodList struct {
	Items []e2ePod `json:"items"`
}

type e2eRoleRef struct {
	APIGroup string `json:"apiGroup"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
}

type e2eSubject struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type e2eRoleBinding struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	RoleRef  e2eRoleRef   `json:"roleRef"`
	Subjects []e2eSubject `json:"subjects"`
}

func readVersionsEnv(t testing.TB) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "install", "versions.env"))
	require.NoError(t, err)
	pins := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		require.True(t, ok, "malformed line in install/versions.env: %q", line)
		pins[k] = v
	}
	return pins
}

func labelSelector(matchLabels map[string]string) string {
	keys := make([]string, 0, len(matchLabels))
	for k := range matchLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+matchLabels[k])
	}
	return strings.Join(parts, ",")
}

func podReady(pod e2ePod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == "Ready" && cond.Status == "True" {
			return true
		}
	}
	return false
}

func runningPods(t testing.TB, ns, selector string) []e2ePod {
	t.Helper()
	var active []e2ePod
	eventually(t, 2*time.Minute, 2*time.Second, fmt.Sprintf("Running Ready pods in %s matching %q", ns, selector), func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", ns, "get", "pods", "-l", selector, "-o", "json")
		if res.code != 0 {
			return false, res.combined()
		}
		var list e2ePodList
		if err := json.Unmarshal([]byte(res.stdout), &list); err != nil {
			return false, err.Error()
		}
		var found []e2ePod
		var states []string
		for _, pod := range list.Items {
			ready := podReady(pod)
			deleting := pod.Metadata.DeletionTimestamp != ""
			states = append(states, fmt.Sprintf("%s(phase=%s,ready=%t,deleting=%t)", pod.Metadata.Name, pod.Status.Phase, ready, deleting))
			if !deleting && pod.Status.Phase == "Running" && ready {
				found = append(found, pod)
			}
		}
		if len(found) == 0 {
			return false, "pods: " + strings.Join(states, ", ")
		}
		active = found
		return true, ""
	})
	return active
}

func controllerPods(t testing.TB) []e2ePod {
	t.Helper()
	var deploy struct {
		Spec struct {
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsAgentgateway, "get", "deployment/agentgateway", "-o", "json")), &deploy))
	require.NotEmpty(t, deploy.Spec.Selector.MatchLabels, "deployment/agentgateway has empty selector")
	return runningPods(t, nsAgentgateway, labelSelector(deploy.Spec.Selector.MatchLabels))
}

func assertPSARestrictedContainer(t testing.TB, podName string, c e2eContainer) {
	t.Helper()
	sc := c.SecurityContext
	require.NotNil(t, sc, "pod %s container %s missing securityContext", podName, c.Name)
	require.NotNil(t, sc.AllowPrivilegeEscalation, "pod %s container %s missing allowPrivilegeEscalation", podName, c.Name)
	assert.False(t, *sc.AllowPrivilegeEscalation, "pod %s container %s allowPrivilegeEscalation", podName, c.Name)
	require.NotNil(t, sc.ReadOnlyRootFilesystem, "pod %s container %s missing readOnlyRootFilesystem", podName, c.Name)
	assert.True(t, *sc.ReadOnlyRootFilesystem, "pod %s container %s readOnlyRootFilesystem", podName, c.Name)
	require.NotNil(t, sc.RunAsNonRoot, "pod %s container %s missing runAsNonRoot", podName, c.Name)
	assert.True(t, *sc.RunAsNonRoot, "pod %s container %s runAsNonRoot", podName, c.Name)
	assert.True(t, sc.RunAsUser == nil || *sc.RunAsUser != 0, "pod %s container %s runAsUser must not be 0", podName, c.Name)
	assert.True(t, sc.SeccompProfile == nil || sc.SeccompProfile.Type == "RuntimeDefault",
		"pod %s container %s seccompProfile.type must be RuntimeDefault when set", podName, c.Name)
	assert.True(t, sc.Privileged == nil || !*sc.Privileged, "pod %s container %s must not be privileged", podName, c.Name)
	require.NotNil(t, sc.Capabilities, "pod %s container %s missing capabilities", podName, c.Name)
	assert.Contains(t, sc.Capabilities.Drop, "ALL", "pod %s container %s must drop ALL capabilities", podName, c.Name)
	assert.Empty(t, sc.Capabilities.Add, "pod %s container %s must not add capabilities", podName, c.Name)
}

func assertPSARestrictedPod(t testing.TB, pod e2ePod, wantImage, wantPullPolicy string) {
	t.Helper()
	name := pod.Metadata.Name
	assert.False(t, pod.Spec.HostNetwork, "pod %s hostNetwork", name)
	assert.False(t, pod.Spec.HostPID, "pod %s hostPID", name)
	assert.False(t, pod.Spec.HostIPC, "pod %s hostIPC", name)

	psc := pod.Spec.SecurityContext
	require.NotNil(t, psc, "pod %s missing pod securityContext", name)
	require.NotNil(t, psc.RunAsNonRoot, "pod %s missing pod runAsNonRoot", name)
	assert.True(t, *psc.RunAsNonRoot, "pod %s pod runAsNonRoot", name)
	assert.True(t, psc.RunAsUser == nil || *psc.RunAsUser != 0, "pod %s pod runAsUser must not be 0", name)
	require.NotNil(t, psc.SeccompProfile, "pod %s missing seccompProfile", name)
	assert.Equal(t, "RuntimeDefault", psc.SeccompProfile.Type, "pod %s seccompProfile.type", name)

	for _, c := range pod.Spec.InitContainers {
		assertPSARestrictedContainer(t, name, c)
	}
	require.Len(t, pod.Spec.Containers, 1, "pod %s expected one container", name)
	c := pod.Spec.Containers[0]
	assert.Equal(t, wantImage, c.Image, "pod %s image", name)
	assert.Equal(t, wantPullPolicy, c.ImagePullPolicy, "pod %s imagePullPolicy", name)
	assertPSARestrictedContainer(t, name, c)
}

// assertPSADryRunClean asks the API server to evaluate PSA restricted against existing pods in ns
// without mutating the namespace, verifying none of the named pods trigger a PSA warning.
func assertPSADryRunClean(t testing.TB, ns string, pods []e2ePod) {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "label", "--dry-run=server", "--overwrite",
		"namespace", ns, "pod-security.kubernetes.io/enforce=restricted")
	require.Equal(t, 0, res.code, "PSA restricted dry-run on namespace %s failed\nstdout: %s\nstderr: %s",
		ns, res.stdout, res.stderr)
	for _, pod := range pods {
		assert.NotContains(t, res.stderr, pod.Metadata.Name,
			"namespace %s PSA restricted dry-run warned about pod %s:\n%s", ns, pod.Metadata.Name, res.stderr)
	}
}

func TestAgentgatewayHardening(t *testing.T) {
	failDiag(t)

	pins := readVersionsEnv(t)
	ver := pins["AGENTGATEWAY_VERSION"]
	ctrlDigest := pins["AGENTGATEWAY_CONTROLLER_DIGEST"]
	proxyDigest := pins["AGENTGATEWAY_PROXY_DIGEST"]
	require.NotEmpty(t, ver)
	require.NotEmpty(t, ctrlDigest)
	require.NotEmpty(t, proxyDigest)

	wantControllerImage := "cr.agentgateway.dev/controller:v" + ver + "@" + ctrlDigest
	wantProxyImage := "cr.agentgateway.dev/agentgateway:v" + ver + "@" + proxyDigest

	t.Run("controller pod image and PSA restricted", func(t *testing.T) {
		pods := controllerPods(t)
		for _, pod := range pods {
			assertPSARestrictedPod(t, pod, wantControllerImage, "IfNotPresent")
		}
		assertPSADryRunClean(t, nsAgentgateway, pods)
	})

	t.Run("deployer RBAC scoped to gateway namespaces", func(t *testing.T) {
		pods := controllerPods(t)
		controllerSA := pods[0].Spec.ServiceAccountName
		require.NotEmpty(t, controllerSA)

		var crbs struct {
			Items []e2eRoleBinding `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "get", "clusterrolebindings", "-o", "json")), &crbs))
		for _, crb := range crbs.Items {
			assert.False(t,
				crb.RoleRef.Kind == "ClusterRole" && crb.RoleRef.Name == deployerClusterRole,
				"ClusterRoleBinding %s must not grant %s cluster-wide", crb.Metadata.Name, deployerClusterRole,
			)
		}

		var allRBs struct {
			Items []e2eRoleBinding `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "get", "rolebindings", "-A", "-o", "json")), &allRBs))
		var boundNamespaces []string
		for _, rb := range allRBs.Items {
			if rb.RoleRef.Kind == "ClusterRole" && rb.RoleRef.Name == deployerClusterRole {
				boundNamespaces = append(boundNamespaces, rb.Metadata.Namespace)
			}
		}
		sort.Strings(boundNamespaces)
		assert.Equal(t, []string{nsInference, nsKagent}, boundNamespaces,
			"only drydock-inference and kagent may bind %s", deployerClusterRole)

		wantRef := e2eRoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     deployerClusterRole,
		}
		wantSubject := e2eSubject{
			Kind:      "ServiceAccount",
			Name:      controllerSA,
			Namespace: nsAgentgateway,
		}
		for _, ns := range []string{nsKagent, nsInference} {
			var rb e2eRoleBinding
			require.NoError(t, json.Unmarshal(
				[]byte(kubectl(t, "-n", ns, "get", "rolebinding/"+deployerRoleBinding, "-o", "json")),
				&rb,
			))
			assert.Equal(t, wantRef, rb.RoleRef, "namespace %s RoleBinding roleRef", ns)
			assert.Equal(t, []e2eSubject{wantSubject}, rb.Subjects, "namespace %s RoleBinding subjects", ns)
		}

		impersonate := "--as=system:serviceaccount:" + nsAgentgateway + ":" + controllerSA
		for _, resource := range []string{"deployments", "secrets"} {
			res := run(t, time.Minute, "kubectl", "-n", "default", "auth", "can-i", "create", resource, impersonate)
			assert.Equal(t, 1, res.code, "controller must not be allowed to create %s in default (stdout=%q stderr=%q)",
				resource, res.stdout, res.stderr)
			assert.Equal(t, "no", strings.TrimSpace(res.stdout), "expected 'no' for create %s in default", resource)
		}
	})

	t.Run("inference-gateway proxy image and PSA restricted", func(t *testing.T) {
		pods := runningPods(t, nsInference, "gateway.networking.k8s.io/gateway-name=inference-gateway")
		for _, pod := range pods {
			assertPSARestrictedPod(t, pod, wantProxyImage, "IfNotPresent")
		}
		assertPSADryRunClean(t, nsInference, pods)
	})

	t.Run("orchestration proxy image and PSA restricted", func(t *testing.T) {
		gwName := strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "gateway.gateway.networking.k8s.io/orchestration",
			"--ignore-not-found", "-o", "name"))
		if gwName == "" {
			if os.Getenv("GITHUB_ACTIONS") == "true" || os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES") != "" {
				require.NotEmpty(t, gwName, "orchestration gateway must be deployed in CI or when DRYDOCK_E2E_ORCHESTRATION_VALUES is set")
			}
			t.Skip("orchestration gateway is not deployed")
		}
		pods := runningPods(t, nsKagent, "gateway.networking.k8s.io/gateway-name=orchestration")
		for _, pod := range pods {
			assertPSARestrictedPod(t, pod, wantProxyImage, "IfNotPresent")
		}
		assertPSADryRunClean(t, nsKagent, pods)
	})
}

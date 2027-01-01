//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

type e2eResources struct {
	Limits   map[string]string `json:"limits"`
	Requests map[string]string `json:"requests"`
}

type e2eContainer struct {
	Name            string              `json:"name"`
	Image           string              `json:"image"`
	ImagePullPolicy string              `json:"imagePullPolicy"`
	SecurityContext *e2eSecurityContext `json:"securityContext"`
	Resources       e2eResources        `json:"resources"`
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

// requireOrchestrationGateway skips a test where the orchestration gateway is not deployed, which CI may not.
func requireOrchestrationGateway(t *testing.T) {
	t.Helper()
	name := strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "gateway.gateway.networking.k8s.io/orchestration",
		"--ignore-not-found", "-o", "name"))
	if name != "" {
		return
	}
	require.False(t, os.Getenv("GITHUB_ACTIONS") == "true" || os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES") != "",
		"orchestration gateway must be deployed in CI or when DRYDOCK_E2E_ORCHESTRATION_VALUES is set")
	t.Skip("orchestration gateway is not deployed")
}

// mebibytes reads a memory or storage quantity as the API server writes it: a whole number of Mi or Gi.
func mebibytes(quantity string) (int, error) {
	for suffix, factor := range map[string]int{"Mi": 1, "Gi": 1024} {
		if number, ok := strings.CutSuffix(quantity, suffix); ok {
			n, err := strconv.Atoi(number)
			if err != nil {
				return 0, fmt.Errorf("quantity %q: %w", quantity, err)
			}
			return n * factor, nil
		}
	}
	return 0, fmt.Errorf("quantity %q is not in Mi or Gi", quantity)
}

func assertMebibytes(t testing.TB, want int, quantity, what string) {
	t.Helper()
	got, err := mebibytes(quantity)
	if assert.NoError(t, err, what) {
		assert.Equal(t, want, got, "%s in MiB", what)
	}
}

// TestGatewayProxyLimits checks that each live gateway proxy container has the memory and ephemeral-storage
// limits of the release's values and the chart's fixed requests, so the fields take effect at run time. It
// looks for the limits on the running container before it reads the release's values.
func TestGatewayProxyLimits(t *testing.T) {
	failDiag(t)

	for _, gw := range []struct{ key, namespace, name string }{
		{"inference", nsInference, "inference-gateway"},
		{"orchestration", nsKagent, "orchestration"},
	} {
		t.Run(gw.name, func(t *testing.T) {
			if gw.key == "orchestration" {
				requireOrchestrationGateway(t)
			}
			pods := runningPods(t, gw.namespace, "gateway.networking.k8s.io/gateway-name="+gw.name)
			for _, pod := range pods {
				require.Len(t, pod.Spec.Containers, 1, "pod %s expected one container", pod.Metadata.Name)
				limits := pod.Spec.Containers[0].Resources.Limits
				require.NotEmpty(t, limits["memory"], "pod %s: the container has no memory limit", pod.Metadata.Name)
				require.NotEmpty(t, limits["ephemeral-storage"], "pod %s: the container has no ephemeral-storage limit",
					pod.Metadata.Name)
			}

			var values struct {
				Gateways map[string]struct {
					MemoryLimitMiB           int `json:"memoryLimitMiB"`
					EphemeralStorageLimitMiB int `json:"ephemeralStorageLimitMiB"`
				} `json:"gateways"`
			}
			require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "--all", "-o", "json")), &values))
			want, ok := values.Gateways[gw.key]
			require.True(t, ok, "the release's values must set gateways.%s", gw.key)

			for _, pod := range pods {
				got := pod.Spec.Containers[0].Resources
				where := "pod " + pod.Metadata.Name
				assertMebibytes(t, want.MemoryLimitMiB, got.Limits["memory"], where+" memory limit")
				assertMebibytes(t, want.EphemeralStorageLimitMiB, got.Limits["ephemeral-storage"], where+" ephemeral-storage limit")
				assert.Equal(t, "100m", got.Requests["cpu"], "%s cpu request", where)
				assertMebibytes(t, 128, got.Requests["memory"], where+" memory request")
				assertMebibytes(t, 64, got.Requests["ephemeral-storage"], where+" ephemeral-storage request")
			}
		})
	}
}

// recreatablePod turns a live pod into a manifest the API server can be asked to create again, under name.
func recreatablePod(pod map[string]any, name string) (map[string]any, error) {
	meta, metaOK := pod["metadata"].(map[string]any)
	spec, specOK := pod["spec"].(map[string]any)
	if !metaOK || !specOK {
		return nil, fmt.Errorf("a pod without metadata or spec: %v", pod["metadata"])
	}
	spec = maps.Clone(spec)
	// The node is the scheduler's choice, and ephemeral containers cannot be set at creation.
	delete(spec, "nodeName")
	delete(spec, "ephemeralContainers")
	kept := map[string]any{"name": name, "namespace": meta["namespace"]}
	for _, key := range []string{"labels", "annotations"} {
		if v, ok := meta[key]; ok {
			kept[key] = v
		}
	}
	return map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": kept, "spec": spec}, nil
}

// TestInferenceNamespaceEnforcesRestricted checks that the namespace drydock-inference enforces the restricted
// Pod Security Standard: it carries the label, a privileged pod is refused there, and every pod it holds would
// still be admitted. Every request is a server-side dry run, so nothing is created.
func TestInferenceNamespaceEnforcesRestricted(t *testing.T) {
	failDiag(t)
	dryRun := func(t *testing.T, pod map[string]any) cmdResult {
		t.Helper()
		return runIn(t, time.Minute, cmdEnv(t), string(mustJSON(t, pod)), "kubectl", "create", "--dry-run=server", "-f", "-")
	}

	t.Run("the namespace carries the enforce label", func(t *testing.T) {
		assert.Equal(t, "restricted", jsonValue(t, nsInference, "namespace/"+nsInference,
			`{.metadata.labels.pod-security\.kubernetes\.io/enforce}`))
	})
	t.Run("a privileged pod is refused", func(t *testing.T) {
		res := dryRun(t, map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "drydock-e2e-privileged", "namespace": nsInference},
			"spec": map[string]any{"containers": []any{map[string]any{
				"name": "probe", "image": "registry.invalid/drydock-e2e:none",
				"securityContext": map[string]any{"privileged": true},
			}}},
		})
		assert.NotZero(t, res.code, res.combined())
		assert.Contains(t, res.stderr, "violates PodSecurity")
		assert.Contains(t, res.stderr, "privileged")
	})
	t.Run("every pod in the namespace would be admitted again", func(t *testing.T) {
		var list struct {
			Items []map[string]any `json:"items"`
		}
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsInference, "get", "pods", "-o", "json")), &list))
		require.NotEmpty(t, list.Items)
		for _, live := range list.Items {
			pod, err := recreatablePod(live, "drydock-e2e-recreate")
			require.NoError(t, err)
			res := dryRun(t, pod)
			original := live["metadata"].(map[string]any)["name"]
			assert.Zero(t, res.code, "pod %s: %s", original, res.combined())
			assert.NotContains(t, res.stderr, "PodSecurity", "pod %s", original)
		}
	})
}

func TestMebibytes(t *testing.T) {
	for _, tc := range []struct {
		quantity string
		want     int
		wantErr  bool
	}{
		{"128Mi", 128, false},
		{"1Gi", 1024, false},
		{"16Gi", 16384, false},
		{"", 0, true},
		{"100m", 0, true},
		{"1.5Gi", 0, true},
		{"1G", 0, true},
	} {
		t.Run(tc.quantity, func(t *testing.T) {
			got, err := mebibytes(tc.quantity)
			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRecreatablePod(t *testing.T) {
	live := map[string]any{
		"metadata": map[string]any{
			"name": "a", "namespace": "n", "uid": "u", "resourceVersion": "1",
			"ownerReferences": []any{}, "labels": map[string]any{"k": "v"},
		},
		"spec":   map[string]any{"nodeName": "w", "ephemeralContainers": []any{}, "containers": []any{}},
		"status": map[string]any{"phase": "Running"},
	}
	got, err := recreatablePod(live, "b")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "b", "namespace": "n", "labels": map[string]any{"k": "v"}},
		"spec":     map[string]any{"containers": []any{}},
	}, got)
	assert.Contains(t, live["spec"], "nodeName", "the input is not changed")

	_, err = recreatablePod(map[string]any{}, "b")
	assert.Error(t, err)
}

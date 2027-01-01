package charts_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	versionsOnce sync.Once
	versionsMap  map[string]string
	versionsErr  error

	sha256DigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	mebibytesRe    = regexp.MustCompile(`^[1-9][0-9]*Mi$`)
)

func loadVersionsEnv() (map[string]string, error) {
	versionsOnce.Do(func() {
		data, err := os.ReadFile(filepath.Join(repoDir, "install", "versions.env"))
		if err != nil {
			versionsErr = err
			return
		}
		m := make(map[string]string)
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				versionsErr = fmt.Errorf("malformed line in install/versions.env: %q", line)
				return
			}
			m[k] = v
		}
		versionsMap = m
	})
	return versionsMap, versionsErr
}

func pinnedVersion(t testing.TB, key string) string {
	t.Helper()
	m, err := loadVersionsEnv()
	require.NoError(t, err)
	v := m[key]
	require.NotEmpty(t, v, "%s is not set in install/versions.env", key)
	return v
}

func wantGatewayImage(t testing.TB) object {
	t.Helper()
	return object{
		"registry":   "cr.agentgateway.dev",
		"repository": "agentgateway",
		"tag":        "v" + pinnedVersion(t, "AGENTGATEWAY_VERSION"),
		"digest":     pinnedVersion(t, "AGENTGATEWAY_PROXY_DIGEST"),
		"pullPolicy": "IfNotPresent",
	}
}

func wantGatewayDeployment() object {
	return object{
		"spec": object{
			"template": object{
				"spec": object{
					"securityContext": object{
						"runAsNonRoot": true,
						"seccompProfile": object{
							"type": "RuntimeDefault",
						},
					},
					"containers": []any{
						object{
							"name": "agentgateway",
							"securityContext": object{
								"allowPrivilegeEscalation": false,
								"readOnlyRootFilesystem":   true,
								"runAsNonRoot":             true,
								"capabilities": object{
									"drop": []any{"ALL"},
								},
							},
						},
					},
				},
			},
		},
	}
}

// gatewayHardeningViolations reports every deviation from the digest-pinned, ClusterIP,
// PSA-restricted contract on an AgentgatewayParameters object.
func gatewayHardeningViolations(t testing.TB, params object, name string) []string {
	t.Helper()
	var bad []string
	wantVersion := pinnedVersion(t, "AGENTGATEWAY_VERSION")
	wantDigest := pinnedVersion(t, "AGENTGATEWAY_PROXY_DIGEST")

	if !reflect.DeepEqual(object{"spec": object{"type": "ClusterIP"}}, at2(params, "spec", "service")) {
		bad = append(bad, name+" spec.service must set only spec.type: ClusterIP")
	}

	img, ok := at2(params, "spec", "image").(object)
	if !ok {
		bad = append(bad, name+" spec.image is missing")
	} else {
		if str(img, "registry") != "cr.agentgateway.dev" {
			bad = append(bad, name+" spec.image.registry must be cr.agentgateway.dev")
		}
		if str(img, "repository") != "agentgateway" {
			bad = append(bad, name+" spec.image.repository must be agentgateway")
		}
		if str(img, "tag") != "v"+wantVersion {
			bad = append(bad, name+" spec.image.tag must be v"+wantVersion)
		}
		digest := str(img, "digest")
		if !sha256DigestRe.MatchString(digest) || digest != wantDigest {
			bad = append(bad, name+" spec.image.digest must match AGENTGATEWAY_PROXY_DIGEST")
		}
		if str(img, "pullPolicy") != "IfNotPresent" {
			bad = append(bad, name+" spec.image.pullPolicy must be IfNotPresent")
		}
		if !reflect.DeepEqual(wantGatewayImage(t), img) {
			bad = append(bad, name+" spec.image contains unexpected keys or values")
		}
	}

	bad = append(bad, gatewayResourceViolations(params, name)...)

	podSpec, ok := at2(params, "spec", "deployment", "spec", "template", "spec").(object)
	if !ok {
		bad = append(bad, name+" spec.deployment.spec.template.spec is missing")
		return bad
	}
	if at2(podSpec, "securityContext", "runAsNonRoot") != true {
		bad = append(bad, name+" pod securityContext.runAsNonRoot must be true")
	}
	if str(podSpec, "securityContext", "seccompProfile", "type") != "RuntimeDefault" {
		bad = append(bad, name+" pod securityContext.seccompProfile.type must be RuntimeDefault")
	}
	containers, ok := podSpec["containers"].([]any)
	if !ok || len(containers) != 1 {
		bad = append(bad, name+" spec.deployment must configure exactly one container")
	} else {
		c, _ := containers[0].(object)
		if str(c, "name") != "agentgateway" {
			bad = append(bad, name+" container name must be agentgateway")
		}
		if at2(c, "securityContext", "allowPrivilegeEscalation") != false {
			bad = append(bad, name+" container allowPrivilegeEscalation must be false")
		}
		if at2(c, "securityContext", "readOnlyRootFilesystem") != true {
			bad = append(bad, name+" container readOnlyRootFilesystem must be true")
		}
		if at2(c, "securityContext", "runAsNonRoot") != true {
			bad = append(bad, name+" container runAsNonRoot must be true")
		}
		drop, _ := at2(c, "securityContext", "capabilities", "drop").([]any)
		if !slices.Equal(drop, []any{"ALL"}) {
			bad = append(bad, name+" container capabilities.drop must be [ALL]")
		}
		if at2(c, "securityContext", "capabilities", "add") != nil {
			bad = append(bad, name+" container must not add capabilities")
		}
	}
	if !reflect.DeepEqual(wantGatewayDeployment(), at2(params, "spec", "deployment")) {
		bad = append(bad, name+" spec.deployment differs from the pinned PSA restricted spec")
	}
	return bad
}

// gatewayResourceViolations reports a proxy without its memory and ephemeral-storage limits, with a limit
// of another resource, or with other requests than the fixed ones.
func gatewayResourceViolations(params object, name string) []string {
	var bad []string
	limits, _ := at2(params, "spec", "resources", "limits").(object)
	for _, resource := range []string{"memory", "ephemeral-storage"} {
		if !mebibytesRe.MatchString(str(limits, resource)) {
			bad = append(bad, name+" spec.resources.limits."+resource+" must be set in Mi")
		}
	}
	if len(limits) != 2 {
		bad = append(bad, name+" spec.resources.limits must hold memory and ephemeral-storage only")
	}
	if !reflect.DeepEqual(wantGatewayResources()["requests"], at2(params, "spec", "resources", "requests")) {
		bad = append(bad, name+" spec.resources.requests differs from the fixed requests")
	}
	return bad
}

func TestAgentgatewayPinsFormat(t *testing.T) {
	pins, err := loadVersionsEnv()
	require.NoError(t, err)

	assert.NotEmpty(t, pins["AGENTGATEWAY_VERSION"])
	assert.Regexp(t, sha256DigestRe, pins["AGENTGATEWAY_CONTROLLER_DIGEST"])
	assert.Regexp(t, sha256DigestRe, pins["AGENTGATEWAY_PROXY_DIGEST"])
	assert.NotEqual(t, pins["AGENTGATEWAY_CONTROLLER_DIGEST"], pins["AGENTGATEWAY_PROXY_DIGEST"],
		"controller and proxy images have distinct OCI index digests")
}

func TestAgentgatewayParametersHardening(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		paramName string
		namespace string
	}{
		{name: "inference-gateway default mock", args: nil, paramName: "inference-gateway", namespace: releaseNS},
		{name: "inference-gateway anthropic", args: []string{"-f", overlay("anthropic")}, paramName: "inference-gateway", namespace: releaseNS},
		{name: "inference-gateway bedrock", args: []string{"-f", overlay("bedrock"), "-f", fixture("bedrock")}, paramName: "inference-gateway", namespace: releaseNS},
		{name: "inference-gateway orchestration", args: orchestrationArgs(), paramName: "inference-gateway", namespace: releaseNS},
		{name: "orchestration gateway", args: orchestrationArgs(), paramName: "orchestration", namespace: "kagent"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			docs := parseDocs(t, renderOK(t, tc.args...))
			params := named(t, docs, "AgentgatewayParameters", tc.paramName)
			assert.Equal(t, "agentgateway.dev/v1alpha1", str(params, "apiVersion"))
			assert.Equal(t, object{"name": tc.paramName, "namespace": tc.namespace}, params["metadata"])
			assert.Equal(t, wantGatewayImage(t), at2(params, "spec", "image"))
			assert.Equal(t, object{"spec": object{"type": "ClusterIP"}}, at2(params, "spec", "service"))
			assert.Equal(t, wantGatewayDeployment(), at2(params, "spec", "deployment"))
			assert.Equal(t, wantGatewayResources(), at2(params, "spec", "resources"))
			assert.Empty(t, gatewayHardeningViolations(t, params, tc.paramName))
		})
	}
}

func TestAgentgatewayParametersHardeningDetectsViolations(t *testing.T) {
	docs := parseDocs(t, renderOK(t, orchestrationArgs()...))

	targets := []struct {
		name string
		base rendered
	}{
		{name: "inference-gateway", base: rendered{obj: named(t, docs, "AgentgatewayParameters", "inference-gateway")}},
		{name: "orchestration", base: rendered{obj: named(t, docs, "AgentgatewayParameters", "orchestration")}},
	}

	mutations := []struct {
		name    string
		mutate  func(params object)
		wantMsg string
	}{
		{
			name:    "missing spec.image",
			mutate:  func(p object) { delete(p["spec"].(object), "image") },
			wantMsg: "spec.image is missing",
		},
		{
			name:    "drifted image digest",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["digest"] = "sha256:" + strings.Repeat("0", 64) },
			wantMsg: "spec.image.digest must match AGENTGATEWAY_PROXY_DIGEST",
		},
		{
			name:    "malformed image digest",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["digest"] = "sha256:short" },
			wantMsg: "spec.image.digest must match AGENTGATEWAY_PROXY_DIGEST",
		},
		{
			name:    "drifted image tag",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["tag"] = "v0.0.0" },
			wantMsg: "spec.image.tag must be",
		},
		{
			name:    "pullPolicy Always",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["pullPolicy"] = "Always" },
			wantMsg: "spec.image.pullPolicy must be IfNotPresent",
		},
		{
			name:    "wrong registry",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["registry"] = "docker.io" },
			wantMsg: "spec.image.registry must be cr.agentgateway.dev",
		},
		{
			name:    "wrong repository",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["repository"] = "other" },
			wantMsg: "spec.image.repository must be agentgateway",
		},
		{
			name:    "extra key in spec.image",
			mutate:  func(p object) { at2(p, "spec", "image").(object)["extra"] = "bad" },
			wantMsg: "spec.image contains unexpected keys or values",
		},
		{
			name:    "service type LoadBalancer",
			mutate:  func(p object) { at2(p, "spec", "service", "spec").(object)["type"] = "LoadBalancer" },
			wantMsg: "spec.service must set only spec.type: ClusterIP",
		},
		{
			name: "service metadata annotations",
			mutate: func(p object) {
				at2(p, "spec", "service").(object)["metadata"] = object{
					"annotations": object{"lbipam.cilium.io/ips": "192.0.2.10"},
				}
			},
			wantMsg: "spec.service must set only spec.type: ClusterIP",
		},
		{
			name:    "missing spec.deployment",
			mutate:  func(p object) { delete(p["spec"].(object), "deployment") },
			wantMsg: "spec.deployment.spec.template.spec is missing",
		},
		{
			name: "pod runAsNonRoot false",
			mutate: func(p object) {
				at2(p, "spec", "deployment", "spec", "template", "spec", "securityContext").(object)["runAsNonRoot"] = false
			},
			wantMsg: "pod securityContext.runAsNonRoot must be true",
		},
		{
			name: "pod seccompProfile Unconfined",
			mutate: func(p object) {
				at2(p, "spec", "deployment", "spec", "template", "spec", "securityContext", "seccompProfile").(object)["type"] = "Unconfined"
			},
			wantMsg: "pod securityContext.seccompProfile.type must be RuntimeDefault",
		},
		{
			name: "wrong container name",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["name"] = "proxy"
			},
			wantMsg: "container name must be agentgateway",
		},
		{
			name: "extra container",
			mutate: func(p object) {
				podSpec := at2(p, "spec", "deployment", "spec", "template", "spec").(object)
				podSpec["containers"] = append(podSpec["containers"].([]any), object{"name": "sidecar"})
			},
			wantMsg: "spec.deployment must configure exactly one container",
		},
		{
			name: "container allowPrivilegeEscalation true",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["allowPrivilegeEscalation"] = true
			},
			wantMsg: "container allowPrivilegeEscalation must be false",
		},
		{
			name: "container readOnlyRootFilesystem false",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["readOnlyRootFilesystem"] = false
			},
			wantMsg: "container readOnlyRootFilesystem must be true",
		},
		{
			name: "container runAsNonRoot false",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["runAsNonRoot"] = false
			},
			wantMsg: "container runAsNonRoot must be true",
		},
		{
			name: "container capabilities.drop empty",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["capabilities"].(object)["drop"] = []any{}
			},
			wantMsg: "container capabilities.drop must be [ALL]",
		},
		{
			name: "container capabilities.add NET_BIND_SERVICE",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["capabilities"].(object)["add"] = []any{"NET_BIND_SERVICE"}
			},
			wantMsg: "container must not add capabilities",
		},
		{
			name: "pod hostNetwork true",
			mutate: func(p object) {
				at2(p, "spec", "deployment", "spec", "template", "spec").(object)["hostNetwork"] = true
			},
			wantMsg: "differs from the pinned PSA restricted spec",
		},
		{
			name: "deployment metadata",
			mutate: func(p object) {
				at2(p, "spec", "deployment").(object)["metadata"] = object{
					"annotations": object{"example.test/key": "val"},
				}
			},
			wantMsg: "differs from the pinned PSA restricted spec",
		},
		{
			name: "pod runAsUser 0",
			mutate: func(p object) {
				at2(p, "spec", "deployment", "spec", "template", "spec", "securityContext").(object)["runAsUser"] = 0
			},
			wantMsg: "differs from the pinned PSA restricted spec",
		},
		{
			name: "container privileged true",
			mutate: func(p object) {
				c := at2(p, "spec", "deployment", "spec", "template", "spec", "containers").([]any)[0].(object)
				c["securityContext"].(object)["privileged"] = true
			},
			wantMsg: "differs from the pinned PSA restricted spec",
		},
		{
			name: "extra pod volumes",
			mutate: func(p object) {
				at2(p, "spec", "deployment", "spec", "template", "spec").(object)["volumes"] = []any{
					object{"name": "host", "hostPath": object{"path": "/"}},
				}
			},
			wantMsg: "differs from the pinned PSA restricted spec",
		},
		{
			name:    "no resources",
			mutate:  func(p object) { delete(p["spec"].(object), "resources") },
			wantMsg: "spec.resources.limits.memory must be set in Mi",
		},
		{
			name:    "no memory limit",
			mutate:  func(p object) { delete(at2(p, "spec", "resources", "limits").(object), "memory") },
			wantMsg: "spec.resources.limits.memory must be set in Mi",
		},
		{
			name:    "no ephemeral-storage limit",
			mutate:  func(p object) { delete(at2(p, "spec", "resources", "limits").(object), "ephemeral-storage") },
			wantMsg: "spec.resources.limits.ephemeral-storage must be set in Mi",
		},
		{
			name:    "a CPU limit",
			mutate:  func(p object) { at2(p, "spec", "resources", "limits").(object)["cpu"] = "1" },
			wantMsg: "spec.resources.limits must hold memory and ephemeral-storage only",
		},
		{
			name:    "no ephemeral-storage request",
			mutate:  func(p object) { delete(at2(p, "spec", "resources", "requests").(object), "ephemeral-storage") },
			wantMsg: "spec.resources.requests differs from the fixed requests",
		},
		{
			name:    "requests raised",
			mutate:  func(p object) { at2(p, "spec", "resources", "requests").(object)["memory"] = "1024Mi" },
			wantMsg: "spec.resources.requests differs from the fixed requests",
		},
	}

	for _, target := range targets {
		require.Empty(t, gatewayHardeningViolations(t, target.base.obj, target.name))
		for _, tc := range mutations {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				mutated := clone(t, []rendered{target.base})[0].obj
				tc.mutate(mutated)
				got := gatewayHardeningViolations(t, mutated, target.name)
				require.NotEmpty(t, got)
				assert.Contains(t, strings.Join(got, "\n"), tc.wantMsg)
			})
		}
	}
}

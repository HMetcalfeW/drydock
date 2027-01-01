package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const syntheticGatewayAPICRDs = "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: gateways.gateway.networking.k8s.io\n"

func installGatewayFixture(t *testing.T) (*fixture, map[string]string) {
	t.Helper()
	f := newFixture(t, "install-gateway.sh")

	// Replace only GATEWAY_API_SHA256 so fetch_verified verifies our synthetic offline CRD file
	// while AGENTGATEWAY_VERSION and AGENTGATEWAY_CONTROLLER_DIGEST come verbatim from the repo.
	versionsPath := filepath.Join(f.root, "install", "versions.env")
	rawVersions, err := os.ReadFile(versionsPath) //nolint:gosec // temp fixture file
	require.NoError(t, err)
	var updated []string
	for _, line := range strings.Split(string(rawVersions), "\n") {
		if strings.HasPrefix(line, "GATEWAY_API_SHA256=") {
			line = "GATEWAY_API_SHA256=" + sha(syntheticGatewayAPICRDs)
		}
		updated = append(updated, line)
	}
	f.write(t, "install/versions.env", strings.Join(updated, "\n"))

	f.stub(t, "curl", `out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    out="$2"
    shift 2
    continue
  fi
  shift
done
if [ "${CURL_BAD_BODY:-}" = "1" ]; then
  printf 'tampered\n' > "$out"
  exit 0
fi
printf '%s' '`+syntheticGatewayAPICRDs+`' > "$out"`)

	f.trusted(t, "kubectl", `if [ "$1" = "apply" ] && [ "$2" = "--server-side" ] && [ "$3" = "-f" ] && [ "$4" = "-" ]; then
  n=0
  [ ! -f "$REC/stdin.seq" ] || n=$(cat "$REC/stdin.seq")
  n=$((n + 1))
  printf '%s' "$n" > "$REC/stdin.seq"
  cat > "$REC/ns-$n.yaml"
  [ "${KUBECTL_NS_FAIL:-}" != "1" ] || { echo "ns apply failed" >&2; exit 1; }
  exit 0
fi
if [ "$1" = "apply" ] && [ "${KUBECTL_CRD_FAIL:-}" = "1" ]; then
  echo "crd apply failed" >&2
  exit 1
fi
if [ "$1" = "wait" ] && [ "${KUBECTL_WAIT_FAIL:-}" = "1" ]; then
  echo "gatewayclass wait failed" >&2
  exit 1
fi`)

	f.trusted(t, "helm", helmFindsFolders+`if [ -n "${HELM_FAIL_CHART:-}" ] && [ "$3" = "$HELM_FAIL_CHART" ]; then
  echo "helm failed for $3" >&2
  exit 1
fi`)

	return f, parseEnvFile(t, versionsPath)
}

func TestInstallGateway(t *testing.T) {
	t.Parallel()
	f, pins := installGatewayFixture(t)
	ver := pins["AGENTGATEWAY_VERSION"]
	ctrlDigest := pins["AGENTGATEWAY_CONTROLLER_DIGEST"]
	require.NotEmpty(t, ver)
	require.NotEmpty(t, ctrlDigest)

	res := f.run(t, "install-gateway.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)

	calls := f.calls(t)
	crdsFile := filepath.Join(f.root, ".cache", "gateway-api-v"+pins["GATEWAY_API_VERSION"]+"-standard-install.yaml")
	crdApplyCall := "kubectl\tapply\t--server-side\t-f\t" + crdsFile
	nsApplyCall := "kubectl\tapply\t--server-side\t-f\t-"

	record := ociRecord(t, filepath.Join(f.root, "install", "oci-digests.txt"))
	crdsDigest := record["cr.agentgateway.dev/charts/agentgateway-crds:v"+ver]
	chartDigest := record["cr.agentgateway.dev/charts/agentgateway:v"+ver]
	require.NotEmpty(t, crdsDigest)
	require.NotEmpty(t, chartDigest)

	wantCRDsHelm := strings.Join([]string{
		"helm", "upgrade", "--install", "agentgateway-crds",
		"oci://cr.agentgateway.dev/charts/agentgateway-crds@" + crdsDigest,
		"--namespace", "agentgateway-system", "--create-namespace",
		"--wait", "--timeout", "5m",
	}, "\t")
	wantAgentgatewayHelm := strings.Join([]string{
		"helm", "upgrade", "--install", "agentgateway",
		"oci://cr.agentgateway.dev/charts/agentgateway@" + chartDigest,
		"--namespace", "agentgateway-system", "--create-namespace",
		"--set", "resources.requests.cpu=25m",
		"--set-string", "controller.image.tag=v" + ver + "@" + ctrlDigest,
		"--set-string", "controller.image.pullPolicy=IfNotPresent",
		"--set-string", "rbac.gatewayNamespaces[0]=kagent",
		"--set-string", "rbac.gatewayNamespaces[1]=drydock-inference",
		"--set", "podSecurityContext.runAsNonRoot=true",
		"--set-string", "podSecurityContext.seccompProfile.type=RuntimeDefault",
		"--wait", "--timeout", "5m",
	}, "\t")
	getGWClassCall := "kubectl\tget\tgatewayclass\tagentgateway"
	waitGWClassCall := "kubectl\twait\t--for=condition=Accepted\tgatewayclass/agentgateway\t--timeout=120s"

	crdApplyIdx := slices.Index(calls, crdApplyCall)
	var nsApplyIdxs []int
	for i, c := range calls {
		if c == nsApplyCall {
			nsApplyIdxs = append(nsApplyIdxs, i)
		}
	}
	crdsHelmIdx := slices.Index(calls, wantCRDsHelm)
	agwHelmIdx := slices.Index(calls, wantAgentgatewayHelm)
	getGWClassIdx := slices.Index(calls, getGWClassCall)
	waitGWClassIdx := slices.Index(calls, waitGWClassCall)

	require.GreaterOrEqual(t, crdApplyIdx, 0, "Gateway API CRDs must be applied: %v", calls)
	require.Len(t, nsApplyIdxs, 2, "must pre-create exactly two namespaces via server-side apply: %v", calls)
	require.GreaterOrEqual(t, crdsHelmIdx, 0, "agentgateway-crds helm install must receive no --set flags: %v", calls)
	require.GreaterOrEqual(t, agwHelmIdx, 0, "agentgateway helm install must receive exact hardened flags: %v", calls)
	require.GreaterOrEqual(t, getGWClassIdx, 0, calls)
	require.GreaterOrEqual(t, waitGWClassIdx, 0, calls)

	assert.Less(t, crdApplyIdx, nsApplyIdxs[0], "CRDs applied before namespace pre-creation")
	assert.Less(t, nsApplyIdxs[1], crdsHelmIdx, "namespaces pre-created before helm installs")
	assert.Less(t, crdsHelmIdx, agwHelmIdx, "agentgateway-crds installed before agentgateway")
	assert.Less(t, agwHelmIdx, getGWClassIdx, "agentgateway installed before waiting for GatewayClass")
	assert.Less(t, getGWClassIdx, waitGWClassIdx, "GatewayClass polled before waiting for Accepted")

	assert.Equal(t, []string{wantCRDsHelm, wantAgentgatewayHelm}, f.callsTo(t, "helm"))

	// kagent is applied by name only, so no label it has is touched; drydock-inference also gets the label that
	// enforces the restricted Pod Security Standard. Neither manifest holds anything else.
	wantNamespaces := []struct {
		name string
		want map[string]any
	}{
		{"kagent", map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "kagent"}}},
		{"drydock-inference", inferenceNamespace()},
	}
	for i, ns := range wantNamespaces {
		t.Run("namespace "+ns.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(f.rec, "ns-"+strconv.Itoa(i+1)+".yaml"))
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, yaml.Unmarshal(raw, &doc))
			assert.Equal(t, ns.want, doc)
		})
	}

	repoKubeconfig := filepath.Join(f.root, ".kube", "config")
	for _, tool := range []string{"kubectl", "helm"} {
		envs := f.childEnvs(t, tool)
		require.NotEmpty(t, envs, tool)
		for _, env := range envs {
			assert.NotEqual(t, repoKubeconfig, env["KUBECONFIG"])
			assert.True(t, strings.HasSuffix(env["KUBECONFIG"], "/kube/config"), "%s: %s", tool, env["KUBECONFIG"])
		}
	}
}

func TestInstallGatewayIgnoresChartFoldersInTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	f, pins := installGatewayFixture(t)
	record := ociRecord(t, f.recordPath())
	dir := t.TempDir()
	for _, chart := range []string{"agentgateway-crds", "agentgateway"} {
		plantChart(t, dir, "oci://cr.agentgateway.dev/charts/"+chart+"@"+
			record["cr.agentgateway.dev/charts/"+chart+":v"+pins["AGENTGATEWAY_VERSION"]])
	}

	res := f.runIn(t, dir, "install-gateway.sh", "DRYDOCK_PLATFORM=kind")
	require.Equal(t, 0, res.code, res.stderr)
	f.assertHelmRanFromRoot(t, 2)
	// Both calls still find the kubeconfig that the script wrote: leaving for / removed nothing.
	kubeconfigs, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-helm-*"))
	require.NoError(t, err)
	assert.Len(t, kubeconfigs, 2)
}

func TestInstallGatewayFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		setup        func(t *testing.T, f *fixture)
		env          []string
		wantStderr   string
		wantNoHelm   bool
		wantNoCalls  bool
		wantHelmCnt  int
		wantNoWait   bool
		checkHelmCnt bool
	}{
		{
			name: "missing kubeconfig",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				content := "#!/bin/sh\nexit 1\n"
				writeFile(t, filepath.Join(f.root, ".bin", "kind"), content, 0o700)
				f.registerBinary(t, "kind", sha(content))
			},
			wantStderr:  "kind cannot print the kubeconfig",
			wantNoCalls: true,
		},
		{
			name: "chart not in the record",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				ref := "cr.agentgateway.dev/charts/agentgateway:v" + parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))["AGENTGATEWAY_VERSION"]
				f.editRecord(t, ref)
			},
			wantStderr:  "has 0 lines for cr.agentgateway.dev/charts/agentgateway:v",
			wantNoCalls: true,
		},
		{
			name: "missing kubectl",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
			},
			wantStderr:  "kubectl is missing from .bin",
			wantNoCalls: true,
		},
		{
			name: "missing helm",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "helm")))
			},
			wantStderr:  "helm is missing from .bin",
			wantNoCalls: true,
		},
		{
			name: "unset agentgateway version",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				p := filepath.Join(f.root, "install", "versions.env")
				data, err := os.ReadFile(p) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				var lines []string
				for _, line := range strings.Split(string(data), "\n") {
					if !strings.HasPrefix(line, "AGENTGATEWAY_VERSION=") {
						lines = append(lines, line)
					}
				}
				f.write(t, "install/versions.env", strings.Join(lines, "\n"))
			},
			wantStderr:  "AGENTGATEWAY_VERSION is not set in install/versions.env",
			wantNoCalls: true,
		},
		{
			name: "malformed controller digest",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				p := filepath.Join(f.root, "install", "versions.env")
				data, err := os.ReadFile(p) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				var lines []string
				for _, line := range strings.Split(string(data), "\n") {
					if strings.HasPrefix(line, "AGENTGATEWAY_CONTROLLER_DIGEST=") {
						line = "AGENTGATEWAY_CONTROLLER_DIGEST=sha256:bad"
					}
					lines = append(lines, line)
				}
				f.write(t, "install/versions.env", strings.Join(lines, "\n"))
			},
			wantStderr:  "AGENTGATEWAY_CONTROLLER_DIGEST must be sha256:<64 lowercase hex>",
			wantNoCalls: true,
		},
		{
			name: "uppercase hex controller digest",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				p := filepath.Join(f.root, "install", "versions.env")
				data, err := os.ReadFile(p) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				var lines []string
				for _, line := range strings.Split(string(data), "\n") {
					if strings.HasPrefix(line, "AGENTGATEWAY_CONTROLLER_DIGEST=") {
						line = "AGENTGATEWAY_CONTROLLER_DIGEST=sha256:" + strings.Repeat("A", 64)
					}
					lines = append(lines, line)
				}
				f.write(t, "install/versions.env", strings.Join(lines, "\n"))
			},
			wantStderr:  "AGENTGATEWAY_CONTROLLER_DIGEST must be sha256:<64 lowercase hex>",
			wantNoCalls: true,
		},
		{
			name: "unset controller digest",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				p := filepath.Join(f.root, "install", "versions.env")
				data, err := os.ReadFile(p) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				var lines []string
				for _, line := range strings.Split(string(data), "\n") {
					if !strings.HasPrefix(line, "AGENTGATEWAY_CONTROLLER_DIGEST=") {
						lines = append(lines, line)
					}
				}
				f.write(t, "install/versions.env", strings.Join(lines, "\n"))
			},
			wantStderr:  "AGENTGATEWAY_CONTROLLER_DIGEST must be sha256:<64 lowercase hex>",
			wantNoCalls: true,
		},
		{
			name:       "Gateway API CRD sha256 mismatch",
			env:        []string{"CURL_BAD_BODY=1"},
			wantStderr: "sha256 mismatch",
			wantNoHelm: true,
		},
		{
			name:       "CRD apply fails",
			env:        []string{"KUBECTL_CRD_FAIL=1"},
			wantStderr: "crd apply failed",
			wantNoHelm: true,
		},
		{
			name:       "namespace pre-creation fails before helm",
			env:        []string{"KUBECTL_NS_FAIL=1"},
			wantStderr: "ns apply failed",
			wantNoHelm: true,
		},
		{
			name:         "agentgateway-crds helm install fails",
			env:          []string{"HELM_FAIL_CHART=agentgateway-crds"},
			wantStderr:   "helm failed for agentgateway-crds",
			checkHelmCnt: true,
			wantHelmCnt:  1,
			wantNoWait:   true,
		},
		{
			name:         "agentgateway helm install fails",
			env:          []string{"HELM_FAIL_CHART=agentgateway"},
			wantStderr:   "helm failed for agentgateway",
			checkHelmCnt: true,
			wantHelmCnt:  2,
			wantNoWait:   true,
		},
		{
			name:       "gatewayclass wait fails",
			env:        []string{"KUBECTL_WAIT_FAIL=1"},
			wantStderr: "gatewayclass wait failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _ := installGatewayFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			res := f.run(t, "install-gateway.sh", nil, tc.env...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			if tc.wantNoCalls {
				assert.Empty(t, f.calls(t))
			}
			if tc.wantNoHelm {
				assert.Empty(t, f.callsTo(t, "helm"))
			}
			if tc.checkHelmCnt {
				assert.Len(t, f.callsTo(t, "helm"), tc.wantHelmCnt)
			}
			if tc.wantNoWait {
				assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "\twait\t")
			}
		})
	}
}

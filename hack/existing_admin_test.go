package hack_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- shared fixtures for cluster-check.sh and verify-mock-models.sh ------------------------------

const clusterCheckKubectlStub = `[ -z "${STUB_STDERR_WARN-}" ] || printf '%s\n' "$STUB_STDERR_WARN" >&2
case "$*" in
  "get --raw=/readyz")
    printf '%s\n' "${STUB_READYZ:-ok}"
    exit "${STUB_READYZ_RC:-0}" ;;
  "version -o json")
    if [ -n "${STUB_VERSION_JSON+x}" ]; then
      printf '%s\n' "$STUB_VERSION_JSON"
    else
      printf '%s\n' '{"serverVersion":{"gitVersion":"v1.37.3"}}'
    fi ;;
  "get nodes -o json")
    if [ -n "${STUB_NODES_JSON+x}" ]; then
      printf '%s\n' "$STUB_NODES_JSON"
    else
      printf '%s\n' '{"items":[{"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":"True"}],"nodeInfo":{"operatingSystem":"linux","architecture":"arm64"}}}]}'
    fi ;;
  "get --raw=/apis")
    if [ -n "${STUB_APIS_JSON+x}" ]; then
      printf '%s\n' "$STUB_APIS_JSON"
    else
      printf '%s\n' '{"groups":[{"name":"apps"},{"name":"networking.k8s.io"},{"name":"rbac.authorization.k8s.io"},{"name":"apiextensions.k8s.io"}]}'
    fi ;;
  "get namespaces -o json")
    if [ -n "${STUB_NS_JSON+x}" ]; then
      printf '%s\n' "$STUB_NS_JSON"
    else
      printf '%s\n' '{"items":[{"metadata":{"name":"kagent"}},{"metadata":{"name":"drydock-inference"}}]}'
    fi ;;
  *"get configmap drydock-e2e-disposable"*)
    [ -z "${STUB_DISPOSABLE_CM-}" ] || printf '%s\n' "$STUB_DISPOSABLE_CM"
    exit "${STUB_DISPOSABLE_CM_RC:-0}" ;;
  "-n kagent get deployment drydock-snapshots --ignore-not-found -o name")
    [ -z "${STUB_STORE_FAIL-}" ] || exit 1
    [ -z "${STUB_STORE-}" ] || echo deployment.apps/drydock-snapshots ;;
  "-n kube-system get configmap coredns -o json")
    cat "${STUB_COREDNS:-/nonexistent}" ;;
  "get storageclass -o json --request-timeout=10s")
    [ -z "${STUB_SC_FAIL-}" ] || exit 1
    if [ -n "${STUB_SC_JSON+x}" ]; then
      printf '%s\n' "$STUB_SC_JSON"
    else
      printf '%s\n' '{"items":[{"metadata":{"name":"standard","annotations":{"storageclass.kubernetes.io/is-default-class":"true"}},"provisioner":"rancher.io/local-path"}]}'
    fi ;;
  "-n kube-system get daemonsets -o json --request-timeout=10s")
    [ -z "${STUB_DS_FAIL-}" ] || exit 1
    if [ -n "${STUB_DS_JSON+x}" ]; then
      printf '%s\n' "$STUB_DS_JSON"
    else
      printf '%s\n' '{"items":[{"metadata":{"name":"kube-proxy"}},{"metadata":{"name":"kindnet"}}]}'
    fi ;;
  "-n kube-system get configmap amazon-vpc-cni -o json --request-timeout=10s")
    [ -n "${STUB_CNI_JSON+x}" ] || exit 1
    printf '%s\n' "$STUB_CNI_JSON" ;;
  "get nodes -l ate.dev/sandboxClass -o json --request-timeout=10s")
    [ -z "${STUB_WORKERS_FAIL-}" ] || exit 1
    if [ -n "${STUB_WORKERS_JSON+x}" ]; then
      printf '%s\n' "$STUB_WORKERS_JSON"
    else
      printf '%s\n' '{"items":[]}'
    fi ;;
  *)
    echo "unexpected kubectl call: $*" >&2
    exit 64 ;;
esac`

func clusterCheckFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "cluster-check.sh")
	f.trusted(t, "kubectl", clusterCheckKubectlStub)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	return f
}

const mockGuardKubectlStub = `case "$*" in
  *"get configmap drydock-e2e-disposable"*)
    [ -z "${STUB_DISPOSABLE_CM-}" ] || printf '%s\n' "$STUB_DISPOSABLE_CM"
    exit "${STUB_DISPOSABLE_CM_RC:-0}" ;;
  *"get agentgatewaymodel -o json"*)
    if [ -n "${STUB_MODELS_JSON+x}" ]; then
      printf '%s\n' "$STUB_MODELS_JSON"
      exit 0
    fi
    gen="${STUB_MODEL_GEN:-1}"
    obs="${STUB_MODEL_OBS:-$gen}"
    prov="${STUB_MODEL_PROVIDER:-OpenAI}"
    url="${STUB_MODEL_URL:-http://mock-llm.drydock-inference.svc.cluster.local:8080/v1}"
    status="$(printf '"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":%s},{"type":"ResolvedRefs","status":"True","observedGeneration":%s}]}]}' "$obs" "$obs")"
    items=""
    for m in claude-opus-5-6 claude-sonnet-5-5 claude-haiku-5-5 ${STUB_EXTRA_MODEL:-}; do
      items="$items$(printf '{"metadata":{"name":"%s","generation":%s},"spec":{"provider":"%s","baseURL":"%s"},%s},' "$m" "$gen" "$prov" "$url" "$status")"
    done
    [ "${STUB_NO_DECISION_MODEL:-}" = yes ] ||
      items="$items$(printf '{"metadata":{"name":"jev-1-14","generation":%s},"spec":{"provider":"%s","baseURL":"%s","custom":{"formats":[{"type":"%s"}]%s}},%s},' \
        "$gen" "${STUB_DECISION_PROVIDER:-Custom}" "${STUB_DECISION_URL:-http://mock-llm.drydock-inference.svc.cluster.local:8080/v1}" \
        "${STUB_DECISION_FORMAT:-Decisions}" "${STUB_DECISION_CUSTOM_EXTRA:-}" "$status")"
    printf '{"items":[%s]}\n' "${items%,}" ;;
  *"get secret "*)
    # argv: -n <ns> get secret <name> --ignore-not-found -o name
    if [ -n "${STUB_PAID_SECRET:-}" ] && [ "$2/$5" = "$STUB_PAID_SECRET" ]; then
      printf 'secret/%s\n' "$5"
    fi ;;
  *"get harness.api.kagent.dev/claude-subscription"*)
    [ -z "${STUB_SUB_HARNESS:-}" ] || printf 'harness.api.kagent.dev/claude-subscription\n' ;;
  *"get gateway inference-gateway"*)
    if [ -n "${STUB_INF_GW_JSON+x}" ]; then
      printf '%s\n' "$STUB_INF_GW_JSON"
    else
      printf '{"metadata":{"generation":1},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"Programmed","status":"True","observedGeneration":1}],"listeners":[{"name":"http","conditions":[{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}}\n'
    fi ;;
  *"get gateway orchestration"*)
    [ -z "${STUB_ORCH_GW_JSON+x}" ] || printf '%s\n' "$STUB_ORCH_GW_JSON" ;;
  *"get httproute orchestration"*)
    [ -z "${STUB_ORCH_ROUTE_JSON+x}" ] || printf '%s\n' "$STUB_ORCH_ROUTE_JSON" ;;
  *)
    echo "unexpected kubectl call: $*" >&2
    exit 64 ;;
esac`

func verifyMockModelsFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "verify-mock-models.sh", "lib-mock-guard.sh")
	f.trusted(t, "kubectl", mockGuardKubectlStub)
	f.trusted(t, "helm", `if [ -n "${STUB_HELM_VALUES+x}" ]; then
  printf '%s\n' "$STUB_HELM_VALUES"
else
  printf '%s\n' '{"subscription":{"enabled":false}}'
fi`)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	return f
}

// --- trust & kubeconfig helpers ------------------------------------------------------------------

const (
	testExistingServer   = "https://192.0.2.1:6443"
	testDisposableServer = "https://198.51.100.1:6443"
	testExistingCAPEM    = "-----BEGIN CERTIFICATE-----\nEXISTING-TEST-CA\n-----END CERTIFICATE-----\n"
	testDisposableCAPEM  = "-----BEGIN CERTIFICATE-----\nDISPOSABLE-TEST-CA\n-----END CERTIFICATE-----\n"
	testClientCertPEM    = "-----BEGIN CERTIFICATE-----\nCLIENT-CERT\n-----END CERTIFICATE-----\n"
	testClientKeyPEM     = "SYNTHETIC-CLIENT-KEY-BYTES\n"
	testDisposableUID    = "disp-uid-0001"
)

func b64String(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeYAMLKubeconfig(server, caPEM string) string {
	return "apiVersion: v1\nkind: Config\nclusters:\n- name: target\n  cluster:\n" +
		"    server: " + server + "\n" +
		"    certificate-authority-data: " + b64String(caPEM) + "\n" +
		"contexts:\n- name: target\n  context:\n    cluster: target\n    user: target\n" +
		"current-context: target\n" +
		"users:\n- name: target\n  user:\n" +
		"    client-certificate-data: " + b64String(testClientCertPEM) + "\n" +
		"    client-key-data: " + b64String(testClientKeyPEM) + "\n"
}

func makeTokenKubeconfig(server, caPEM, token string) string {
	return "apiVersion: v1\nkind: Config\nclusters:\n- name: target\n  cluster:\n" +
		"    server: " + server + "\n" +
		"    certificate-authority-data: " + b64String(caPEM) + "\n" +
		"contexts:\n- name: target\n  context:\n    cluster: target\n    user: target\n" +
		"current-context: target\n" +
		"users:\n- name: target\n  user:\n" +
		"    token: " + token + "\n"
}

func disposableMarkerJSON(uid, server string) string {
	doc := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "drydock-e2e-disposable", "namespace": "kube-system"},
		"data": map[string]any{
			"mode":        "disposable",
			"disposable":  "true",
			"cluster_uid": uid,
			"api_server":  server,
		},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

func setupExistingTrust(t *testing.T, f *fixture, server, caPEM, kcContent string) (kcPath, trustPath string) {
	t.Helper()
	trustDir := filepath.Join(f.home, ".config", "drydock")
	require.NoError(t, os.MkdirAll(trustDir, 0o700))
	trustPath = filepath.Join(trustDir, "cluster-trust.json")
	trustDoc, err := json.Marshal(map[string]string{
		"api_server":    server,
		"api_ca_sha256": sha256Hex([]byte(caPEM)),
	})
	require.NoError(t, err)
	writeFile(t, trustPath, string(trustDoc)+"\n", 0o600)

	kcDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	kcPath = filepath.Join(kcDir, "existing.kubeconfig")
	writeFile(t, kcPath, kcContent, 0o600)
	return kcPath, trustPath
}

func setupDisposableTrust(t *testing.T, server, caPEM, kcContent string) (trustFile, trustSHA string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	kcPath := filepath.Join(dir, "disposable.kubeconfig")
	writeFile(t, kcPath, kcContent, 0o600)

	trustDoc, err := json.Marshal(map[string]any{
		"api_server":      server,
		"api_ca_sha256":   sha256Hex([]byte(caPEM)),
		"kubeconfig_path": kcPath,
		"cluster_uid":     testDisposableUID,
	})
	require.NoError(t, err)
	trustDoc = append(trustDoc, '\n')
	trustFile = filepath.Join(dir, "disposable-trust.json")
	writeFile(t, trustFile, string(trustDoc), 0o600)
	trustSHA = sha256Hex(trustDoc)
	return trustFile, trustSHA
}

func TestExistingAdminMakeParseTimeGuards(t *testing.T) {
	t.Parallel()
	newGuardedMake := func(t *testing.T) *fixture {
		t.Helper()
		f := makeFixture(t)
		f.binRecorder(t, "terraform")
		f.binRecorder(t, "kind")
		f.stub(t, "docker", "exit 0")
		for _, name := range []string{"tools.sh", "install-kagent.sh", "install-gateway.sh", "profile.sh", "local-gateway.sh", "cluster-check.sh", "task.sh", "host-kubeconfig.sh"} {
			writeFile(t, filepath.Join(f.root, "hack", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
		}
		return f
	}

	t.Run("guard (a): rejects invalid DRYDOCK_PLATFORM including whitespace tricks", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"bogus", "kind existing", " ", " kind", "kind ", "existing,disposable"} {
			t.Run("platform="+bad, func(t *testing.T) {
				t.Parallel()
				f := newGuardedMake(t)
				res := f.makeWithEnv(t, []string{"DRYDOCK_PLATFORM=" + bad}, "help")
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, "invalid DRYDOCK_PLATFORM")
				assert.Empty(t, f.calls(t))
			})
		}
		t.Run("shell function injection in DRYDOCK_PLATFORM is never evaluated", func(t *testing.T) {
			t.Parallel()
			f := newGuardedMake(t)
			marker := filepath.Join(f.rec, "shell-ran")
			res := f.makeWithEnv(t, []string{"DRYDOCK_PLATFORM=$(shell touch " + marker + ")"}, "help")
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, "invalid DRYDOCK_PLATFORM")
			assert.NoFileExists(t, marker, "$(shell ...) must never be evaluated")
			assert.Empty(t, f.calls(t))
		})
	})

	t.Run("guard (b): rejects non-empty DRYDOCK_KUBECONFIG unless DRYDOCK_PLATFORM=existing", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			env   []string
			goals []string
		}{
			{"unset platform on down", []string{"DRYDOCK_KUBECONFIG=/tmp/kc"}, []string{"down"}},
			{"empty platform on up", []string{"DRYDOCK_PLATFORM=", "DRYDOCK_KUBECONFIG=/tmp/kc"}, []string{"up"}},
			{"kind platform on down cluster-check", []string{"DRYDOCK_PLATFORM=kind", "DRYDOCK_KUBECONFIG=/tmp/kc"}, []string{"down", "cluster-check"}},
			{"disposable platform on cluster-check", []string{"DRYDOCK_PLATFORM=disposable", "DRYDOCK_KUBECONFIG=/tmp/kc"}, []string{"cluster-check"}},
			{"whitespace kubeconfig on down", []string{"DRYDOCK_KUBECONFIG= "}, []string{"down"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newGuardedMake(t)
				res := f.makeWithEnv(t, tc.env, tc.goals...)
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, "DRYDOCK_KUBECONFIG is allowed only when DRYDOCK_PLATFORM=existing")
				assert.Empty(t, f.calls(t), "zero Terraform, Docker, or script invocations")
			})
		}
	})

	t.Run("guard (c): rejects disposable trust vars unless DRYDOCK_PLATFORM=disposable", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, envKey, envVal, plat string
		}{
			{"file on unset platform", "DRYDOCK_DISPOSABLE_TRUST_FILE", "/tmp/t.json", ""},
			{"file on kind", "DRYDOCK_DISPOSABLE_TRUST_FILE", "/tmp/t.json", "kind"},
			{"file on existing", "DRYDOCK_DISPOSABLE_TRUST_FILE", "/tmp/t.json", "existing"},
			{"sha on unset platform", "DRYDOCK_DISPOSABLE_TRUST_SHA256", strings.Repeat("a", 64), ""},
			{"sha on existing", "DRYDOCK_DISPOSABLE_TRUST_SHA256", strings.Repeat("a", 64), "existing"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newGuardedMake(t)
				env := []string{tc.envKey + "=" + tc.envVal}
				if tc.plat != "" {
					env = append(env, "DRYDOCK_PLATFORM="+tc.plat)
				}
				res := f.makeWithEnv(t, env, "cluster-check")
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, tc.envKey+" is allowed only when DRYDOCK_PLATFORM=disposable")
				assert.Empty(t, f.calls(t))
			})
		}
	})

	t.Run("guard (c2): rejects DRYDOCK_KAGENT_CONFIG under kind", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			env  []string
		}{
			{"unset platform", []string{"DRYDOCK_KAGENT_CONFIG=/tmp/cfg.yaml"}},
			{"empty platform", []string{"DRYDOCK_PLATFORM=", "DRYDOCK_KAGENT_CONFIG=/tmp/cfg.yaml"}},
			{"explicit kind", []string{"DRYDOCK_PLATFORM=kind", "DRYDOCK_KAGENT_CONFIG=/tmp/cfg.yaml"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newGuardedMake(t)
				res := f.makeWithEnv(t, tc.env, "install")
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, "DRYDOCK_KAGENT_CONFIG is allowed only when DRYDOCK_PLATFORM=existing or disposable")
				assert.Empty(t, f.calls(t))
			})
		}
	})

	t.Run("guard (d): rejects kind-only lifecycle goals under existing and disposable", func(t *testing.T) {
		t.Parallel()
		kindGoals := [][]string{
			{"up"}, {"down"}, {"cluster"}, {"metrics-server"}, {"image-load"}, {"subscription-image"}, {"build-image"},
			{"orchestration"}, {"orchestrator"}, {"e2e"}, {"bedrock-live"}, {"bedrock-credentials"},
			{"task"}, {"host-kubeconfig-before"},
			{"down", "cluster-check"},
		}
		for _, plat := range []string{"existing", "disposable"} {
			for _, goals := range kindGoals {
				t.Run(plat+" "+strings.Join(goals, " "), func(t *testing.T) {
					t.Parallel()
					f := newGuardedMake(t)
					res := f.makeWithEnv(t, []string{"DRYDOCK_PLATFORM=" + plat}, append([]string{"-n"}, goals...)...)
					assert.NotEqual(t, 0, res.code, res.stdout)
					assert.Contains(t, res.stderr, "require DRYDOCK_PLATFORM=kind")
					assert.Empty(t, f.calls(t), "zero Terraform, Docker, or script invocations")
				})
			}
		}
	})

	t.Run("make-shell strips admin/trust vars on non-admin recipes and Makefile exports ENOTDIR KUBECONFIG", func(t *testing.T) {
		t.Parallel()
		f := makeFixture(t)
		dump := "#!/bin/sh\n/usr/bin/env > \"" + f.rec + "/env-${0##*/}-${DRYDOCK_PLATFORM:-kind}\"\nexit 0\n"
		writeFile(t, filepath.Join(f.root, "hack", "tools.sh"), dump, 0o700)
		writeFile(t, filepath.Join(f.root, "hack", "cluster-check.sh"), dump, 0o700)

		res := f.makeWithEnv(t, []string{
			"DRYDOCK_PLATFORM=existing",
			"DRYDOCK_EXISTING_ADMIN_RECIPE=1",
			"DRYDOCK_KUBECONFIG=/tmp/existing-kc",
			"DRYDOCK_KAGENT_CONFIG=/tmp/admin-cfg.yaml",
		}, "tools")
		require.Equal(t, 0, res.code, res.stderr)
		data, err := os.ReadFile(filepath.Join(f.rec, "env-tools.sh-existing"))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "DRYDOCK_KAGENT_CONFIG=")
		assert.NotContains(t, string(data), "DRYDOCK_KUBECONFIG=")
		assert.NotContains(t, string(data), "DRYDOCK_EXISTING_ADMIN_RECIPE=1")
		assert.Contains(t, string(data), "KUBECONFIG=/dev/null/drydock-disabled")

		res = f.makeWithEnv(t, []string{
			"DRYDOCK_PLATFORM=disposable",
			"DRYDOCK_EXISTING_ADMIN_RECIPE=1",
			"DRYDOCK_DISPOSABLE_TRUST_FILE=/tmp/disp.json",
			"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + strings.Repeat("a", 64),
			"DRYDOCK_KAGENT_CONFIG=/tmp/admin-cfg.yaml",
		}, "tools")
		require.Equal(t, 0, res.code, res.stderr)
		dispData, err := os.ReadFile(filepath.Join(f.rec, "env-tools.sh-disposable"))
		require.NoError(t, err)
		assert.NotContains(t, string(dispData), "DRYDOCK_DISPOSABLE_TRUST_FILE=")
		assert.NotContains(t, string(dispData), "DRYDOCK_DISPOSABLE_TRUST_SHA256=")
		assert.NotContains(t, string(dispData), "DRYDOCK_KAGENT_CONFIG=")
		assert.NotContains(t, string(dispData), "DRYDOCK_EXISTING_ADMIN_RECIPE=1")
		assert.Contains(t, string(dispData), "KUBECONFIG=/dev/null/drydock-disabled")

		// Admin recipe (cluster-check) under existing receives both and still starts with ENOTDIR KUBECONFIG.
		res = f.makeWithEnv(t, []string{
			"DRYDOCK_PLATFORM=existing",
			"DRYDOCK_KUBECONFIG=/tmp/existing-kc",
			"DRYDOCK_KAGENT_CONFIG=/tmp/admin-cfg.yaml",
		}, "cluster-check")
		require.Equal(t, 0, res.code, res.stderr)
		adminData, err := os.ReadFile(filepath.Join(f.rec, "env-cluster-check.sh-existing"))
		require.NoError(t, err)
		assert.Contains(t, string(adminData), "DRYDOCK_EXISTING_ADMIN_RECIPE=1")
		assert.Contains(t, string(adminData), "DRYDOCK_KUBECONFIG=/tmp/existing-kc")
		assert.Contains(t, string(adminData), "DRYDOCK_KAGENT_CONFIG=/tmp/admin-cfg.yaml")
		assert.Contains(t, string(adminData), "KUBECONFIG=/dev/null/drydock-disabled")
	})
}

func TestExistingAdminLibPlatformGuardsAndENOTDIR(t *testing.T) {
	t.Parallel()
	_, statErr := os.Stat("/dev/null/drydock-disabled")
	require.ErrorIs(t, statErr, syscall.ENOTDIR, "expected ENOTDIR for /dev/null/drydock-disabled")

	cases := []struct {
		name     string
		env      []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "default kind sets repo kubeconfig", wantCode: 0, wantOut: "/.kube/config\n"},
		{name: "existing sets ENOTDIR sentinel", env: []string{"DRYDOCK_PLATFORM=existing"}, wantCode: 0, wantOut: "/dev/null/drydock-disabled\n"},
		{name: "disposable sets ENOTDIR sentinel", env: []string{"DRYDOCK_PLATFORM=disposable"}, wantCode: 0, wantOut: "/dev/null/drydock-disabled\n"},
		{name: "invalid platform exits 2", env: []string{"DRYDOCK_PLATFORM=bogus"}, wantCode: 2, wantErr: "invalid DRYDOCK_PLATFORM"},
		{name: "whitespace platform exits 2", env: []string{"DRYDOCK_PLATFORM=kind existing"}, wantCode: 2, wantErr: "invalid DRYDOCK_PLATFORM"},
		{name: "DRYDOCK_KUBECONFIG under kind exits 2", env: []string{"DRYDOCK_KUBECONFIG=/tmp/kc"}, wantCode: 2, wantErr: "DRYDOCK_KUBECONFIG is allowed only"},
		{name: "DRYDOCK_KUBECONFIG under disposable exits 2", env: []string{"DRYDOCK_PLATFORM=disposable", "DRYDOCK_KUBECONFIG=/tmp/kc"}, wantCode: 2, wantErr: "DRYDOCK_KUBECONFIG is allowed only"},
		{name: "disposable trust file under existing exits 2", env: []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_DISPOSABLE_TRUST_FILE=/tmp/t"}, wantCode: 2, wantErr: "DRYDOCK_DISPOSABLE_TRUST_FILE"},
		{name: "disposable trust sha under kind exits 2", env: []string{"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + strings.Repeat("a", 64)}, wantCode: 2, wantErr: "DRYDOCK_DISPOSABLE_TRUST_SHA256"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.pre = tc.env
			res := f.bash(t, `printf '%s\n' "$KUBECONFIG"`)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			if tc.wantOut != "" {
				assert.True(t, strings.HasSuffix(res.stdout, tc.wantOut), "got stdout %q", res.stdout)
			}
			if tc.wantErr != "" {
				assert.Contains(t, res.stderr, tc.wantErr)
			}
		})
	}

	t.Run("clean_env fails closed on non-kind DRYDOCK_PLATFORM for scripts that do not opt in", func(t *testing.T) {
		t.Parallel()
		for _, sc := range []struct {
			name   string
			script string
			extra  []string
			args   []string
		}{
			{"task.sh", "task.sh", []string{"gateway-client.sh"}, []string{"hello"}},
			{"pr-review.sh", "pr-review.sh", nil, []string{"1"}},
			{"eks-scan.sh", "eks-scan.sh", nil, nil},
			{"aws.sh eks plan", "aws.sh", nil, []string{"eks", "plan"}},
		} {
			for _, plat := range []string{"existing", "disposable"} {
				t.Run(sc.name+" under "+plat, func(t *testing.T) {
					t.Parallel()
					f := newFixture(t, append([]string{sc.script}, sc.extra...)...)
					res := f.run(t, sc.script, sc.args, "DRYDOCK_PLATFORM="+plat)
					assert.Equal(t, 2, res.code, res.stderr)
					assert.Contains(t, res.stderr, "DRYDOCK_PLATFORM="+plat+" is not supported by this script")
					assert.Empty(t, f.calls(t), "must fail before invoking kind or any tool")
					assert.Empty(t, f.childEnvs(t, "kind"))
				})
			}
		}
	})
}

func TestExistingAdminKubeconfigProjection(t *testing.T) {
	t.Parallel()

	t.Run("existing mode projects 4 mTLS scalar fields for YAML and JSON kubeconfigs", func(t *testing.T) {
		t.Parallel()
		jsonKC, err := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "Config",
			"clusters": []map[string]any{{
				"name": "j",
				"cluster": map[string]any{
					"server":                     testExistingServer,
					"certificate-authority-data": b64String(testExistingCAPEM),
				},
			}},
			"users": []map[string]any{{
				"name": "j",
				"user": map[string]any{
					"client-certificate-data": b64String(testClientCertPEM),
					"client-key-data":         b64String(testClientKeyPEM),
				},
			}},
		})
		require.NoError(t, err)

		for _, tc := range []struct {
			name    string
			kcBody  string
			wantSub string
		}{
			{"YAML mTLS", makeYAMLKubeconfig(testExistingServer, testExistingCAPEM), "client-key-data: " + b64String(testClientKeyPEM)},
			{"JSON mTLS", string(jsonKC), "client-certificate-data: " + b64String(testClientCertPEM)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := clusterCheckFixture(t)
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, tc.kcBody)
				res := f.run(t, "cluster-check.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kcPath)
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stdout, "platform: existing")
				assert.Contains(t, res.stdout, "server: "+testExistingServer)
				assert.Empty(t, f.childEnvs(t, "kind"), "kind never ran under existing")
				files, globErr := filepath.Glob(filepath.Join(f.rec, "kubeconfig-kubectl-*"))
				require.NoError(t, globErr)
				require.NotEmpty(t, files)
				projected, readErr := os.ReadFile(files[0])
				require.NoError(t, readErr)
				assert.Contains(t, string(projected), "server: "+testExistingServer)
				assert.Contains(t, string(projected), tc.wantSub)
			})
		}
	})

	t.Run("disposable mode verifies full-file SHA-256 and kube-system marker", func(t *testing.T) {
		t.Parallel()
		f := clusterCheckFixture(t)
		trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
		res := f.run(t, "cluster-check.sh", nil,
			"DRYDOCK_PLATFORM=disposable",
			"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
			"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
			"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, testDisposableServer),
		)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "platform: disposable")
		assert.Contains(t, res.stdout, "server: "+testDisposableServer)
	})

	t.Run("kubectl stderr warnings do not break existing-admin or cluster-check", func(t *testing.T) {
		t.Parallel()
		const skewWarn = "Warning: version skew between client and server"
		t.Run("existing mode", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
			res := f.run(t, "cluster-check.sh", nil,
				"DRYDOCK_PLATFORM=existing",
				"DRYDOCK_KUBECONFIG="+kcPath,
				"STUB_STDERR_WARN="+skewWarn,
			)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, "readyz: ok")
			assert.Contains(t, res.stdout, "platform: existing")
		})
		t.Run("disposable mode", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
			res := f.run(t, "cluster-check.sh", nil,
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
				"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, testDisposableServer),
				"STUB_STDERR_WARN="+skewWarn,
			)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, "readyz: ok")
			assert.Contains(t, res.stdout, "platform: disposable")
		})
	})

	t.Run("server URL canonicalization matches equivalent forms and catches cross-form collisions", func(t *testing.T) {
		t.Parallel()
		equivalents := []struct {
			name        string
			trustServer string
			kcServer    string
			wantCanon   string
		}{
			{"omitted port equals :443", "https://192.0.2.1:443", "https://192.0.2.1", "https://192.0.2.1:443"},
			{"explicit :443 equals omitted port", "https://192.0.2.1", "https://192.0.2.1:443", "https://192.0.2.1:443"},
			{"IPv6 uncompressed equals compressed", "https://[2001:0db8:0000:0000:0000:0000:0000:0001]:6443", "https://[2001:db8::1]:6443", "https://[2001:db8::1]:6443"},
			{"IPv4-mapped IPv6 equals IPv4", "https://192.0.2.1:6443", "https://[::ffff:192.0.2.1]:6443", "https://192.0.2.1:6443"},
			{"trailing DNS dot equals bare DNS name", "https://api.example.test:6443", "https://api.example.test.:6443", "https://api.example.test:6443"},
		}
		for _, tc := range equivalents {
			t.Run("existing "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := clusterCheckFixture(t)
				kcPath, _ := setupExistingTrust(t, f, tc.trustServer, testExistingCAPEM, makeYAMLKubeconfig(tc.kcServer, testExistingCAPEM))
				res := f.run(t, "cluster-check.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kcPath)
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stdout, "server: "+tc.wantCanon)
			})
		}

		t.Run("disposable marker api_server canonicalizes omitted :443", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			trustFile, trustSHA := setupDisposableTrust(t, "https://198.51.100.1:443", testDisposableCAPEM, makeYAMLKubeconfig("https://198.51.100.1", testDisposableCAPEM))
			res := f.run(t, "cluster-check.sh", nil,
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
				"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, "https://198.51.100.1"),
			)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, "server: https://198.51.100.1:443")
		})

		t.Run("disposable collision detects :443 and IPv4-mapped IPv6 aliases of persistent cluster", func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name, persistentURL, dispURL string
			}{
				{"default port :443 alias", "https://192.0.2.1:443", "https://192.0.2.1"},
				{"IPv4-mapped IPv6 alias", "https://192.0.2.1:6443", "https://[::ffff:192.0.2.1]:6443"},
				{"trailing DNS dot alias", "https://api.example.test:6443", "https://api.example.test.:6443"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					f := clusterCheckFixture(t)
					_, _ = setupExistingTrust(t, f, tc.persistentURL, testExistingCAPEM, makeYAMLKubeconfig(tc.persistentURL, testExistingCAPEM))
					trustFile, trustSHA := setupDisposableTrust(t, tc.dispURL, testDisposableCAPEM, makeYAMLKubeconfig(tc.dispURL, testDisposableCAPEM))
					res := f.run(t, "cluster-check.sh", nil,
						"DRYDOCK_PLATFORM=disposable",
						"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
						"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
						"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, tc.dispURL),
					)
					assert.NotEqual(t, 0, res.code, res.stdout)
					assert.Contains(t, res.stderr, "collides with enrolled persistent cluster-trust.json")
				})
			}
		})
	})

	t.Run("malformed kubeconfig errors never echo secret canaries from broken lines, anchors, or URLs", func(t *testing.T) {
		t.Parallel()
		const canary = "CANARY_SECRET_XYZ_999"
		cases := []struct {
			name   string
			kcBody string
		}{
			{"broken YAML line with secret", "apiVersion: v1\nkind: Config\nnot-a-mapping " + canary + "\n"},
			{"anchor value with secret", "apiVersion: v1\nkind: Config\nclusters: &" + canary + "\n"},
			{"http URL with userinfo secret", makeYAMLKubeconfig("http://user:"+canary+"@192.0.2.1:6443", testExistingCAPEM)},
			{"https URL with userinfo secret", makeYAMLKubeconfig("https://user:"+canary+"@192.0.2.1:6443", testExistingCAPEM)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := clusterCheckFixture(t)
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, tc.kcBody)
				res := f.run(t, "cluster-check.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kcPath)
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.NotContains(t, res.stderr, canary, "stderr must never echo raw kubeconfig content")
				assert.NotContains(t, res.stdout, canary)
			})
		}
	})

	validKC := makeYAMLKubeconfig(testExistingServer, testExistingCAPEM)
	negatives := []struct {
		name    string
		mutate  func(t *testing.T, f *fixture) []string
		wantErr string
	}{
		{
			name: "static bearer token kubeconfig rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeTokenKubeconfig(testExistingServer, testExistingCAPEM, "synthetic-admin-token-01"))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'token' is forbidden",
		},
		{
			name: "exec plugin rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-key-data:", "    exec:\n      command: /bin/sh\n    client-key-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'exec' is forbidden",
		},
		{
			name: "auth-provider rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-key-data:", "    auth-provider:\n      name: gcp\n    client-key-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'auth-provider' is forbidden",
		},
		{
			name: "tokenFile rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-key-data:", "    tokenFile: /etc/hosts\n    client-key-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'tokenFile' is forbidden",
		},
		{
			name: "external client-certificate path rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-certificate-data:", "    client-certificate: /tmp/c.pem\n    client-certificate-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'client-certificate' is forbidden",
		},
		{
			name: "external client-key path rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-key-data:", "    client-key: /tmp/k.pem\n    client-key-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'client-key' is forbidden",
		},
		{
			name: "external certificate-authority path rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    server:", "    certificate-authority: /tmp/ca.pem\n    server:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'certificate-authority' is forbidden",
		},
		{
			name: "insecure-skip-tls-verify rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    server:", "    insecure-skip-tls-verify: true\n    server:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'insecure-skip-tls-verify' is forbidden",
		},
		{
			name: "proxy-url rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    server:", "    proxy-url: http://127.0.0.1:8888\n    server:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'proxy-url' is forbidden",
		},
		{
			name: "tls-server-name rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    server:", "    tls-server-name: evil.example.test\n    server:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "field 'tls-server-name' is forbidden",
		},
		{
			name: "empty trailing port rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://192.0.2.1:", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "has an empty port",
		},
		{
			name: "bare trailing question mark rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://192.0.2.1:6443?", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "without path, query, or fragment",
		},
		{
			name: "bare trailing fragment hash rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://192.0.2.1:6443#", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "without path, query, or fragment",
		},
		{
			name: "malformed bracketed host suffix rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://[2001:db8::1]foo:6443", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "malformed bracketed host",
		},
		{
			name: "bracketed IPv4 literal rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://[192.0.2.1]:6443", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "bracketed host must be a valid IPv6 literal",
		},
		{
			name: "all-digit final DNS label rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://3221225985:6443", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "invalid numeric hostname",
		},
		{
			name: "octal-style numeric final DNS label rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://0177.0.0.1:6443", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "invalid numeric hostname",
		},
		{
			name: "hex 0x final DNS label rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig("https://0xC0000201:6443", testExistingCAPEM))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "invalid numeric hostname",
		},
		{
			name: "non-ASCII persistent api_ca_sha256 fails cleanly without TypeError",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				trustDir := filepath.Join(f.home, ".config", "drydock")
				require.NoError(t, os.MkdirAll(trustDir, 0o700))
				badTrust, _ := json.Marshal(map[string]string{
					"api_server":    testExistingServer,
					"api_ca_sha256": "not-ascii-é-hash",
				})
				writeFile(t, filepath.Join(trustDir, "cluster-trust.json"), string(badTrust)+"\n", 0o600)
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
				}
			},
			wantErr: "persistent cluster-trust.json api_ca_sha256 must be 64 lowercase hex characters",
		},
		{
			name: "content after YAML document end marker rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := validKC + "...\nextra: true\n"
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "content after YAML document end marker",
		},
		{
			name: "multi-cluster ambiguity rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "clusters:\n", "clusters:\n- name: extra\n  cluster:\n    server: "+testExistingServer+"\n    certificate-authority-data: "+b64String(testExistingCAPEM)+"\n", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "exactly one cluster entry",
		},
		{
			name: "mismatched api_server rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, "https://192.0.2.2:6443", testExistingCAPEM, validKC)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "does not match trusted api_server",
		},
		{
			name: "mismatched api_ca_sha256 rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testDisposableCAPEM, validKC)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "does not match trusted api_ca_sha256",
		},
		{
			name: "default host ~/.kube/config rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				_, _ = setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				hostKC := filepath.Join(f.home, ".kube", "config")
				writeFile(t, hostKC, validKC, 0o600)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + hostKC}
			},
			wantErr: "default host kubeconfig",
		},
		{
			name: "group-readable kubeconfig rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				require.NoError(t, os.Chmod(kc, 0o640)) //nolint:gosec // intentional negative test
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "group or world permissions",
		},
		{
			name: "symlink kubeconfig rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				link := filepath.Join(filepath.Dir(kc), "kc-link")
				require.NoError(t, os.Symlink(kc, link))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + link}
			},
			wantErr: "symbolic link",
		},
		{
			name: "symlinked ~/.config/drydock trust directory rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, trust := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				realDir := filepath.Dir(trust)
				moved := realDir + "-moved"
				require.NoError(t, os.Rename(realDir, moved))
				require.NoError(t, os.Symlink(moved, realDir))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "cluster trust directory",
		},
		{
			name: "group-writable ~/.config/drydock trust directory rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, trust := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				require.NoError(t, os.Chmod(filepath.Dir(trust), 0o770)) //nolint:gosec // intentional negative test
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "writable by its group or by others",
		},
		{
			name: "unenrolled missing cluster-trust.json rejected",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, trust := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				require.NoError(t, os.Remove(trust))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			},
			wantErr: "does not exist",
		},
		{
			name: "existing mode rejects disposable cluster marker",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc, "STUB_DISPOSABLE_CM=configmap/drydock-e2e-disposable"}
			},
			wantErr: "refusing existing-cluster admin against a disposable cluster",
		},
		{
			name: "disposable mode rejects bad SHA-256",
			mutate: func(t *testing.T, _ *fixture) []string {
				t.Helper()
				trustFile, _ := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + strings.Repeat("0", 64),
				}
			},
			wantErr: "sha256 does not match",
		},
		{
			name: "disposable mode rejects missing cluster marker",
			mutate: func(t *testing.T, _ *fixture) []string {
				t.Helper()
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM_RC=1",
				}
			},
			wantErr: "marker kube-system/drydock-e2e-disposable is missing",
		},
		{
			name: "disposable mode rejects marker missing mode=disposable even if disposable=true",
			mutate: func(t *testing.T, _ *fixture) []string {
				t.Helper()
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				doc, _ := json.Marshal(map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata":   map[string]any{"name": "drydock-e2e-disposable", "namespace": "kube-system"},
					"data": map[string]any{
						"disposable":  "true",
						"cluster_uid": testDisposableUID,
						"api_server":  testDisposableServer,
					},
				})
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM=" + string(doc),
				}
			},
			wantErr: "must set mode=disposable",
		},
		{
			name: "disposable mode rejects malformed marker api_server without traceback",
			mutate: func(t *testing.T, _ *fixture) []string {
				t.Helper()
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, "https://198.51.100.1:"),
				}
			},
			wantErr: "has an empty port",
		},
		{
			name: "disposable mode rejects mismatched cluster_uid",
			mutate: func(t *testing.T, _ *fixture) []string {
				t.Helper()
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM=" + disposableMarkerJSON("wrong-uid", testDisposableServer),
				}
			},
			wantErr: "cluster_uid does not match",
		},
		{
			name: "disposable mode rejects persistent cluster-trust.json collision",
			mutate: func(t *testing.T, f *fixture) []string {
				t.Helper()
				_, _ = setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				trustFile, trustSHA := setupDisposableTrust(t, testExistingServer, testExistingCAPEM, validKC)
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, testExistingServer),
				}
			},
			wantErr: "collides with enrolled persistent cluster-trust.json",
		},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			env := tc.mutate(t, f)
			res := f.run(t, "cluster-check.sh", nil, env...)
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, tc.wantErr)
			assert.NotContains(t, res.stderr, "Traceback (most recent call last)")
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "get --raw=/readyz", "never proceeds past kubeconfig guard")
		})
	}
}

func TestExistingAdminHostileEnvIsolation(t *testing.T) {
	t.Parallel()
	for _, plat := range []string{"existing", "disposable"} {
		t.Run(plat+" strips hostile proxy, helm, kuberc, and HOME before kubectl", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			hostileHome, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			writeFile(t, filepath.Join(hostileHome, ".kube", "config"), "evil: true\n", 0o600)
			writeFile(t, filepath.Join(hostileHome, ".kube", "kuberc"), "evil: true\n", 0o600)

			var platEnv []string
			if plat == "existing" {
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
				platEnv = []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kcPath}
			} else {
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				platEnv = []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
					"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, testDisposableServer),
				}
			}
			hostile := []string{
				"HTTPS_PROXY=http://127.0.0.1:9999",
				"HTTP_PROXY=http://127.0.0.1:9999",
				"ALL_PROXY=socks5://127.0.0.1:9999",
				"HELM_KUBEAPISERVER=https://192.0.2.99:6443",
				"HELM_KUBETOKEN=hostile-token-canary",
				"KUBERC=" + filepath.Join(hostileHome, ".kube", "kuberc"),
				"HOME=" + hostileHome,
			}
			res := f.run(t, "cluster-check.sh", nil, append(platEnv, hostile...)...)
			require.Equal(t, 0, res.code, res.stderr)
			envs := f.childEnvs(t, "kubectl")
			require.NotEmpty(t, envs)
			for _, env := range envs {
				for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "HELM_KUBEAPISERVER", "HELM_KUBETOKEN"} {
					_, present := env[k]
					assert.False(t, present, "kubectl must not inherit %s", k)
				}
				assert.Equal(t, "off", env["KUBERC"])
				assert.NotEqual(t, hostileHome, env["HOME"])
			}
		})

		t.Run(plat+" refuses hostile TMPDIR inside repo before kubectl", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			badTmp := filepath.Join(f.root, "tmp-inside-repo")
			require.NoError(t, os.MkdirAll(badTmp, 0o700))
			var platEnv []string
			if plat == "existing" {
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
				platEnv = []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kcPath}
			} else {
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				platEnv = []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
				}
			}
			res := f.run(t, "cluster-check.sh", nil, append(platEnv, "TMPDIR="+badTmp)...)
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, "TMPDIR")
			assert.Empty(t, f.callsTo(t, "kubectl"))
		})
	}
}

func TestExistingAdminEnrollmentBeforeKeyringAndDisposableMockOnly(t *testing.T) {
	t.Parallel()

	t.Run("disposable refuses non-mock profiles and put-secret before keyring or kubectl", func(t *testing.T) {
		t.Parallel()
		for _, platform := range []string{"macos", "linux"} {
			for _, profile := range []string{"anthropic", "openrouter", "bedrock"} {
				t.Run(platform+" profile "+profile, func(t *testing.T) {
					t.Parallel()
					f := keyringProfileFor(t, profile, platform, map[string]string{
						"ANTHROPIC_API_KEY":  keyringSecret,
						"OPENROUTER_API_KEY": keyringSecret,
					})
					trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
					res := f.run(t, "profile.sh", []string{profile},
						"DRYDOCK_PLATFORM=disposable",
						"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
						"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
						"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, testDisposableServer),
					)
					assert.Equal(t, 2, res.code, res.stderr)
					assert.Contains(t, res.stderr, "DRYDOCK_PLATFORM=disposable supports only INFERENCE_PROFILE=mock")
					assert.Empty(t, f.callsTo(t, "security"))
					assert.Empty(t, f.callsTo(t, "secret-tool"))
					assert.Empty(t, f.callsTo(t, "kubectl"))
					assert.Empty(t, f.callsTo(t, "helm"))
				})
			}
			t.Run(platform+" put-secret.sh refused under disposable", func(t *testing.T) {
				t.Parallel()
				f, sc := putSecretKeyringFixture(t, platform, "ANTHROPIC_API_KEY")
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				res := f.run(t, sc.script, sc.args,
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
				)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "DRYDOCK_PLATFORM=disposable is mock-only")
				assert.Empty(t, f.callsTo(t, "security"))
				assert.Empty(t, f.callsTo(t, "secret-tool"))
				assert.Empty(t, f.callsTo(t, "kubectl"))
			})
		}

		// Positive control: mock profile succeeds against a valid enrolled disposable fixture.
		f := newFixture(t, "profile.sh")
		f.gitInit(t)
		withSecretScripts(t, f)
		f.trusted(t, "kubectl", `case "$*" in
  *"get configmap drydock-e2e-disposable"*) printf '%s\n' "$STUB_DISPOSABLE_CM"; exit 0 ;;
  *"get svc inference-gateway -o jsonpath="*) printf 'ClusterIP\n8080 8081\n\nEND\n'; exit 0 ;;
esac
`+kubectlStubBody)
		// Every selection reads the release's values and Helm's dry run with the verified jq before it changes
		// anything; a release with no values keeps this control about the platform checks. Off kind the mock image
		// must be pinned by digest, so a deployment file pins it and helm answers with the real dry run of that file.
		deployment := "mock:\n  image: registry.test/drydock/mock-llm@sha256:" + strings.Repeat("a", 64) + "\n"
		values := filepath.Join(f.rec, "deployment.yaml")
		writeFile(t, values, deployment, 0o600)
		writeFile(t, filepath.Join(f.rec, "dryrun.json"), mockDryRun(t, deployment), 0o600)
		f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
		f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' null ;;
  "install drydock "*) cat "$REC/dryrun.json" ;;
esac
exit 0`)
		trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
		res := f.run(t, "profile.sh", []string{"mock"},
			"DRYDOCK_VALUES="+values,
			"DRYDOCK_PLATFORM=disposable",
			"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
			"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
			"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, testDisposableServer),
		)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "profile mock ready")
	})

	t.Run("unenrolled or malicious existing kubeconfig stops before macOS security or Linux secret-tool", func(t *testing.T) {
		t.Parallel()
		validKC := makeYAMLKubeconfig(testExistingServer, testExistingCAPEM)
		badCases := []struct {
			name   string
			mutate func(t *testing.T, f *fixture) []string
		}{
			{"unenrolled cluster-trust.json", func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, trust := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				require.NoError(t, os.Remove(trust))
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			}},
			{"exec plugin kubeconfig", func(t *testing.T, f *fixture) []string {
				t.Helper()
				bad := strings.Replace(validKC, "    client-key-data:", "    exec:\n      command: /bin/sh\n    client-key-data:", 1)
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, bad)
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			}},
			{"tampered .bin/kubectl", func(t *testing.T, f *fixture) []string {
				t.Helper()
				kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, validKC)
				plant(t, f, "kubectl")
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
			}},
		}
		for _, platform := range []string{"macos", "linux"} {
			for _, bc := range badCases {
				t.Run(platform+" profile.sh "+bc.name, func(t *testing.T) {
					t.Parallel()
					f := keyringProfile(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
					env := bc.mutate(t, f)
					res := f.run(t, "profile.sh", []string{"anthropic"}, env...)
					assert.NotEqual(t, 0, res.code, res.stdout)
					assert.Empty(t, f.callsTo(t, "security"), "zero macOS security calls")
					assert.Empty(t, f.callsTo(t, "secret-tool"), "zero Linux secret-tool calls")
					assert.Empty(t, f.plantedRuns(t))
				})
				t.Run(platform+" put-secret.sh "+bc.name, func(t *testing.T) {
					t.Parallel()
					f, sc := putSecretKeyringFixture(t, platform, "ANTHROPIC_API_KEY")
					env := bc.mutate(t, f)
					res := f.run(t, sc.script, sc.args, env...)
					assert.NotEqual(t, 0, res.code, res.stdout)
					assert.Empty(t, f.callsTo(t, "security"), "zero macOS security calls")
					assert.Empty(t, f.callsTo(t, "secret-tool"), "zero Linux secret-tool calls")
					assert.Empty(t, f.plantedRuns(t))
				})
			}
		}
	})
}

func TestInstallKagentSnapshotAndAuthGuard(t *testing.T) {
	t.Parallel()

	t.Run("DRYDOCK_KAGENT_CONFIG is refused under kind", func(t *testing.T) {
		t.Parallel()
		f := installKagentFixture(t, false)
		res := f.run(t, "install-kagent.sh", nil, "DRYDOCK_KAGENT_CONFIG=/tmp/custom.yaml")
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "DRYDOCK_KAGENT_CONFIG is allowed only when DRYDOCK_PLATFORM=existing or disposable")
		assert.Empty(t, f.calls(t))
	})

	t.Run("real Helm 4.3.3 auth guard accepts real kagent-export values and rejects tampered or missing auth before cluster contact", func(t *testing.T) {
		t.Parallel()
		repoExport := readRepoFile(t, "install", "kagent-export", "values", "kagent.yaml")
		cases := []struct {
			name     string
			yaml     string
			wantCode int
			wantErr  string
		}{
			{"real install/kagent-export/values/kagent.yaml passes", repoExport, 0, ""},
			{"tampered mode insecure fails", "config:\n  server:\n    auth:\n      mode: insecure\n      serviceAccount:\n        authority: drydock\n", 1, "auth configuration failed validation"},
			{"tampered authority fails", "config:\n  server:\n    auth:\n      mode: trusted-proxy\n      serviceAccount:\n        authority: other\n", 1, "auth configuration failed validation"},
			{"missing auth block fails", "controller:\n  resources:\n    requests:\n      cpu: 25m\n", 1, "auth configuration failed validation"},
			{"non-map config fails", "config: insecure\n", 1, "auth configuration failed validation"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, true)
				res := f.run(t, "install-kagent.sh", nil, "KAGENT_DRYRUN_YAML="+tc.yaml)
				assert.Equal(t, tc.wantCode, res.code, res.stderr)
				if tc.wantCode != 0 {
					assert.Contains(t, res.stderr, tc.wantErr)
					assert.Empty(t, f.callsTo(t, "kubectl"), "cluster never contacted when auth guard fails")
					assert.Len(t, f.callsTo(t, "kagent"), 1, "only dry-run ran; install never ran")
				} else {
					assert.Len(t, f.callsTo(t, "kagent"), 2, "dry-run then install")
				}
			})
		}
	})

	t.Run("real Helm 4.3.3 scope guard requires the controller's rights to stop at kagent before cluster contact", func(t *testing.T) {
		t.Parallel()
		const auth = "config:\n  server:\n    auth:\n      mode: trusted-proxy\n      serviceAccount:\n        authority: drydock\n"
		const scope = "global:\n  watchNamespaces: [kagent]\n"
		const (
			globalMust = "global.watchNamespaces must be [\"kagent\"] (got "
			rbacMust   = "rbac.namespaces must be unset (got "
			watchMust  = "config.kubernetes.watchNamespaces must be unset or [\"kagent\"] (got "
			nsMust     = "namespaceOverride must be unset or \"kagent\" (got "
		)
		cases := []struct {
			name    string
			yaml    string
			wantErr string
		}{
			{"shipped install/values/kagent.yaml passes", readRepoFile(t, "install", "values", "kagent.yaml"), ""},
			{"block list, empty rbac map and the same config watch list pass", auth + "  kubernetes:\n    watchNamespaces: [kagent]\nglobal:\n  watchNamespaces:\n    - kagent\nrbac: {}\n", ""},
			{"namespace override of kagent passes", auth + scope + "namespaceOverride: kagent\n", ""},
			{"scope missing", auth, globalMust + "null)"},
			{"global without watchNamespaces", auth + "global:\n  imageRegistry: \"\"\n", globalMust + "null)"},
			{"scope empty", auth + "global:\n  watchNamespaces: []\n", globalMust + "[])"},
			{"scope with a second namespace", auth + "global:\n  watchNamespaces: [kagent, drydock-inference]\n", globalMust + "[\"kagent\",\"drydock-inference\"])"},
			{"scope is another namespace", auth + "global:\n  watchNamespaces: [default]\n", globalMust + "[\"default\"])"},
			{"scope as a string", auth + "global:\n  watchNamespaces: kagent\n", globalMust + "\"kagent\")"},
			{"global is not a map", auth + "global: kagent\n", globalMust + "null)"},
			{"rbac.namespaces set", auth + scope + "rbac:\n  namespaces: [kagent, drydock-inference]\n", rbacMust + "[\"kagent\",\"drydock-inference\"])"},
			{"rbac.namespaces empty restores the cluster-wide roles", auth + scope + "rbac:\n  namespaces: []\n", rbacMust + "[])"},
			{"rbac.namespaces null restores the cluster-wide roles", auth + scope + "rbac:\n  namespaces:\n", rbacMust + "null)"},
			{"config watch list adds a namespace to the roles", auth + "  kubernetes:\n    watchNamespaces: [drydock-inference]\n" + scope, watchMust + "[\"drydock-inference\"])"},
			{"empty config watch list means every namespace", auth + "  kubernetes:\n    watchNamespaces: []\n" + scope, watchMust + "[])"},
			{"null config watch list", auth + "  kubernetes:\n    watchNamespaces:\n" + scope, watchMust + "null)"},
			{"empty string config watch list", auth + "  kubernetes:\n    watchNamespaces: \"\"\n" + scope, watchMust + "\"\")"},
			{"false config watch list", auth + "  kubernetes:\n    watchNamespaces: false\n" + scope, watchMust + "false)"},
			{"namespace override moves the controller out of kagent", auth + scope + "namespaceOverride: default\n", nsMust + "\"default\")"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, true)
				res := f.run(t, "install-kagent.sh", nil, "KAGENT_DRYRUN_YAML="+tc.yaml)
				if tc.wantErr == "" {
					require.Equal(t, 0, res.code, res.stderr)
					assert.Len(t, f.callsTo(t, "kagent"), 2, "dry-run then install")
					return
				}
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.wantErr)
				assert.Contains(t, res.stderr, "global.watchNamespaces=[kagent] with no rbac.namespaces", "the last line names the requirement")
				assert.Empty(t, f.callsTo(t, "kubectl"), "cluster never contacted when the scope guard fails")
				assert.Len(t, f.callsTo(t, "kagent"), 1, "only dry-run ran; install never ran")
			})
		}
	})

	t.Run("connection.namespace must be unset or kagent before cluster contact", func(t *testing.T) {
		t.Parallel()
		shipped := readRepoFile(t, "install", "kagent-config.yaml")
		const must = "connection.namespace must be unset or \"kagent\" (got "
		cases := []struct {
			name     string
			prefix   string
			external bool // an operator's own file in DRYDOCK_KAGENT_CONFIG
			wantErr  string
		}{
			{name: "shipped config passes"},
			{name: "kagent passes", prefix: "connection:\n  namespace: kagent\n"},
			{name: "namespace left empty passes", prefix: "connection:\n  namespace:\n"},
			{name: "operator's file with kagent passes", prefix: "connection:\n  namespace: kagent\n", external: true},
			{name: "another namespace", prefix: "connection:\n  namespace: other\n", wantErr: must + "\"other\")"},
			{name: "empty string", prefix: "connection:\n  namespace: \"\"\n", wantErr: must + "\"\")"},
			{name: "not a string", prefix: "connection:\n  namespace: 5\n", wantErr: must + "5)"},
			{name: "connection is not a mapping", prefix: "connection: other\n", wantErr: "connection must be a mapping"},
			{name: "another namespace in the operator's file", prefix: "connection:\n  namespace: other\n", external: true, wantErr: must + "\"other\")"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, true)
				config := tc.prefix + shipped
				var env []string
				if tc.external {
					kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
					extDir, err := filepath.EvalSymlinks(t.TempDir())
					require.NoError(t, err)
					cfgPath := filepath.Join(extDir, "kagent-config.yaml")
					writeFile(t, cfgPath, strings.ReplaceAll(config, "[values/", "["+filepath.Join(f.root, "install", "values")+"/"), 0o600)
					env = []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kcPath, "DRYDOCK_KAGENT_CONFIG=" + cfgPath}
				} else {
					f.write(t, "install/kagent-config.yaml", config)
				}
				res := f.run(t, "install-kagent.sh", nil, env...)
				if tc.wantErr == "" {
					require.Equal(t, 0, res.code, res.stderr)
					assert.Len(t, f.callsTo(t, "kagent"), 2, "dry-run then install")
					return
				}
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.wantErr)
				assert.Empty(t, f.callsTo(t, "kubectl"), "cluster never contacted")
				assert.Empty(t, f.callsTo(t, "kagent"), "refused before the CLI reads the config")
			})
		}
	})

	t.Run("existing mode snapshots valuesFiles, values_files, quoted keys, and JSON configs into canonical JSON", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			makeCfg func(baseVals, overlayPath string) string
			wantKey string
		}{
			{
				name: "block valuesFiles",
				makeCfg: func(baseVals, overlayPath string) string {
					return "install:\n  defaultModelProvider: Ollama\n  kagent:\n    valuesFiles:\n      - " + baseVals + "\n      - " + overlayPath + "\n"
				},
				wantKey: "valuesFiles",
			},
			{
				name: "snake_case values_files",
				makeCfg: func(baseVals, overlayPath string) string {
					return "install:\n  defaultModelProvider: Ollama\n  kagent:\n    values_files:\n      - " + baseVals + "\n      - " + overlayPath + "\n"
				},
				wantKey: "values_files",
			},
			{
				name: "quoted valuesFiles key",
				makeCfg: func(baseVals, overlayPath string) string {
					return "install:\n  defaultModelProvider: Ollama\n  kagent:\n    \"valuesFiles\": [" + baseVals + ", " + overlayPath + "]\n"
				},
				wantKey: "valuesFiles",
			},
			{
				name: "JSON config",
				makeCfg: func(baseVals, overlayPath string) string {
					b, _ := json.Marshal(map[string]any{
						"install": map[string]any{
							"defaultModelProvider": "Ollama",
							"kagent": map[string]any{
								"valuesFiles": []string{baseVals, overlayPath},
							},
						},
					})
					return string(b) + "\n"
				},
				wantKey: "valuesFiles",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, true)
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))

				extDir, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				overlayPath := filepath.Join(extDir, "overlay.yaml")
				writeFile(t, overlayPath, "ui:\n  enabled: false\n", 0o600)
				cfgPath := filepath.Join(extDir, "kagent-config.yaml")
				writeFile(t, cfgPath, tc.makeCfg(filepath.Join(f.root, "install", "values", "kagent.yaml"), overlayPath), 0o600)

				res := f.run(t, "install-kagent.sh", nil,
					"DRYDOCK_PLATFORM=existing",
					"DRYDOCK_KUBECONFIG="+kcPath,
					"DRYDOCK_KAGENT_CONFIG="+cfgPath,
					"KAGENT_TOCTOU_MUTATE="+overlayPath,
				)
				require.Equal(t, 0, res.code, res.stderr)
				installedCfg, readErr := os.ReadFile(filepath.Join(f.rec, "installed-config.yaml"))
				require.NoError(t, readErr)
				var parsed map[string]any
				require.NoError(t, json.Unmarshal(installedCfg, &parsed), "rewritten config must be valid canonical JSON")
				assert.Contains(t, string(installedCfg), `"`+tc.wantKey+`"`)
				assert.Contains(t, string(installedCfg), "values-0.yaml")
				assert.Contains(t, string(installedCfg), "values-1.yaml")
				assert.NotContains(t, string(installedCfg), overlayPath, "install uses immutable snapshot path, not live overlay path")
				installedOverlay, overlayErr := os.ReadFile(filepath.Join(f.rec, "installed-overlay.yaml"))
				require.NoError(t, overlayErr)
				assert.Equal(t, "ui:\n  enabled: false\n", string(installedOverlay), "mutating the live overlay after dry-run must not affect the snapshotted install")
			})
		}
	})

	t.Run("rejects YAML smuggling, unknown valuesFiles casing, symlinks, traversal, and group-writable values files", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			setup   func(t *testing.T, f *fixture, extDir string) string
			wantErr string
		}{
			{
				name: "YAML flow mapping bypass rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					cfg := filepath.Join(extDir, "flow.yaml")
					writeFile(t, cfg, "install:\n  kagent: { valuesFiles: ["+filepath.Join(f.root, "install", "values", "kagent.yaml")+"] }\n", 0o600)
					return cfg
				},
				wantErr: "flow-style YAML mappings are not permitted",
			},
			{
				name: "YAML anchor rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					cfg := filepath.Join(extDir, "anchor.yaml")
					writeFile(t, cfg, "install:\n  kagent: &a\n    valuesFiles: ["+filepath.Join(f.root, "install", "values", "kagent.yaml")+"]\n", 0o600)
					return cfg
				},
				wantErr: "YAML anchors, aliases, and tags are not permitted",
			},
			{
				name: "content after YAML document end marker rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					cfg := filepath.Join(extDir, "docend.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    valuesFiles: ["+filepath.Join(f.root, "install", "values", "kagent.yaml")+"]\n...\nextra: 1\n", 0o600)
					return cfg
				},
				wantErr: "content after YAML document end marker",
			},
			{
				name: "unknown ValuesFiles casing rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					cfg := filepath.Join(extDir, "case.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    ValuesFiles: ["+filepath.Join(f.root, "install", "values", "kagent.yaml")+"]\n", 0o600)
					return cfg
				},
				wantErr: "unsupported valuesFiles key spelling",
			},
			{
				name: "symlinked values file under values_files rejected",
				setup: func(t *testing.T, _ *fixture, extDir string) string {
					t.Helper()
					target := filepath.Join(extDir, "real-overlay.yaml")
					writeFile(t, target, "ui:\n  enabled: false\n", 0o600)
					link := filepath.Join(extDir, "sym-overlay.yaml")
					require.NoError(t, os.Symlink(target, link))
					cfg := filepath.Join(extDir, "sym.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    values_files:\n      - "+link+"\n", 0o600)
					return cfg
				},
				wantErr: "is a symbolic link",
			},
			{
				name: "group-writable external values file (0664) rejected",
				setup: func(t *testing.T, _ *fixture, extDir string) string {
					t.Helper()
					overlay := filepath.Join(extDir, "gw-overlay.yaml")
					writeFile(t, overlay, "ui:\n  enabled: false\n", 0o600)
					require.NoError(t, os.Chmod(overlay, 0o664)) //nolint:gosec // intentional negative test
					cfg := filepath.Join(extDir, "gw.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    valuesFiles:\n      - "+overlay+"\n", 0o600)
					return cfg
				},
				wantErr: "writable by its group or by others",
			},
			{
				name: "symlinked external dir with .. traversal into repo rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					f.write(t, "install/untracked-escape.yaml", "config:\n  server:\n    auth:\n      mode: insecure\n")
					symDir := filepath.Join(extDir, "sym_to_repo_subdir")
					require.NoError(t, os.Symlink(filepath.Join(f.root, "install", "values"), symDir))
					cfg := filepath.Join(extDir, "dotdot.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    valuesFiles:\n      - "+symDir+"/../untracked-escape.yaml\n", 0o600)
					return cfg
				},
				wantErr: "must not contain '..' path segments",
			},
			{
				name: "symlinked external dir into repo targeting untracked file rejected",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					f.write(t, "install/values/untracked-via-symdir.yaml", "config:\n  server:\n    auth:\n      mode: insecure\n")
					symDir := filepath.Join(extDir, "sym_to_repo_values")
					require.NoError(t, os.Symlink(filepath.Join(f.root, "install", "values"), symDir))
					cfg := filepath.Join(extDir, "symdir.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    valuesFiles:\n      - "+filepath.Join(symDir, "untracked-via-symdir.yaml")+"\n", 0o600)
					return cfg
				},
				wantErr: "not tracked by git",
			},
			{
				name: "glob metacharacter filename inside repo rejected via --literal-pathspecs",
				setup: func(t *testing.T, f *fixture, extDir string) string {
					t.Helper()
					f.write(t, "install/values/*.yaml", "config:\n  server:\n    auth:\n      mode: insecure\n")
					cfg := filepath.Join(extDir, "glob.yaml")
					writeFile(t, cfg, "install:\n  kagent:\n    valuesFiles:\n      - "+filepath.Join(f.root, "install", "values", "*.yaml")+"\n", 0o600)
					return cfg
				},
				wantErr: "not tracked by git",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, false)
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
				extDir, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				cfgPath := tc.setup(t, f, extDir)
				res := f.run(t, "install-kagent.sh", nil,
					"DRYDOCK_PLATFORM=existing",
					"DRYDOCK_KUBECONFIG="+kcPath,
					"DRYDOCK_KAGENT_CONFIG="+cfgPath,
				)
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, tc.wantErr)
				assert.Empty(t, f.callsTo(t, "kagent"))
			})
		}
	})

	t.Run("git-tracked 0664 files inside repository succeed (umask 002) while 0666 fails", func(t *testing.T) {
		t.Parallel()
		t.Run("0664 tracked files pass", func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, true)
			require.NoError(t, os.Chmod(filepath.Join(f.root, "install", "kagent-config.yaml"), 0o664))       //nolint:gosec // intentional umask 002 test
			require.NoError(t, os.Chmod(filepath.Join(f.root, "install", "values", "kagent.yaml"), 0o664))    //nolint:gosec // intentional umask 002 test
			require.NoError(t, os.Chmod(filepath.Join(f.root, "install", "values", "substrate.yaml"), 0o664)) //nolint:gosec // intentional umask 002 test
			res := f.run(t, "install-kagent.sh", nil)
			require.Equal(t, 0, res.code, res.stderr)
		})
		t.Run("0666 world-writable tracked file fails", func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, false)
			require.NoError(t, os.Chmod(filepath.Join(f.root, "install", "values", "kagent.yaml"), 0o666)) //nolint:gosec // intentional negative test
			res := f.run(t, "install-kagent.sh", nil)
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, "writable by others")
			assert.Empty(t, f.callsTo(t, "kagent"))
		})
	})

	t.Run("rejects untracked or ignored valuesFiles inside repository", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, rel string
			ignore    bool
		}{
			{"untracked file under $ROOT", "install/values/untracked-overlay.yaml", false},
			{"gitignored file under $ROOT", "install/values/ignored-overlay.yaml", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, false)
				if tc.ignore {
					f.write(t, ".gitignore", "install/values/ignored-overlay.yaml\n")
					gitRun(t, f.root, "add", ".gitignore")
					gitRun(t, f.root, "commit", "-q", "-m", "gitignore")
				}
				f.write(t, tc.rel, "config:\n  server:\n    auth:\n      mode: insecure\n")
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
				extDir, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				cfgPath := filepath.Join(extDir, "cfg.yaml")
				writeFile(t, cfgPath, "install:\n  kagent:\n    valuesFiles: ["+filepath.Join(f.root, tc.rel)+"]\n", 0o600)

				res := f.run(t, "install-kagent.sh", nil,
					"DRYDOCK_PLATFORM=existing",
					"DRYDOCK_KUBECONFIG="+kcPath,
					"DRYDOCK_KAGENT_CONFIG="+cfgPath,
				)
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, "not tracked by git")
				assert.Empty(t, f.callsTo(t, "kagent"))
			})
		}
	})
}

func TestClusterCheck(t *testing.T) {
	t.Parallel()

	t.Run("passes read-only preflight on kind", func(t *testing.T) {
		t.Parallel()
		f := clusterCheckFixture(t)
		res := f.run(t, "cluster-check.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "platform: kind")
		assert.Contains(t, res.stdout, "server: https://127.0.0.1:34567")
		assert.Contains(t, res.stdout, "readyz: ok")
		assert.Contains(t, res.stdout, "kubernetes: v1.37.3")
		assert.Contains(t, res.stdout, "nodes: 1/1 ready (linux/arm64)")
		assert.Contains(t, res.stdout, "namespaces: kagent=present agentgateway-system=absent drydock-inference=present")
		assert.Contains(t, res.stdout, "\nsnapshot dns: not needed (no snapshot store)\n"+
			"storage class: default standard (rancher.io/local-path)\n"+
			"network policy: on (kindnet; not proven)\n"+
			"worker nodes: none (no node carries the label ate.dev/sandboxClass)\n")
		for _, c := range f.callsTo(t, "kubectl") {
			assert.NotContains(t, c, "apply")
			assert.NotContains(t, c, "create")
			assert.NotContains(t, c, "delete")
			assert.NotContains(t, c, "patch")
		}
	})

	t.Run("kubectl stderr URLs and cert details never leak on marker or cluster-check failure", func(t *testing.T) {
		t.Parallel()
		const secretErr = "Error from server: dial tcp https://192.0.2.1:6443: tls: bad certificate SAN internal.corp"
		t.Run("existing-admin marker check hides kubectl stderr", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
			res := f.run(t, "cluster-check.sh", nil,
				"DRYDOCK_PLATFORM=existing",
				"DRYDOCK_KUBECONFIG="+kcPath,
				"STUB_DISPOSABLE_CM_RC=1",
				"STUB_STDERR_WARN="+secretErr,
			)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "kubectl exited 1")
			assert.NotContains(t, res.stderr, "192.0.2.1:6443")
			assert.NotContains(t, res.stderr, "internal.corp")
		})
		t.Run("disposable marker check hides kubectl stderr", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
			res := f.run(t, "cluster-check.sh", nil,
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
				"STUB_DISPOSABLE_CM_RC=1",
				"STUB_STDERR_WARN="+secretErr,
			)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "kubectl exited 1")
			assert.NotContains(t, res.stderr, "192.0.2.1:6443")
			assert.NotContains(t, res.stderr, "internal.corp")
		})
		t.Run("cluster-check readyz hides kubectl stderr", func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			res := f.run(t, "cluster-check.sh", nil,
				"STUB_READYZ_RC=1",
				"STUB_STDERR_WARN="+secretErr,
			)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "kubectl exited 1")
			assert.NotContains(t, res.stderr, "192.0.2.1:6443")
			assert.NotContains(t, res.stderr, "internal.corp")
		})
	})

	// Off kind a server that passes the minimum and is below the patched release gets one more report line. The
	// fixture's two pins are set here, so a bump of the tracked ones leaves these versions meaning the same.
	patches := []struct {
		name     string
		platform string
		version  string
		reported bool
		wantErr  string // "" for a check that passes
	}{
		{name: "existing at the lowest minor release that lacks the fixes", platform: "existing", version: "v1.37.1", reported: true},
		{name: "existing with a vendor suffix below the patched release", platform: "existing", version: "v1.37.3-eks-abc1234", reported: true},
		{name: "existing at the minimum", platform: "existing", version: "v1.37.0", reported: true},
		{name: "existing at the patched release", platform: "existing", version: "v1.37.4"},
		{name: "existing at the patched release with a vendor suffix", platform: "existing", version: "v1.37.4-eks-abc1234"},
		{name: "existing with a two-digit patch compares by number", platform: "existing", version: "v1.37.10"},
		{name: "existing on a newer minor", platform: "existing", version: "v1.38.0"},
		{name: "existing below the minimum", platform: "existing", version: "v1.36.8", wantErr: "Kubernetes server version v1.36.8 is older than required minimum v1.37.0"},
		{name: "disposable below the patched release", platform: "disposable", version: "v1.37.3", reported: true},
		{name: "disposable at the patched release", platform: "disposable", version: "v1.37.4"},
		{name: "kind at the minimum", platform: "kind", version: "v1.37.0"},
	}
	patchedFixture := func(t *testing.T, platform, patched string) (*fixture, []string) {
		t.Helper()
		f := clusterCheckFixture(t)
		f.setPin(t, "KUBERNETES_VERSION", "1.37.0", false)
		f.setPin(t, "KUBERNETES_PATCHED_VERSION", patched, false)
		switch platform {
		case "existing":
			kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
			return f, []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kcPath}
		case "disposable":
			trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
			return f, []string{
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
				"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, testDisposableServer),
			}
		default:
			return f, nil
		}
	}
	version := func(v string) string { return `STUB_VERSION_JSON={"serverVersion":{"gitVersion":"` + v + `"}}` }
	for _, tc := range patches {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, env := patchedFixture(t, tc.platform, "1.37.4")
			// A caller's own value of the pin does not count: versions.env is what the script reads.
			res := f.run(t, "cluster-check.sh", nil, append(env, version(tc.version), "KUBERNETES_PATCHED_VERSION=1.0.0")...)
			if tc.wantErr != "" {
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, tc.wantErr)
				assert.NotContains(t, res.stdout, "kubernetes patches")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, "kubernetes: "+tc.version+" (min v1.37.0)\n")
			assert.Contains(t, res.stdout, "\nworker nodes: ", "the check ran to its end")
			if !tc.reported {
				assert.NotContains(t, res.stdout, "kubernetes patches")
				assert.NotContains(t, res.stdout, "patched release")
				return
			}
			assert.Equal(t, tc.version+" is below the patched release v1.37.4; move to a platform version that includes the fixes when one is available",
				reportLine(t, res.stdout, "kubernetes patches"))
		})
	}

	t.Run("a patched release pin that is no version stops the check", func(t *testing.T) {
		t.Parallel()
		f, env := patchedFixture(t, "existing", "latest")
		res := f.run(t, "cluster-check.sh", nil, env...)
		assert.NotEqual(t, 0, res.code, res.stdout)
		assert.Contains(t, res.stderr, "cannot parse KUBERNETES_PATCHED_VERSION 'latest' as major.minor.patch")
		assert.NotContains(t, res.stdout, "kubernetes patches")
	})

	failures := []struct {
		name    string
		env     []string
		wantErr string
	}{
		{"readyz not ok", []string{"STUB_READYZ=degraded"}, "expected 'ok'"},
		{"server version below KUBERNETES_VERSION", []string{`STUB_VERSION_JSON={"serverVersion":{"gitVersion":"v1.30.0"}}`}, "older than required minimum"},
		{"no ready Linux node", []string{`STUB_NODES_JSON={"items":[{"status":{"conditions":[{"type":"Ready","status":"False"}],"nodeInfo":{"operatingSystem":"linux","architecture":"arm64"}}}]}`}, "no Ready Linux"},
		{"unsupported node architecture", []string{`STUB_NODES_JSON={"items":[{"status":{"conditions":[{"type":"Ready","status":"True"}],"nodeInfo":{"operatingSystem":"linux","architecture":"ppc64le"}}}]}`}, "no Ready Linux"},
		{"missing required API group", []string{`STUB_APIS_JSON={"groups":[{"name":"apps"}]}`}, "missing required API groups"},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := clusterCheckFixture(t)
			res := f.run(t, "cluster-check.sh", nil, tc.env...)
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, tc.wantErr)
		})
	}
}

// TestVerifyMockModelsPair runs the table that internal/e2eguard's TestMockPair runs against the Go guard:
// the two-format shape of the chart's mock models, then that shape with one part changed.
func TestVerifyMockModelsPair(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../internal/e2eguard/testdata/mock_pair.json")
	require.NoError(t, err)
	var cases []struct {
		Name string          `json:"name"`
		Safe bool            `json:"safe"`
		Spec json.RawMessage `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(data, &cases))
	require.NotEmpty(t, cases)
	const status = `"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}`
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			models := `{"items":[{"metadata":{"name":"m","generation":1},"spec":` + string(tc.Spec) + `,` + status + `}]}`
			f := verifyMockModelsFixture(t)
			res := f.run(t, "verify-mock-models.sh", nil, "STUB_MODELS_JSON="+models)
			if tc.Safe {
				require.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, "exact mock endpoint")
		})
	}
}

func TestVerifyMockModels(t *testing.T) {
	t.Parallel()

	t.Run("valid mock cluster passes", func(t *testing.T) {
		t.Parallel()
		f := verifyMockModelsFixture(t)
		res := f.run(t, "verify-mock-models.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "verified mock-only models")
	})

	t.Run("a decision model on the mock's /api/v1 path passes", func(t *testing.T) {
		t.Parallel()
		f := verifyMockModelsFixture(t)
		res := f.run(t, "verify-mock-models.sh", nil, "STUB_DECISION_URL=http://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1")
		require.Equal(t, 0, res.code, res.stderr)
	})

	// The guard is a rule by provider, not by name: none of these models is one the chart ships.
	const mockURL = "http://mock-llm.drydock-inference.svc.cluster.local:8080/v1"
	const status = `"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}`
	chat := func(name, url string) string {
		return `{"metadata":{"name":"` + name + `","generation":1},"spec":{"provider":"OpenAI","baseURL":"` + url + `"},` + status + `}`
	}
	decision := func(name, url, formats string) string {
		return `{"metadata":{"name":"` + name + `","generation":1},"spec":{"provider":"Custom","baseURL":"` + url + `","custom":{"formats":` + formats + `}},` + status + `}`
	}
	list := func(items ...string) string { return `{"items":[` + strings.Join(items, ",") + `]}` }
	byRule := []struct {
		name    string
		models  string
		wantErr string // empty: the guard passes
	}{
		{"three OpenAI models at the mock pass", list(chat("claude-opus-5-6", mockURL), chat("claude-sonnet-5-5", mockURL), chat("claude-haiku-5-5", mockURL)), ""},
		{"models under names no chart ships pass", list(chat("a-model", mockURL), chat("another", mockURL)), ""},
		{"one model is enough", list(chat("only-one", mockURL)), ""},
		{"a Custom decisions-only model at the mock passes under any name", list(chat("a-model", mockURL), decision("any-decision-name", mockURL, `[{"type":"Decisions"}]`)), ""},
		{"a Custom decisions-only model alone passes", list(decision("jev-1-14", mockURL, `[{"type":"Decisions"}]`)), ""},
		{"no model", list(), "at least one model"},
		{"a chat model at another URL", list(chat("a-model", mockURL), chat("elsewhere", "https://openrouter.ai/api/v1")), "exact mock endpoint"},
		{"a chat model on the mock's host under another path", list(chat("a-model", "http://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1")), "exact mock endpoint"},
		{"a Custom model with a second format", list(chat("a-model", mockURL), decision("two-formats", mockURL, `[{"type":"Decisions"},{"type":"Completions"}]`)), "exact mock endpoint"},
		{"a Custom model that serves chat", list(decision("chatty", mockURL, `[{"type":"Completions"}]`)), "exact mock endpoint"},
		{"a Custom model at another URL", list(decision("far-away", "https://openrouter.ai/api/v1", `[{"type":"Decisions"}]`)), "exact mock endpoint"},
		{"a provider that is neither OpenAI nor Custom", list(`{"metadata":{"name":"a-model","generation":1},"spec":{"provider":"Openrouter","baseURL":"` + mockURL + `"},` + status + `}`), "exact mock endpoint"},
	}
	for _, tc := range byRule {
		t.Run("by provider: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := verifyMockModelsFixture(t)
			res := f.run(t, "verify-mock-models.sh", nil, "STUB_MODELS_JSON="+tc.models)
			if tc.wantErr == "" {
				require.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, tc.wantErr)
		})
	}

	failures := []struct {
		name    string
		env     []string
		wantErr string
	}{
		{"retained Anthropic provider", []string{"STUB_MODEL_PROVIDER=Anthropic", "STUB_MODEL_URL=https://api.anthropic.com"}, "exact mock endpoint"},
		{"decision model on the live OpenRouter URL", []string{"STUB_DECISION_URL=https://openrouter.ai/api/v1"}, "exact mock endpoint"},
		{"decision model on another host", []string{"STUB_DECISION_URL=http://mock-llm.drydock-inference.svc.cluster.local.evil.example:8080/v1"}, "exact mock endpoint"},
		{"decision model that serves chat", []string{"STUB_DECISION_FORMAT=Completions"}, "exact mock endpoint"},
		{"decision model with a backendRef", []string{`STUB_DECISION_CUSTOM_EXTRA=,"backendRef":{"name":"elsewhere"}`}, "exact mock endpoint"},
		{"decision model with a providerOverride", []string{`STUB_DECISION_CUSTOM_EXTRA=,"providerOverride":{}`}, "exact mock endpoint"},
		{"stale decision model observedGeneration", []string{"STUB_MODEL_GEN=2", "STUB_MODEL_OBS=1"}, "current-generation Accepted=True"},
		{"retained anthropic-api-key Secret", []string{"STUB_PAID_SECRET=drydock-inference/anthropic-api-key"}, "paid credential Secret drydock-inference/anthropic-api-key"},
		{"retained bedrock-credentials Secret", []string{"STUB_PAID_SECRET=drydock-inference/bedrock-credentials"}, "paid credential Secret drydock-inference/bedrock-credentials"},
		{"retained openrouter-api-key Secret", []string{"STUB_PAID_SECRET=drydock-inference/openrouter-api-key"}, "paid credential Secret drydock-inference/openrouter-api-key"},
		{"retained claude-oauth-token Secret", []string{"STUB_PAID_SECRET=kagent/claude-oauth-token"}, "paid credential Secret kagent/claude-oauth-token"},
		{"stale model observedGeneration", []string{"STUB_MODEL_GEN=2", "STUB_MODEL_OBS=1"}, "current-generation Accepted=True"},
		{"stale inference-gateway observedGeneration", []string{`STUB_INF_GW_JSON={"metadata":{"generation":2},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"Programmed","status":"True","observedGeneration":1}]}}`}, "gateway drydock-inference/inference-gateway"},
		{"stale orchestration httproute observedGeneration", []string{`STUB_ORCH_ROUTE_JSON={"metadata":{"generation":3},"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":2},{"type":"ResolvedRefs","status":"True","observedGeneration":2}]}]}}`}, "httproute kagent/orchestration"},
		{"subscription harness present", []string{"STUB_SUB_HARNESS=1"}, "subscription harness must be absent"},
		{"subscription enabled in release", []string{`STUB_HELM_VALUES={"subscription":{"enabled":true}}`}, "subscription must be disabled"},
		{"incomplete models JSON", []string{"STUB_MODELS_JSON={"}, "exact mock endpoint"},
		{"incomplete Helm values JSON", []string{"STUB_HELM_VALUES={}"}, "subscription must be disabled"},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := verifyMockModelsFixture(t)
			res := f.run(t, "verify-mock-models.sh", nil, tc.env...)
			assert.NotEqual(t, 0, res.code, res.stdout)
			assert.Contains(t, res.stderr, tc.wantErr)
		})
	}
}

func TestDiagModesAndRedaction(t *testing.T) {
	t.Parallel()

	t.Run("kind mode warns and exits 0 when .bin/kubectl is absent", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "diag.sh")
		res := f.run(t, "diag.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "kubectl is absent from .bin")
	})

	t.Run("kind mode warns and exits 0 when kind cluster is absent without reading .kube/config", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "diag.sh")
		f.trusted(t, "kubectl", "exit 0")
		f.write(t, ".kube/config", makeYAMLKubeconfig("https://127.0.0.1:34567", testExistingCAPEM))
		badKind := "#!/bin/sh\nexit 1\n"
		writeFile(t, filepath.Join(f.root, ".bin", "kind"), badKind, 0o700)
		f.registerBinary(t, "kind", sha(badKind))

		res := f.run(t, "diag.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cluster kubeconfig unavailable")
		assert.Empty(t, f.callsTo(t, "kubectl"), "never falls back to .kube/config")
	})

	t.Run("kind mode fails non-zero when .bin/kubectl or .bin/kind is tampered", func(t *testing.T) {
		t.Parallel()
		for _, tool := range []string{"kubectl", "kind"} {
			t.Run("tampered "+tool, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t, "diag.sh")
				f.trusted(t, "kubectl", "exit 0")
				plant(t, f, tool)
				res := f.run(t, "diag.sh", nil)
				assert.NotEqual(t, 0, res.code, res.stdout)
				assert.Contains(t, res.stderr, tool+" in .bin is not the verified binary")
				assert.Empty(t, f.plantedRuns(t))
			})
		}
	})

	t.Run("existing and disposable modes fail closed non-zero on trust errors", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "diag.sh")
		f.trusted(t, "kubectl", "exit 0")
		res := f.run(t, "diag.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=/tmp/missing-kc")
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.callsTo(t, "kubectl"))

		res = f.run(t, "diag.sh", nil, "DRYDOCK_PLATFORM=disposable", "DRYDOCK_DISPOSABLE_TRUST_FILE=/tmp/missing", "DRYDOCK_DISPOSABLE_TRUST_SHA256="+strings.Repeat("0", 64))
		assert.NotEqual(t, 0, res.code)
		assert.Empty(t, f.callsTo(t, "kubectl"))
	})

	t.Run("existing mode redacts synthetic secrets, multi-PEM lines, truncated PEMs, JSON/YAML env pairs, JWTs, Basic/x-api-key, and bounds output", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "diag.sh")
		// Build synthetic patterns dynamically so static secret scanners do not treat test canaries as real keys.
		synBearer := "eyJhbGciOiJub25lIn0." + "c3ludGhldGljLXBheWxvYWQ." + "c3ludGhldGljLXNpZw"
		synBareJWT := "eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiJzeW50aGV0aWMifQ." + "c3ludGhldGljX2JhcmVfc2ln"
		synBasic := "dXNlcjpzeW50aGV0aWMtcGFzc3dvcmQ="
		synBasicJSON := "anNvbnVzZXI6c3ludGhldGljLXBhc3M="
		synBasicGo := "Z29tYXB1c2VyOnN5bnRoZXRpYy1wYXNz"
		synHeaderVal := "synthetic-" + "xapi-" + "canary-777"
		synAnth := "sk-" + "ant-" + "synthetic0123456789ABCDEF"
		synOR := "sk-" + "or-" + "v1-synthetic0123456789abcdef"
		synAWSID := "AKIA" + "SYNTHETIC0123456"
		synAWSSec := "syntheticAwsSecretKeyValue987654321"
		synK8sEnvVal := "synthetic-k8s-yaml-env-secret-888"
		synK8sTokVal := "synthetic-k8s-yaml-token-999"
		synBareTokVal := "synthetic-bare-token-name-111"
		synBlockLine1 := "synthetic-block-scalar-secret-line-one"
		synBlockLine2 := "synthetic-block-scalar-secret-line-two"
		synBlockIndChomp := "synthetic-block-indent-chomp-secret-line"
		synJSONEnv1 := "synthetic-json-env-secret-val-222"
		synJSONEnv2 := "synthetic-json-env-token-val-333"
		synRustAK := "ddrustfs_" + "ak_" + "0123456789abcdef"
		synRustSK := "ddrustfs_" + "sk_" + "fedcba9876543210"
		pemBegin := "-----BEGIN " + "PRIVATE KEY-----"
		pemEnd := "-----END " + "PRIVATE KEY-----"
		pemBody1 := "SYNTHETIC_PEM_BODY_ONE_SCRUB"
		pemBody2 := "SYNTHETIC_PEM_BODY_TWO_SCRUB"
		pemBody3 := "SYNTHETIC_PEM_END_BEFORE_BEGIN_SCRUB"
		pemTail64A := "QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"
		pemTail64B := "QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJC"
		pemTailShort := "Ag=="
		pemBodyHeadCut := "SYNTHETIC_PEM_HEAD_CUT_SHOULD_SCRUB"
		posCanary := "harmless-diag-canary-ok-42"
		posModelCanary := "harmless-agentgatewaymodel-after-cut-pem-99"
		posEnvVal := "harmless-log-level-debug"

		f.trusted(t, "kubectl", `case "$*" in
  *"get configmap drydock-e2e-disposable"*) exit 0 ;;
  "get pods -A -o wide")
    i=1
    while [ "$i" -le 520 ]; do
      printf 'pod-row-%03d %s\n' "$i" '`+posCanary+`'
      i=$((i + 1))
    done ;;
  "describe nodes")
    printf 'Allocated resources:\n'
    i=1
    while [ "$i" -le 520 ]; do
      printf '  alloc-row-%03d 10m\n' "$i"
      i=$((i + 1))
    done
    printf 'Events:\n' ;;
  *"get events"*)
    printf '%s Authorization: Bearer %s Authorization: Basic %s X-API-Key: %s %s %s\n' '`+posCanary+`' '`+synBearer+`' '`+synBasic+`' '`+synHeaderVal+`' '`+synBareJWT+`' '`+synAnth+`'
    printf '{"Authorization":"Basic %s"} map[Authorization:[Basic %s]]\n' '`+synBasicJSON+`' '`+synBasicGo+`'
    printf '{"name":"MY_SECRET","value":"%s"} {"value":"%s","name":"API_TOKEN"}\n' '`+synJSONEnv1+`' '`+synJSONEnv2+`' ;;
  *"get gateways"*)
    printf 'note: %s %s AWS_SECRET_ACCESS_KEY=%s\n' '`+posCanary+`' '`+synOR+`' '`+synAWSSec+`'
    printf 'env:\n  - name: AWS_SECRET_ACCESS_KEY\n    value: %s\n  - name: CUSTOM_SERVICE_TOKEN\n    value: "%s"\n  - name: TOKEN\n    value: %s\n  - name: SECRET\n    value: |\n      %s\n      %s\n  - name: PASSWORD\n    value: |2-\n      %s\n  - name: LOG_LEVEL\n    value: %s\n' '`+synK8sEnvVal+`' '`+synK8sTokVal+`' '`+synBareTokVal+`' '`+synBlockLine1+`' '`+synBlockLine2+`' '`+synBlockIndChomp+`' '`+posEnvVal+`'
    printf '%s\n%s\n' '`+pemBegin+`' '`+pemBodyHeadCut+`' ;;
  *"get agentgatewaymodels"*)
    printf '%s\n' '`+posModelCanary+`' ;;
  *"logs "*)
    printf '%s %s %s %s\n' '`+posCanary+`' '`+synAWSID+`' '`+synRustAK+`' '`+synRustSK+`'
    printf 'two-pems: %s%s%s mid %s%s%s tail\n' '`+pemBegin+`' '`+pemBody1+`' '`+pemEnd+`' '`+pemBegin+`' '`+pemBody2+`' '`+pemEnd+`'
    printf 'end-before-begin: %s ok %s%s\n%s\n' '`+pemEnd+`' '`+pemBegin+`' '`+pemBody3+`' '`+pemEnd+`'
    printf '%s\n%s\n%s\n%s\n' '`+pemTail64A+`' '`+pemTail64B+`' '`+pemTailShort+`' '`+pemEnd+`' ;;
  *)
    printf '%s\n' '`+posCanary+`' ;;
esac`)

		kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
		res := f.run(t, "diag.sh", nil, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kcPath)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, posCanary, "positive canary must remain intact")
		assert.Contains(t, res.stdout, posEnvVal, "non-sensitive K8s env value must remain intact after redacted block scalar")
		assert.Contains(t, res.stdout, "===== agentgatewaymodels.agentgateway.dev =====", "unterminated BEGIN in previous section must not swallow next section header")
		assert.Contains(t, res.stdout, posModelCanary, "unterminated BEGIN in previous section must not swallow next section content")
		assert.Contains(t, res.stdout, "pod-row-500")
		assert.NotContains(t, res.stdout, "pod-row-501", "pods output must be bounded to 500 lines")
		assert.Contains(t, res.stdout, "alloc-row-499")
		assert.NotContains(t, res.stdout, "alloc-row-501", "node allocated resources output must be bounded to 500 lines")

		for _, secret := range []string{
			synBearer, synBareJWT, synBasic, synBasicJSON, synBasicGo, synHeaderVal, synAnth, synOR,
			synAWSID, synAWSSec, synK8sEnvVal, synK8sTokVal, synBareTokVal, synBlockLine1, synBlockLine2, synBlockIndChomp,
			synJSONEnv1, synJSONEnv2, synRustAK, synRustSK, pemBody1, pemBody2, pemBody3, pemTail64A, pemTail64B, pemTailShort, pemBodyHeadCut,
		} {
			assert.NotContains(t, res.stdout, secret, "sensitive marker must be redacted")
		}
		assert.Contains(t, res.stdout, "Authorization: Bearer [REDACTED]")
		assert.Contains(t, res.stdout, "Authorization: Basic [REDACTED]")
		assert.Contains(t, res.stdout, `{"Authorization":"Basic [REDACTED]"}`)
		assert.Contains(t, res.stdout, "map[Authorization:[Basic [REDACTED]]]")
		assert.Contains(t, res.stdout, `{"name":"MY_SECRET","value":"[REDACTED]"}`)
		assert.Contains(t, res.stdout, `{"value":"[REDACTED]","name":"API_TOKEN"}`)
		assert.Contains(t, res.stdout, "X-API-Key: [REDACTED]")
		assert.Contains(t, res.stdout, "[REDACTED:JWT]")
		assert.Contains(t, res.stdout, "[REDACTED:ANTHROPIC_KEY]")
		assert.Contains(t, res.stdout, "[REDACTED:OPENROUTER_KEY]")
		assert.Contains(t, res.stdout, "[REDACTED:AWS_ACCESS_KEY_ID]")
		assert.Contains(t, res.stdout, "[REDACTED:RUSTFS_AK]")
		assert.Contains(t, res.stdout, "[REDACTED:RUSTFS_SK]")
		assert.Contains(t, res.stdout, "[REDACTED-PEM]")
		assert.Contains(t, res.stdout, "two-pems: [REDACTED:PRIVATE_KEY] mid [REDACTED:PRIVATE_KEY] tail")
	})
}

func TestExistingAdminKindOnlyScriptsRefuseNonKind(t *testing.T) {
	t.Parallel()
	scripts := []struct {
		name   string
		script string
		args   []string
		build  func(t *testing.T) *fixture
	}{
		{"local-gateway.sh", "local-gateway.sh", nil, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "local-gateway.sh", "gateway-client.sh")
		}},
		{"install-metrics-server.sh", "install-metrics-server.sh", nil, func(t *testing.T) *fixture {
			t.Helper()
			f, _ := installMetricsServerFixture(t)
			return f
		}},
		{"subscription-image.sh", "subscription-image.sh", nil, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "subscription-image.sh")
		}},
		{"bedrock-live.sh", "bedrock-live.sh", nil, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "bedrock-live.sh")
		}},
		{"orchestration-kind.sh", "orchestration-kind.sh", []string{"up"}, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "orchestration-kind.sh", "gateway-client.sh", "lib-mock-guard.sh")
		}},
		{"put-aws-secret.sh", "../profiles/secrets/k8s/put-aws-secret.sh", []string{"ns", "name"}, func(t *testing.T) *fixture {
			t.Helper()
			f := newFixture(t)
			withSecretScripts(t, f)
			return f
		}},
		{"orchestrator.sh forward", "orchestrator.sh", []string{"forward"}, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "orchestrator.sh", "gateway-client.sh")
		}},
		{"orchestrator.sh header", "orchestrator.sh", []string{"header"}, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "orchestrator.sh", "gateway-client.sh")
		}},
		{"orchestrator.sh print-config", "orchestrator.sh", []string{"print-config"}, func(t *testing.T) *fixture {
			t.Helper()
			return newFixture(t, "orchestrator.sh", "gateway-client.sh")
		}},
	}
	for _, sc := range scripts {
		for _, plat := range []string{"existing", "disposable"} {
			t.Run(sc.name+" under "+plat, func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				res := f.run(t, sc.script, sc.args, "DRYDOCK_PLATFORM="+plat)
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, "supports only DRYDOCK_PLATFORM=kind")
				assert.Empty(t, f.calls(t))
			})
		}
	}
}

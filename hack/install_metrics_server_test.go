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

// syntheticMetricsServerManifest has upstream's v0.9.2 shape where hack/install-metrics-server.sh
// edits it (the args, image and CPU lines at their exact indentation) and a few other objects.
func syntheticMetricsServerManifest(version string) string {
	return `apiVersion: v1
kind: ServiceAccount
metadata:
  name: metrics-server
  namespace: kube-system
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: metrics-server
  namespace: kube-system
spec:
  replicas: 1
  template:
    metadata:
      labels:
        k8s-app: metrics-server
    spec:
      containers:
      - args:
        - --cert-dir=/tmp
        - --secure-port=10250
        - --kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname
        - --kubelet-use-node-status-port
        - --metric-resolution=15s
        image: registry.k8s.io/metrics-server/metrics-server:v` + version + `
        imagePullPolicy: IfNotPresent
        name: metrics-server
        resources:
          requests:
            cpu: 100m
            memory: 200Mi
---
apiVersion: apiregistration.k8s.io/v1
kind: APIService
metadata:
  name: v1beta1.metrics.k8s.io
spec:
  group: metrics.k8s.io
  version: v1beta1
`
}

// editedMetricsServerManifest is what the script must apply for a manifest in upstream's shape.
func editedMetricsServerManifest(manifest, version, digest string) string {
	for _, edit := range [][2]string{
		{"      - args:\n", "      - args:\n        - --kubelet-insecure-tls\n"},
		{"metrics-server:v" + version + "\n", "metrics-server:v" + version + "@" + digest + "\n"},
		{"            cpu: 100m\n", "            cpu: 25m\n"},
	} {
		manifest = strings.Replace(manifest, edit[0], edit[1], 1)
	}
	return manifest
}

// setPin rewrites (or, with drop, removes) KEY in the fixture's versions.env.
func (f *fixture) setPin(t *testing.T, key, val string, drop bool) {
	t.Helper()
	path := filepath.Join(f.root, "install", "versions.env")
	data, err := os.ReadFile(path) //nolint:gosec // temp fixture file
	require.NoError(t, err)
	var out []string
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, key+"=") {
			found = true
			if drop {
				continue
			}
			line = key + "=" + val
		}
		out = append(out, line)
	}
	require.True(t, found, "%s is not in versions.env", key)
	f.write(t, "install/versions.env", strings.Join(out, "\n"))
}

// serveMetricsServerManifest makes the fixture's curl write body, and pins its sha256 to wantSHA.
func (f *fixture) serveMetricsServerManifest(t *testing.T, body, wantSHA string) {
	t.Helper()
	writeFile(t, filepath.Join(f.rec, "body"), body, 0o600)
	f.setPin(t, "METRICS_SERVER_SHA256", wantSHA, false)
}

// installMetricsServerFixture builds an offline fixture for hack/install-metrics-server.sh with fake
// curl and kubectl stubs (kubectl is a verified .bin binary, the kubeconfig comes from the kind stub),
// the repository's real METRICS_SERVER_* pins (but the sha256 of the synthetic
// manifest) and the real awk. The kubectl stub saves the stdin of each apply and fails the step named
// by KUBECTL_FAIL (apply, rollout or wait).
func installMetricsServerFixture(t *testing.T) (*fixture, map[string]string) {
	t.Helper()
	f := newFixture(t, "install-metrics-server.sh")
	pins := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
	require.NotEmpty(t, pins["METRICS_SERVER_VERSION"])
	body := syntheticMetricsServerManifest(pins["METRICS_SERVER_VERSION"])
	f.serveMetricsServerManifest(t, body, sha(body))

	f.stub(t, "curl", `out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    out="$2"
    shift 2
    continue
  fi
  shift
done
[ "${CURL_FAIL:-}" != "1" ] || { echo "curl: (22) not found" >&2; exit 22; }
cat "$REC/body" > "$out"`)

	f.trusted(t, "kubectl", `case "$*" in
"apply --server-side -f -")
  n=0
  [ ! -f "$REC/apply.seq" ] || n=$(cat "$REC/apply.seq")
  n=$((n + 1))
  printf '%s' "$n" > "$REC/apply.seq"
  cat > "$REC/apply-$n.yaml"
  [ "${KUBECTL_FAIL:-}" != "apply" ] || { echo "apply failed" >&2; exit 1; }
  ;;
*" rollout status "*)
  [ "${KUBECTL_FAIL:-}" != "rollout" ] || { echo "rollout failed" >&2; exit 1; }
  ;;
"wait "*)
  [ "${KUBECTL_FAIL:-}" != "wait" ] || { echo "wait failed" >&2; exit 1; }
  ;;
esac`)
	return f, pins
}

func (f *fixture) appliedManifest(t *testing.T, n int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.rec, "apply-"+strconv.Itoa(n)+".yaml"))
	require.NoError(t, err)
	return string(raw)
}

func (f *fixture) metricsServerCache(pins map[string]string) string {
	return filepath.Join(f.root, ".cache", "metrics-server-v"+pins["METRICS_SERVER_VERSION"]+"-components.yaml")
}

// kubectlVerbs lists the verb of each recorded kubectl call (the first word that is not -n NAMESPACE).
func kubectlVerbs(calls []string) []string {
	var verbs []string
	for _, c := range calls {
		fields := strings.Split(c, "\t")[1:]
		if len(fields) >= 2 && fields[0] == "-n" {
			fields = fields[2:]
		}
		if len(fields) > 0 {
			verbs = append(verbs, fields[0])
		}
	}
	return verbs
}

type msDeployment struct {
	Kind string `json:"kind"`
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

func TestInstallMetricsServer(t *testing.T) {
	t.Parallel()

	t.Run("fetches, edits once, applies once, then waits for the rollout and the APIService", func(t *testing.T) {
		t.Parallel()
		f, pins := installMetricsServerFixture(t)
		ver, digest := pins["METRICS_SERVER_VERSION"], pins["METRICS_SERVER_IMAGE_DIGEST"]
		upstream := syntheticMetricsServerManifest(ver)

		res := f.run(t, "install-metrics-server.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)

		curls := f.callsTo(t, "curl")
		require.Len(t, curls, 1, "one download")
		fields := strings.Split(curls[0], "\t")
		assert.Equal(t, "-q", fields[1], "curl ignores the user's curlrc")
		assert.True(t, strings.HasSuffix(curls[0], "/releases/download/v"+ver+"/components.yaml"), curls[0])

		assert.Equal(t, []string{
			"kubectl\tapply\t--server-side\t-f\t-",
			"kubectl\t-n\tkube-system\trollout\tstatus\tdeployment/metrics-server\t--timeout=5m",
			"kubectl\twait\t--for=condition=Available\tapiservice/v1beta1.metrics.k8s.io\t--timeout=2m",
		}, f.callsTo(t, "kubectl"))

		applied := f.appliedManifest(t, 1)
		assert.Equal(t, editedMetricsServerManifest(upstream, ver, digest), applied, "the applied text is the manifest with exactly three edits")
		assert.Equal(t, 1, strings.Count(applied, "--kubelet-insecure-tls"))

		var found int
		for _, doc := range strings.Split(applied, "\n---\n") {
			var d msDeployment
			require.NoError(t, yaml.Unmarshal([]byte(doc), &d))
			if d.Kind != "Deployment" {
				continue
			}
			found++
			require.Len(t, d.Spec.Template.Spec.Containers, 1)
			c := d.Spec.Template.Spec.Containers[0]
			assert.Equal(t, "registry.k8s.io/metrics-server/metrics-server:v"+ver+"@"+digest, c.Image)
			assert.Equal(t, 1, strings.Count(strings.Join(c.Args, " "), "--kubelet-insecure-tls"))
			for _, a := range []string{"--cert-dir=/tmp", "--secure-port=10250", "--kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname", "--kubelet-use-node-status-port", "--metric-resolution=15s"} {
				assert.Contains(t, c.Args, a, "upstream's args stay")
			}
			assert.Equal(t, map[string]string{"cpu": "25m", "memory": "200Mi"}, c.Resources.Requests)
		}
		assert.Equal(t, 1, found, "one Deployment")

		cached, err := os.ReadFile(f.metricsServerCache(pins))
		require.NoError(t, err)
		assert.Equal(t, upstream, string(cached), "the cache holds upstream's bytes, not the edited text")

		repoKubeconfig := filepath.Join(f.root, ".kube", "config")
		envs := f.childEnvs(t, "kubectl")
		require.NotEmpty(t, envs)
		for _, env := range envs {
			assert.NotEqual(t, repoKubeconfig, env["KUBECONFIG"])
			assert.True(t, strings.HasSuffix(env["KUBECONFIG"], "/kube/config"), "KUBECONFIG: %s", env["KUBECONFIG"])
		}
	})

	t.Run("a re-run downloads nothing and applies identical text", func(t *testing.T) {
		t.Parallel()
		f, _ := installMetricsServerFixture(t)
		for range 2 {
			res := f.run(t, "install-metrics-server.sh", nil)
			require.Equal(t, 0, res.code, res.stderr)
		}
		assert.Len(t, f.callsTo(t, "curl"), 1, "the second run uses the verified cache")
		assert.Equal(t, f.appliedManifest(t, 1), f.appliedManifest(t, 2))
		assert.Equal(t, 1, strings.Count(f.appliedManifest(t, 2), "--kubelet-insecure-tls"))
		assert.Equal(t, 2, strings.Count(strings.Join(kubectlVerbs(f.callsTo(t, "kubectl")), " "), "apply"))
	})

	t.Run("a stale cache is downloaded again", func(t *testing.T) {
		t.Parallel()
		f, pins := installMetricsServerFixture(t)
		cache := f.metricsServerCache(pins)
		writeFile(t, cache, "stale\n", 0o600)
		res := f.run(t, "install-metrics-server.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, f.callsTo(t, "curl"), 1)
		assert.Equal(t, editedMetricsServerManifest(syntheticMetricsServerManifest(pins["METRICS_SERVER_VERSION"]), pins["METRICS_SERVER_VERSION"], pins["METRICS_SERVER_IMAGE_DIGEST"]), f.appliedManifest(t, 1))
		cached, err := os.ReadFile(cache) //nolint:gosec // temp fixture file
		require.NoError(t, err)
		assert.Equal(t, syntheticMetricsServerManifest(pins["METRICS_SERVER_VERSION"]), string(cached))
	})
}

func TestInstallMetricsServerFailures(t *testing.T) {
	t.Parallel()
	badPin := func(key, val string, drop bool) func(*testing.T, *fixture, map[string]string) {
		return func(t *testing.T, f *fixture, _ map[string]string) {
			t.Helper()
			f.setPin(t, key, val, drop)
		}
	}
	// reshape serves a manifest that passes sha256 verification but is not upstream's shape.
	reshape := func(mutate func(manifest, version string) string) func(*testing.T, *fixture, map[string]string) {
		return func(t *testing.T, f *fixture, pins map[string]string) {
			t.Helper()
			upstream := syntheticMetricsServerManifest(pins["METRICS_SERVER_VERSION"])
			body := mutate(upstream, pins["METRICS_SERVER_VERSION"])
			require.NotEqual(t, upstream, body, "the mutation must change the manifest")
			f.serveMetricsServerManifest(t, body, sha(body))
		}
	}
	replaceOnce := func(oldStr, newStr string) func(string, string) string {
		return func(manifest, _ string) string {
			return strings.Replace(manifest, oldStr, newStr, 1)
		}
	}
	const hex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name        string
		setup       func(t *testing.T, f *fixture, pins map[string]string)
		env         []string
		wantStderr  string
		noCalls     bool
		wantKubectl []string // verbs of the kubectl calls made
	}{
		{
			name: "kind cannot print the kubeconfig",
			setup: func(t *testing.T, f *fixture, _ map[string]string) {
				t.Helper()
				content := "#!/bin/sh\nexit 1\n"
				writeFile(t, filepath.Join(f.root, ".bin", "kind"), content, 0o700)
				f.registerBinary(t, "kind", sha(content))
			},
			wantStderr: "kind cannot print the kubeconfig",
			noCalls:    true,
		},
		{
			name: "missing kubectl",
			setup: func(t *testing.T, f *fixture, _ map[string]string) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
			},
			wantStderr: "kubectl is missing from .bin",
			noCalls:    true,
		},
		{name: "version unset", setup: badPin("METRICS_SERVER_VERSION", "", true), wantStderr: "METRICS_SERVER_VERSION must be X.Y.Z in install/versions.env", noCalls: true},
		{name: "version has a v prefix", setup: badPin("METRICS_SERVER_VERSION", "v0.9.2", false), wantStderr: "METRICS_SERVER_VERSION must be X.Y.Z", noCalls: true},
		{name: "version has two parts", setup: badPin("METRICS_SERVER_VERSION", "0.9", false), wantStderr: "METRICS_SERVER_VERSION must be X.Y.Z", noCalls: true},
		{name: "sha256 unset", setup: badPin("METRICS_SERVER_SHA256", "", true), wantStderr: "METRICS_SERVER_SHA256 must be 64 lowercase hex in install/versions.env", noCalls: true},
		{name: "sha256 short", setup: badPin("METRICS_SERVER_SHA256", hex[:63], false), wantStderr: "METRICS_SERVER_SHA256 must be 64 lowercase hex", noCalls: true},
		{name: "sha256 uppercase", setup: badPin("METRICS_SERVER_SHA256", strings.ToUpper(hex), false), wantStderr: "METRICS_SERVER_SHA256 must be 64 lowercase hex", noCalls: true},
		{name: "image digest unset", setup: badPin("METRICS_SERVER_IMAGE_DIGEST", "", true), wantStderr: "METRICS_SERVER_IMAGE_DIGEST must be sha256:<64 lowercase hex> in install/versions.env", noCalls: true},
		{name: "image digest malformed", setup: badPin("METRICS_SERVER_IMAGE_DIGEST", "sha256:bad", false), wantStderr: "METRICS_SERVER_IMAGE_DIGEST must be sha256:<64 lowercase hex>", noCalls: true},
		{name: "image digest without prefix", setup: badPin("METRICS_SERVER_IMAGE_DIGEST", hex, false), wantStderr: "METRICS_SERVER_IMAGE_DIGEST must be sha256:<64 lowercase hex>", noCalls: true},
		{name: "image digest uppercase", setup: badPin("METRICS_SERVER_IMAGE_DIGEST", "sha256:"+strings.ToUpper(hex), false), wantStderr: "METRICS_SERVER_IMAGE_DIGEST must be sha256:<64 lowercase hex>", noCalls: true},
		{
			name: "tampered download",
			setup: func(t *testing.T, f *fixture, _ map[string]string) {
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "body"), "tampered\n", 0o600)
			},
			wantStderr: "sha256 mismatch",
		},
		{name: "curl fails", env: []string{"CURL_FAIL=1"}, wantStderr: "download failed"},
		{
			name:       "no args line",
			setup:      reshape(replaceOnce("      - args:\n", "      - command:\n")),
			wantStderr: "unexpected shape",
		},
		{
			name: "a second container has its own args line",
			setup: reshape(replaceOnce("        name: metrics-server\n",
				"        name: metrics-server\n      - args:\n        - --other\n        name: sidecar\n")),
			wantStderr: "unexpected shape",
		},
		{
			name: "image tag differs from the pinned version",
			setup: reshape(func(manifest, version string) string {
				return strings.Replace(manifest, "metrics-server:v"+version, "metrics-server:v0.0.1", 1)
			}),
			wantStderr: "unexpected shape",
		},
		{
			name: "image already carries a digest",
			setup: reshape(func(manifest, version string) string {
				return strings.Replace(manifest, "metrics-server:v"+version+"\n", "metrics-server:v"+version+"@sha256:"+hex+"\n", 1)
			}),
			wantStderr: "unexpected shape",
		},
		{
			name: "image line appears twice",
			setup: reshape(func(manifest, version string) string {
				line := "        image: registry.k8s.io/metrics-server/metrics-server:v" + version + "\n"
				return strings.Replace(manifest, line, line+line, 1)
			}),
			wantStderr: "unexpected shape",
		},
		{
			name:       "CPU request is not 100m",
			setup:      reshape(replaceOnce("            cpu: 100m\n", "            cpu: 200m\n")),
			wantStderr: "unexpected shape",
		},
		{
			name:       "CPU request is missing",
			setup:      reshape(replaceOnce("            cpu: 100m\n", "")),
			wantStderr: "unexpected shape",
		},
		{
			name:       "CPU request appears twice",
			setup:      reshape(replaceOnce("            cpu: 100m\n", "            cpu: 100m\n            cpu: 100m\n")),
			wantStderr: "unexpected shape",
		},
		{
			name:       "upstream already passes --kubelet-insecure-tls",
			setup:      reshape(replaceOnce("        - --metric-resolution=15s\n", "        - --metric-resolution=15s\n        - --kubelet-insecure-tls\n")),
			wantStderr: "unexpected shape",
		},
		{name: "apply fails", env: []string{"KUBECTL_FAIL=apply"}, wantStderr: "apply failed", wantKubectl: []string{"apply"}},
		{name: "rollout status fails", env: []string{"KUBECTL_FAIL=rollout"}, wantStderr: "rollout failed", wantKubectl: []string{"apply", "rollout"}},
		{name: "APIService wait fails", env: []string{"KUBECTL_FAIL=wait"}, wantStderr: "wait failed", wantKubectl: []string{"apply", "rollout", "wait"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, pins := installMetricsServerFixture(t)
			if tc.setup != nil {
				tc.setup(t, f, pins)
			}
			res := f.run(t, "install-metrics-server.sh", nil, tc.env...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			if tc.noCalls {
				assert.Empty(t, f.calls(t), "nothing is called before the pins and the kubeconfig are checked")
			}
			assert.Equal(t, tc.wantKubectl, kubectlVerbsOrNil(f.callsTo(t, "kubectl")), "kubectl calls")
			if strings.Contains(tc.wantStderr, "unexpected shape") {
				assert.Contains(t, res.stderr, pins["METRICS_SERVER_VERSION"], "the error names the version")
				assert.Contains(t, res.stderr, "hack/install-metrics-server.sh")
			}
			if slices.Contains([]string{"tampered download", "curl fails"}, tc.name) {
				assert.NoFileExists(t, f.metricsServerCache(pins))
				leftovers, err := filepath.Glob(filepath.Join(f.root, ".cache", "fetch.*"))
				require.NoError(t, err)
				assert.Empty(t, leftovers, "no partial download is left")
			}
		})
	}
}

// kubectlVerbsOrNil is kubectlVerbs with nil, not an empty slice, for no calls.
func kubectlVerbsOrNil(calls []string) []string {
	verbs := kubectlVerbs(calls)
	if len(verbs) == 0 {
		return nil
	}
	return verbs
}

func TestInstallMetricsServerKindOnly(t *testing.T) {
	t.Parallel()
	// The names carry no "=": the fixture's directories are named after the subtest, and env treats a
	// program path with "=" in it as an assignment.
	tests := []struct {
		name string
		env  []string
		args []string
		code int
		want string
	}{
		{name: "refuses the existing platform", env: []string{"DRYDOCK_PLATFORM=existing"}, code: 2, want: "supports only DRYDOCK_PLATFORM=kind (got existing)"},
		{name: "refuses the disposable platform", env: []string{"DRYDOCK_PLATFORM=disposable"}, code: 2, want: "supports only DRYDOCK_PLATFORM=kind (got disposable)"},
		{name: "refuses an extra argument", args: []string{"extra"}, code: 2, want: "usage: install-metrics-server.sh"},
		{name: "runs under the kind platform", env: []string{"DRYDOCK_PLATFORM=kind"}, code: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _ := installMetricsServerFixture(t)
			res := f.run(t, "install-metrics-server.sh", tc.args, tc.env...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			if tc.code != 0 {
				assert.Empty(t, f.calls(t), "nothing is called when the script refuses")
				assert.Empty(t, f.childEnvs(t, "kind"), "not even kind is asked for a kubeconfig")
				return
			}
			assert.Len(t, f.callsTo(t, "kubectl"), 3)
		})
	}
}

package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// baseApply is everything install-kagent.sh applies before kagent starts. It is written out in full so
// that an added peer, another selector or another document fails.
const baseApply = `apiVersion: v1
kind: Namespace
metadata:
  name: kagent
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: kagent-controller-base
  namespace: kagent
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: kagent
      app.kubernetes.io/component: controller
  policyTypes:
    - Ingress
  ingress: []
`

// installKagentPlatforms returns, for each platform, the environment install-kagent.sh needs on it.
func installKagentPlatforms() []struct {
	name string
	env  func(t *testing.T, f *fixture) []string
} {
	return []struct {
		name string
		env  func(t *testing.T, f *fixture) []string
	}{
		{name: "kind", env: func(*testing.T, *fixture) []string { return nil }},
		{name: "existing", env: func(t *testing.T, f *fixture) []string {
			t.Helper()
			kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
			return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
		}},
		{name: "disposable", env: func(t *testing.T, _ *fixture) []string {
			t.Helper()
			trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
			return []string{
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
				"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, testDisposableServer),
			}
		}},
	}
}

// installSteps returns where the dry run, the base policy apply and the install are in the calls.
func installSteps(t *testing.T, f *fixture) (dryRun, apply, install int) {
	t.Helper()
	calls := f.calls(t)
	index := func(tool, args string) int {
		return slices.IndexFunc(calls, func(c string) bool {
			return strings.HasPrefix(c, tool+"\t") && strings.Contains(c, args)
		})
	}
	return index("kagent", "\t--dry-run\t"), index("kubectl", "\tapply\t--server-side\t-f\t-"), index("kagent", "\t--timeout\t20m\tinstall")
}

func TestInstallKagentBasePolicy(t *testing.T) {
	t.Parallel()
	for _, platform := range installKagentPlatforms() {
		for _, tc := range []struct {
			name      string
			applyFail bool
		}{
			{name: "is applied after the dry run and before the install"},
			{name: "that cannot be applied stops the script before the install", applyFail: true},
		} {
			t.Run(platform.name+": the base policy "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := installKagentFixture(t, true)
				env := platform.env(t, f)
				if tc.applyFail {
					env = append(env, "KUBECTL_APPLY_FAIL=1")
				}
				res := f.run(t, "install-kagent.sh", nil, env...)

				applied, err := os.ReadFile(filepath.Join(f.rec, "base-apply.yaml"))
				require.NoError(t, err, res.stderr)
				assert.Equal(t, baseApply, string(applied))
				dryRun, apply, install := installSteps(t, f)
				require.GreaterOrEqual(t, dryRun, 0, "no dry run")
				assert.Greater(t, apply, dryRun, "the base policy is applied after the offline checks")
				assert.Contains(t, res.stderr, "make profile installs the chart's policy")

				if tc.applyFail {
					assert.Equal(t, 1, res.code, res.stderr)
					assert.Contains(t, res.stderr, "could not apply the controller's base NetworkPolicy kagent-controller-base")
					assert.Contains(t, res.stderr, "run make install again")
					assert.Equal(t, -1, install, "kagent was installed without the base policy")
					assert.Len(t, f.callsTo(t, "kagent"), 1, "only the dry run")
					return
				}
				require.Equal(t, 0, res.code, res.stderr)
				assert.Greater(t, install, apply, "kagent is installed after the base policy")
			})
		}
	}
}

// A config the auth guard refuses changes nothing in the cluster.
func TestInstallKagentRefusedConfigAppliesNoPolicy(t *testing.T) {
	t.Parallel()
	for _, platform := range installKagentPlatforms() {
		t.Run(platform.name, func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, true)
			env := append(platform.env(t, f), "KAGENT_DRYRUN_YAML=config:\n  server:\n    auth:\n      mode: insecure\n")
			res := f.run(t, "install-kagent.sh", nil, env...)

			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "auth configuration failed validation")
			assert.NoFileExists(t, filepath.Join(f.rec, "base-apply.yaml"))
			_, apply, install := installSteps(t, f)
			assert.Equal(t, -1, apply, "the base policy was applied for a refused config")
			assert.Equal(t, -1, install)
		})
	}
}

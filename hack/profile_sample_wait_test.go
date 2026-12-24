package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The chart declares the agent sample, and a deployment file can set it to null (docs/deployment.md).
// profile.sh waits for agent/sample only when the values of its run declare it.

const (
	sampleWaitCall = "kubectl\t-n\tkagent\twait\t--for=condition=Ready\tagent/sample\t--timeout=10m"
	sampleSkipped  = "the values of this run declare no agent sample: not waiting for agent/sample"
)

// mockDryRun is what the pinned helm prints for the dry run of profile.sh mock with the deployment file
// deployment.
func mockDryRun(t *testing.T, deployment string) string {
	t.Helper()
	repo := repoRoot(t)
	helm := filepath.Join(repo, ".bin", "helm")
	if _, err := os.Stat(helm); err != nil {
		failOrSkipPrereq(t, "pinned helm is missing; run make tools")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "deployment.yaml")
	writeFile(t, file, deployment, 0o600)
	chart := filepath.Join(repo, "charts", "drydock")
	cmd := exec.CommandContext(t.Context(), helm, "install", "drydock", chart, "--namespace", "drydock-inference", //nolint:gosec // pinned helm, fixed chart
		"--dry-run=client", "-o", "json", "-f", filepath.Join(chart, "profiles", "mock.yaml"), "-f", file)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=" + dir, "KUBECONFIG=/dev/null",
		"HELM_CACHE_HOME=" + dir, "HELM_CONFIG_HOME=" + dir, "HELM_DATA_HOME=" + dir,
	}
	out, err := cmd.Output()
	require.NoError(t, err)
	return string(out)
}

// sampleWaitFixture is profile.sh against a Helm whose dry run prints dryRun, and a cluster whose Service
// has both listeners' ports and that lists the AgentgatewayModels models.
func sampleWaitFixture(t *testing.T, dryRun, models string) *fixture {
	t.Helper()
	f := keyringProfile(t, "linux", bothKeys())
	f.trusted(t, "kubectl", `case "$*" in
  *"get svc inference-gateway -o jsonpath="*) printf 'ClusterIP\n8080 8081\n\nEND\n'; exit 0 ;;
  *"get agentgatewaymodel -o jsonpath={range"*) printf '`+models+`'; exit 0 ;;
esac
`+kubectlStubBody)
	answer := filepath.Join(f.rec, "dry-run.json")
	writeFile(t, answer, dryRun, 0o600)
	f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' null ;;
  "install drydock "*) cat "$REC/dry-run.json" ;;
esac
exit 0`)
	return f
}

func TestProfileScriptWaitsForSampleOnlyWhenDeclared(t *testing.T) {
	t.Parallel()
	const own = "  mine:\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: You are mine.\n"
	for _, tc := range []struct {
		name, deployment string
		wait             bool
	}{
		{name: "the chart's default values", deployment: "providers: {}\n", wait: true},
		{name: "another agent beside sample", deployment: "agents:\n" + own, wait: true},
		{name: "sample set to null, another agent declared", deployment: "agents:\n  sample: null\n" + own},
		{name: "sample set to null and nothing else", deployment: "agents:\n  sample: null\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := sampleWaitFixture(t, mockDryRun(t, tc.deployment), `claude-opus-5-6\n`)
			res := f.run(t, "profile.sh", []string{"mock"})
			require.Equal(t, 0, res.code, res.stderr)
			if tc.wait {
				assert.Contains(t, f.callsTo(t, "kubectl"), sampleWaitCall)
				assert.NotContains(t, res.stderr, sampleSkipped)
			} else {
				for _, call := range f.callsTo(t, "kubectl") {
					assert.NotContains(t, call, "agent/sample")
				}
				assert.Contains(t, res.stderr, sampleSkipped)
			}
			assert.Contains(t, res.stderr, "profile mock ready")
		})
	}
}

// A dry run that holds no chart values says nothing about the agents of the run: that is an error, not a run
// that declares no sample.
func TestProfileScriptDoesNotSkipTheSampleWaitOnUnreadableValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, dryRun string }{
		{name: "an empty answer", dryRun: ""},
		{name: "an answer with no chart values", dryRun: "{}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := sampleWaitFixture(t, tc.dryRun, "")
			res := f.run(t, "profile.sh", []string{"mock"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "could not read the agents of this run")
			assert.NotContains(t, res.stderr, sampleSkipped)
			assert.NotContains(t, res.stderr, "profile mock ready")
		})
	}
}

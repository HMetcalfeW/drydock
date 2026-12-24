package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// profile.sh waits for every agent the values of its run declare, by its exact name. The chart declares the
// agent sample, and a deployment file can set it to null (docs/deployment.md).

const agentWaitArgv = "kubectl\t-n\tkagent\twait\t--for=condition=Ready\t"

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
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "helm: %s", stderr.String())
	return string(out)
}

// agentWaitFixture is profile.sh against a Helm whose dry run prints dryRun, and a cluster whose Service
// has both listeners' ports and that lists the AgentgatewayModels models.
func agentWaitFixture(t *testing.T, dryRun, models string) *fixture {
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

func TestProfileScriptWaitsForTheDeclaredAgents(t *testing.T) {
	t.Parallel()
	agent := func(name string) string {
		return "  " + name + ":\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: You are one.\n"
	}
	for _, tc := range []struct {
		name, deployment string
		want             []string
	}{
		{name: "the chart's default values", deployment: "providers: {}\n", want: []string{"agent/sample"}},
		{name: "another agent beside sample", deployment: "agents:\n" + agent("mine"), want: []string{"agent/mine", "agent/sample"}},
		{name: "sample set to null beside my-sample", deployment: "agents:\n  sample: null\n" + agent("my-sample"), want: []string{"agent/my-sample"}},
		{name: "sample set to null and nothing else", deployment: "agents:\n  sample: null\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := agentWaitFixture(t, mockDryRun(t, tc.deployment), `claude-opus-5-6\n`)
			res := f.run(t, "profile.sh", []string{"mock"})
			require.Equal(t, 0, res.code, res.stderr)
			var waits []string
			for _, call := range f.callsTo(t, "kubectl") {
				if strings.HasPrefix(call, agentWaitArgv) {
					waits = append(waits, call)
				}
			}
			if tc.want == nil {
				assert.Empty(t, waits)
			} else {
				assert.Equal(t, []string{agentWaitArgv + strings.Join(tc.want, "\t") + "\t--timeout=10m"}, waits)
			}
			assert.Contains(t, res.stderr, "profile mock ready")
		})
	}
}

// A dry run that holds no chart values says nothing about the agents of the run: that is an error, not a run
// that declares none.
func TestProfileScriptDoesNotSkipTheAgentWaitOnUnreadableValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, dryRun string }{
		{name: "an empty answer", dryRun: ""},
		{name: "an answer with no chart values", dryRun: "{}\n"},
		{name: "user values and no chart values", dryRun: `{"config":{"agents":{"mine":{}}}}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := agentWaitFixture(t, tc.dryRun, "")
			res := f.run(t, "profile.sh", []string{"mock"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "could not read the agents of this run")
			for _, call := range f.callsTo(t, "kubectl") {
				assert.NotContains(t, call, agentWaitArgv)
			}
			assert.NotContains(t, res.stderr, "profile mock ready")
		})
	}
}

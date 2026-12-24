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

const agentReadArgv = "kubectl\t-n\tkagent\tget\tagents.api.kagent.dev,"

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
// has both listeners' ports, that lists the AgentgatewayModels models and that holds the agents ready, each
// prepared and Ready. The seconds of the agent wait are short in the fixture's copy of the script.
func agentWaitFixture(t *testing.T, dryRun, models string, ready ...string) *fixture {
	t.Helper()
	f := keyringProfile(t, "linux", bothKeys())
	state := filepath.Join(f.rec, "agents.state")
	writeFile(t, state, readyAgents(ready...), 0o600)
	f.trusted(t, "kubectl", `case "$*" in
  *"get svc inference-gateway -o jsonpath="*) printf 'ClusterIP\n8080 8081\n\nEND\n'; exit 0 ;;
  *"get agentgatewaymodel -o jsonpath={range"*) printf '`+models+`'; exit 0 ;;
  *"get agents.api.kagent.dev,"*) cat "$REC/agents.state"; exit 0 ;;
esac
`+kubectlStubBody)
	answer := filepath.Join(f.rec, "dry-run.json")
	writeFile(t, answer, dryRun, 0o600)
	f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' null ;;
  "install drydock "*) cat "$REC/dry-run.json" ;;
esac
exit 0`)
	path := filepath.Join(f.root, "hack", "profile.sh")
	script, err := os.ReadFile(path) //nolint:gosec // the fixture's own file
	require.NoError(t, err)
	const wait = "\nAGENT_WAIT_SECONDS=600\n"
	require.Contains(t, string(script), wait, "the seam is in the script")
	writeFile(t, path, strings.Replace(string(script), wait, "\nAGENT_WAIT_SECONDS=1\n", 1), 0o700)
	return f
}

// readyAgents is the answer of the cluster for agents that are prepared and Ready.
func readyAgents(names ...string) string {
	var b strings.Builder
	for _, name := range names {
		b.WriteString("Agent|" + name + "|uid-a-" + name + "|1|1|r1|r1|True|\n")
		b.WriteString("AgentTemplate|" + name + "|uid-t-" + name + "|1|||||claude-opus-5-6\n")
	}
	return b.String()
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
		{name: "the chart's default values", deployment: "providers: {}\n", want: []string{"sample"}},
		{name: "another agent beside sample", deployment: "agents:\n" + agent("mine"), want: []string{"mine", "sample"}},
		{name: "sample set to null beside my-sample", deployment: "agents:\n  sample: null\n" + agent("my-sample"), want: []string{"my-sample"}},
		{name: "sample set to null and nothing else", deployment: "agents:\n  sample: null\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dryRun := mockDryRun(t, tc.deployment)
			// A cluster that holds exactly these agents: the run waits for no other.
			f := agentWaitFixture(t, dryRun, `claude-opus-5-6\n`, tc.want...)
			res := f.run(t, "profile.sh", []string{"mock"})
			require.Equal(t, 0, res.code, res.stderr)
			reads := 0
			for _, call := range f.callsTo(t, "kubectl") {
				if strings.HasPrefix(call, agentReadArgv) {
					reads++
				}
			}
			assert.Contains(t, res.stderr, "profile mock ready")
			if tc.want == nil {
				assert.Zero(t, reads)
				return
			}
			assert.Equal(t, 2, reads)
			// A cluster that holds none of them: the run waits for each, by its name.
			missing := make([]string, 0, len(tc.want))
			for _, name := range tc.want {
				missing = append(missing, name+" (does not exist)")
			}
			f = agentWaitFixture(t, dryRun, `claude-opus-5-6\n`, "other-sample", "sampled")
			res = f.run(t, "profile.sh", []string{"mock"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "not Ready on it after 1s: "+strings.Join(missing, ", ")+"; see kubectl")
			assert.NotContains(t, res.stderr, "profile mock ready")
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
			// The one read before the upgrade may happen; no agent is waited for after it.
			upgraded := false
			for _, call := range f.calls(t) {
				upgraded = upgraded || strings.HasPrefix(call, "helm\tupgrade\t")
				if upgraded {
					assert.NotContains(t, call, agentReadArgv)
				}
			}
			assert.True(t, upgraded, "the run got to the upgrade")
			assert.NotContains(t, res.stderr, "profile mock ready")
		})
	}
}

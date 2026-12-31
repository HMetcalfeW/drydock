package charts_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hack/profile.sh asks Helm for a dry run (helm install --dry-run=client -o json) and reads from its output,
// with jq, which models and agents the values declare. jq lays the user values (.config) over the chart's
// defaults (.chart.values) with its own recursive merge, which stands in for Helm's coalesce. These tests run
// the very program the script runs, on the dry run of every golden case's arguments, and compare what it
// derives with what the same arguments render: a place where jq and Helm disagree fails here.

const (
	factsStart = "facts=\"$(printf '%s' \"$dry_run\" | jq -r '\n"
	factsEnd   = "\n' | awk '!seen[$0]++')\""
)

// factsProgram is the jq program of hack/profile.sh, cut out of the script so that what is tested is what runs.
func factsProgram(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoDir, "hack", "profile.sh"))
	require.NoError(t, err)
	text := string(data)
	_, rest, found := strings.Cut(text, factsStart)
	require.True(t, found, "hack/profile.sh no longer holds the facts program where this test looks for it")
	program, _, found := strings.Cut(rest, factsEnd)
	require.True(t, found, "hack/profile.sh no longer ends the facts program where this test looks for it")
	return program
}

// helmDryRun is `helm install --dry-run=client -o json` of the chart with these arguments, as release drydock
// in the release namespace, offline.
func helmDryRun(t *testing.T, args ...string) string {
	t.Helper()
	helm := requireHelm(t)
	full := append([]string{"install", "drydock", chartDir, "--namespace", releaseNS, "--dry-run=client", "-o", "json"}, args...)
	cmd := exec.CommandContext(t.Context(), helm, full...) //nolint:gosec // pinned helm, fixed chart path
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"HELM_CACHE_HOME=" + t.TempDir(),
		"HELM_CONFIG_HOME=" + t.TempDir(),
		"HELM_DATA_HOME=" + t.TempDir(),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	return stdout.String()
}

// dryRunFacts runs the script's jq program on a dry run's output and returns what it prints, by kind: the
// names after "model ", "agent " and "secret ", whether "decisions" came out, the provider types, and the values
// keys after "tag ".
type dryRunFacts struct {
	models, agents, types, secrets, tags []string
	decisions                            bool
}

func factsOf(t *testing.T, dry string) dryRunFacts {
	t.Helper()
	jq, err := exec.LookPath("jq")
	require.NoError(t, err, "jq is not on PATH: run make tools, with .bin first on PATH")
	cmd := exec.CommandContext(t.Context(), jq, "-r", factsProgram(t)) //nolint:gosec // pinned jq, the script's own program
	cmd.Stdin = strings.NewReader(dry)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	var f dryRunFacts
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		switch kind, name, _ := strings.Cut(line, " "); kind {
		case "model":
			f.models = append(f.models, name)
		case "agent":
			f.agents = append(f.agents, name)
		case "type":
			f.types = append(f.types, name)
		case "secret":
			f.secrets = append(f.secrets, name)
		case "tag":
			f.tags = append(f.tags, name)
		case "decisions":
			f.decisions = true
		default:
			require.Failf(t, "the program printed a line it should not", "%q", line)
		}
	}
	slices.Sort(f.models)
	slices.Sort(f.agents)
	slices.Sort(f.tags)
	return f
}

// unpinnedImages are the values keys of drydock's own images that the render runs without a sha256 digest, sorted.
func unpinnedImages(t *testing.T, text string) []string {
	t.Helper()
	keys := map[string]string{
		"mock-llm":             "mock.image",
		"orchestration-filter": "orchestration.filterImage",
		"drydock-snapshots":    "orchestration.snapshotImage",
	}
	pinned := regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)
	var out []string
	for _, d := range parseDocs(t, text) {
		key, ours := keys[str(d.obj, "metadata", "name")]
		if !ours || str(d.obj, "kind") != "Deployment" {
			continue
		}
		image, ok := at(t, d.obj, "spec", "template", "spec", "containers", 0, "image").(string)
		require.True(t, ok, "%s has no image", key)
		if !pinned.MatchString(image) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// names are the metadata.name of every object of this kind in the rendered text, sorted.
func names(t *testing.T, text, kind string) []string {
	t.Helper()
	var out []string
	for _, d := range parseDocs(t, text) {
		if str(d.obj, "kind") == kind {
			out = append(out, str(d.obj, "metadata", "name"))
		}
	}
	slices.Sort(out)
	return out
}

// TestDryRunFactsMatchTheRender: for every golden case's arguments, the models and agents jq derives from the
// dry run equal the AgentgatewayModels and the Agents of the golden render, and the chart's own decision
// models are the ones jq flags. Cases that null a default model and an added one are covered too, since a
// null is where a merge by hand goes wrong.
func TestDryRunFactsMatchTheRender(t *testing.T) {
	t.Parallel()
	type tc struct {
		name   string
		args   []string
		golden string // the golden to compare with; empty means the render of args
	}
	var all []tc
	for _, c := range append(cases(), renderCase{name: "mock-orchestration", args: decisionOrchestrationArgs},
		renderCase{name: "mock-orchestration-build", args: decisionBuildArgs}) {
		all = append(all, tc{name: c.name, args: c.args(), golden: c.name})
	}
	all = append(all,
		tc{name: "a default model nulled", args: []string{"--set", "models.claude-haiku-5-5=null"}},
		tc{name: "every default model but one nulled, one added", args: []string{
			"--set", "models.claude-sonnet-5-5=null", "--set", "models.claude-haiku-5-5=null",
			"--set", "models.extra-1.provider=mock",
		}},
		tc{name: "the mock profile with a default model nulled", args: append(mockArgs(), "--set", "models.claude-haiku-5-5=null")},
		tc{name: "the decision model nulled", args: append(mockArgs(), "--set", "models.jev-1-14=null", "--set", "orchestration.decisionModel=null")},
		tc{name: "an agent at max, which adds a gateway model", args: append(openrouterArgs(), personaArgs("security-audit-max")...)},
		tc{name: "two agents at max on one model and one at a kagent level", args: append(append(openrouterArgs(), personaArgs("security-audit-max")...),
			"--set-json", `agents.sample.models=[{"use":"deepseek-v4-pro","reasoningEffort":"max"}]`,
			"--set-json", `agents.extra={"harness":"kagent","models":[{"use":"kimi-k3-1-pro","reasoningEffort":"high"}],"prompt":{"text":"p"}}`)},
	)
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var rendered string
			if c.golden != "" {
				rendered = readGolden(t, c.golden)
			} else {
				rendered = renderOK(t, c.args...)
			}
			facts := factsOf(t, helmDryRun(t, c.args...))
			assert.Equal(t, names(t, rendered, "AgentgatewayModel"), facts.models, "the models jq derives are the ones the chart renders")
			assert.NotEmpty(t, facts.models)
			// The subscription probe is an agent of the chart's own, not one of the values'. A build agent is
			// one of the values' with no Agent.
			wantAgents := slices.DeleteFunc(names(t, rendered, "Agent"), func(n string) bool { return n == "subscription-probe" })
			wantAgents = slices.Sorted(slices.Values(append(wantAgents, buildAgentNames(parseDocs(t, rendered))...)))
			assert.Equal(t, wantAgents, facts.agents, "the agents jq derives are the ones the chart renders")
			// A decision model is served by the decisions listener: the golden renders it, and jq says so.
			assert.Equal(t, strings.Contains(rendered, "name: decisions"), facts.decisions, "jq flags a decision model exactly when the render has the decisions listener")
			assert.Equal(t, unpinnedImages(t, rendered), facts.tags, "jq flags exactly the images the render runs that no digest pins")
		})
	}
}

// TestDryRunFactsAreNotEmpty: the comparison above would pass for a program that prints nothing and a render
// that holds nothing, so these say what is there to find.
func TestDryRunFactsAreNotEmpty(t *testing.T) {
	t.Parallel()
	t.Run("the mock profile: the three Claude names, a decision model, the sample agent, the mock", func(t *testing.T) {
		t.Parallel()
		facts := factsOf(t, helmDryRun(t, mockArgs()...))
		assert.Equal(t, []string{"claude-haiku-5-5", "claude-opus-5-6", "claude-sonnet-5-5", "jev-1-14"}, facts.models)
		assert.Equal(t, []string{"sample"}, facts.agents)
		assert.True(t, facts.decisions)
		assert.Contains(t, facts.types, "mock")
	})
	t.Run("a model that is nulled is not a model", func(t *testing.T) {
		t.Parallel()
		facts := factsOf(t, helmDryRun(t, "--set", "models.claude-haiku-5-5=null"))
		assert.Equal(t, []string{"claude-opus-5-6", "claude-sonnet-5-5"}, facts.models)
		assert.False(t, facts.decisions, "the chart's defaults hold no decision model")
	})
	t.Run("the key Secret of a self-hosted provider that serves a model", func(t *testing.T) {
		t.Parallel()
		args := []string{
			"--set", "providers.local.type=selfhosted", "--set", "providers.local.baseURL=https://models.example.com/v1",
			"--set", "providers.local.secretRef.name=local-model-key",
			"--set", "providers.local.modelIds.local-coder=qwen", "--set", "models.local-coder.provider=local",
		}
		assert.Equal(t, []string{"local-model-key"}, factsOf(t, helmDryRun(t, args...)).secrets)
	})
	t.Run("a provider type is the type of the provider that serves a model", func(t *testing.T) {
		t.Parallel()
		facts := factsOf(t, helmDryRun(t, "-f", overlay("anthropic")))
		assert.Equal(t, []string{"anthropic", "anthropic", "anthropic"}, facts.types, "all three on anthropic, none on the mock")
	})
}

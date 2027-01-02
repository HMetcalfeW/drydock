package hack_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

type ciWorkflow struct {
	Permissions map[string]string `json:"permissions"`
	Concurrency ciConcurrency     `json:"concurrency"`
	Jobs        map[string]ciJob  `json:"jobs"`
}

type ciConcurrency struct {
	Group            string `json:"group"`
	CancelInProgress bool   `json:"cancel-in-progress"`
}

type ciJob struct {
	Name            string            `json:"name"`
	Needs           any               `json:"needs"`
	If              string            `json:"if"`
	RunsOn          string            `json:"runs-on"`
	TimeoutMins     any               `json:"timeout-minutes"` // a number, or a matrix expression
	Permissions     map[string]string `json:"permissions"`
	ContinueOnError any               `json:"continue-on-error"`
	Strategy        ciStrategy        `json:"strategy"`
	Steps           []ciStep          `json:"steps"`
}

type ciStrategy struct {
	FailFast *bool `json:"fail-fast"`
	Matrix   struct {
		Include []map[string]any `json:"include"`
	} `json:"matrix"`
}

type ciStep struct {
	Name            string            `json:"name"`
	ID              string            `json:"id"`
	Uses            string            `json:"uses"`
	If              string            `json:"if"`
	Run             string            `json:"run"`
	With            map[string]any    `json:"with"`
	Env             map[string]string `json:"env"`
	ContinueOnError any               `json:"continue-on-error"`
	TimeoutMins     any               `json:"timeout-minutes"`
}

// ciShards returns the shard of each entry of job e2e's matrix, in order.
func ciShards(t *testing.T, wf ciWorkflow) []string {
	t.Helper()
	var out []string
	for _, entry := range wf.Jobs["e2e"].Strategy.Matrix.Include {
		shard, ok := entry["shard"].(string)
		require.True(t, ok, "matrix entry without a shard: %v", entry)
		out = append(out, shard)
	}
	return out
}

func loadCIWorkflow(t *testing.T) ciWorkflow {
	t.Helper()
	var wf ciWorkflow
	require.NoError(t, yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &wf))
	return wf
}

func findStepByName(t *testing.T, job ciJob, name string) ciStep {
	t.Helper()
	for _, s := range job.Steps {
		if s.Name == name {
			return s
		}
	}
	require.FailNowf(t, "missing step", "step %q not found in job %q", name, job.Name)
	return ciStep{}
}

func findChangesStep(t *testing.T, job ciJob) ciStep {
	t.Helper()
	for _, s := range job.Steps {
		if s.ID == "changes" {
			return s
		}
	}
	require.FailNowf(t, "missing step", "step with id \"changes\" not found in job %q", job.Name)
	return ciStep{}
}

const (
	latestPinsStepName   = "Latest upstream pins"
	vulncheckStepName    = "Go vulnerability check"
	publishedScanName    = "Scan the published images"
	builtScanStepName    = "Scan the image that main builds"
	platformScanStepName = "Scan the platform images"
)

// The two halves of make test as CI runs them. go test's limit is below the jobs' 15 minutes by enough for the
// steps before it, so a hung test fails and prints its goroutines; at the job's own limit GitHub would cancel it.
const (
	ciUnitTests = "make test-unit TEST_TIMEOUT=10m"
	ciHackTests = "make test-hack TEST_TIMEOUT=10m"
)

func TestCIWorkflowLatestPinsStep(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	static := wf.Jobs["static"]
	step := findStepByName(t, static, latestPinsStepName)

	t.Run("runs the make target and nothing else", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "make check-latest-pins", strings.TrimSpace(step.Run))
		assert.Empty(t, step.Uses, "no action: a third-party one would have to be pinned and trusted")
		assert.Empty(t, step.Env, "the check needs no token and no other environment")
		assert.Empty(t, step.With)
	})

	t.Run("runs on the nightly only", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "github.event_name == 'schedule'", step.If)
	})

	t.Run("is the last step of static, so a real failure is named first", func(t *testing.T) {
		t.Parallel()
		require.NotEmpty(t, static.Steps)
		assert.Equal(t, latestPinsStepName, static.Steps[len(static.Steps)-1].Name)
	})

	t.Run("runs in static only", func(t *testing.T) {
		t.Parallel()
		for name, job := range wf.Jobs {
			if name == "static" {
				continue
			}
			for _, s := range job.Steps {
				assert.NotContains(t, s.Run, "check-latest-pins", "job %q must not run the pin check", name)
			}
		}
	})
}

// ciGateJobs are the jobs that job check gathers: their ids and names.
var ciGateJobs = map[string]string{
	"static": "lint, build, image, drift",
	"unit":   "unit tests, race detector",
	"hack":   "unit tests, hack",
}

const (
	ciCheckName = "lint, unit tests, build, image, drift"
	ciCacheSHA  = "55cc8345863c7cc4c66a329aec7e433d2d1c52a9"
)

// TestCIWorkflowVulncheckStep: the Go vulnerability check is the nightly's alone, as the pin check is.
func TestCIWorkflowVulncheckStep(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	static := wf.Jobs["static"]
	step := findStepByName(t, static, vulncheckStepName)

	t.Run("runs the make target and nothing else", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "make vulncheck", strings.TrimSpace(step.Run))
		assert.Empty(t, step.Uses)
		assert.Empty(t, step.Env, "the check needs no token and no other environment")
		assert.Empty(t, step.With)
		assert.Nil(t, step.ContinueOnError, "a finding fails the nightly")
	})

	t.Run("runs on the nightly only", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "github.event_name == 'schedule'", step.If)
		for _, event := range []string{"push", "pull_request", "workflow_dispatch"} {
			assert.NotContains(t, step.If, event, "a %s run must not depend on what upstream published", event)
		}
	})

	t.Run("a hung database download fails the step before the job is cancelled", func(t *testing.T) {
		t.Parallel()
		limit, ok := step.TimeoutMins.(float64)
		require.True(t, ok, "the step needs a numeric timeout-minutes")
		jobLimit, ok := static.TimeoutMins.(float64)
		require.True(t, ok, "the job needs a numeric timeout-minutes")
		assert.InDelta(t, 5, limit, 0)
		assert.Less(t, limit, jobLimit)
	})

	t.Run("comes after the drift step and directly before the pin check", func(t *testing.T) {
		t.Parallel()
		at := map[string]int{}
		for i, s := range static.Steps {
			at[s.Name] = i
		}
		require.Contains(t, at, "Drift")
		assert.Greater(t, at[vulncheckStepName], at["Drift"])
		assert.Equal(t, at[latestPinsStepName]-1, at[vulncheckStepName])
	})

	t.Run("runs once in the workflow", func(t *testing.T) {
		t.Parallel()
		var found []string
		for id, job := range wf.Jobs {
			for _, s := range job.Steps {
				if strings.Contains(s.Run, "vulncheck") {
					found = append(found, id+" / "+s.Name)
				}
			}
		}
		assert.Equal(t, []string{"static / " + vulncheckStepName}, found)
	})
}

// TestCIWorkflowCheckResult covers the job that reports the required check. GitHub counts a skipped required job
// as passing, so it must always run and fail unless every job it needs succeeded.
func TestCIWorkflowCheckResult(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	gate, ok := wf.Jobs["check"]
	require.True(t, ok, "check job must exist")

	t.Run("holds the required name, and no other job does", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, ciCheckName, gate.Name)
		for id, job := range wf.Jobs {
			if id != "check" {
				assert.NotEqual(t, ciCheckName, job.Name, "job %s", id)
			}
		}
	})

	t.Run("always runs after the three jobs, on every event", func(t *testing.T) {
		t.Parallel()
		assert.ElementsMatch(t, []any{"static", "unit", "hack"}, gate.Needs)
		assert.Equal(t, "always()", gate.If)
		assert.Positive(t, gate.TimeoutMins)
		assert.Nil(t, gate.ContinueOnError)
		assert.Empty(t, gate.Strategy.Matrix.Include)
	})

	require.Len(t, gate.Steps, 1, "no checkout and nothing else that could be skipped")
	step := gate.Steps[0]

	t.Run("the results come through env, never into the script body", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{
			"STATIC_RESULT": "${{ needs.static.result }}",
			"UNIT_RESULT":   "${{ needs.unit.result }}",
			"HACK_RESULT":   "${{ needs.hack.result }}",
		}, step.Env)
		assert.NotContains(t, step.Run, "${{")
		assert.Empty(t, step.Uses)
		assert.Empty(t, step.If)
		assert.Nil(t, step.ContinueOnError)
	})

	run := func(t *testing.T, env []string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-e", "-c", step.Run) //nolint:gosec // repository workflow script
		cmd.Dir = t.TempDir()
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	names := []string{"STATIC_RESULT", "UNIT_RESULT", "HACK_RESULT"}
	allSuccess := []string{"STATIC_RESULT=success", "UNIT_RESULT=success", "HACK_RESULT=success"}

	t.Run("passes when all three succeeded", func(t *testing.T) {
		t.Parallel()
		out, err := run(t, allSuccess)
		assert.NoError(t, err, out)
	})

	for i, name := range names {
		for _, bad := range []struct{ label, value string }{
			{"failure", "failure"}, {"cancelled", "cancelled"}, {"skipped", "skipped"}, {"empty", ""},
			{"unset", "unset"}, {"another spelling", "Success"}, {"success with more after it", "success failure"}, {"a pattern", "*"},
		} {
			t.Run(name+" "+bad.label+" fails", func(t *testing.T) {
				t.Parallel()
				env := append([]string(nil), allSuccess...)
				env[i] = name + "=" + bad.value
				if bad.label == "unset" {
					env = append(env[:i], env[i+1:]...)
				}
				out, err := run(t, env)
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr, "the step must fail: %s", out)
				assert.Equal(t, 1, exitErr.ExitCode(), out)
			})
		}
	}
}

// ciRunLines is every command line of every step of job.
func ciRunLines(job ciJob) []string {
	var out []string
	for _, s := range job.Steps {
		for _, line := range strings.Split(s.Run, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				out = append(out, line)
			}
		}
	}
	return out
}

func TestCIWorkflowEveryGateRunsInOneJob(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	for command, want := range map[string]string{
		"make lint": "static", "make build": "static", "make image": "static", "make drift": "static",
		"make check-latest-pins": "static", "make vulncheck": "static", ciUnitTests: "unit", ciHackTests: "hack",
		"make scan-published": "image-scan", "make scan-built": "image-scan", "make scan-platform": "image-scan",
	} {
		var jobs []string
		for id, job := range wf.Jobs {
			for _, line := range ciRunLines(job) {
				if line == command {
					jobs = append(jobs, id)
				}
			}
		}
		assert.Equal(t, []string{want}, jobs, "%s runs in exactly one job", command)
	}
	for id, job := range wf.Jobs {
		for _, line := range ciRunLines(job) {
			assert.NotRegexp(t, `^make test( |$)`, line, "job %s: the two halves replace the whole", id)
		}
	}
	for id := range ciGateJobs {
		lines := ciRunLines(wf.Jobs[id])
		require.NotEmpty(t, lines, id)
		if id == "static" { // its Lint step makes the provider cache directory first
			assert.Equal(t, []string{"make tools", "mkdir -p .cache/tofu-plugins"}, lines[:2], id)
			continue
		}
		assert.Equal(t, "make tools", lines[0], id)
	}
}

// TestCIWorkflowCaches: every job restores, and only main saves, except the tool archives, which any run that
// misses them saves.
func TestCIWorkflowCaches(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	prefix := func(key any) string {
		s, _ := key.(string)
		head, _, _ := strings.Cut(s, "-${{")
		return head
	}

	t.Run("restore and save apart, at one pinned commit, never .bin, kubeconform or a key per commit", func(t *testing.T) {
		t.Parallel()
		for id, job := range wf.Jobs {
			for _, s := range job.Steps {
				if !strings.HasPrefix(s.Uses, "actions/cache") {
					continue
				}
				assert.Regexp(t, `^actions/cache/(restore|save)@`+ciCacheSHA+`$`, s.Uses, "job %s step %q", id, s.Name)
				path, _ := s.With["path"].(string)
				assert.NotContains(t, path, ".bin", "job %s step %q", id, s.Name)
				assert.NotContains(t, path, "kubeconform", "job %s step %q", id, s.Name)
				key, _ := s.With["key"].(string)
				for _, moving := range []string{"github.sha", "github.run_id", "github.run_number", "github.run_attempt"} {
					assert.NotContains(t, key, moving, "job %s step %q", id, s.Name)
				}
			}
		}
	})

	t.Run("each job restores what it needs and saves what it owns", func(t *testing.T) {
		t.Parallel()
		restored := map[string][]string{
			"static":     {"drydock-cache", "drydock-providers", "drydock-golangci", "drydock-go-static"},
			"unit":       {"drydock-cache", "drydock-providers", "drydock-go-unit"},
			"hack":       {"drydock-cache", "drydock-go-hack"},
			"e2e":        {"drydock-cache"},
			"image-scan": {"drydock-cache"},
		}
		saved := map[string][]string{
			"static": {"drydock-cache", "drydock-providers", "drydock-golangci", "drydock-go-static"},
			"unit":   {"drydock-go-unit"},
			"hack":   {"drydock-go-hack"},
		}
		for id, job := range wf.Jobs {
			restores := map[string]ciStep{} // by step id, or by name for a restore that nothing saves
			var gotRestored, gotSaved []string
			for _, s := range job.Steps {
				switch {
				case strings.HasPrefix(s.Uses, "actions/cache/restore@"):
					gotRestored = append(gotRestored, prefix(s.With["key"]))
					if s.ID != "" {
						restores[s.ID] = s
					}
					assert.Empty(t, s.With["lookup-only"], "job %s step %q", id, s.Name)
				case strings.HasPrefix(s.Uses, "actions/cache/save@"):
					key, _ := s.With["key"].(string)
					m := regexp.MustCompile(`^\$\{\{ steps\.([a-z-]+)\.outputs\.cache-primary-key \}\}$`).FindStringSubmatch(key)
					require.Len(t, m, 2, "job %s step %q saves under its restore step's key: %q", id, s.Name, key)
					restore, ok := restores[m[1]]
					require.True(t, ok, "job %s step %q: no earlier restore step %q", id, s.Name, m[1])
					assert.Equal(t, restore.With["path"], s.With["path"], "job %s step %q: the path is part of the cache's version", id, s.Name)
					name := prefix(restore.With["key"])
					gotSaved = append(gotSaved, name)
					miss := "steps." + m[1] + ".outputs.cache-hit != 'true'"
					want := "github.ref == 'refs/heads/main' && " + miss
					if name == "drydock-cache" {
						want = miss
					}
					assert.Equal(t, want, s.If, "job %s step %q", id, s.Name)
				}
			}
			assert.ElementsMatch(t, restored[id], gotRestored, "job %s restores", id)
			assert.ElementsMatch(t, saved[id], gotSaved, "job %s saves", id)
		}
	})

	t.Run("a job saves only once every gate it runs has finished", func(t *testing.T) {
		t.Parallel()
		for id, job := range wf.Jobs {
			saving := ""
			for _, s := range job.Steps {
				if strings.HasPrefix(s.Uses, "actions/cache/save@") {
					saving = s.Name
				}
				// The two nightly checks may come after: the pin check fills no cache, and no run but the nightly
				// compiles govulncheck, so a saved cache has no use for it.
				if s.Run != "" && s.Name != latestPinsStepName && s.Name != vulncheckStepName {
					assert.Empty(t, saving, "job %s: step %q comes after a save, whose key is never written again", id, s.Name)
				}
			}
		}
	})

	t.Run("one Go cache for each job, keyed by go.mod and go.sum alone", func(t *testing.T) {
		t.Parallel()
		for id := range ciGateJobs {
			goStep := findStepByName(t, wf.Jobs[id], "Set up Go")
			assert.Equal(t, false, goStep.With["cache"], "job %s: setup-go would save a cache of its own", id)
			restore := findStepByName(t, wf.Jobs[id], "Restore Go cache")
			assert.Equal(t, "drydock-go-"+id+"-${{ runner.os }}-${{ runner.arch }}-${{ hashFiles('go.mod', 'go.sum') }}", restore.With["key"])
			assert.Equal(t, "~/go/pkg/mod\n~/.cache/go-build\n", restore.With["path"])
			assert.Nil(t, restore.With["restore-keys"], "job %s", id)
		}
		// A restored cache holds the test results of the commit that saved it.
		for id, target := range map[string]string{"unit": ciUnitTests, "hack": ciHackTests} {
			var order []string
			for _, s := range wf.Jobs[id].Steps {
				if s.Name == "Restore Go cache" || s.Run == "go clean -testcache" || s.Run == target {
					order = append(order, s.Name)
				}
			}
			assert.Equal(t, []string{"Restore Go cache", "Expire cached test results", "Test"}, order, "job %s", id)
		}
	})

	t.Run("the tool archives have one path and key in every job", func(t *testing.T) {
		t.Parallel()
		want := findStepByName(t, wf.Jobs["static"], "Restore tool archives").With
		for _, id := range []string{"unit", "hack", "e2e", "image-scan"} {
			assert.Equal(t, want, findStepByName(t, wf.Jobs[id], "Restore tool archives").With, "job %s", id)
		}
	})

	t.Run("the golangci-lint cache key includes .custom-gcl.yml", func(t *testing.T) {
		t.Parallel()
		restore := findStepByName(t, wf.Jobs["static"], "Restore golangci-lint cache")
		assert.Equal(t, "drydock-golangci-${{ runner.os }}-${{ runner.arch }}-${{ hashFiles('.golangci.yml', '.custom-gcl.yml', 'go.sum', 'install/versions.env') }}", restore.With["key"])
	})

	t.Run("the provider plugin directory is set where the workflow's own tofu init runs", func(t *testing.T) {
		t.Parallel()
		for id, job := range wf.Jobs {
			for _, s := range job.Steps {
				if id == "static" && s.Name == "Lint" {
					assert.Equal(t, map[string]string{"TF_PLUGIN_CACHE_DIR": "${{ github.workspace }}/.cache/tofu-plugins"}, s.Env)
					continue
				}
				assert.NotContains(t, s.Env, "TF_PLUGIN_CACHE_DIR", "job %s step %q", id, s.Name)
			}
		}
	})
}

func TestCIWorkflowStructure(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)

	e2eJob, ok := wf.Jobs["e2e"]
	require.True(t, ok, "e2e job must exist")

	assert.Equal(t, "kind e2e (${{ matrix.shard }})", e2eJob.Name, "the required name belongs to e2e-result")
	assert.Nil(t, e2eJob.Needs, "e2e runs in parallel with the other jobs")
	assert.Equal(t, "github.event_name != 'schedule'", e2eJob.If, "the nightly never runs e2e")

	for id, name := range ciGateJobs {
		job, ok := wf.Jobs[id]
		require.True(t, ok, "%s job must exist", id)
		assert.Equal(t, name, job.Name)
		assert.Nil(t, job.Needs, "%s runs side by side with the others", id)
		assert.Empty(t, job.If, "%s runs on every event", id)
		assert.InDelta(t, 15, job.TimeoutMins, 0, id)
		assert.Nil(t, job.ContinueOnError, id)
		for _, s := range job.Steps {
			assert.Nil(t, s.ContinueOnError, "%s step %q", id, s.Name)
			// The only conditional steps are the cache saves (TestCIWorkflowCaches), the Go vulnerability check
			// (TestCIWorkflowVulncheckStep) and the upstream pin check (TestCIWorkflowLatestPinsStep).
			if s.Name != latestPinsStepName && s.Name != vulncheckStepName && !strings.HasPrefix(s.Uses, "actions/cache/save@") {
				assert.Empty(t, s.If, "%s step %q must run unconditionally", id, s.Name)
			}
		}
	}
	for id, job := range wf.Jobs {
		assert.Equal(t, "ubuntu-24.04-arm", job.RunsOn, id)
	}
	assert.InDelta(t, 0, findStepByName(t, wf.Jobs["static"], "Check out").With["fetch-depth"], 0,
		"gitleaks reads the whole history")

	checkout := findStepByName(t, e2eJob, "Check out")
	assert.InDelta(t, 2, checkout.With["fetch-depth"], 0)

	const skipGuard = "steps.changes.outputs.skip != 'true'"
	for _, name := range []string{"Set up Go", "Restore tool archives", "Prepare the runner", "Up", "E2E"} {
		step := findStepByName(t, e2eJob, name)
		assert.Equal(t, skipGuard, step.If, "e2e step %q must be guarded by the skip of step changes", name)
	}

	e2eGo := findStepByName(t, e2eJob, "Set up Go")
	assert.Equal(t, false, e2eGo.With["cache"], "e2e Set up Go must not save a cache")

	restore := findStepByName(t, e2eJob, "Restore tool archives")
	assert.Nil(t, restore.With["restore-keys"], "tool archive cache must not use restore-keys")
}

func TestCIWorkflowE2EShards(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	e2e := wf.Jobs["e2e"]

	t.Run("every shard runs to the end whatever the others do", func(t *testing.T) {
		t.Parallel()
		require.NotNil(t, e2e.Strategy.FailFast, "fail-fast defaults to true")
		assert.False(t, *e2e.Strategy.FailFast)
		assert.Nil(t, e2e.ContinueOnError)
	})

	t.Run("each shard outlasts go test's own timeout, so a hang still prints its goroutines", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "${{ matrix.timeout }}", e2e.TimeoutMins)
		m := regexp.MustCompile(`go test -tags e2e .*-timeout (\d+)m `).FindStringSubmatch(readRepoFile(t, "Makefile"))
		require.Len(t, m, 2, "make e2e must set go test's timeout in minutes")
		goTest, err := strconv.ParseFloat(m[1], 64)
		require.NoError(t, err)
		for _, entry := range e2e.Strategy.Matrix.Include {
			assert.Greater(t, entry["timeout"], goTest, "shard %v", entry["shard"])
		}
	})

	t.Run("the shard reaches the script through env, and every other step is the same in all", func(t *testing.T) {
		t.Parallel()
		for name, action := range map[string]string{"Up": "up", "E2E": "test"} {
			step := findStepByName(t, e2e, name)
			assert.Equal(t, map[string]string{"E2E_SHARD": "${{ matrix.shard }}"}, step.Env, "step %q", name)
			assert.Equal(t, `hack/orchestration-kind.sh `+action+` "$E2E_SHARD"`, strings.TrimSpace(step.Run), "step %q", name)
		}
		assert.Equal(t, "${{ matrix.shard }}", findChangesStep(t, e2e).Env["E2E_SHARD"],
			"the push lookup asks for this shard's own job")
		for _, s := range e2e.Steps {
			assert.NotContains(t, s.If, "matrix.", "step %q must run in every shard", s.Name)
			assert.NotContains(t, s.Run, "matrix.", "step %q", s.Name)
			assert.NotContains(t, fmt.Sprint(s.With), "matrix.", "step %q", s.Name)
			if s.Name != "Up" && s.Name != "E2E" && s.ID != "changes" {
				assert.NotContains(t, fmt.Sprint(s.Env), "matrix.", "step %q", s.Name)
			}
			assert.Nil(t, s.ContinueOnError, "step %q", s.Name)
		}
	})
}

// TestCIWorkflowE2EResult covers the job that reports the required check `end-to-end on kind`. GitHub counts
// a skipped required job as passing, so it must always run where the check is required and fail unless every
// shard succeeded.
func TestCIWorkflowE2EResult(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	gate, ok := wf.Jobs["e2e-result"]
	require.True(t, ok, "e2e-result job must exist")

	t.Run("holds the required name, and no other job does", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "end-to-end on kind", gate.Name)
		for id, job := range wf.Jobs {
			if id != "e2e-result" {
				assert.NotEqual(t, "end-to-end on kind", job.Name, "job %s", id)
			}
		}
	})

	t.Run("always runs after the shards, on everything but the nightly", func(t *testing.T) {
		t.Parallel()
		assert.ElementsMatch(t, []any{"e2e"}, gate.Needs)
		assert.Equal(t, "always() && github.event_name != 'schedule'", gate.If)
		assert.Positive(t, gate.TimeoutMins)
		assert.Nil(t, gate.ContinueOnError)
		assert.Empty(t, gate.Strategy.Matrix.Include)
	})

	t.Run("no permissions, no checkout, no action, no skippable step", func(t *testing.T) {
		t.Parallel()
		require.NotNil(t, gate.Permissions, "without the key the job inherits contents: read")
		assert.Empty(t, gate.Permissions)
		require.Len(t, gate.Steps, 1)
		assert.Empty(t, gate.Steps[0].Uses)
		assert.Empty(t, gate.Steps[0].If)
		assert.Nil(t, gate.Steps[0].ContinueOnError)
	})

	require.Len(t, gate.Steps, 1)
	step := gate.Steps[0]

	t.Run("the result comes through env, never into the script body", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"E2E_RESULT": "${{ needs.e2e.result }}"}, step.Env)
		assert.NotContains(t, step.Run, "${{")
	})

	for _, tc := range []struct {
		name string
		env  []string
		pass bool
	}{
		{"success", []string{"E2E_RESULT=success"}, true},
		{"failure", []string{"E2E_RESULT=failure"}, false},
		{"cancelled", []string{"E2E_RESULT=cancelled"}, false},
		{"skipped", []string{"E2E_RESULT=skipped"}, false},
		{"empty", []string{"E2E_RESULT="}, false},
		{"unset", nil, false},
		{"another spelling", []string{"E2E_RESULT=Success"}, false},
		{"success with more after it", []string{"E2E_RESULT=success failure"}, false},
		{"a pattern", []string{"E2E_RESULT=*"}, false},
	} {
		t.Run("result "+tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", step.Run) //nolint:gosec // repository workflow script
			cmd.Dir = t.TempDir()
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, tc.env...)
			out, err := cmd.CombinedOutput()
			if tc.pass {
				assert.NoError(t, err, string(out))
				return
			}
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "the step must fail: %s", out)
			assert.Equal(t, 1, exitErr.ExitCode(), string(out))
		})
	}
}

func ciGitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{
		"-C", dir,
		"-c", "user.name=t",
		"-c", "user.email=t@example.test",
		"-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=/dev/null",
	}, args...)
	cmd := exec.CommandContext(t.Context(), "git", full...) //nolint:gosec // fixed tool, temp repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v:\n%s", args, string(out))
}

func initBaseCIRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	ciGitRun(t, dir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(dir, "docs", "existing.md"), "doc\n", 0o600)
	writeFile(t, filepath.Join(dir, "README.md"), "readme\n", 0o600)
	writeFile(t, filepath.Join(dir, "AGENTS.md"), "agents\n", 0o600)
	writeFile(t, filepath.Join(dir, "LICENSE"), "license\n", 0o600)
	writeFile(t, filepath.Join(dir, "hack", "foo.sh"), "#!/bin/sh\n", 0o600)
	writeFile(t, filepath.Join(dir, ".github", "workflows", "ci.yml"), "name: ci\n", 0o600)
	ciGitRun(t, dir, "add", ".")
	ciGitRun(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func makePRMergeCommit(t *testing.T, dir string, mutate func(t *testing.T, dir string), allowEmpty bool) {
	t.Helper()
	ciGitRun(t, dir, "checkout", "-q", "-b", "pr")
	if mutate != nil {
		mutate(t, dir)
	}
	ciGitRun(t, dir, "add", "-A")
	commitArgs := []string{"commit", "-q", "-m", "pr change"}
	if allowEmpty {
		commitArgs = append(commitArgs, "--allow-empty")
	}
	ciGitRun(t, dir, commitArgs...)
	ciGitRun(t, dir, "checkout", "-q", "main")
	ciGitRun(t, dir, "merge", "-q", "--no-ff", "--no-edit", "pr")
}

func TestCIWorkflowSkipClassifier(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	changesStep := findChangesStep(t, wf.Jobs["e2e"])
	script := changesStep.Run
	require.NotEmpty(t, script)

	tests := []struct {
		name      string
		eventName string
		setup     func(t *testing.T) string
		wantSkip  string
		// noOwnTree marks a pull_request checkout that must not write own_tree=true; any other one must.
		noOwnTree bool
	}{
		{
			name:      "docs-only PR across docs, README, AGENTS, LICENSE",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "new.md"), "hi\n", 0o600)
					writeFile(t, filepath.Join(d, "README.md"), "updated\n", 0o600)
					writeFile(t, filepath.Join(d, "AGENTS.md"), "updated\n", 0o600)
					writeFile(t, filepath.Join(d, "LICENSE"), "updated\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "true",
		},
		{
			name:      "mixed docs and code PR",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "new.md"), "hi\n", 0o600)
					writeFile(t, filepath.Join(d, "hack", "foo.sh"), "#!/bin/sh\necho hi\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "workflow file edit",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, ".github", "workflows", "ci.yml"), "name: ci-updated\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "code file deletion",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					ciGitRun(t, d, "rm", "-q", "hack/foo.sh")
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "cross-directory rename from code into docs",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					ciGitRun(t, d, "mv", "hack/foo.sh", "docs/foo.md")
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "docs filename with spaces",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "a b.md"), "hi\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "true",
		},
		{
			name:      "code filename with space and newline",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "hack", "a \nb.sh"), "#!/bin/sh\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "code filename with embedded newline mimicking docs path",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "ok.md"), "hi\n", 0o600)
					writeFile(t, filepath.Join(d, "notes.md\ndocs", "run.sh"), "nope\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "push event with docs-only diff never skips",
			eventName: "push",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "new.md"), "hi\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "workflow_dispatch with a docs-only diff never skips",
			eventName: "workflow_dispatch",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "new.md"), "hi\n", 0o600)
				}, false)
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "non-merge 1-parent commit on pull_request fails closed",
			eventName: "pull_request",
			noOwnTree: true,
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				writeFile(t, filepath.Join(dir, "docs", "new.md"), "hi\n", 0o600)
				ciGitRun(t, dir, "add", ".")
				ciGitRun(t, dir, "commit", "-q", "-m", "single parent doc commit")
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "3-parent octopus merge commit on pull_request fails closed",
			eventName: "pull_request",
			noOwnTree: true,
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				ciGitRun(t, dir, "checkout", "-q", "-b", "b1")
				writeFile(t, filepath.Join(dir, "docs", "b1.md"), "1\n", 0o600)
				ciGitRun(t, dir, "add", ".")
				ciGitRun(t, dir, "commit", "-q", "-m", "b1")
				ciGitRun(t, dir, "checkout", "-q", "main")
				ciGitRun(t, dir, "checkout", "-q", "-b", "b2")
				writeFile(t, filepath.Join(dir, "docs", "b2.md"), "2\n", 0o600)
				ciGitRun(t, dir, "add", ".")
				ciGitRun(t, dir, "commit", "-q", "-m", "b2")
				ciGitRun(t, dir, "checkout", "-q", "main")
				ciGitRun(t, dir, "merge", "-q", "--no-ff", "--no-edit", "b1", "b2")
				return dir
			},
			wantSkip: "false",
		},
		{
			name:      "shallow clone lacking parents on pull_request fails closed",
			eventName: "pull_request",
			noOwnTree: true,
			setup: func(t *testing.T) string {
				t.Helper()
				origin := initBaseCIRepo(t)
				makePRMergeCommit(t, origin, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, "docs", "new.md"), "hi\n", 0o600)
				}, false)
				shallow := filepath.Join(t.TempDir(), "shallow")
				ciGitRun(t, t.TempDir(), "clone", "-q", "--depth=1", "file://"+origin, shallow)
				return shallow
			},
			wantSkip: "false",
		},
		{
			name:      "empty merge commit diff on pull_request fails closed",
			eventName: "pull_request",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, nil, true)
				return dir
			},
			wantSkip: "false",
		},
	}

	// A pull request whose base moved on, so the merge's tree is not the head's; and the same two as
	// actions/checkout fetches them, at depth 2.
	for _, c := range []struct{ change, path, wantSkip string }{
		{"docs-only", "docs/new.md", "true"},
		{"code", "hack/new.sh", "false"},
	} {
		for _, stale := range []bool{false, true} {
			for _, shallow := range []bool{false, true} {
				if !stale && !shallow {
					continue // the cases above
				}
				tests = append(tests, struct {
					name      string
					eventName string
					setup     func(t *testing.T) string
					wantSkip  string
					noOwnTree bool
				}{
					name:      fmt.Sprintf("%s change, base moved on %t, depth 2 %t", c.change, stale, shallow),
					eventName: "pull_request", wantSkip: c.wantSkip, noOwnTree: stale,
					setup: func(t *testing.T) string {
						t.Helper()
						dir := initBaseCIRepo(t)
						makePRMergeCommit(t, dir, func(t *testing.T, d string) {
							t.Helper()
							writeFile(t, filepath.Join(d, filepath.FromSlash(c.path)), "new\n", 0o600)
						}, false)
						if stale {
							ciGitRun(t, dir, "reset", "-q", "--hard", "HEAD^1")
							writeFile(t, filepath.Join(dir, "hack", "base.sh"), "#!/bin/sh\n", 0o600)
							ciGitRun(t, dir, "add", "-A")
							ciGitRun(t, dir, "commit", "-q", "-m", "base moved on")
							ciGitRun(t, dir, "merge", "-q", "--no-ff", "--no-edit", "pr")
						}
						if !shallow {
							return dir
						}
						clone := filepath.Join(t.TempDir(), "depth2")
						ciGitRun(t, t.TempDir(), "clone", "-q", "--depth=2", "file://"+dir, clone)
						return clone
					},
				})
			}
		}
	}

	// A pull request that changes one file. Each is on the head's own tree, so a skipped one writes own_tree=true
	// beside skip=true: the step that records the proof does not run, and a later push finds none.
	for _, f := range []struct{ path, wantSkip string }{
		{"test/README.md", "true"},
		{"charts/x/README.md", "true"},
		{"charts/drydock/README.md", "true"},
		// Helm reads the chart's folders, so a file in one counts whatever its name.
		{"charts/drydock/templates/README.md", "false"},
		{"charts/drydock/templates/security/README.md", "false"},
		{"charts/drydock/templatesx/README.md", "false"},
		{"charts/drydock/charts/README.md", "false"},
		{"charts/drydock/charts/x/templates/README.md", "false"},
		{"charts/drydock/personas/README.md", "false"},
		{"charts/drydockx/a/README.md", "true"},
		{"x/charts/drydock/templates/README.md", "true"},
		{"docs2/x.yaml", "false"},
		{"adocs/x.yaml", "false"},
		{"x/docs/y.yaml", "false"},
		{"README.md.sh", "false"},
		{"test/xREADME.md", "false"},
		{"charts/drydock/xREADME.md", "false"},
		{"charts/README.mdx", "false"},
		{"charts/README.md/run.sh", "false"},
		{"charts/drydock/AGENTS.md", "false"},
		{"charts/LICENSE", "false"},
		// Go unit tests, Markdown and the AWS modules, which no shard uses.
		{"hack/x_test.go", "true"},
		{"internal/orchestration/x_test.go", "true"},
		{"charts/x_test.go", "true"},
		{"cmd/mock-llm/x_test.go", "true"},
		{"images/images_test.go", "true"},
		{"latest/x_test.go", "true"},
		{"xtestdata/a_test.go", "true"},
		{"hack/notes.md", "true"},
		{".claude/skills/x/SKILL.md", "true"},
		{".agents/skills/x/SKILL.md", "true"},
		{"infra/aws/bedrock/main.tf", "true"},
		{"infra/aws/eks/eks.tfvars.example", "true"},
		// What a shard reads, builds or imports, and every testdata folder: the e2e tests read charts/testdata.
		{"test/e2e/x_test.go", "false"},
		{"test/gatewayreview/x_test.go", "false"},
		{"test/e2e/testdata/agents/notes.md", "false"},
		{"charts/testdata/overlay/x.yaml", "false"},
		{"charts/testdata/golden/mock.yaml", "false"},
		{"internal/e2eguard/testdata/mock_pair.json", "false"},
		{"internal/x/testdata/notes.md", "false"},
		{"internal/x/testdata/x_test.go", "false"},
		{"charts/drydock/notes.md", "false"},
		{"charts/drydock/templates/notes.md", "false"},
		{"charts/drydock/templates/x_test.go", "false"},
		{"charts/drydock/templates/x.yaml", "false"},
		{"images/build-agent/notes.md", "false"},
		{"images/build-agent/x_test.go", "false"},
		{"infra/kind/main.tf", "false"},
		{"infra/x.tf", "false"},
		{"internal/orchestration/x.go", "false"},
		{"hack/orchestration-kind.sh", "false"},
		{".github/workflows/ci.yml", "false"},
		{"go.mod", "false"},
		{"install/versions.env", "false"},
		// Paths that only look like a match.
		{"hack/x_test.go.sh", "false"},
		{"hack/x_test.gox", "false"},
		{"hack/x_testxgo", "false"},
		{"hack/x.md.sh", "false"},
		{"hack/xmd", "false"},
		{"infra/awsx/a.tf", "false"},
		{"infra/aws.tf", "false"},
		{"x/infra/aws/a.tf", "false"},
		{"xtestdata/a", "false"},
	} {
		tests = append(tests, struct {
			name      string
			eventName string
			setup     func(t *testing.T) string
			wantSkip  string
			noOwnTree bool
		}{
			name: "a change to " + f.path + " alone", eventName: "pull_request", wantSkip: f.wantSkip,
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					writeFile(t, filepath.Join(d, filepath.FromSlash(f.path)), "new\n", 0o600)
				}, false)
				return dir
			},
		})
	}

	// A pull request that writes, renames or deletes several files. A rename counts as both of its paths.
	for _, c := range []struct {
		name, wantSkip     string
		base, write, remov []string
		renames            [][2]string
	}{
		{
			name: "every kind no shard uses, together", wantSkip: "true",
			write: []string{"hack/x_test.go", "hack/notes.md", "infra/aws/bedrock/main.tf", "docs/new.md"},
		},
		{name: "a unit test beside kind's module", wantSkip: "false", write: []string{"hack/x_test.go", "infra/kind/main.tf"}},
		{name: "a unit test beside the code it tests", wantSkip: "false", write: []string{"internal/x/a_test.go", "internal/x/a.go"}},
		{name: "kind's module listed before a note", wantSkip: "false", write: []string{"infra/kind/main.tf", "zz/notes.md"}},
		{name: "an AWS module beside an e2e test", wantSkip: "false", write: []string{"infra/aws/a.tf", "test/e2e/x_test.go"}},
		{name: "a deleted unit test", wantSkip: "true", base: []string{"hack/x_test.go"}, remov: []string{"hack/x_test.go"}},
		{name: "a deleted e2e test", wantSkip: "false", base: []string{"test/e2e/x_test.go"}, remov: []string{"test/e2e/x_test.go"}},
		{
			name: "a unit test renamed", wantSkip: "true", base: []string{"hack/x_test.go"},
			renames: [][2]string{{"hack/x_test.go", "internal/x_test.go"}},
		},
		{
			name: "an e2e test renamed out of test", wantSkip: "false", base: []string{"test/e2e/x_test.go"},
			renames: [][2]string{{"test/e2e/x_test.go", "hack/x_test.go"}},
		},
		{name: "a script renamed to a unit test", wantSkip: "false", renames: [][2]string{{"hack/foo.sh", "hack/foo_test.go"}}},
	} {
		tests = append(tests, struct {
			name      string
			eventName string
			setup     func(t *testing.T) string
			wantSkip  string
			noOwnTree bool
		}{
			name: c.name, eventName: "pull_request", wantSkip: c.wantSkip,
			setup: func(t *testing.T) string {
				t.Helper()
				dir := initBaseCIRepo(t)
				for _, f := range c.base {
					writeFile(t, filepath.Join(dir, filepath.FromSlash(f)), "base\n", 0o600)
				}
				ciGitRun(t, dir, "add", "-A")
				ciGitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "base files")
				makePRMergeCommit(t, dir, func(t *testing.T, d string) {
					t.Helper()
					for _, f := range c.write {
						writeFile(t, filepath.Join(d, filepath.FromSlash(f)), "new\n", 0o600)
					}
					for _, f := range c.remov {
						ciGitRun(t, d, "rm", "-q", f)
					}
					for _, r := range c.renames {
						require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(d, filepath.FromSlash(r[1]))), 0o700))
						ciGitRun(t, d, "mv", r[0], r[1])
					}
				}, false)
				return dir
			},
		})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := tc.setup(t)
			outFile := filepath.Join(t.TempDir(), "github_output")
			tmp := t.TempDir()
			// The fake stands first on PATH, so no case reaches the real gh; it holds no records.
			gh := newCIRecordsGH(t, t.TempDir(), ciRecords{})
			newCITimeout(t, gh.dir, 0)
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-e", "-c", script) //nolint:gosec // repository workflow script
			cmd.Dir = repo
			cmd.Env = []string{
				"PATH=" + gh.dir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"EVENT_NAME=" + tc.eventName,
				"E2E_SHARD=main",
				"GITHUB_REPOSITORY=" + ciRepoName,
				"GITHUB_SHA=" + ciPRHead,
				"GITHUB_OUTPUT=" + outFile,
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_GLOBAL=/dev/null",
				"TMPDIR=" + tmp,
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			require.NoError(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout.String(), stderr.String())

			left, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, left, "changes script must clean up its temp diff file")

			if tc.eventName != "push" {
				assert.Empty(t, gh.calls(t), "only a push asks GitHub")
			}

			data, err := os.ReadFile(outFile) //nolint:gosec // test temp file
			require.NoError(t, err)
			want := "skip=" + tc.wantSkip + "\n"
			if tc.eventName == "pull_request" && !tc.noOwnTree {
				want = "own_tree=true\n" + want
			}
			assert.Equal(t, want, string(data))
			if tc.wantSkip == "true" {
				assert.Contains(t, stdout.String(), "no changed file is used by the cluster tests; skipping kind e2e")
			} else {
				assert.NotContains(t, stdout.String(), "skipping kind e2e")
			}
		})
	}
}

// ciSkipped runs the step "Check changed files" once for each path, as if that path alone had changed, with git
// replaced by a shell function, and returns the paths it would skip. The step also writes other outputs, so only
// its skip lines are read, and it must write exactly one: anything else is a fault, not "not skipped".
func ciSkipped(t *testing.T, script string, paths []string) []string {
	t.Helper()
	const driver = `
git() { case "$1" in rev-parse) [ "$4" != "HEAD^3" ] ;; diff) printf '%s\0' "$file_under_test"; return "${diff_status:-0}" ;; esac; }
for file_under_test in "$@"; do
  : >"$GITHUB_OUTPUT"
  (eval "$STEP") >/dev/null || exit 1
  skips=
  while IFS= read -r line; do
    [[ "$line" != skip=* ]] || skips+="$line;"
  done <"$GITHUB_OUTPUT"
  case "$skips" in
    'skip=true;') printf '%s\n' "$file_under_test" ;;
    'skip=false;') ;;
    *) echo "$file_under_test: want one skip line, true or false, got '$skips'" >&2; exit 1 ;;
  esac
done
`
	cmd := exec.CommandContext(t.Context(), "/bin/bash", append([]string{"-e", "-c", driver, "_"}, paths...)...) //nolint:gosec // repository workflow script
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "EVENT_NAME=pull_request", "STEP=" + script,
		"GITHUB_OUTPUT=" + filepath.Join(t.TempDir(), "github_output"), "TMPDIR=" + t.TempDir(),
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "stderr: %s", stderr.String())
	return strings.Fields(string(out))
}

// ciRepoLines runs a command at the repository's root and returns the lines it prints.
func ciRepoLines(t *testing.T, env []string, name string, args ...string) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(ciRepoOutput(t, env, name, args...)), "\n")
}

// ciRepoOutput runs a command at the repository's root and returns what it prints.
func ciRepoOutput(t *testing.T, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...) //nolint:gosec // fixed tools and arguments
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "%s %v: %s", name, args, stderr.String())
	return string(out)
}

// ciGoPackage is what `go list -json` says about a package.
type ciGoPackage struct {
	ImportPath, Dir                                                string
	Module                                                         *struct{ Main bool }
	GoFiles, EmbedFiles, TestGoFiles, XTestGoFiles, InvalidGoFiles []string
	Error                                                          *struct{ Err string }
}

// TestCIWorkflowSkipLeavesClusterInputs: no file that job e2e compiles, or reads by its directory, may be skipped.
func TestCIWorkflowSkipLeavesClusterInputs(t *testing.T) {
	t.Parallel()
	script := findChangesStep(t, loadCIWorkflow(t).Jobs["e2e"]).Run

	t.Run("the check itself can see a skipped file", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, []string{"docs/a.md", "hack/a_test.go"},
			ciSkipped(t, script, []string{"docs/a.md", "go.mod", "hack/a_test.go"}))
	})

	t.Run("a git diff that fails after it printed a name skips nothing", func(t *testing.T) {
		t.Parallel()
		paths := []string{"docs/a.md", "hack/a_test.go"}
		assert.Equal(t, paths, ciSkipped(t, "diff_status=0\n"+script, paths))
		assert.Empty(t, ciSkipped(t, "diff_status=1\n"+script, paths))
	})

	t.Run("the Go files of the test binaries and images", func(t *testing.T) {
		t.Parallel()
		root, err := filepath.EvalSymlinks(repoRoot(t))
		require.NoError(t, err)
		// The runner's platform, so that a file built only there is listed. Job hack has only the modules of
		// ./hack: GOPROXY=off keeps go list from downloading the others, and -e lets them be missing.
		env := []string{"GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0", "GOFLAGS=", "GOPROXY=off"}
		list := func(args ...string) []string {
			args = append([]string{
				"list", "-e", "-deps",
				"-json=ImportPath,Dir,Module,GoFiles,EmbedFiles,TestGoFiles,XTestGoFiles,InvalidGoFiles,Error",
			}, args...)
			var out []string
			for dec := json.NewDecoder(strings.NewReader(ciRepoOutput(t, env, "go", args...))); dec.More(); {
				var p ciGoPackage
				require.NoError(t, dec.Decode(&p))
				// -e hides every error. Only another module's package may fail, and only for lack of its module.
				if p.Error != nil {
					require.False(t, strings.HasPrefix(p.ImportPath, "github.com/HMetcalfeW/drydock") ||
						strings.HasPrefix(p.ImportPath, "."), "package %s: %s", p.ImportPath, p.Error.Err)
					require.Contains(t, p.Error.Err, "module lookup disabled by GOPROXY=off", "package %s", p.ImportPath)
					continue
				}
				// A test binary's generated main lies in the build cache.
				if p.Module == nil || !p.Module.Main || strings.HasSuffix(p.ImportPath, ".test") {
					continue
				}
				require.Empty(t, p.InvalidGoFiles, "package %s", p.ImportPath)
				for _, name := range slices.Concat(p.GoFiles, p.EmbedFiles, p.TestGoFiles, p.XTestGoFiles) {
					rel, err := filepath.Rel(root, filepath.Join(p.Dir, name))
					require.NoError(t, err)
					// -deps lists a dependency's unit tests too, which nothing compiles here.
					if !strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "test/") {
						out = append(out, filepath.ToSlash(rel))
					}
				}
			}
			return out
		}
		files := list("-test", "-tags", "e2e", "./test/e2e", "./test/gatewayreview")
		files = append(files, list("./cmd/mock-llm", "./cmd/orchestration-filter", "./cmd/snapshot-store")...)
		for _, dir := range []string{
			"test/e2e", "test/gatewayreview", "cmd/mock-llm", "cmd/orchestration-filter", "cmd/snapshot-store",
		} {
			require.True(t, slices.ContainsFunc(files, func(f string) bool { return path.Dir(f) == dir }),
				"go list found no file of %s", dir)
		}
		require.Contains(t, files, "test/e2e/suite_test.go", "the list must hold the e2e tests")
		require.Contains(t, files, "internal/mockllm/fault.go", "the list must hold their dependencies")
		assert.Empty(t, ciSkipped(t, script, files))
	})

	t.Run("the files of the directories the shards read", func(t *testing.T) {
		t.Parallel()
		// Where a shard reads by directory, so that Markdown there can be an input.
		readByDir := regexp.MustCompile(`^(test|charts/drydock|images/[^/]+)/|(^|/)testdata/`)
		var files []string
		for _, f := range ciRepoLines(t, nil, "git", "ls-files", "--",
			"test", "charts/drydock", "charts/testdata", "infra/kind", "install",
			"hack", "profiles", "examples", "images", "Makefile", "Dockerfile", ".dockerignore", "go.mod", "go.sum") {
			var used bool
			switch {
			case strings.HasPrefix(f, "charts/drydock/") && path.Dir(f) != "charts/drydock": // Helm reads these folders.
				used = true
			case filepath.Base(f) == "README.md": // Documentation anywhere else.
			case strings.HasSuffix(f, ".md"):
				used = readByDir.MatchString(f)
			default: // The unit tests of hack and images run in other jobs.
				used = !strings.HasSuffix(f, "_test.go") || strings.HasPrefix(f, "test/")
			}
			if used {
				files = append(files, f)
			}
		}
		require.Contains(t, files, "charts/testdata/overlay/orchestration.yaml")
		assert.Empty(t, ciSkipped(t, script, files))
	})

	t.Run("no symlink gives a file a second name", func(t *testing.T) {
		t.Parallel()
		for _, line := range ciRepoLines(t, nil, "git", "ls-files", "--stage") {
			assert.False(t, strings.HasPrefix(line, "120000 "),
				"a change to a link's target would be judged by the target's name: %s", line)
		}
	})
}

const (
	ciRepoName = "owner/repo"
	ciPRHead   = "ead26a8fca9dd5f1df175dc1b1d1de4439c132dc"
	ciOtherSHA = "47ca4a8282c2eb60afa32f8a0e08bd3cf047f9eb"
	ciPRNumber = 178
	ciRunID    = 53199575130
)

// ciRecords is what the fake gh answers to the four lookups of a push run, one text for each.
type ciRecords struct{ pulls, commit, runs, jobs string }

// newCIRecordsGH puts a gh stub in dir. It logs each call as fakeGH does and prints the record that the URL
// asks for. fail names a lookup that prints its record and still exits 1, so only the status gives it away.
func newCIRecordsGH(t *testing.T, dir string, records ciRecords, fail ...string) *fakeGH {
	t.Helper()
	data := t.TempDir()
	for name, content := range map[string]string{
		"pulls": records.pulls, "commit": records.commit, "runs": records.runs, "jobs": records.jobs,
	} {
		writeFile(t, filepath.Join(data, name), content, 0o600)
	}
	f := &fakeGH{dir: dir, log: filepath.Join(data, "calls")}
	script := `#!/bin/bash
for a in "$@"; do printf '%s\0' "$a" >> '` + f.log + `'; done
printf '\0' >> '` + f.log + `'
case "$2" in
  */git/commits/*) call=commit ;;
  */commits/*/pulls) call=pulls ;;
  */actions/workflows/ci.yml/runs\?*) call=runs ;;
  */actions/runs/*/jobs\?*) call=jobs ;;
  *) exit 97 ;;
esac
/bin/cat '` + data + `'/"$call"
[ "$call" != '` + strings.Join(fail, "") + `' ]
`
	writeFile(t, filepath.Join(dir, "gh"), script, 0o700)
	return f
}

// newCITimeout puts a timeout stub in dir, because not every Mac has one. It logs each call's limit to the file it
// returns and runs the command; call number expire then exits 124, as on expiry (0: none does).
func newCITimeout(t *testing.T, dir string, expire int) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "limits")
	script := `#!/bin/bash
echo "$1" >> '` + log + `'
shift
"$@"
status=$?
[ "$(/usr/bin/wc -l < '` + log + `')" -ne ` + strconv.Itoa(expire) + ` ] || exit 124
exit "$status"
`
	writeFile(t, filepath.Join(dir, "timeout"), script, 0o700)
	return log
}

// ciProof holds records that prove a push repeats a passed pull request; each test case breaks one of them.
type ciProof struct {
	pull, run, job, marker map[string]any
	pulls, runs, jobs      []any
	tree                   string
}

func newCIProof(mergeSHA, tree, jobName, markerName string) *ciProof {
	p := &ciProof{
		pull: map[string]any{
			"number": ciPRNumber, "merge_commit_sha": mergeSHA, "merged_at": "2027-01-01T00:00:00Z",
			"base": map[string]any{"ref": "main"}, "head": map[string]any{"sha": ciPRHead},
		},
		run:    map[string]any{"id": ciRunID, "head_sha": ciPRHead, "status": "completed", "conclusion": "success"},
		marker: map[string]any{"name": markerName, "conclusion": "success"},
		tree:   tree,
	}
	p.job = map[string]any{
		"name": jobName, "conclusion": "success",
		"steps": []any{map[string]any{"name": "E2E", "conclusion": "success"}, p.marker},
	}
	p.pulls, p.runs, p.jobs = []any{p.pull}, []any{p.run}, []any{p.job}
	return p
}

func (p *ciProof) records(t *testing.T) ciRecords {
	t.Helper()
	text := func(v any) string {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return string(data)
	}
	return ciRecords{
		pulls:  text(p.pulls),
		commit: text(map[string]any{"tree": map[string]any{"sha": p.tree}}),
		runs:   text(map[string]any{"workflow_runs": p.runs}),
		jobs:   text(map[string]any{"jobs": p.jobs}),
	}
}

// ciCopy is a shallow copy of record with one field replaced.
func ciCopy(record map[string]any, key string, value any) map[string]any {
	out := maps.Clone(record)
	out[key] = value
	return out
}

func ciGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // fixed tool, temp repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.Output()
	require.NoError(t, err, "git %v", args)
	return strings.TrimSpace(string(out))
}

// ciMarkerStep is the step that stands directly after E2E in job e2e.
func ciMarkerStep(t *testing.T, job ciJob) ciStep {
	t.Helper()
	for i, s := range job.Steps {
		if s.Name == "E2E" && i+1 < len(job.Steps) {
			return job.Steps[i+1]
		}
	}
	require.FailNow(t, "missing step", "job e2e has no step after E2E")
	return ciStep{}
}

// ciToolDir is a PATH that holds git and jq and nothing else, so that no real gh is in reach.
func ciToolDir(t *testing.T) string {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	for name, path := range map[string]string{"git": git, "jq": findJQ(t)} {
		writeFile(t, filepath.Join(dir, name), "#!/bin/bash\nexec '"+path+"' \"$@\"\n", 0o700)
	}
	return dir
}

// TestCIWorkflowPushRepeat runs the real step on a push: it skips only when every record proves that this
// shard's E2E step passed on the pushed tree, and any doubt runs the shard without failing the step.
func TestCIWorkflowPushRepeat(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	e2e := wf.Jobs["e2e"]
	script := findChangesStep(t, e2e).Run

	// The names that GitHub records come from the workflow, so renaming the job or the step fails here.
	jobName := func(shard string) string { return strings.ReplaceAll(e2e.Name, "${{ matrix.shard }}", shard) }
	markerName := ciMarkerStep(t, e2e).Name

	type pushRun struct {
		shard  string
		fail   string // a lookup whose gh call exits 1
		expire int    // the gh call, counted from 1, whose time limit expires
		noGH   bool
		edit   func(p *ciProof)
		raw    func(r *ciRecords) // replaces a record's text
	}
	type pushResult struct {
		output, stdout, sha string
		calls               [][]string
		limits              []string
	}
	tools := ciToolDir(t) // one pair for all cases: macOS checks every new executable
	// run executes the step in a fresh repository.
	run := func(t *testing.T, tc pushRun) pushResult {
		t.Helper()
		if tc.shard == "" {
			tc.shard = "main"
		}
		repo := initBaseCIRepo(t)
		sha := ciGitOutput(t, repo, "rev-parse", "HEAD")
		proof := newCIProof(sha, ciGitOutput(t, repo, "rev-parse", "HEAD^{tree}"), jobName(tc.shard), markerName)
		if tc.edit != nil {
			tc.edit(proof)
		}
		records := proof.records(t)
		if tc.raw != nil {
			tc.raw(&records)
		}
		path := t.TempDir()
		gh := &fakeGH{log: filepath.Join(t.TempDir(), "none")}
		if !tc.noGH {
			gh = newCIRecordsGH(t, path, records, tc.fail)
		}
		limits := newCITimeout(t, path, tc.expire)
		outFile := filepath.Join(t.TempDir(), "github_output")
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-e", "-c", script) //nolint:gosec // repository workflow script
		cmd.Dir = repo
		cmd.Env = []string{
			"PATH=" + path + string(os.PathListSeparator) + tools,
			"EVENT_NAME=push",
			"E2E_SHARD=" + tc.shard,
			"GITHUB_REPOSITORY=" + ciRepoName,
			"GITHUB_SHA=" + sha,
			"GITHUB_OUTPUT=" + outFile,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"TMPDIR=" + t.TempDir(),
		}
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		require.NoError(t, cmd.Run(), "the step must not fail\nstdout: %s\nstderr: %s", out.String(), errOut.String())
		data, err := os.ReadFile(outFile) //nolint:gosec // test temp file
		require.NoError(t, err)
		logged, err := os.ReadFile(limits) //nolint:gosec // test temp file
		require.NoError(t, err)
		return pushResult{
			output: string(data), stdout: out.String(), sha: sha,
			calls: gh.calls(t), limits: strings.Fields(string(logged)),
		}
	}
	logLine := fmt.Sprintf("pull request %d passed E2E on this tree in run %d; skipping kind e2e\n", ciPRNumber, ciRunID)

	t.Run("every record holds, so each shard skips after four reads of at most 30s", func(t *testing.T) {
		t.Parallel()
		for _, shard := range ciShards(t, wf) {
			res := run(t, pushRun{shard: shard})
			assert.Equal(t, "skip=true\n", res.output, shard)
			assert.Equal(t, logLine, res.stdout, shard)
			assert.Equal(t, []string{"30", "30", "30", "30"}, res.limits, shard)
			repo := "repos/" + ciRepoName
			assert.Equal(t, [][]string{
				{"api", repo + "/commits/" + res.sha + "/pulls"},
				{"api", repo + "/git/commits/" + ciPRHead},
				{"api", repo + "/actions/workflows/ci.yml/runs?event=pull_request&head_sha=" + ciPRHead},
				{"api", fmt.Sprintf("%s/actions/runs/%d/jobs?per_page=100", repo, ciRunID)},
			}, res.calls, shard)
		}
	})

	for name, edit := range map[string]func(p *ciProof){
		"other pull requests, runs and jobs beside the proof change nothing": func(p *ciProof) {
			p.pulls = []any{ciCopy(p.pull, "merge_commit_sha", ciOtherSHA), p.pull}
			p.runs = []any{ciCopy(p.run, "conclusion", "failure"), p.run}
			p.jobs = []any{ciCopy(p.job, "name", jobName("sweep")), p.job}
		},
		"of two successful runs of the head, the first listed counts": func(p *ciProof) {
			p.runs = []any{p.run, ciCopy(p.run, "id", ciRunID-1)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res := run(t, pushRun{edit: edit})
			assert.Equal(t, "skip=true\n", res.output)
			assert.Equal(t, logLine, res.stdout)
		})
	}

	// Each group breaks one of the four checks, and the log names that check.
	pulls := map[string]pushRun{
		"no pull request":  {edit: func(p *ciProof) { p.pulls = []any{} }},
		"two that match":   {edit: func(p *ciProof) { p.pulls = []any{p.pull, ciCopy(p.pull, "number", 179)} }},
		"another merge":    {edit: func(p *ciProof) { p.pull["merge_commit_sha"] = ciOtherSHA }},
		"not merged":       {edit: func(p *ciProof) { p.pull["merged_at"] = nil }},
		"another base":     {edit: func(p *ciProof) { p.pull["base"] = map[string]any{"ref": "release"} }},
		"a number as text": {edit: func(p *ciProof) { p.pull["number"] = "178; true" }},
		"gh missing":       {noGH: true},
	}
	for label, head := range map[string]any{
		"short": ciPRHead[:39], "long": ciPRHead + "0", "upper case": strings.ToUpper(ciPRHead),
		"a path": "../" + ciPRHead[3:], "a second line": ciPRHead + "\nx", "null": nil,
	} {
		pulls["head SHA "+label] = pushRun{edit: func(p *ciProof) { p.pull["head"] = map[string]any{"sha": head} }}
	}
	commit := map[string]pushRun{
		"tree differs": {edit: func(p *ciProof) { p.tree = ciOtherSHA }},
	}
	runs := map[string]pushRun{
		"no run":        {edit: func(p *ciProof) { p.runs = []any{} }},
		"run failed":    {edit: func(p *ciProof) { p.run["conclusion"] = "failure" }},
		"run cancelled": {edit: func(p *ciProof) { p.run["conclusion"] = "cancelled" }},
		"run in progress": {edit: func(p *ciProof) {
			p.run["status"], p.run["conclusion"] = "in_progress", nil
		}},
		"run not completed, though a success": {edit: func(p *ciProof) { p.run["status"] = "in_progress" }},
		"run of another head":                 {edit: func(p *ciProof) { p.run["head_sha"] = ciOtherSHA }},
		"run id with a path":                  {edit: func(p *ciProof) { p.run["id"] = "1/../2" }},
		"no run id":                           {edit: func(p *ciProof) { p.run["id"] = nil }},
	}
	// E2E itself is green in every one of these records, so only the step after it can tell.
	jobs := map[string]pushRun{
		"marker skipped, as on another tree or a pull request that changes no file the shards use": {
			edit: func(p *ciProof) { p.marker["conclusion"] = "skipped" },
		},
		"marker failed":                  {edit: func(p *ciProof) { p.marker["conclusion"] = "failure" }},
		"marker cancelled":               {edit: func(p *ciProof) { p.marker["conclusion"] = "cancelled" }},
		"marker absent, as in older run": {edit: func(p *ciProof) { p.marker["name"] = "Down" }},
		"marker twice": {edit: func(p *ciProof) {
			p.job["steps"] = []any{p.marker, p.marker}
		}},
		"job without steps": {edit: func(p *ciProof) { delete(p.job, "steps") }},
		"job missing":       {edit: func(p *ciProof) { p.jobs = []any{} }},
		"job twice":         {edit: func(p *ciProof) { p.jobs = []any{p.job, p.job} }},
		"only another shard's marker passed": {edit: func(p *ciProof) {
			other := ciCopy(p.job, "name", jobName("sweep"))
			p.jobs = []any{other, ciCopy(p.job, "steps", []any{ciCopy(p.marker, "conclusion", "skipped")})}
		}},
	}

	for i, group := range []struct {
		call, why string
		cases     map[string]pushRun
		record    func(r *ciRecords) *string
	}{
		{
			"pulls", "no single merged pull request found for this commit",
			pulls, func(r *ciRecords) *string { return &r.pulls },
		},
		{
			"commit", "the pull request's head was not shown to have this tree",
			commit, func(r *ciRecords) *string { return &r.commit },
		},
		{
			"runs", "no successful pull request run found for that head",
			runs, func(r *ciRecords) *string { return &r.runs },
		},
		{
			"jobs", "that run does not show this shard passing E2E on the head's own tree",
			jobs, func(r *ciRecords) *string { return &r.jobs },
		},
	} {
		group.cases["gh fails at "+group.call] = pushRun{fail: group.call}
		group.cases["the time limit expires at "+group.call] = pushRun{expire: i + 1}
		for label, text := range map[string]string{
			"empty": "", "not JSON": "<html>502</html>", "an error object": `{"message":"Not Found"}`,
		} {
			group.cases[group.call+" answer "+label] = pushRun{raw: func(r *ciRecords) { *group.record(r) = text }}
		}
		for name, tc := range group.cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				res := run(t, tc)
				assert.Equal(t, "skip=false\n", res.output)
				assert.Equal(t, "running kind e2e: "+group.why+"\n", res.stdout)
			})
		}
	}
}

// TestCIWorkflowPushRepeatStep pins what the push lookup may reach, the step that records the proof, and the
// names the lookup looks for.
func TestCIWorkflowPushRepeatStep(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	e2e := wf.Jobs["e2e"]
	step := findChangesStep(t, e2e)

	t.Run("the job holds three reads and nothing else", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"contents": "read", "actions": "read", "pull-requests": "read"}, e2e.Permissions)
	})

	t.Run("the token is in the lookup's environment alone", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{ //nolint:gosec // a workflow expression, not a credential
			"EVENT_NAME": "${{ github.event_name }}",
			"E2E_SHARD":  "${{ matrix.shard }}",
			"GH_TOKEN":   "${{ github.token }}",
		}, step.Env)
		var raw map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &raw))
		assert.NotContains(t, raw, "env", "a workflow env would reach every step")
		jobs, ok := raw["jobs"].(map[string]any)
		require.True(t, ok)
		job, err := yaml.Marshal(jobs["e2e"])
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(job), "github.token"))
		assert.Equal(t, 1, strings.Count(string(job), "GH_TOKEN"))
		assert.NotContains(t, string(job), "secrets.")
	})

	t.Run("no expression is pasted into the script", func(t *testing.T) {
		t.Parallel()
		assert.NotContains(t, step.Run, "${{")
	})

	t.Run("the step right after E2E runs only where E2E passed on the head's own tree", func(t *testing.T) {
		t.Parallel()
		marker := ciMarkerStep(t, e2e)
		assert.Equal(t, "E2E passed on the head's own tree", marker.Name)
		// No status function, so GitHub adds success(): a failed E2E skips the step.
		assert.Equal(t, "steps.changes.outputs.skip != 'true' && steps.changes.outputs.own_tree == 'true'", marker.If)
		assert.Equal(t, "steps.changes.outputs.skip != 'true'", findStepByName(t, e2e, "E2E").If)
		assert.Equal(t, `echo "E2E passed on the head's own tree"`, strings.TrimSpace(marker.Run))
		assert.Empty(t, marker.Uses)
		assert.Empty(t, marker.Env)
		assert.Nil(t, marker.ContinueOnError)
	})

	t.Run("the script looks for the job and step names that the workflow has", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "kind e2e (${{ matrix.shard }})", e2e.Name)
		assert.Contains(t, step.Run, `--arg job "kind e2e ($E2E_SHARD)"`)
		assert.Contains(t, step.Run, `--arg step "`+ciMarkerStep(t, e2e).Name+`"`)
	})
}

const (
	nightlyTitle   = "Nightly CI failed on main"
	nightlyRunURL  = "https://github.test/owner/repo/actions/runs/42"
	nightlyHeadSHA = "0123456789abcdef0123456789abcdef01234567"
)

// loadCITriggers returns the `on:` map. The YAML 1.1 reader turns the bare key `on` into the boolean true,
// which JSON spells "true", so both spellings are accepted.
func loadCITriggers(t *testing.T) map[string]any {
	t.Helper()
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &raw))
	for _, key := range []string{"on", "true"} {
		if on, ok := raw[key].(map[string]any); ok {
			return on
		}
	}
	require.FailNow(t, "ci.yml has no on: map")
	return nil
}

func TestCIWorkflowNightlyTriggers(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	on := loadCITriggers(t)

	t.Run("event triggers", func(t *testing.T) {
		t.Parallel()
		for _, event := range []string{"push", "pull_request", "schedule", "workflow_dispatch"} {
			assert.Contains(t, on, event, "ci must trigger on %s", event)
		}
		// With a filter here, a pull request it leaves out never gets the required checks and can't merge.
		assert.Empty(t, on["pull_request"], "ci must run for every pull request, with no filter")
		assert.Equal(t, map[string]any{"branches": []any{"main"}}, on["push"], "ci must run for every push to main")
	})

	t.Run("cron is a nightly off the hour", func(t *testing.T) {
		t.Parallel()
		entries, ok := on["schedule"].([]any)
		require.True(t, ok, "schedule must be a list")
		require.Len(t, entries, 1)
		entry, ok := entries[0].(map[string]any)
		require.True(t, ok)
		cron, _ := entry["cron"].(string)
		fields := strings.Fields(cron)
		require.Len(t, fields, 5, "cron %q", cron)
		assert.Regexp(t, `^[1-9][0-9]?$`, fields[0], "minute must be a single number off the hour")
		assert.Regexp(t, `^[0-9]{1,2}$`, fields[1], "hour must be a single number")
		for _, f := range fields[2:] {
			assert.Equal(t, "*", f, "the nightly runs every day")
		}
	})

	t.Run("concurrency isolates the nightly", func(t *testing.T) {
		t.Parallel()
		group := wf.Concurrency.Group
		assert.Contains(t, group, "github.event_name == 'schedule' && 'nightly'")
		assert.Contains(t, group, "github.event_name == 'workflow_dispatch' && format('manual-{0}', github.ref)")
		assert.True(t, strings.HasSuffix(group, " || github.ref }}"), "push and pull_request stay grouped by ref: %s", group)
		assert.True(t, wf.Concurrency.CancelInProgress)
	})

	t.Run("workflow default stays read-only", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"contents": "read"}, wf.Permissions)
		for scope, level := range wf.Permissions {
			assert.NotEqual(t, "write", level, "no write scope at workflow level: %s", scope)
		}
	})
}

func TestCIWorkflowNightlyReportJob(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	report, ok := wf.Jobs["nightly-report"]
	require.True(t, ok, "nightly-report job must exist")

	t.Run("runs after the three jobs and the image scan on a schedule, whatever they did", func(t *testing.T) {
		t.Parallel()
		assert.ElementsMatch(t, []any{"static", "unit", "hack", "image-scan"}, report.Needs)
		assert.Contains(t, report.If, "always()")
		assert.Contains(t, report.If, "github.event_name == 'schedule'")
		assert.Positive(t, report.TimeoutMins)
	})

	t.Run("least privilege", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"issues": "write", "actions": "read"}, report.Permissions)
	})

	t.Run("no checkout and no third-party action", func(t *testing.T) {
		t.Parallel()
		require.Len(t, report.Steps, 1)
		for _, s := range report.Steps {
			assert.Empty(t, s.Uses, "step %q must not use an action", s.Name)
			assert.NotEmpty(t, s.Run)
		}
		assert.NotContains(t, report.Steps[0].Run, "checkout")
	})

	t.Run("context comes through env, never into the script body", func(t *testing.T) {
		t.Parallel()
		step := report.Steps[0]
		assert.Equal(t, "${{ github.token }}", step.Env["GH_TOKEN"])
		for name, job := range map[string]string{
			"STATIC_RESULT": "static", "UNIT_RESULT": "unit", "HACK_RESULT": "hack", "IMAGE_SCAN_RESULT": "image-scan",
		} {
			assert.Equal(t, "${{ needs."+job+".result }}", step.Env[name], name)
		}
		for _, name := range []string{"GH_REPO", "RUN_ID", "RUN_URL", "HEAD_SHA"} {
			assert.NotEmpty(t, step.Env[name], name)
		}
		assert.NotContains(t, step.Run, "${{", "expressions in a run body invite injection")
		for name, value := range step.Env {
			assert.NotContains(t, value, "secrets.", name)
		}
	})

	t.Run("no other job has write permissions, and only the two gates drop every permission", func(t *testing.T) {
		t.Parallel()
		for id, job := range wf.Jobs {
			switch id {
			case "nightly-report":
			case "e2e": // its three reads are pinned by TestCIWorkflowPushRepeatStep
				for scope, level := range job.Permissions {
					assert.Equal(t, "read", level, "job %s scope %s", id, scope)
				}
			case "check", "e2e-result":
				require.NotNil(t, job.Permissions, "without the key job %s inherits contents: read", id)
				assert.Empty(t, job.Permissions, "job %s", id)
			default:
				assert.Nil(t, job.Permissions, "job %s inherits the read-only default", id)
			}
		}
	})
}

// findJQ returns the jq the fake gh applies the script's --jq filters with: the pinned .bin/jq, else jq
// on PATH; with neither it skips, or fails in CI.
func findJQ(t *testing.T) string {
	t.Helper()
	pinned := filepath.Join(repoRoot(t), ".bin", "jq")
	if _, err := os.Stat(pinned); err == nil {
		return pinned
	}
	if p, err := exec.LookPath("jq"); err == nil {
		return p
	}
	// CI runs make tools first, so a missing jq there is a broken setup, not a reason to skip the
	// tests that run the report script's filters.
	if os.Getenv("CI") != "" {
		t.Fatal("jq is neither in .bin nor on PATH: run make tools")
	}
	t.Skip("jq is neither in .bin nor on PATH (run make tools): the report script's jq filters cannot run")
	return ""
}

// fakeGH puts a gh stub first on PATH. It appends each call's argv to a log, every argument followed by a
// NUL and every call by one more. `issue list` and `api` print the canned JSON after applying the call's own
// --jq filter with a real jq, so the filters in the workflow run. fail names a call ("issue comment",
// "api") that exits 1.
type fakeGH struct {
	dir      string
	log      string
	jq       string
	listJSON string
	apiJSON  string
	fail     string
}

const (
	noIssuesJSON = `[]`
	noJobsJSON   = `{"jobs":[]}`
)

func newFakeGH(t *testing.T, listJSON, apiJSON, fail string) *fakeGH {
	t.Helper()
	jq := findJQ(t)
	dir := t.TempDir()
	f := &fakeGH{dir: dir, log: filepath.Join(t.TempDir(), "calls"), jq: jq, listJSON: listJSON, apiJSON: apiJSON, fail: fail}
	script := `#!/bin/bash
for a in "$@"; do printf '%s\0' "$a" >> "$FAKE_GH_LOG"; done
printf '\0' >> "$FAKE_GH_LOG"
case "$FAKE_GH_FAIL" in
  "$1 $2" | "$1") exit 1 ;;
esac
filter=""
prev=""
for a in "$@"; do
  if [ "$prev" = --jq ]; then filter="$a"; fi
  prev="$a"
done
case "$1 $2" in
  "issue list") printf '%s' "$FAKE_GH_LIST_JSON" | "$FAKE_GH_JQ" -r "$filter" ;;
esac
if [ "$1" = api ]; then printf '%s' "$FAKE_GH_API_JSON" | "$FAKE_GH_JQ" -r "$filter"; fi
exit 0
`
	writeFile(t, filepath.Join(dir, "gh"), script, 0o700)
	return f
}

func (f *fakeGH) calls(t *testing.T) [][]string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out [][]string
	for _, raw := range strings.Split(strings.TrimSuffix(string(data), "\x00\x00"), "\x00\x00") {
		if raw == "" {
			continue
		}
		out = append(out, strings.Split(raw, "\x00"))
	}
	return out
}

func (f *fakeGH) withSub(t *testing.T, sub string) [][]string {
	t.Helper()
	var out [][]string
	for _, c := range f.calls(t) {
		if len(c) >= 2 && c[0]+" "+c[1] == sub {
			out = append(out, c)
		}
	}
	return out
}

func argAfter(call []string, flag string) string {
	for i, a := range call {
		if a == flag && i+1 < len(call) {
			return call[i+1]
		}
	}
	return ""
}

type nightlyRun struct {
	code   int
	stdout string
	stderr string
}

// runNightlyScript runs script as `bash -c`, without -e, so only the script's own `set -euo pipefail`
// can stop it on a failing command. checkResult is job static's result, beside three successes; env overrides.
func runNightlyScript(t *testing.T, f *fakeGH, script, checkResult string, env ...string) nightlyRun {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", script) //nolint:gosec // repository workflow script
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"PATH=" + f.dir + ":" + os.Getenv("PATH"),
		"GH_TOKEN=placeholder",
		"GH_REPO=owner/repo",
		"RUN_ID=42",
		"RUN_URL=" + nightlyRunURL,
		"HEAD_SHA=" + nightlyHeadSHA,
		"STATIC_RESULT=" + checkResult,
		"UNIT_RESULT=success",
		"HACK_RESULT=success",
		"IMAGE_SCAN_RESULT=success",
		"FAKE_GH_LOG=" + f.log,
		"FAKE_GH_JQ=" + f.jq,
		"FAKE_GH_LIST_JSON=" + f.listJSON,
		"FAKE_GH_API_JSON=" + f.apiJSON,
		"FAKE_GH_FAIL=" + f.fail,
	}
	cmd.Env = append(cmd.Env, env...) // a later duplicate wins
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	res := nightlyRun{stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.code = exitErr.ExitCode()
	default:
		require.NoError(t, err)
	}
	return res
}

func runNightlyReport(t *testing.T, f *fakeGH, checkResult string) nightlyRun {
	t.Helper()
	step := loadCIWorkflow(t).Jobs["nightly-report"].Steps[0]
	require.NotEmpty(t, step.Run)
	return runNightlyScript(t, f, step.Run, checkResult)
}

const (
	issuesExactJSON = `[
  {"number": 3, "title": "Unrelated problem", "author": {"is_bot": false, "login": "octocat"}},
  {"number": 5, "title": "Nightly CI failed on main (old)", "author": {"is_bot": true, "login": "app/github-actions"}},
  {"number": 17, "title": "Nightly CI failed on main", "author": {"is_bot": true, "login": "app/github-actions"}}
]`
	issuesNearMissJSON = `[
  {"number": 5, "title": "Nightly CI failed on main (old)", "author": {"is_bot": true, "login": "app/github-actions"}},
  {"number": 6, "title": "nightly ci failed on main", "author": {"is_bot": true, "login": "app/github-actions"}},
  {"number": 3, "title": "Unrelated problem", "author": {"is_bot": false, "login": "octocat"}}
]`
	issuesHumanJSON = `[
  {"number": 9, "title": "Nightly CI failed on main", "author": {"is_bot": false, "login": "octocat"}}
]`
	issuesHumanFirstJSON = `[
  {"number": 9, "title": "Nightly CI failed on main", "author": {"is_bot": false, "login": "octocat"}},
  {"number": 17, "title": "Nightly CI failed on main", "author": {"is_bot": true, "login": "app/github-actions"}}
]`
	issuesBotSpoofJSON = `[
  {"number": 9, "title": "Nightly CI failed on main", "author": {"is_bot": false, "login": "app/github-actions"}},
  {"number": 10, "title": "Nightly CI failed on main", "author": {"is_bot": true, "login": "someone-else[bot]"}},
  {"number": 11, "title": "Nightly CI failed on main", "author": {"is_bot": true, "login": "xgithub-actions"}}
]`
	jobsMixedJSON = `{"jobs": [
  {"name": "check", "conclusion": "failure", "steps": [
    {"name": "Set up Go", "conclusion": "success"},
    {"name": "Lint", "conclusion": "failure"},
    {"name": "Test", "conclusion": "skipped"}]},
  {"name": "e2e", "conclusion": "failure", "steps": []},
  {"name": "image", "conclusion": "success", "steps": [{"name": "Build", "conclusion": "success"}]},
  {"name": "slow", "conclusion": "timed_out", "steps": [
    {"name": "Drift", "conclusion": "cancelled"}]},
  {"name": "stopped", "conclusion": "cancelled", "steps": [
    {"name": "Image", "conclusion": "timed_out"}]},
  {"name": "skipped-job", "conclusion": "skipped", "steps": []},
  {"name": "lint, unit tests, build, image, drift", "conclusion": "failure", "steps": [
    {"name": "Require every job to pass", "conclusion": "failure"}]},
  {"name": "nightly-report", "conclusion": null, "steps": [
    {"name": "Open, update or close the nightly issue", "conclusion": null}]}
]}`
)

func TestCIWorkflowNightlyReportScript(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		result      string
		listJSON    string
		apiJSON     string
		fail        string
		wantFail    bool
		wantCreate  int
		wantComment int
		wantClose   int
		check       func(t *testing.T, f *fakeGH, res nightlyRun)
	}{
		{
			name: "failure with no open issue creates exactly one", result: "failure",
			apiJSON:    `{"jobs":[{"name":"check","conclusion":"failure","steps":[{"name":"Lint","conclusion":"failure"}]}]}`,
			wantCreate: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				c := f.withSub(t, "issue create")[0]
				assert.Equal(t, nightlyTitle, argAfter(c, "--title"))
				body := argAfter(c, "--body")
				assert.Contains(t, body, nightlyRunURL)
				assert.Contains(t, body, "0123456")
				assert.NotContains(t, body, nightlyHeadSHA, "short SHA only")
				assert.Contains(t, body, "- check / Lint")
				assert.Contains(t, body, "full log is in the run")
			},
		},
		{
			name: "both failed scans are named", result: "failure",
			apiJSON: `{"jobs":[{"name":"scan the images","conclusion":"failure","steps":[` +
				`{"name":"Scan the published images","conclusion":"failure"},{"name":"Scan the platform images","conclusion":"failure"}]}]}`,
			wantCreate: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				body := argAfter(f.withSub(t, "issue create")[0], "--body")
				assert.Contains(t, body, "- scan the images / "+publishedScanName)
				assert.Contains(t, body, "- scan the images / "+platformScanStepName)
			},
		},
		{
			name: "failure comments on the exact-title issue only", result: "failure", listJSON: issuesExactJSON,
			apiJSON:     `{"jobs":[{"name":"check","conclusion":"failure","steps":[{"name":"Test","conclusion":"failure"}]}]}`,
			wantComment: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				c := f.withSub(t, "issue comment")[0]
				assert.Equal(t, "17", c[2], "near-miss titles 5 and 6 must not be picked")
				assert.Contains(t, argAfter(c, "--body"), nightlyRunURL)
				assert.Contains(t, argAfter(c, "--body"), "- check / Test")
			},
		},
		{
			name: "failure with only near-miss titles creates", result: "failure", listJSON: issuesNearMissJSON,
			wantCreate: 1,
		},
		{
			name: "failed, timed out and cancelled jobs report their steps", result: "failure", apiJSON: jobsMixedJSON,
			wantCreate: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				body := argAfter(f.withSub(t, "issue create")[0], "--body")
				want := "Failing job / step:\n- check / Lint\n- e2e\n- slow / Drift\n- stopped / Image\n\n"
				assert.Contains(t, body, want)
				for _, absent := range []string{"image", "skipped-job", "nightly-report", "Set up Go", "unknown", "Require every job"} {
					assert.NotContains(t, body, absent)
				}
			},
		},
		{
			name: "failure where the jobs payload has no failed job still reports", result: "failure",
			apiJSON: `{"jobs":[{"name":"nightly-report","conclusion":null,"steps":[]}]}`, wantCreate: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				body := argAfter(f.withSub(t, "issue create")[0], "--body")
				assert.Contains(t, body, "- unknown")
				assert.Contains(t, body, nightlyRunURL)
			},
		},
		{
			name: "failure where the api call fails still reports", result: "failure", fail: "api", wantCreate: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				assert.Contains(t, argAfter(f.withSub(t, "issue create")[0], "--body"), "- unknown")
			},
		},
		{
			name: "success with an open issue comments then closes", result: "success", listJSON: issuesExactJSON,
			wantComment: 1, wantClose: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				var order []string
				for _, c := range f.calls(t) {
					if len(c) >= 3 && c[0] == "issue" && (c[1] == "comment" || c[1] == "close") {
						order = append(order, c[1]+" "+c[2])
					}
				}
				assert.Equal(t, []string{"comment 17", "close 17"}, order)
				assert.Contains(t, argAfter(f.withSub(t, "issue comment")[0], "--body"), nightlyRunURL)
			},
		},
		{
			name: "human-authored exact-title issue is ignored on failure", result: "failure", listJSON: issuesHumanJSON,
			wantCreate: 1,
		},
		{name: "human-authored exact-title issue is ignored on success", result: "success", listJSON: issuesHumanJSON},
		{
			name: "bot-spelled login with is_bot false is ignored", result: "failure", listJSON: issuesBotSpoofJSON,
			wantCreate: 1,
		},
		{name: "bot-spelled login with is_bot false is ignored on success", result: "success", listJSON: issuesBotSpoofJSON},
		{
			name: "bot issue wins over a human issue with the same title", result: "failure", listJSON: issuesHumanFirstJSON,
			wantComment: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				assert.Equal(t, "17", f.withSub(t, "issue comment")[0][2])
			},
		},
		{
			name: "bot issue wins over a human issue on success", result: "success", listJSON: issuesHumanFirstJSON,
			wantComment: 1, wantClose: 1,
			check: func(t *testing.T, f *fakeGH, _ nightlyRun) {
				t.Helper()
				assert.Equal(t, "17", f.withSub(t, "issue close")[0][2])
			},
		},
		{name: "success with no open issue does nothing", result: "success"},
		{name: "success with only near-miss titles does nothing", result: "success", listJSON: issuesNearMissJSON},
		{name: "cancelled touches nothing", result: "cancelled", listJSON: issuesExactJSON},
		{name: "skipped touches nothing", result: "skipped", listJSON: issuesExactJSON},
		{name: "failing issue create fails the step", result: "failure", fail: "issue create", wantFail: true, wantCreate: 1},
		{
			name: "failing issue comment fails the step", result: "failure", listJSON: issuesExactJSON,
			fail: "issue comment", wantFail: true, wantComment: 1,
		},
		{
			name: "failing comment on success stops before close", result: "success", listJSON: issuesExactJSON,
			fail: "issue comment", wantFail: true, wantComment: 1,
		},
		{
			name: "failing issue close fails the step", result: "success", listJSON: issuesExactJSON,
			fail: "issue close", wantFail: true, wantComment: 1, wantClose: 1,
		},
		{name: "failing issue list fails the step", result: "failure", fail: "issue list", wantFail: true},
		{name: "failing issue list fails a success report", result: "success", fail: "issue list", wantFail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			list, api := tc.listJSON, tc.apiJSON
			if list == "" {
				list = noIssuesJSON
			}
			if api == "" {
				api = noJobsJSON
			}
			f := newFakeGH(t, list, api, tc.fail)
			res := runNightlyReport(t, f, tc.result)
			if tc.wantFail {
				assert.NotZero(t, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			} else {
				require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			}
			assert.Len(t, f.withSub(t, "issue create"), tc.wantCreate)
			assert.Len(t, f.withSub(t, "issue comment"), tc.wantComment)
			assert.Len(t, f.withSub(t, "issue close"), tc.wantClose)
			if tc.result == "cancelled" || tc.result == "skipped" {
				assert.Empty(t, f.calls(t), "a %s check must not call gh", tc.result)
				assert.Contains(t, res.stdout, tc.result)
			}
			if tc.check != nil {
				tc.check(t, f, res)
			}
		})
	}
}

// TestCIWorkflowNightlyReportResultOfFourJobs: a failed job reports, a cancelled one beside it included, four
// successes close, and anything else, a cancelled job with no failure included, touches nothing.
func TestCIWorkflowNightlyReportResultOfFourJobs(t *testing.T) {
	t.Parallel()
	script := loadCIWorkflow(t).Jobs["nightly-report"].Steps[0].Run
	for _, tc := range []struct {
		static, unit, hack, scan string
		comments, closes         int
	}{
		{"success", "success", "success", "success", 1, 1},
		{"failure", "success", "success", "success", 1, 0},
		{"success", "failure", "success", "success", 1, 0},
		{"success", "success", "failure", "success", 1, 0},
		{"success", "success", "success", "failure", 1, 0},
		{"failure", "failure", "failure", "failure", 1, 0},
		{"skipped", "failure", "success", "success", 1, 0},
		{"cancelled", "success", "success", "success", 0, 0},
		{"success", "cancelled", "success", "success", 0, 0},
		{"success", "success", "cancelled", "success", 0, 0},
		{"success", "success", "success", "cancelled", 0, 0},
		{"cancelled", "failure", "success", "success", 1, 0},
		{"failure", "success", "cancelled", "success", 1, 0},
		{"success", "success", "cancelled", "failure", 1, 0},
		{"cancelled", "cancelled", "failure", "cancelled", 1, 0},
		{"cancelled", "cancelled", "cancelled", "cancelled", 0, 0},
		{"success", "skipped", "success", "success", 0, 0},
		{"success", "success", "success", "skipped", 0, 0},
		{"success", "success", "", "success", 0, 0},
		{"success", "success", "success", "", 0, 0},
		{"success", "Success", "success", "success", 0, 0},
	} {
		t.Run(strings.Join([]string{tc.static, tc.unit, tc.hack, tc.scan}, ","), func(t *testing.T) {
			t.Parallel()
			f := newFakeGH(t, issuesExactJSON, noJobsJSON, "")
			assert.Contains(t, script, `select(.name != "`+ciCheckName+`")`, "the listing leaves out job check by its name")
			res := runNightlyScript(t, f, script, tc.static, "UNIT_RESULT="+tc.unit, "HACK_RESULT="+tc.hack, "IMAGE_SCAN_RESULT="+tc.scan)
			require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Len(t, f.withSub(t, "issue comment"), tc.comments)
			assert.Len(t, f.withSub(t, "issue close"), tc.closes)
			assert.Empty(t, f.withSub(t, "issue create"))
			if tc.comments == 0 {
				assert.Empty(t, f.calls(t))
				assert.Contains(t, res.stdout, "leaving the nightly issue alone")
			}
		})
	}
}

// TestCIWorkflowImageScanJob: the published images, the snapshot store that main builds and the platform images
// are scanned by the nightly alone, in a job of its own that no other job waits for. The later scans run even when
// an earlier one failed, and no failure is swallowed.
func TestCIWorkflowImageScanJob(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	job, ok := wf.Jobs["image-scan"]
	require.True(t, ok, "image-scan job must exist")

	assert.Equal(t, "github.event_name == 'schedule'", job.If, "only the nightly scans")
	assert.InDelta(t, 95, job.TimeoutMins, 0)
	jobLimit, ok := job.TimeoutMins.(float64)
	require.True(t, ok, "the job needs a number as its limit")
	var scanLimits float64
	for _, name := range []string{publishedScanName, builtScanStepName, platformScanStepName} {
		limit, ok := findStepByName(t, job, name).TimeoutMins.(float64)
		require.True(t, ok, "step %q needs a timeout of its own", name)
		scanLimits += limit
	}
	assert.Greater(t, jobLimit, scanLimits, "every scan can run to its limit, with time left for setup")
	assert.Nil(t, job.Needs, "it runs beside the other jobs")
	assert.Nil(t, job.Permissions, "it inherits the read-only default")
	assert.Nil(t, job.ContinueOnError)
	for id, other := range wf.Jobs {
		if id != "nightly-report" {
			needs, _ := other.Needs.([]any)
			assert.NotContains(t, needs, "image-scan", "job %s must not wait for the scan", id)
		}
	}
	assert.Equal(t, []string{"make tools", "make scan-published", "make scan-built", "make scan-platform"}, ciRunLines(job))
	assert.Equal(t, false, findStepByName(t, job, "Check out").With["persist-credentials"])
	at := map[string]int{}
	for i, s := range job.Steps {
		at[s.Name] = i
		if s.Name != builtScanStepName && s.Name != platformScanStepName {
			assert.Empty(t, s.If, "step %q", s.Name)
		}
		assert.Nil(t, s.ContinueOnError, "step %q: the job ends red when a step fails", s.Name)
		assert.Empty(t, s.Env, "step %q: the scan takes no token", s.Name)
	}
	for _, tc := range []struct {
		step, run, condition string
		limit                float64
	}{
		{step: publishedScanName, run: "make scan-published", limit: 25},
		{step: builtScanStepName, run: "make scan-built", condition: "${{ !cancelled() }}", limit: 20},
		{step: platformScanStepName, run: "make scan-platform", condition: "${{ !cancelled() }}", limit: 40},
	} {
		t.Run(tc.step, func(t *testing.T) {
			t.Parallel()
			scan := findStepByName(t, job, tc.step)
			assert.Equal(t, tc.run, strings.TrimSpace(scan.Run))
			assert.Equal(t, tc.condition, scan.If)
			limit, ok := scan.TimeoutMins.(float64)
			require.True(t, ok, "the scan step needs a timeout of its own")
			assert.InDelta(t, tc.limit, limit, 0, "under the job's limit, so that a hung scan fails")
		})
	}
	require.Contains(t, at, publishedScanName)
	assert.Equal(t, at[publishedScanName]+1, at[builtScanStepName], "the built image is scanned after the published ones")
	assert.Equal(t, at[builtScanStepName]+1, at[platformScanStepName], "the platform scan comes last")
}

// TestCIWorkflowNightlyReportKeepsItsStrictMode: the report's script sets -e, -u and pipefail itself.
func TestCIWorkflowNightlyReportKeepsItsStrictMode(t *testing.T) {
	t.Parallel()
	script := loadCIWorkflow(t).Jobs["nightly-report"].Steps[0].Run
	const strict = "set -euo pipefail\n"
	require.Contains(t, script, strict)
}

func TestCIWorkflowNightlyReportListsOpenIssuesByExactTitle(t *testing.T) {
	t.Parallel()
	f := newFakeGH(t, noIssuesJSON, noJobsJSON, "")
	res := runNightlyReport(t, f, "failure")
	require.Equal(t, 0, res.code, res.stderr)
	list := f.withSub(t, "issue list")
	require.Len(t, list, 1)
	assert.Equal(t, "open", argAfter(list[0], "--state"))
	assert.Equal(t, "100", argAfter(list[0], "--limit"))
	assert.NotContains(t, list[0], "--search", "the search index can lag and hide the open issue")
	assert.Equal(t, "number,title,author", argAfter(list[0], "--json"))
	filter := argAfter(list[0], "--jq")
	assert.Contains(t, filter, `.title == "`+nightlyTitle+`"`)
	assert.Contains(t, filter, ".author.is_bot == true")
	assert.Contains(t, filter, "github-actions")
}

func TestCIWorkflowNightlyReportAcceptsEveryBotSpelling(t *testing.T) {
	t.Parallel()
	for _, login := range []string{"app/github-actions", "github-actions[bot]", "github-actions"} {
		t.Run(login, func(t *testing.T) {
			t.Parallel()
			list := `[{"number": 21, "title": "` + nightlyTitle + `", "author": {"is_bot": true, "login": "` + login + `"}}]`
			f := newFakeGH(t, list, noJobsJSON, "")
			res := runNightlyReport(t, f, "failure")
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.withSub(t, "issue create"))
			require.Len(t, f.withSub(t, "issue comment"), 1)
			assert.Equal(t, "21", f.withSub(t, "issue comment")[0][2])
		})
	}
}

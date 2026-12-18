package hack_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

type ciWorkflow struct {
	Jobs map[string]ciJob `json:"jobs"`
}

type ciJob struct {
	Name  string   `json:"name"`
	Needs any      `json:"needs"`
	If    string   `json:"if"`
	Steps []ciStep `json:"steps"`
}

type ciStep struct {
	Name string            `json:"name"`
	ID   string            `json:"id"`
	Uses string            `json:"uses"`
	If   string            `json:"if"`
	Run  string            `json:"run"`
	With map[string]any    `json:"with"`
	Env  map[string]string `json:"env"`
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

func findStepByID(t *testing.T, job ciJob, id string) ciStep {
	t.Helper()
	for _, s := range job.Steps {
		if s.ID == id {
			return s
		}
	}
	require.FailNowf(t, "missing step", "step with id %q not found in job %q", id, job.Name)
	return ciStep{}
}

func TestCIWorkflowStructure(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)

	checkJob, ok := wf.Jobs["check"]
	require.True(t, ok, "check job must exist")
	e2eJob, ok := wf.Jobs["e2e"]
	require.True(t, ok, "e2e job must exist")

	assert.Equal(t, "lint, unit tests, build, image, drift", checkJob.Name)
	assert.Equal(t, "end-to-end on kind", e2eJob.Name)
	assert.Nil(t, e2eJob.Needs, "e2e runs in parallel with check")
	assert.Empty(t, checkJob.If, "check runs unconditionally")

	hasLint := false
	hasTest := false
	for _, s := range checkJob.Steps {
		assert.Empty(t, s.If, "check step %q must run unconditionally", s.Name)
		if strings.Contains(s.Run, "make lint") {
			hasLint = true
		}
		if strings.TrimSpace(s.Run) == "make test" {
			hasTest = true
		}
		if strings.HasPrefix(s.Uses, "actions/cache") {
			pathStr, _ := s.With["path"].(string)
			assert.NotContains(t, pathStr, ".bin", "never cache .bin in %q", s.Name)
			assert.NotContains(t, pathStr, "kubeconform", "never persist unauthenticated kubeconform cache in %q", s.Name)
		}
	}
	assert.True(t, hasLint, "check must run make lint")
	assert.True(t, hasTest, "check must run make test")

	checkout := findStepByName(t, e2eJob, "Check out")
	assert.InDelta(t, 2, checkout.With["fetch-depth"], 0)

	const skipGuard = "steps.changes.outputs.skip != 'true'"
	for _, name := range []string{"Set up Go", "Restore tool archives", "Prepare the runner", "Up", "E2E"} {
		step := findStepByName(t, e2eJob, name)
		assert.Equal(t, skipGuard, step.If, "e2e step %q must be guarded by docs-only skip", name)
	}

	e2eGo := findStepByName(t, e2eJob, "Set up Go")
	assert.Equal(t, false, e2eGo.With["cache"], "e2e Set up Go must disable cache saving so check is the sole writer")

	restore := findStepByName(t, e2eJob, "Restore tool archives")
	assert.True(t, strings.HasPrefix(restore.Uses, "actions/cache/restore@"), "e2e must use restore-only cache action")
	assert.Nil(t, restore.With["restore-keys"], "tool archive cache must not use restore-keys")
	restorePath, _ := restore.With["path"].(string)
	assert.NotContains(t, restorePath, ".bin")
	assert.NotContains(t, restorePath, "kubeconform")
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

func TestCIWorkflowDocsOnlyClassifier(t *testing.T) {
	t.Parallel()
	wf := loadCIWorkflow(t)
	changesStep := findStepByID(t, wf.Jobs["e2e"], "changes")
	script := changesStep.Run
	require.NotEmpty(t, script)

	tests := []struct {
		name      string
		eventName string
		setup     func(t *testing.T) string
		wantSkip  string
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
					writeFile(t, filepath.Join(d, "hack", "a\ndocs", "x.md"), "nope\n", 0o600)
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
			name:      "non-merge 1-parent commit on pull_request fails closed",
			eventName: "pull_request",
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

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := tc.setup(t)
			outFile := filepath.Join(t.TempDir(), "github_output")
			tmp := t.TempDir()
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-e", "-c", script) //nolint:gosec // repository workflow script
			cmd.Dir = repo
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"EVENT_NAME=" + tc.eventName,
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

			data, err := os.ReadFile(outFile) //nolint:gosec // test temp file
			require.NoError(t, err)
			assert.Equal(t, "skip="+tc.wantSkip+"\n", string(data))
			if tc.wantSkip == "true" {
				assert.Contains(t, stdout.String(), "docs-only pull request; skipping kind e2e")
			} else {
				assert.NotContains(t, stdout.String(), "skipping kind e2e")
			}
		})
	}
}

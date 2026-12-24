package hack_test

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

type releaseImagesWorkflow struct {
	Name        string                      `json:"name"`
	On          map[string]any              `json:"on"`
	Permissions map[string]string           `json:"permissions"`
	Jobs        map[string]releaseImagesJob `json:"jobs"`
}

type releaseImagesJob struct {
	ciJob
	RunsOn string              `json:"runs-on"`
	Steps  []releaseImagesStep `json:"steps"`
}

type releaseImagesStep struct {
	ciStep
	Shell string `json:"shell"`
}

const (
	releaseImagePrefix = "ghcr.io/hmetcalfew/drydock/"
	releaseIdentity    = "https://github.com/HMetcalfeW/drydock/.github/workflows/release-images.yml@refs/heads/main"
	releaseIssuer      = "https://token.actions.githubusercontent.com"
)

func loadReleaseImagesWorkflow(t *testing.T) (string, releaseImagesWorkflow) {
	t.Helper()
	src := readRepoFile(t, ".github", "workflows", "release-images.yml")
	var wf releaseImagesWorkflow
	require.NoError(t, yaml.UnmarshalStrict([]byte(src), &wf))
	return src, wf
}

func TestReleaseImagesWorkflow(t *testing.T) {
	t.Parallel()
	src, wf := loadReleaseImagesWorkflow(t)
	assert.Equal(t, map[string]any{"workflow_dispatch": map[string]any{}}, wf.On)
	assert.Equal(t, map[string]string{}, wf.Permissions)

	require.Len(t, wf.Jobs, 1)
	job, ok := wf.Jobs["publish"]
	require.True(t, ok)
	assert.Equal(t, "github.repository == 'HMetcalfeW/drydock' && github.ref == 'refs/heads/main'", job.If)
	assert.Equal(t, "ubuntu-24.04", job.RunsOn)
	assert.InDelta(t, 30, job.TimeoutMins, 0)
	assert.Nil(t, job.ContinueOnError)
	assert.Equal(t, map[string]string{
		"contents": "read",
		"packages": "write",
		"id-token": "write",
	}, job.Permissions)
	assert.Equal(t, []map[string]any{
		{"image": "mock-llm", "dockerfile": "Dockerfile"},
		{"image": "orchestration-filter", "dockerfile": "images/orchestration-filter/Dockerfile"},
		{"image": "snapshot-store", "dockerfile": "images/snapshot-store/Dockerfile"},
	}, job.Strategy.Matrix.Include)

	actions := []struct {
		repo string
		with map[string]any
	}{
		{repo: "actions/checkout", with: map[string]any{
			"ref": "${{ github.sha }}", "persist-credentials": false,
		}},
		{repo: "docker/setup-buildx-action"},
		{repo: "sigstore/cosign-installer", with: map[string]any{"cosign-release": "v3.1.7"}},
		{repo: "docker/login-action", with: map[string]any{ //nolint:gosec // the password input is a GitHub Actions expression
			"registry": "ghcr.io", "username": "${{ github.actor }}", "password": "${{ github.token }}",
		}},
		{repo: "docker/build-push-action", with: map[string]any{
			"context": ".", "file": "${{ matrix.dockerfile }}", "platforms": "linux/amd64,linux/arm64",
			"push": true, "tags": releaseImagePrefix + "${{ matrix.image }}:sha-${{ github.sha }}",
		}},
	}
	require.Len(t, job.Steps, len(actions)+2)
	guard := job.Steps[0]
	assert.Empty(t, guard.Uses)
	assert.Empty(t, guard.If)
	assert.Nil(t, guard.ContinueOnError)
	assert.Equal(t, "bash", guard.Shell)
	assert.NotEmpty(t, guard.Run)

	steps := job.Steps[1:]
	pins := regexp.MustCompile(`(?m)^[ \t]+uses: ([^ @]+)@([0-9a-f]{40}) # v[0-9]+\.[0-9]+\.[0-9]+$`).FindAllStringSubmatch(src, -1)
	require.Len(t, pins, len(actions))
	for i, action := range actions {
		step := steps[i]
		assert.Equal(t, action.repo, pins[i][1])
		assert.Equal(t, action.repo+"@"+pins[i][2], step.Uses)
		assert.Equal(t, action.with, step.With, step.Name)
		assert.Empty(t, step.If, step.Name)
		assert.Nil(t, step.ContinueOnError, step.Name)
	}
	assert.Equal(t, "build", steps[len(actions)-1].ID)

	signing := steps[len(actions)]
	assert.Equal(t, "bash", signing.Shell)
	assert.Empty(t, signing.If)
	assert.Nil(t, signing.ContinueOnError)
	assert.NotEmpty(t, signing.Run)
	assert.Equal(t, map[string]string{
		"IMAGE_REPOSITORY": releaseImagePrefix + "${{ matrix.image }}",
		"IMAGE_DIGEST":     "${{ steps.build.outputs.digest }}",
	}, signing.Env)
}

func TestReleaseImagesGuard(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	steps := wf.Jobs["publish"].Steps
	require.NotEmpty(t, steps)
	script := steps[0].Run
	require.NotEmpty(t, script)

	const repo = "HMetcalfeW/drydock"
	const main = "refs/heads/main"
	cases := []struct {
		name       string
		repository string
		ref        string
		allowed    bool
	}{
		{name: "exact repository and branch", repository: repo, ref: main, allowed: true},
		{name: "branch case", repository: repo, ref: "refs/heads/Main"},
		{name: "repository case", repository: "hmetcalfew/drydock", ref: main},
		{name: "other repository", repository: "HMetcalfeW/other", ref: main},
		{name: "other branch", repository: repo, ref: "refs/heads/feature"},
		{name: "tag named main", repository: repo, ref: "refs/tags/main"},
		{name: "empty repository", ref: main},
		{name: "empty ref", repository: repo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", script) //nolint:gosec // repository workflow script
			cmd.Env = []string{"GITHUB_REPOSITORY=" + tc.repository, "GITHUB_REF=" + tc.ref}
			out, err := cmd.CombinedOutput()
			if tc.allowed {
				require.NoError(t, err, "%s", out)
				return
			}
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
			assert.Equal(t, 1, exit.ExitCode(), "%s", out)
		})
	}
}

func TestReleaseImagesSigning(t *testing.T) {
	t.Parallel()
	_, wf := loadReleaseImagesWorkflow(t)
	steps := wf.Jobs["publish"].Steps
	require.NotEmpty(t, steps)
	script := steps[len(steps)-1].Run
	require.NotEmpty(t, script)
	valid := "sha256:" + strings.Repeat("a1", 32)
	cases := []struct {
		name       string
		image      string
		digest     *string
		fail       string
		wantStatus int
	}{
		{name: "mock", image: "mock-llm", digest: &valid},
		{name: "filter", image: "orchestration-filter", digest: &valid},
		{name: "store", image: "snapshot-store", digest: &valid},
		{name: "absent digest", image: "mock-llm", wantStatus: 1},
		{name: "empty digest", image: "mock-llm", digest: new(""), wantStatus: 1},
		{name: "short digest", image: "mock-llm", digest: new(valid[:len(valid)-1]), wantStatus: 1},
		{name: "long digest", image: "mock-llm", digest: new(valid + "1"), wantStatus: 1},
		{name: "uppercase digest", image: "mock-llm", digest: new("sha256:" + strings.Repeat("B", 64)), wantStatus: 1},
		{name: "digest with arguments", image: "mock-llm", digest: new(valid + " --insecure-ignore-tlog"), wantStatus: 1},
		{name: "sign fails", image: "mock-llm", digest: &valid, fail: "sign", wantStatus: 42},
		{name: "verify fails", image: "mock-llm", digest: &valid, fail: "verify", wantStatus: 42},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, root.Close()) })
			const existing = "Existing summary\n"
			require.NoError(t, root.WriteFile("calls", nil, 0o600))
			require.NoError(t, root.WriteFile("summary", []byte(existing), 0o600))
			require.NoError(t, root.WriteFile("cosign", []byte(`#!/bin/bash
printf '%s\0' "$@" >> "$COSIGN_CALLS"
printf '\0' >> "$COSIGN_CALLS"
if [[ "$1" == "$COSIGN_FAIL" ]]; then
	exit 42
fi
`), 0o600))
			require.NoError(t, root.Chmod("cosign", 0o700))

			repository := releaseImagePrefix + tc.image
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", script) //nolint:gosec // repository workflow script
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + dir, "IMAGE_REPOSITORY=" + repository,
				"GITHUB_STEP_SUMMARY=summary", "COSIGN_CALLS=calls", "COSIGN_FAIL=" + tc.fail,
			}
			if tc.digest != nil {
				cmd.Env = append(cmd.Env, "IMAGE_DIGEST="+*tc.digest)
			}
			out, err := cmd.CombinedOutput()
			if tc.wantStatus == 0 {
				require.NoError(t, err, "%s", out)
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				assert.Equal(t, tc.wantStatus, exit.ExitCode(), "%s", out)
			}

			ref := repository + "@" + valid
			var wantCalls string
			if tc.wantStatus != 1 {
				wantCalls = strings.Join([]string{"sign", "--yes", ref}, "\x00") + "\x00\x00"
				if tc.fail != "sign" {
					wantCalls += strings.Join([]string{"verify", "--certificate-identity", releaseIdentity,
						"--certificate-oidc-issuer", releaseIssuer, ref}, "\x00") + "\x00\x00"
				}
			}
			gotCalls, err := root.ReadFile("calls")
			require.NoError(t, err)
			assert.Equal(t, wantCalls, string(gotCalls))

			wantSummary := existing
			if tc.wantStatus == 0 {
				wantSummary += "Verified image: " + ref + "\n"
			}
			gotSummary, err := root.ReadFile("summary")
			require.NoError(t, err)
			assert.Equal(t, wantSummary, string(gotSummary))
		})
	}
}

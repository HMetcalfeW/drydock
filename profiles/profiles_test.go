package profiles_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretValue = "sk-test-SECRETVALUE-0123456789"

// kubectlStub records each call's argv (one line per call, in kubectl.argv)
// and its stdin (stdin.create, stdin.apply or stdin.<pid>), then answers the
// few queries profile.sh makes. Both ends of the secret pipeline run at once,
// so the stdin file is named by the call's kind, not by a shared counter.
const kubectlStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_DIR/kubectl.argv"
case "$*" in
  *"create secret generic"*) name=create ;;
  *"apply --server-side -f -"*) name=apply ;;
  *) name=$$ ;;
esac
cat > "$STUB_DIR/stdin.$name"
case "$*" in
  *"create secret generic"*) echo "stub-secret-yaml" ;;
  *"jsonpath={.spec.ports"*) echo "${STUB_SVC_PORTS-8080}" ;;
  *"conditions[?"*) echo True ;;
esac
exit 0
`

// repoRoot is the repository root; tests run with the package directory as cwd.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	return root
}

// copyFile copies src to dst, making dst executable when it is a shell script.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src) //nolint:gosec // paths are repo files chosen by the tests
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o750))
	mode := os.FileMode(0o600)
	if strings.HasSuffix(src, ".sh") {
		mode = 0o700
	}
	require.NoError(t, os.WriteFile(dst, data, mode)) //nolint:gosec // temp dir; scripts must be executable
}

// sandbox is a throwaway repo root holding the real scripts and manifests, so
// lib.sh derives ROOT from it and no real .bin/kubectl can shadow the stub.
type sandbox struct {
	root    string
	stubDir string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	repo := repoRoot(t)
	root := t.TempDir()
	for _, f := range []string{"hack/lib.sh", "hack/profile.sh", "install/versions.env"} {
		copyFile(t, filepath.Join(repo, f), filepath.Join(root, f))
	}
	for _, dir := range []string{"profiles/inference", "profiles/secrets"} {
		walkErr := filepath.WalkDir(filepath.Join(repo, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, relErr := filepath.Rel(repo, path)
			if relErr != nil {
				return relErr
			}
			copyFile(t, path, filepath.Join(root, rel))
			return nil
		})
		require.NoError(t, walkErr)
	}
	stubDir := t.TempDir()
	stubBin := filepath.Join(stubDir, "bin")
	require.NoError(t, os.MkdirAll(stubBin, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stubBin, "kubectl"), []byte(kubectlStub), 0o700)) //nolint:gosec // stub must be executable
	return &sandbox{root: root, stubDir: stubDir}
}

type result struct {
	exit   int
	output string
}

// run executes a script from the sandbox with the stub kubectl first on PATH.
// The environment is built from scratch, so ANTHROPIC_API_KEY is only set when
// the test passes it in env.
func (s *sandbox) run(t *testing.T, script string, env []string, args ...string) result {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(s.root, script)}, args...)...) //nolint:gosec // fixed shell, scripts under test
	cmd.Env = []string{
		"PATH=" + filepath.Join(s.stubDir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + s.stubDir,
		"STUB_DIR=" + s.stubDir,
	}
	cmd.Env = append(cmd.Env, env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	res := result{output: out.String()}
	if err != nil {
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr), "script did not start: %v", err)
		res.exit = exitErr.ExitCode()
	}
	return res
}

// calls returns the recorded kubectl argv lines.
func (s *sandbox) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.stubDir, "kubectl.argv"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func (s *sandbox) stdin(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.stubDir, "stdin."+name)) //nolint:gosec // temp dir
	require.NoError(t, err)
	return string(data)
}

func TestPutSecret(t *testing.T) {
	const script = "profiles/secrets/k8s/put-secret.sh"
	tests := []struct {
		name      string
		env       []string
		args      []string
		wantExit  int
		wantCalls int
		wantOut   string
	}{
		{
			name:      "value set",
			env:       []string{"MY_KEY=" + secretValue},
			args:      []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantCalls: 2,
		},
		{
			name:     "variable unset",
			args:     []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantExit: 1,
			wantOut:  "MY_KEY",
		},
		{
			name:     "variable empty",
			env:      []string{"MY_KEY="},
			args:     []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantExit: 1,
			wantOut:  "MY_KEY",
		},
		{
			name:     "wrong argument count",
			env:      []string{"MY_KEY=" + secretValue},
			args:     []string{"ns1", "my-secret"},
			wantExit: 2,
			wantOut:  "usage",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSandbox(t)
			res := s.run(t, script, tt.env, tt.args...)
			calls := s.calls(t)
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Len(t, calls, tt.wantCalls)
			assert.Contains(t, res.output, tt.wantOut)
			assert.NotContains(t, res.output, secretValue)
			for _, c := range calls {
				assert.NotContains(t, c, secretValue, "value must never be in argv")
			}
			if tt.wantCalls == 0 {
				return
			}
			assert.Equal(t, secretValue, s.stdin(t, "create"), "value reaches kubectl through stdin")
			assert.Equal(t, "stub-secret-yaml\n", s.stdin(t, "apply"))
			assert.Contains(t, calls, "apply --server-side -f -")
			create := strings.Join(calls, "\n")
			assert.Contains(t, create, "-n ns1 create secret generic my-secret")
			assert.Contains(t, create, "--from-file=Authorization=/dev/stdin")
			assert.Contains(t, create, "--dry-run=client")
		})
	}
}

func TestProfileScript(t *testing.T) {
	const script = "hack/profile.sh"
	tests := []struct {
		name      string
		env       []string
		args      []string
		wantExit  int
		wantOut   string
		wantCalls bool
		check     func(t *testing.T, calls []string)
	}{
		{
			name:      "mock applies base and mock",
			args:      []string{"mock"},
			wantCalls: true,
			check: func(t *testing.T, calls []string) {
				var applied, secret, mockRollout bool
				for _, c := range calls {
					if strings.HasPrefix(c, "apply --server-side") &&
						strings.Contains(c, "profiles/inference/base") &&
						strings.Contains(c, "profiles/inference/mock") {
						applied = true
					}
					secret = secret || strings.Contains(c, "create secret")
					mockRollout = mockRollout || strings.Contains(c, "rollout status deployment/mock-llm")
				}
				assert.True(t, applied, "base and mock applied together: %v", calls)
				assert.False(t, secret, "mock profile must not create a secret")
				assert.True(t, mockRollout, "mock-llm rollout awaited")
			},
		},
		{
			name:      "anthropic stores the key then applies base and anthropic",
			env:       []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:      []string{"anthropic"},
			wantCalls: true,
			check: func(t *testing.T, calls []string) {
				var secret, applied, mock bool
				for _, c := range calls {
					secret = secret || strings.Contains(c, "create secret generic anthropic-api-key")
					applied = applied || (strings.Contains(c, "profiles/inference/base") &&
						strings.Contains(c, "profiles/inference/anthropic"))
					mock = mock || strings.Contains(c, "mock-llm")
				}
				assert.True(t, secret, "secret created: %v", calls)
				assert.True(t, applied, "base and anthropic applied: %v", calls)
				assert.False(t, mock, "anthropic profile has no mock-llm")
			},
		},
		{
			name:     "anthropic without key fails before any cluster call",
			args:     []string{"anthropic"},
			wantExit: 1,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "anthropic with empty key fails before any cluster call",
			env:      []string{"ANTHROPIC_API_KEY="},
			args:     []string{"anthropic"},
			wantExit: 1,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "unknown profile",
			env:      []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:     []string{"bogus"},
			wantExit: 2,
			wantOut:  "usage",
		},
		{
			name:     "no profile",
			wantExit: 2,
			wantOut:  "usage",
		},
		{
			name:      "gateway service without port 8080",
			env:       []string{"STUB_SVC_PORTS=15021"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "8080",
			wantCalls: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSandbox(t)
			res := s.run(t, script, tt.env, tt.args...)
			calls := s.calls(t)
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.NotContains(t, res.output, secretValue)
			if tt.wantCalls {
				assert.NotEmpty(t, calls)
			} else {
				assert.Empty(t, calls, "kubectl must not be called")
			}
			for _, c := range calls {
				assert.NotContains(t, c, secretValue, "value must never be in argv")
			}
			if tt.check != nil {
				tt.check(t, calls)
			}
		})
	}
}

var (
	modelNames = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	dateSuffix = regexp.MustCompile(`claude-(opus|sonnet|haiku)-5-5-[0-9]`)
	modelName  = regexp.MustCompile(`(?m)^kind: AgentgatewayModel\nmetadata:\n {2}name: (\S+)$`)
)

// TestModelManifests checks the allow-list shape: every profile holds exactly
// the three model IDs, each once, never with a date suffix, and pins nothing.
func TestModelManifests(t *testing.T) {
	repo := repoRoot(t)
	files := map[string]string{
		"mock":      "profiles/inference/mock/models.yaml",
		"anthropic": "profiles/inference/anthropic/models.yaml",
		"dead":      "test/e2e/testdata/dead/models.yaml",
	}
	for profile, rel := range files {
		t.Run(profile, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(repo, rel)) //nolint:gosec // repo file
			require.NoError(t, err)
			text := string(data)
			var got []string
			for _, m := range modelName.FindAllStringSubmatch(text, -1) {
				got = append(got, m[1])
			}
			assert.ElementsMatch(t, modelNames, got)
			assert.Equal(t, 3, strings.Count(text, "kind: AgentgatewayModel"))
			assert.False(t, dateSuffix.MatchString(text), "no date suffix on model IDs")
			assert.NotContains(t, text, "\n  match:")
			assert.NotContains(t, text, "visibility:")
			assert.NotContains(t, text, "transformations:")
		})
	}
}

func TestModelRegexps(t *testing.T) {
	assert.True(t, dateSuffix.MatchString("model: "+modelNames[0]+"-2026"))
	assert.False(t, dateSuffix.MatchString("model: claude-opus-5-5"))
	assert.Empty(t, modelName.FindAllStringSubmatch("kind: AgentgatewayModel\nmetadata:\n  namespace: x\n", -1))
}

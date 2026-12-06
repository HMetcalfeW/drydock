package images_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	realBinary = "/usr/local/bin/claude"
	// dummies only: the wrapper never sees a real credential in a test.
	dummyKey   = "dummy-api-key-placeholder"
	dummyOAuth = "dummy-oauth-token-placeholder"
)

// stubBody stands in for the real Claude binary: it prints what it was given and exits with STUB_EXIT.
const stubBody = `#!/bin/sh
printf 'api=%s\n' "${ANTHROPIC_API_KEY-<unset>}"
printf 'oauth=%s\n' "${CLAUDE_CODE_OAUTH_TOKEN-<unset>}"
for a in "$@"; do printf 'arg=%s\n' "$a"; done
exit "${STUB_EXIT:-0}"
`

func claudeDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Join(wd, "claude-subscription")
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(claudeDir(t), name)) //nolint:gosec // repo file
	require.NoError(t, err)
	return string(data)
}

// wrapper returns a copy of the real wrapper whose exec target is a stub, so the test runs the
// shipped script text and only the absolute path of the real binary differs.
func wrapper(t *testing.T) string {
	t.Helper()
	script := readFile(t, "claude-wrapper.sh")
	require.Contains(t, script, "exec "+realBinary+` "$@"`)
	dir := t.TempDir()
	stub := filepath.Join(dir, "real-claude")
	require.NoError(t, os.WriteFile(stub, []byte(stubBody), 0o700)) //nolint:gosec // test stub must be executable
	path := filepath.Join(dir, "claude")
	patched := strings.Replace(script, realBinary, stub, 1)
	require.NoError(t, os.WriteFile(path, []byte(patched), 0o700)) //nolint:gosec // test wrapper must be executable
	return path
}

type run struct {
	stdout, stderr string
	code           int
}

func runWrapper(t *testing.T, path string, args []string, env ...string) run {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{path}, args...)...) //nolint:gosec // test wrapper
	cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := run{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.code = ee.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return res
}

func TestWrapperEnvironment(t *testing.T) {
	tests := []struct {
		name    string
		env     []string
		wantAPI string
		wantOA  string
	}{
		{name: "both set: the API key placeholder is dropped",
			env: []string{"ANTHROPIC_API_KEY=" + dummyKey, "CLAUDE_CODE_OAUTH_TOKEN=" + dummyOAuth}, wantAPI: "<unset>", wantOA: dummyOAuth},
		{name: "only the API key: unchanged",
			env: []string{"ANTHROPIC_API_KEY=" + dummyKey}, wantAPI: dummyKey, wantOA: "<unset>"},
		{name: "only the OAuth token: unchanged",
			env: []string{"CLAUDE_CODE_OAUTH_TOKEN=" + dummyOAuth}, wantAPI: "<unset>", wantOA: dummyOAuth},
		{name: "empty OAuth token: the API key stays",
			env: []string{"ANTHROPIC_API_KEY=" + dummyKey, "CLAUDE_CODE_OAUTH_TOKEN="}, wantAPI: dummyKey, wantOA: ""},
		{name: "neither", wantAPI: "<unset>", wantOA: "<unset>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := runWrapper(t, wrapper(t), nil, tc.env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, "api="+tc.wantAPI+"\n")
			assert.Contains(t, res.stdout, "oauth="+tc.wantOA+"\n")
			assert.Empty(t, res.stderr)
		})
	}
}

func TestWrapperPassesArgsAndExitCode(t *testing.T) {
	args := []string{"-p", "--output-format", "stream-json", "", "two words", "--setting-sources", "", "$HOME", "a;b"}
	res := runWrapper(t, wrapper(t), args, "ANTHROPIC_API_KEY="+dummyKey, "CLAUDE_CODE_OAUTH_TOKEN="+dummyOAuth, "STUB_EXIT=7")
	assert.Equal(t, 7, res.code, "the real binary's exit code is the wrapper's")
	var got []string
	for _, line := range strings.Split(res.stdout, "\n") {
		if v, ok := strings.CutPrefix(line, "arg="); ok {
			got = append(got, v)
		}
	}
	assert.Equal(t, args, got, "every argument arrives intact, including empty and shell-special ones")
}

func TestWrapperNeverPrintsTheEnvironment(t *testing.T) {
	res := runWrapper(t, wrapper(t), []string{"--version"}, "ANTHROPIC_API_KEY="+dummyKey, "CLAUDE_CODE_OAUTH_TOKEN="+dummyOAuth)
	assert.NotContains(t, res.stderr, dummyOAuth)
	assert.NotContains(t, res.stderr, dummyKey)
	script := readFile(t, "claude-wrapper.sh")
	for _, banned := range []string{"printenv", "env ", "set -x", "echo", "printf", "logger"} {
		assert.NotContains(t, script, banned)
	}
}

func TestWrapperIsPOSIXShell(t *testing.T) {
	script := readFile(t, "claude-wrapper.sh")
	assert.True(t, strings.HasPrefix(script, "#!/bin/sh\n"), "the image is Alpine: no bash")
	info, err := os.Stat(filepath.Join(claudeDir(t), "claude-wrapper.sh"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the wrapper must be executable")
}

// The image is not built in unit tests; these assertions keep the Dockerfile honest where hadolint
// is absent.
func TestDockerfile(t *testing.T) {
	text := readFile(t, "Dockerfile")
	var instructions []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			instructions = append(instructions, line)
		}
	}
	require.NotEmpty(t, instructions)

	t.Run("base is the pinned kagent Claude harness by digest", func(t *testing.T) {
		assert.Regexp(t, regexp.MustCompile(`^FROM ghcr\.io/kagent-dev/kagent/claude-harness@sha256:[a-f0-9]{64}$`), instructions[0])
		assert.Equal(t, 1, strings.Count(text, "\nFROM "), "one stage only")
	})
	t.Run("wrapper shadows the binary via PATH order without replacing it", func(t *testing.T) {
		assert.Contains(t, instructions, "COPY --chmod=0755 claude-wrapper.sh /usr/local/sbin/claude")
		assert.NotContains(t, text, "/usr/local/bin/claude", "the real binary stays untouched")
	})
	t.Run("runs as the base image's non-root user", func(t *testing.T) {
		assert.Equal(t, "USER 65532:65532", instructions[len(instructions)-1])
	})
	t.Run("no secrets or environment defaults", func(t *testing.T) {
		for _, banned := range []string{"ENV ", "ARG ", "TOKEN", "API_KEY"} {
			for _, in := range instructions {
				assert.NotContains(t, in, banned)
			}
		}
	})
}

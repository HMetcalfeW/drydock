package images_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{path}, args...)...) //nolint:gosec // test wrapper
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

// The image is not built in unit tests and no Dockerfile linter runs, so these assertions keep the
// Dockerfile honest.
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
		assert.Regexp(t, `^FROM ghcr\.io/kagent-dev/kagent/claude-harness@sha256:[a-f0-9]{64}$`, instructions[0])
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

const (
	patchBegin = "-----BEGIN DRYDOCK PATCH-----\n"
	patchEnd   = "-----END DRYDOCK PATCH-----\n"
)

// patchRepo is a git work tree with one commit, and a HOME and environment that keep the developer's own
// git configuration out of both the test's git and the script's.
type patchRepo struct {
	dir  string
	home string
}

func newPatchRepo(t *testing.T, files map[string]string) *patchRepo {
	t.Helper()
	r := &patchRepo{dir: filepath.Join(t.TempDir(), "repo"), home: t.TempDir()}
	require.NoError(t, os.Mkdir(r.dir, 0o750))
	r.git(t, "init", "-q")
	for name, content := range files {
		r.write(t, name, content)
	}
	r.git(t, "add", "-A")
	r.git(t, "commit", "-q", "--allow-empty", "-m", "base")
	return r
}

func (r *patchRepo) env(extra ...string) []string {
	return append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + r.home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(r.dir),
	}, extra...)
}

func (r *patchRepo) gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return r.gitEnv(t, dir, nil, args...)
}

func (r *patchRepo) gitEnv(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // fixed tool, test arguments
	cmd.Dir, cmd.Env = dir, r.env(env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	require.NoError(t, cmd.Run(), "git %v: %s", args, errb.String())
	return out.String()
}

func (r *patchRepo) git(t *testing.T, args ...string) string {
	t.Helper()
	return r.gitIn(t, r.dir, args...)
}

func (r *patchRepo) write(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(r.dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// patch runs the shipped drydock-patch with /bin/sh in dir.
func (r *patchRepo) patch(t *testing.T, dir string, env ...string) run {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(wd, "build-agent", "drydock-patch")) //nolint:gosec // repo script
	cmd.Dir, cmd.Env = dir, r.env(env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	res := run{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.code = ee.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return res
}

// readBlock takes a success output apart the way its reader does: by the byte count, then the sha256.
func readBlock(t *testing.T, out string) (base, patch string) {
	t.Helper()
	rest, ok := strings.CutPrefix(out, patchBegin)
	require.True(t, ok, "no begin marker: %q", out)
	head, rest, ok := strings.Cut(rest, "\n\n")
	require.True(t, ok, "no empty line after the header")
	m := regexp.MustCompile(`^base ([0-9a-f]{40})\nbytes ([1-9][0-9]*)\nsha256 ([0-9a-f]{64})$`).FindStringSubmatch(head)
	require.NotNil(t, m, "header %q", head)
	n, err := strconv.Atoi(m[2])
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(rest), n, "fewer bytes than declared")
	patch = rest[:n]
	require.Equal(t, patchEnd, rest[n:], "the end marker follows the declared bytes, and nothing follows it")
	sum := sha256.Sum256([]byte(patch))
	assert.Equal(t, hex.EncodeToString(sum[:]), m[3])
	return m[1], patch
}

// workTree is the tree of what the work tree holds, ignored files left out, built in an index of the test's own.
func (r *patchRepo) workTree(t *testing.T) string {
	t.Helper()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(t.TempDir(), "index")}
	r.gitEnv(t, r.dir, env, "read-tree", "HEAD")
	r.gitEnv(t, r.dir, env, "add", "-A")
	return r.gitEnv(t, r.dir, env, "write-tree")
}

// staged is what a user sees of the index that git uses in dir.
func (r *patchRepo) staged(t *testing.T, dir string, env ...string) string {
	t.Helper()
	return r.gitEnv(t, dir, env, "diff", "--cached", "--name-only") + "--\n" +
		r.gitEnv(t, dir, env, "status", "--porcelain")
}

// indexFile is the bytes of the index that git uses in dir, nil where there is no file.
func (r *patchRepo) indexFile(t *testing.T, dir string, env ...string) []byte {
	t.Helper()
	path := strings.TrimSuffix(r.gitEnv(t, dir, env, "rev-parse", "--git-path", "index"), "\n")
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the test repository's index
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return data
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is left in the temporary directory")
}

// assertApplies applies patch to a clean clone at base and requires the tree of the work tree.
func (r *patchRepo) assertApplies(t *testing.T, base, patch string) {
	t.Helper()
	assert.Equal(t, strings.TrimSpace(r.git(t, "rev-parse", "HEAD")), base)
	clone := filepath.Join(t.TempDir(), "clone")
	r.git(t, "clone", "-q", r.dir, clone)
	r.gitIn(t, clone, "checkout", "-q", base)
	file := filepath.Join(t.TempDir(), "patch")
	require.NoError(t, os.WriteFile(file, []byte(patch), 0o600))
	r.gitIn(t, clone, "apply", "--check", file)
	r.gitIn(t, clone, "apply", "--index", file)
	assert.Equal(t, r.workTree(t), r.gitIn(t, clone, "write-tree"))
}

func TestBuildAgentPatch(t *testing.T) {
	t.Parallel()
	baseFiles := map[string]string{
		"main.go":      "package main\n\nfunc main() {}\n",
		"gone.txt":     "gone\n",
		"sub/kept.txt": "kept\n",
		".gitignore":   "ignored.txt\n",
		// Removed, this line reads "-----END DRYDOCK PATCH-----" in a diff.
		"marker.txt": "before\n----END DRYDOCK PATCH-----\nafter\n",
	}
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, r *patchRepo)
		subdir  string
		want    []string
		notWant []string
	}{
		{name: "a text change", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "main.go", "package main\n\nfunc main() { run() }\n")
		}, want: []string{"diff --git a/main.go b/main.go\n", "+func main() { run() }\n"}},
		{name: "a new file", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "new/file.txt", "new\n")
		}, want: []string{"new file mode 100644\n", "+++ b/new/file.txt\n"}},
		{name: "a deleted file", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(r.dir, "gone.txt")))
		}, want: []string{"deleted file mode 100644\n"}},
		{name: "a renamed file", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			require.NoError(t, os.Rename(filepath.Join(r.dir, "gone.txt"), filepath.Join(r.dir, "moved.txt")))
		}, want: []string{"deleted file mode", "new file mode"}},
		{name: "a binary file", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "blob.bin", "a\x00b\x01c\xff")
		}, want: []string{"GIT binary patch\n"}},
		{name: "a file name outside ASCII", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "caf\u00e9.txt", "x\n")
		}, want: []string{`"b/caf\303\251.txt"`}},
		{name: "an ignored file is left out", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "ignored.txt", "not this\n")
			r.write(t, "new.txt", "this\n")
		}, want: []string{"b/new.txt"}, notWant: []string{"ignored.txt", "not this"}},
		{name: "a line of the patch reads like the end marker", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "marker.txt", "before\nafter\n")
		}, want: []string{"\n" + patchEnd}},
		{name: "run in a subdirectory, the whole tree counts", subdir: "sub", change: func(t *testing.T, r *patchRepo) {
			t.Helper()
			r.write(t, "main.go", "package main\n")
			r.write(t, "sub/kept.txt", "changed\n")
		}, want: []string{"a/main.go", "a/sub/kept.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPatchRepo(t, baseFiles)
			tc.change(t, r)
			res := r.patch(t, filepath.Join(r.dir, tc.subdir))
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stderr)
			base, patch := readBlock(t, res.stdout)
			for _, s := range tc.want {
				assert.Contains(t, patch, s)
			}
			for _, s := range tc.notWant {
				assert.NotContains(t, patch, s)
			}
			r.assertApplies(t, base, patch)
		})
	}

	// A repository's own settings and attributes leave the form of the patch alone.
	t.Run("the repository's settings do not change the patch", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"main.go":        "package main\n\n// one\n\n// two\n\n// three\nfunc main() {}\n",
			".gitattributes": "*.go diff=loud\n",
		}
		r := newPatchRepo(t, files)
		external := filepath.Join(t.TempDir(), "external")
		require.NoError(t, os.WriteFile(external, []byte("#!/bin/sh\necho EXTERNAL\n"), 0o700)) //nolint:gosec // test stub must be executable
		textconv := filepath.Join(t.TempDir(), "textconv")
		require.NoError(t, os.WriteFile(textconv, []byte("#!/bin/sh\necho TEXTCONV\ncat \"$1\"\n"), 0o700)) //nolint:gosec // test stub must be executable
		for key, value := range map[string]string{
			"diff.noprefix": "true", "diff.mnemonicPrefix": "true", "diff.external": external,
			"diff.context": "0", "diff.suppressBlankEmpty": "true", "diff.renames": "copies",
			"diff.loud.textconv": textconv, "diff.loud.command": external,
			"color.ui": "always", "color.diff": "always",
		} {
			r.git(t, "config", key, value)
		}
		r.write(t, "main.go", strings.Replace(files["main.go"], "func main() {}", "func main() { run() }", 1))
		res := r.patch(t, r.dir)
		require.Equal(t, 0, res.code, res.stderr)
		base, patch := readBlock(t, res.stdout)
		assert.Contains(t, patch, "diff --git a/main.go b/main.go\nindex ")
		assert.Contains(t, patch, "\n--- a/main.go\n+++ b/main.go\n@@ ")
		assert.Contains(t, patch, "\n \n // three\n-func main() {}\n", "three context lines, an empty one with its space")
		for _, s := range []string{"EXTERNAL", "TEXTCONV", "\x1b["} {
			assert.NotContains(t, patch, s)
		}
		r.assertApplies(t, base, patch)
	})
}

func TestBuildAgentPatchRefusals(t *testing.T) {
	t.Parallel()
	const (
		badLimit = "drydock-patch: DRYDOCK_MAX_PATCH_KIB must be a number from 4 to 512\n"
		outside  = "drydock-patch: run it inside the repository's work tree\n"
		notOwned = "drydock-patch: git refuses this repository: another user owns it (dubious ownership)\n"
		noChange = "drydock-patch: no changes to report\n"
	)
	baseFiles := map[string]string{"a.txt": "a\n", ".gitignore": "ignored.txt\n"}
	changed := func(t *testing.T, r *patchRepo) string {
		t.Helper()
		r.write(t, "a.txt", "b\n")
		return r.dir
	}
	type refusal struct {
		name       string
		env        []string
		setup      func(t *testing.T, r *patchRepo) string // returns the directory to run in
		wantCode   int
		wantStderr string
	}
	tests := []refusal{
		{name: "no change", setup: func(_ *testing.T, r *patchRepo) string { return r.dir }, wantCode: 3, wantStderr: noChange},
		{name: "only an ignored file", setup: func(t *testing.T, r *patchRepo) string {
			t.Helper()
			r.write(t, "ignored.txt", "x\n")
			return r.dir
		}, wantCode: 3, wantStderr: noChange},
		{name: "outside a work tree", setup: func(t *testing.T, r *patchRepo) string {
			t.Helper()
			dir := filepath.Join(filepath.Dir(r.dir), "plain")
			require.NoError(t, os.Mkdir(dir, 0o750))
			return dir
		}, wantCode: 2, wantStderr: outside},
		{name: "inside the git directory", setup: func(_ *testing.T, r *patchRepo) string { return filepath.Join(r.dir, ".git") },
			wantCode: 2, wantStderr: outside},
		{name: "a work tree that core.worktree moved elsewhere", setup: func(t *testing.T, r *patchRepo) string {
			t.Helper()
			dir := filepath.Join(filepath.Dir(r.dir), "elsewhere")
			require.NoError(t, os.Mkdir(dir, 0o750))
			r.git(t, "config", "core.worktree", dir)
			return changed(t, r)
		}, wantCode: 2, wantStderr: outside},
		// git's own test switch: it treats every repository as another user's.
		{name: "a work tree another user owns", env: []string{"GIT_TEST_ASSUME_DIFFERENT_OWNER=1"}, setup: changed,
			wantCode: 2, wantStderr: notOwned},
		{name: "a directory with no repository, whoever owns it", env: []string{"GIT_TEST_ASSUME_DIFFERENT_OWNER=1"},
			setup: func(t *testing.T, r *patchRepo) string {
				t.Helper()
				dir := filepath.Join(filepath.Dir(r.dir), "plain")
				require.NoError(t, os.Mkdir(dir, 0o750))
				return dir
			}, wantCode: 2, wantStderr: outside},
		{name: "a repository with no commit", setup: func(t *testing.T, r *patchRepo) string {
			t.Helper()
			dir := filepath.Join(filepath.Dir(r.dir), "empty")
			r.git(t, "init", "-q", dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o600))
			return dir
		}, wantCode: 2, wantStderr: outside},
	}
	for _, limit := range []string{"", "0", "3", "513", "064", "-4", "+4", "4.5", " 64", "64 ", "64k", "0x40", "1+1", "99999999999999999999"} {
		tests = append(tests, refusal{name: "limit " + strconv.Quote(limit), env: []string{"DRYDOCK_MAX_PATCH_KIB=" + limit},
			setup: changed, wantCode: 2, wantStderr: badLimit})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPatchRepo(t, baseFiles)
			res := r.patch(t, tc.setup(t, r), tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStderr, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Empty(t, r.git(t, "diff", "--cached", "--name-only"), "a refusal left nothing staged")
		})
	}
}

// sizedPatch puts into a new work tree one new file whose patch is exactly size bytes, and returns it.
// A file of one line adds its length to the patch byte for byte.
func sizedPatch(t *testing.T, size int) *patchRepo {
	t.Helper()
	r := newPatchRepo(t, nil)
	r.write(t, "big.txt", strings.Repeat("x", 1000)+"\n")
	res := r.patch(t, r.dir, "DRYDOCK_MAX_PATCH_KIB=512")
	require.Equal(t, 0, res.code, res.stderr)
	_, probe := readBlock(t, res.stdout)
	r.write(t, "big.txt", strings.Repeat("x", 1000+size-len(probe))+"\n")
	return r
}

func TestBuildAgentPatchLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		limit string // unset when empty
		kib   int    // the limit that applies
		size  int
		over  bool
	}{
		{name: "the smallest limit, met exactly", limit: "4", kib: 4, size: 4 * 1024},
		{name: "the smallest limit, one byte over", limit: "4", kib: 4, size: 4*1024 + 1, over: true},
		{name: "the default, met exactly", kib: 24, size: 24 * 1024},
		{name: "the default, one byte over", kib: 24, size: 24*1024 + 1, over: true},
		{name: "the largest limit, met exactly", limit: "512", kib: 512, size: 512 * 1024},
		{name: "the largest limit, one byte over", limit: "512", kib: 512, size: 512*1024 + 1, over: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := sizedPatch(t, tc.size)
			var env []string
			if tc.limit != "" {
				env = append(env, "DRYDOCK_MAX_PATCH_KIB="+tc.limit)
			}
			res := r.patch(t, r.dir, env...)
			if tc.over {
				assert.Equal(t, 4, res.code, res.stderr)
				assert.Empty(t, res.stdout)
				assert.Equal(t, "drydock-patch: the patch is "+strconv.Itoa(tc.size)+" bytes, over the limit of "+
					strconv.Itoa(tc.kib)+" KiB (DRYDOCK_MAX_PATCH_KIB)\n", res.stderr)
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			base, patch := readBlock(t, res.stdout)
			assert.Len(t, patch, tc.size)
			r.assertApplies(t, base, patch)
		})
	}
}

// The script works on a copy of the index, so what is staged stays as it was, whatever the outcome.
func TestBuildAgentPatchLeavesTheIndex(t *testing.T) {
	t.Parallel()
	files := map[string]string{"a.txt": "a\n", "sub/b.txt": "b\n", ".gitignore": "ignored.txt\n"}
	large := strings.Repeat("x", 5000) + "\n"
	type patchRun struct {
		dir     string   // where drydock-patch runs
		env     []string // beside TMPDIR
		tmpdir  string   // TMPDIR as the script gets it
		scratch string   // the directory TMPDIR names
	}
	stage := func(t *testing.T, r *patchRepo, name, content string) {
		t.Helper()
		r.write(t, name, content)
		r.git(t, "add", name)
	}
	mkdir := func(t *testing.T, path ...string) string {
		t.Helper()
		dir := filepath.Join(path...)
		require.NoError(t, os.Mkdir(dir, 0o750))
		return dir
	}
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, r *patchRepo, p *patchRun)
		code    int
		want    []string // in the patch
		notWant []string
	}{
		{name: "success", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			r.write(t, "a.txt", "changed\n")
			r.write(t, "new.txt", "new\n")
		}, want: []string{"+changed\n", "+++ b/new.txt\n"}},
		{name: "success, a file staged and then changed again", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			stage(t, r, "a.txt", "one\n")
			r.write(t, "a.txt", "two\n")
		}, want: []string{"+two\n"}, notWant: []string{"+one\n"}},
		{name: "success, a new file staged and then deleted", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			stage(t, r, "new.txt", "new\n")
			require.NoError(t, os.Remove(filepath.Join(r.dir, "new.txt")))
			r.write(t, "a.txt", "changed\n")
		}, want: []string{"+changed\n"}, notWant: []string{"new.txt"}},
		{name: "success, a removal staged before", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			r.git(t, "rm", "-q", "a.txt")
			r.write(t, "sub/b.txt", "changed\n")
		}, want: []string{"deleted file mode 100644\n", "+changed\n"}},
		{name: "success, an intent-to-add entry", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			r.write(t, "new.txt", "meant\n")
			r.git(t, "add", "-N", "new.txt")
		}, want: []string{"+meant\n"}},
		{name: "success, an ignored file that was staged by force stays in", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			r.write(t, "ignored.txt", "forced\n")
			r.git(t, "add", "-f", "ignored.txt")
			r.write(t, "a.txt", "changed\n")
		}, want: []string{"+forced\n", "+changed\n"}},
		{name: "success, from a subdirectory", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			stage(t, r, "a.txt", "one\n")
			r.write(t, "sub/b.txt", "changed\n")
			p.dir = filepath.Join(r.dir, "sub")
		}, want: []string{"+one\n", "+changed\n"}},
		{name: "success, in a linked worktree", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			p.dir = filepath.Join(filepath.Dir(r.dir), "linked")
			r.git(t, "worktree", "add", "-q", p.dir)
			require.NoError(t, os.WriteFile(filepath.Join(p.dir, "a.txt"), []byte("one\n"), 0o600))
			r.gitIn(t, p.dir, "add", "a.txt")
			require.NoError(t, os.WriteFile(filepath.Join(p.dir, "new.txt"), []byte("linked\n"), 0o600))
		}, want: []string{"+one\n", "+linked\n"}},
		{name: "success, a repository with no index file", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			r.write(t, "a.txt", "changed\n")
			require.NoError(t, os.Remove(filepath.Join(r.dir, ".git", "index")))
		}, want: []string{"+changed\n"}},
		{name: "success, the caller's GIT_INDEX_FILE is where it starts", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			p.env = []string{"GIT_INDEX_FILE=" + filepath.Join(filepath.Dir(r.dir), "own-index")}
			r.gitEnv(t, r.dir, p.env, "read-tree", "HEAD")
			r.write(t, "ignored.txt", "forced\n")
			r.gitEnv(t, r.dir, p.env, "add", "-f", "ignored.txt")
			r.write(t, "a.txt", "changed\n")
		}, want: []string{"+forced\n", "+changed\n"}},
		// git takes a relative GIT_INDEX_FILE from the top of the work tree.
		{name: "success, a relative GIT_INDEX_FILE from a subdirectory", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			p.dir, p.env = filepath.Join(r.dir, "sub"), []string{"GIT_INDEX_FILE=../own-index"}
			r.gitEnv(t, p.dir, p.env, "read-tree", "HEAD")
			r.write(t, "ignored.txt", "forced\n")
			r.gitEnv(t, p.dir, p.env, "add", "-f", "../ignored.txt")
			r.write(t, "a.txt", "changed\n")
		}, want: []string{"+forced\n", "+changed\n"}},
		{name: "success, a relative TMPDIR from a subdirectory", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			r.write(t, "a.txt", "changed\n")
			p.dir, p.tmpdir = filepath.Join(r.dir, "sub"), "../../tmp"
			p.scratch = mkdir(t, filepath.Dir(r.dir), "tmp")
		}, want: []string{"+changed\n"}},
		{name: "success, a TMPDIR inside the work tree stays out of the patch", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			r.write(t, "a.txt", "changed\n")
			p.scratch = mkdir(t, r.dir, "scratch")
			p.tmpdir = p.scratch
		}, want: []string{"+changed\n"}, notWant: []string{"scratch/"}},
		{name: "exit 3, no change", setup: func(*testing.T, *patchRepo, *patchRun) {}, code: 3},
		{name: "exit 3, a change staged and then put back", setup: func(t *testing.T, r *patchRepo, _ *patchRun) {
			t.Helper()
			stage(t, r, "a.txt", "one\n")
			r.write(t, "a.txt", "a\n")
		}, code: 3},
		{name: "exit 4, over the limit", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			r.write(t, "big.txt", large)
			p.env = []string{"DRYDOCK_MAX_PATCH_KIB=4"}
		}, code: 4},
		{name: "exit 4, with something staged before", setup: func(t *testing.T, r *patchRepo, p *patchRun) {
			t.Helper()
			stage(t, r, "a.txt", "one\n")
			r.write(t, "big.txt", large)
			p.env = []string{"DRYDOCK_MAX_PATCH_KIB=4"}
		}, code: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newPatchRepo(t, files)
			scratch := t.TempDir()
			p := &patchRun{dir: r.dir, tmpdir: scratch, scratch: scratch}
			tc.setup(t, r, p)
			staged := r.staged(t, p.dir, p.env...)
			index, own := r.indexFile(t, p.dir, p.env...), r.indexFile(t, p.dir)

			res := r.patch(t, p.dir, append(slices.Clone(p.env), "TMPDIR="+p.tmpdir)...)

			require.Equal(t, tc.code, res.code, res.stderr)
			assert.Equal(t, index, r.indexFile(t, p.dir, p.env...), "the index file git uses is as it was")
			assert.Equal(t, own, r.indexFile(t, p.dir), "the repository's own index file is as it was")
			assert.Equal(t, staged, r.staged(t, p.dir, p.env...))
			assertEmptyDir(t, p.scratch)
			if tc.code != 0 {
				assert.Empty(t, res.stdout)
				return
			}
			assert.Empty(t, res.stderr)
			_, patch := readBlock(t, res.stdout)
			for _, s := range tc.want {
				assert.Contains(t, patch, s)
			}
			for _, s := range tc.notWant {
				assert.NotContains(t, patch, s)
			}
		})
	}

	t.Run("a signal ends the run and removes the copy", func(t *testing.T) {
		t.Parallel()
		r := newPatchRepo(t, files)
		r.write(t, "a.txt", "changed\n")
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		// A git in front of the real one, which signals the script when it stages.
		bin, scratch := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), //nolint:gosec // test stub must be executable
			[]byte("#!/bin/sh\n[ \"$1\" != add ] || kill -TERM \"$PPID\"\nexec '"+realGit+"' \"$@\"\n"), 0o700))
		staged, index := r.staged(t, r.dir), r.indexFile(t, r.dir)

		res := r.patch(t, r.dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+scratch)

		assert.Equal(t, 1, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Equal(t, index, r.indexFile(t, r.dir))
		assert.Equal(t, staged, r.staged(t, r.dir))
		assertEmptyDir(t, scratch)
	})

	// git reads a file again when it is not older than the index. A copy that had a new time would pass over
	// a change made in the same second as the index was written.
	t.Run("a change made in the second the index was written is in the patch", func(t *testing.T) {
		t.Parallel()
		r := newPatchRepo(t, files)
		r.git(t, "config", "core.trustctime", "false")
		name, when := filepath.Join(r.dir, "a.txt"), time.Now().Add(-time.Hour).Truncate(time.Second)
		require.NoError(t, os.Chtimes(name, when, when))
		r.git(t, "add", "a.txt")
		r.write(t, "a.txt", "z\n") // the same size, in the same inode
		require.NoError(t, os.Chtimes(name, when, when))
		require.NoError(t, os.Chtimes(filepath.Join(r.dir, ".git", "index"), when, when))

		res := r.patch(t, r.dir)

		require.Equal(t, 0, res.code, res.stderr)
		_, patch := readBlock(t, res.stdout)
		assert.Contains(t, patch, "\n-a\n+z\n")
	})
}

// The image is not built in unit tests, so these assertions keep its Dockerfile honest.
func TestBuildAgentDockerfile(t *testing.T) {
	t.Parallel()
	read := func(t *testing.T, path ...string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(path...)) //nolint:gosec // repo file
		require.NoError(t, err)
		return string(data)
	}
	var instructions, froms []string
	joined := strings.ReplaceAll(read(t, "build-agent", "Dockerfile"), "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		instructions = append(instructions, line)
		if strings.HasPrefix(strings.ToUpper(line), "FROM ") {
			froms = append(froms, line)
		}
	}
	require.Len(t, froms, 2, "the Go stage and the stage that ships")
	goVersion := regexp.MustCompile(`(?m)^GO_VERSION=(.+)$`).FindStringSubmatch(read(t, "..", "install", "versions.env"))
	require.NotNil(t, goVersion)

	t.Run("the stage that ships is the pinned kagent Claude harness, as for the subscription image", func(t *testing.T) {
		assert.Regexp(t, `^FROM ghcr\.io/kagent-dev/kagent/claude-harness@sha256:[a-f0-9]{64}$`, froms[1])
		assert.Contains(t, read(t, "claude-subscription", "Dockerfile"), "\n"+froms[1]+"\n")
	})
	t.Run("the Go stage is GO_VERSION by digest, and only its toolchain is copied", func(t *testing.T) {
		assert.Regexp(t, `^FROM golang:`+regexp.QuoteMeta(goVersion[1])+`-alpine@sha256:[a-f0-9]{64} AS go$`, froms[0])
		assert.Contains(t, instructions, "COPY --from=go /usr/local/go /usr/local/go")
		assert.Contains(t, instructions, "RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/")
	})
	t.Run("the tools, and no compiler or cluster tool", func(t *testing.T) {
		assert.Contains(t, instructions, "RUN apk add --no-cache make curl tar unzip openssl coreutils findutils diffutils")
		assert.Equal(t, 1, strings.Count(joined, "apk add"))
	})
	t.Run("drydock-patch is installed and is POSIX shell", func(t *testing.T) {
		assert.Contains(t, instructions, "COPY --chmod=0755 drydock-patch /usr/local/bin/drydock-patch")
		assert.True(t, strings.HasPrefix(read(t, "build-agent", "drydock-patch"), "#!/bin/sh\n"))
		info, err := os.Stat(filepath.Join("build-agent", "drydock-patch"))
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&0o111, "drydock-patch must be executable")
	})
	t.Run("Claude Code's policy file is root's and denies whole tools", func(t *testing.T) {
		copied := slices.Index(instructions, "COPY --chmod=0644 managed-settings.json /etc/claude-code/managed-settings.json")
		made := slices.Index(instructions, "RUN install -d -m 0755 /etc/claude-code")
		require.Positive(t, copied)
		require.Positive(t, made)
		assert.Less(t, made, copied, "COPY would make the directory with the file's mode, which user 65532 cannot enter")
		var settings map[string]map[string][]string
		require.NoError(t, json.Unmarshal([]byte(read(t, "build-agent", "managed-settings.json")), &settings))
		require.Len(t, settings, 1)
		require.Len(t, settings["permissions"], 1, "deny rules only: an allow rule has no effect here")
		denied := settings["permissions"]["deny"]
		for _, tool := range []string{"Agent", "AskUserQuestion", "SendMessage", "Skill", "WebFetch", "WebSearch", "Workflow"} {
			assert.Contains(t, denied, tool)
		}
		for _, rule := range denied {
			assert.Regexp(t, `^[A-Za-z]+$`, rule, "a rule with a specifier leaves the tool on offer")
			assert.NotContains(t, []string{"Bash", "Edit", "NotebookEdit", "Read", "TaskStop", "Write"}, rule, "the agent needs it")
		}
	})
	t.Run("ends as the non-root user", func(t *testing.T) {
		assert.Equal(t, "USER 65532:65532", instructions[len(instructions)-1])
	})
	t.Run("downloads nothing with ADD and holds no credential", func(t *testing.T) {
		for _, in := range instructions {
			word, rest, _ := strings.Cut(in, " ")
			switch strings.ToUpper(word) {
			case "ADD":
				assert.NotContains(t, rest, "://", in)
				assert.NotContains(t, rest, "git@", in)
			case "ARG", "ENV":
				for _, banned := range []string{"TOKEN", "KEY", "SECRET"} {
					assert.NotContains(t, strings.ToUpper(rest), banned, in)
				}
			}
		}
	})
}

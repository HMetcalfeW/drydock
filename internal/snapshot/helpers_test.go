package snapshot

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMain gives the tests a temporary directory of their own: Take removes old copies from the one it uses.
func TestMain(m *testing.M) { os.Exit(inPrivateTMPDIR(m)) }

func inPrivateTMPDIR(m *testing.M) int {
	tmp, err := os.MkdirTemp("", "drydock-snapshot-test-")
	if err == nil {
		defer func() { _ = os.RemoveAll(tmp) }()
		err = os.Setenv("TMPDIR", tmp)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// parentOf is the directory in tmp that the copies are made in.
func parentOf(tmp string) string { return filepath.Join(tmp, parentPrefix+strconv.Itoa(os.Geteuid())) }

// write makes each file of files below root, with its directories.
func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	}
}

// writeProgram writes a script that a test runs. No process is started while the file is open: one would
// inherit it, and Linux then refuses to run the script ("text file busy").
func writeProgram(t *testing.T, path, script string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700)) //nolint:gosec // it has to be runnable
}

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write(t, root, files)
	return root
}

// options is what the command uses with no flag but these --exclude ones.
func options(exclude ...string) Options { return Options{MaxMiB: DefaultMaxMiB, Exclude: exclude} }

func take(t *testing.T, root string, exclude ...string) *Snapshot {
	t.Helper()
	s, err := Take(t.Context(), root, options(exclude...))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

// gitIn runs git in dir the way a user's own git would read the repository there.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	g, err := findGit(t.Context(), t.TempDir(), "/nonexistent")
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), g.bin, append([]string{"-c", "protocol.file.allow=always"}, args...)...) //nolint:gosec // the git under test, on test folders
	cmd.Dir, cmd.Env = dir, g.env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return string(out)
}

func paths(s *Snapshot) []string {
	var names []string
	for _, f := range s.files {
		names = append(names, f.path)
	}
	return names
}

// tree is what the commit holds: each path with its mode.
func tree(t *testing.T, s *Snapshot) map[string]string {
	t.Helper()
	out, err := s.git.output(t.Context(), nil, "ls-tree", "-r", "-z", "--full-tree", s.Commit)
	require.NoError(t, err)
	held := map[string]string{}
	for record := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		meta, name, ok := strings.Cut(record, "\t")
		require.True(t, ok)
		held[name], _, _ = strings.Cut(meta, " ")
	}
	return held
}

func blob(t *testing.T, s *Snapshot, name string) string {
	t.Helper()
	out, err := s.git.output(t.Context(), nil, "cat-file", "blob", s.Commit+":"+name)
	require.NoError(t, err)
	return string(out)
}

// refused asserts that Take stops with a Refusal that says want.
func refused(t *testing.T, root, want string, exclude ...string) {
	t.Helper()
	s, err := Take(t.Context(), root, options(exclude...))
	require.Nil(t, s)
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.ErrorContains(t, err, want)
}

// privateTMPDIR returns a fresh TMPDIR, so a test can see that nothing is left in it.
func privateTMPDIR(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

func requireEmpty(t *testing.T, tmp string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(parentOf(tmp), "*"))
	require.NoError(t, err)
	require.Empty(t, left)
}

// entries names what a directory holds.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	found, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range found {
		names = append(names, e.Name())
	}
	return names
}

func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
}

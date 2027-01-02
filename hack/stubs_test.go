package hack_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// macOS scans every newly written executable when it first runs, one at a time for the whole machine.
// A hard link to a script that has run costs nothing, so the tests share equal scripts: writeFile keeps
// one copy of each in sharedScripts and links it to where a test wants it. Every link is the same file,
// so the shared copy has no write bit, writeFile replaces a file instead of writing into it, a test that
// changes a script in place takes a copy of its own first (ownScript), and TestMain fails the run if a
// shared copy changed all the same.
var sharedScripts scriptStore

type scriptStore struct {
	mu  sync.Mutex
	dir string // made at the first script, so a helper subprocess of the test binary leaves nothing behind
}

// link makes path, which must not exist, a hard link to the shared copy of content with mode less its
// write bits. It writes that copy first when there is none, under the lock, so no test sees half of it.
func (s *scriptStore) link(path, content string, mode os.FileMode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.makeDir(); err != nil {
		return err
	}
	mode = mode.Perm() &^ 0o222
	// The name says what the file must hold, for check.
	shared := filepath.Join(s.dir, fmt.Sprintf("%s-%o", sha(content), mode))
	if _, err := os.Lstat(shared); errors.Is(err, fs.ErrNotExist) { //nolint:gosec,nolintlint // the store's own directory
		err = os.WriteFile(shared, []byte(content), mode) //nolint:gosec,nolintlint // the same
		if err == nil {
			err = os.Chmod(shared, mode) //nolint:gosec,nolintlint // the same; whatever the umask
		}
		if err != nil {
			_ = os.Remove(shared) //nolint:gosec,nolintlint // the same
			return err
		}
	}
	return os.Link(shared, path)
}

// makeDir makes the store's directory if there is none. The caller holds the lock.
func (s *scriptStore) makeDir() error {
	if s.dir != "" {
		return nil
	}
	dir, err := os.MkdirTemp("", "drydock-scripts-*")
	s.dir = dir
	return err
}

// straysName is the file in the store's directory where a stub that finds no file beside it names itself.
const straysName = "strays"

// strays is the path of that file.
func (s *scriptStore) strays(t *testing.T) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NoError(t, s.makeDir())
	return filepath.Join(s.dir, straysName)
}

// check reports every shared copy that no longer has the content and mode it was written with, and every stub
// that ran from somewhere it could not record from.
func (s *scriptStore) check() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var changed []error
	for _, e := range entries {
		path := filepath.Join(s.dir, e.Name())
		if e.Name() == straysName {
			ran, err := os.ReadFile(path) //nolint:gosec // the store's own file
			if err != nil {
				return err
			}
			changed = append(changed, fmt.Errorf("stubs ran with no %s beside them, so what they were to record is lost: %q", stubEnvName, ran))
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // the store's own file
		if err != nil {
			changed = append(changed, fmt.Errorf("shared script %s cannot be read: %w", path, err))
			continue
		}
		if now := fmt.Sprintf("%s-%o", sha(string(data)), info.Mode().Perm()); now != e.Name() {
			body := strings.TrimPrefix(string(data), stubHead(filepath.Join(s.dir, straysName)))
			changed = append(changed, fmt.Errorf("shared script %s changed: it is now %s and holds %.200q", path, now, body))
		}
	}
	return errors.Join(changed...)
}

// close checks the shared copies and removes them.
func (s *scriptStore) close() error {
	err := s.check()
	if s.dir != "" {
		err = errors.Join(err, os.RemoveAll(s.dir))
	}
	return err
}

// ownScript replaces the script at path with a copy of its own that can be written, for a test that changes
// the mode, owner, times or content of a script in place: a shared one is one file for every test that has it.
func ownScript(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "%s is not a plain file", path)
	data, err := os.ReadFile(path) //nolint:gosec // a test's own script
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	mode := info.Mode().Perm() | 0o200
	require.NoError(t, os.WriteFile(path, data, mode)) //nolint:gosec,nolintlint // a test's own script
	require.NoError(t, os.Chmod(path, mode))
}

// stubEnvName is the file beside a generated stub that holds what differs between one test's stub and
// another's, so that the stubs themselves are equal and shared.
const stubEnvName = ".stub-env"

// stubHead starts such a stub: it reads the file beside it. A stub started through one
// absolute link (install-kagent.sh links helm and kubectl into a directory of its own) reads the one beside
// the target; a relative link or a link to a link is not followed.
// It uses builtins and an absolute path only, as a stub must when a script runs it under env -i.
// A stub that finds no such file was copied, moved or linked from where it was written. It could not record that it ran,
// and a test that expects no run would pass, so it names itself in strays, which fails the whole run.
func stubHead(strays string) string {
	return `#!/bin/sh
stub_self=$0
[ ! -L "$stub_self" ] || stub_self=$(/usr/bin/readlink "$stub_self")
case $stub_self in */*) ;; *) stub_self=./$stub_self ;; esac
stub_vars="${stub_self%/*}/` + stubEnvName + `"
[ -r "$stub_vars" ] || { echo "$0" >>'` + strays + `'; echo "stub: no ` + stubEnvName + ` beside $0" >&2; exit 97; }
. "$stub_vars"
`
}

// writeShared writes the stub of stubHead and body to path with env, the shell assignments it reads, beside it, and
// returns the stub's content.
func writeShared(t *testing.T, path, env, body string) string {
	t.Helper()
	envFile := filepath.Join(filepath.Dir(path), stubEnvName)
	// Left alone when it is the same: a stub of the directory may be running.
	if have, err := os.ReadFile(envFile); err != nil || string(have) != env { //nolint:gosec // a test's own file
		writeFile(t, envFile, env, 0o600)
	}
	content := stubHead(sharedScripts.strays(t)) + body
	writeFile(t, path, content, 0o700)
	return content
}

// writeStub writes one of the fixture's stubs, which reads REC, FIXTURE_ROOT, KR and stubVars from the file
// beside it. Every stub of a directory reads the same file, so one fixture's stubs all go through here.
func (f *fixture) writeStub(t *testing.T, path, body string) string {
	t.Helper()
	return writeShared(t, path, "REC='"+f.rec+"'\nFIXTURE_ROOT='"+f.root+"'\nKR='"+f.kr+"'\n"+f.stubVars, body)
}

// sameScript reports whether the two paths are one file.
func sameScript(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	require.NoError(t, err)
	bi, err := os.Stat(b)
	require.NoError(t, err)
	return os.SameFile(ai, bi)
}

func TestEqualScriptsAreOneFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, content, mode)
		return p
	}
	const script = "#!/bin/sh\necho TestEqualScriptsAreOneFile\n"
	first := write("first", script, 0o700)
	tests := []struct {
		name    string
		content string
		mode    os.FileMode
		shared  bool
	}{
		{"equal content and mode", script, 0o700, true},
		{"other content", script + "exit 0\n", 0o700, false},
		{"other mode", script, 0o755, false},
		{"not executable", script, 0o600, false},
		{"no interpreter line", "echo TestEqualScriptsAreOneFile\n", 0o700, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := write(strings.ReplaceAll(tc.name, " ", "-"), tc.content, tc.mode)
			assert.Equal(t, tc.shared, sameScript(t, first, p))
			data, err := os.ReadFile(p) //nolint:gosec // the test's own file
			require.NoError(t, err)
			assert.Equal(t, tc.content, string(data))
		})
	}
	t.Run("a shared script has no write bit", func(t *testing.T) {
		info, err := os.Stat(first)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o500), info.Mode().Perm())
	})
	t.Run("written at the same time", func(t *testing.T) {
		const many = script + "# at the same time\n"
		var wg sync.WaitGroup
		var errs [16]error
		for i := range errs {
			wg.Go(func() {
				p := filepath.Join(dir, fmt.Sprint("at-once-", i))
				if errs[i] = sharedScripts.link(p, many, 0o700); errs[i] != nil {
					return
				}
				data, err := os.ReadFile(p) //nolint:gosec // the test's own file
				errs[i] = err
				assert.Equal(t, many, string(data))
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		assert.True(t, sameScript(t, filepath.Join(dir, "at-once-0"), filepath.Join(dir, "at-once-15")))
	})
}

// TestScriptThatCannotBeLinked: the file is then written as any other, and nothing is shared.
func TestScriptThatCannotBeLinked(t *testing.T) {
	t.Parallel()
	const script = "#!/bin/sh\necho TestScriptThatCannotBeLinked\n"
	store := scriptStore{dir: filepath.Join(t.TempDir(), "gone")} // never made, so no copy can be kept in it
	a, b := filepath.Join(t.TempDir(), "s"), filepath.Join(t.TempDir(), "s")

	for _, path := range []string{a, b} {
		store.writeFile(t, path, script, 0o700)
		data, err := os.ReadFile(path) //nolint:gosec // the test's own file
		require.NoError(t, err)
		assert.Equal(t, script, string(data))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	}
	assert.False(t, sameScript(t, a, b))
}

func TestRewritingAScriptLeavesTheOthers(t *testing.T) {
	t.Parallel()
	const script = "#!/bin/sh\necho TestRewritingAScriptLeavesTheOthers\n"
	tests := []struct {
		name     string
		content  string
		mode     os.FileMode
		wantMode os.FileMode // as a write into the file would leave it: the mode it had
	}{
		{"another script", "#!/bin/sh\nexit 3\n", 0o700, 0o500},
		{"data, asked for without the executable bit", "data\n", 0o600, 0o700},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, b := filepath.Join(t.TempDir(), "s"), filepath.Join(t.TempDir(), "s")
			writeFile(t, a, script, 0o700)
			writeFile(t, b, script, 0o700)
			require.True(t, sameScript(t, a, b))

			writeFile(t, b, tc.content, tc.mode)

			for path, want := range map[string]string{a: script, b: tc.content} {
				data, err := os.ReadFile(path) //nolint:gosec // the test's own file
				require.NoError(t, err)
				assert.Equal(t, want, string(data))
			}
			info, err := os.Stat(b)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, info.Mode().Perm())
		})
	}
	// A file that is no shared script keeps its mode too, whatever the umask and the mode asked for.
	for _, had := range []os.FileMode{0o600, 0o666} {
		t.Run(fmt.Sprintf("a script over data of mode %o", had), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "s")
			writeFile(t, path, "data\n", 0o600)
			require.NoError(t, os.Chmod(path, had))

			writeFile(t, path, script, 0o700)

			data, err := os.ReadFile(path) //nolint:gosec // the test's own file
			require.NoError(t, err)
			assert.Equal(t, script, string(data))
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, had, info.Mode().Perm())
		})
	}
}

func TestOwnScriptCanBeChanged(t *testing.T) {
	t.Parallel()
	const script = "#!/bin/sh\necho TestOwnScriptCanBeChanged\n"
	a, b := filepath.Join(t.TempDir(), "s"), filepath.Join(t.TempDir(), "s")
	writeFile(t, a, script, 0o700)
	writeFile(t, b, script, 0o700)

	ownScript(t, b)

	require.False(t, sameScript(t, a, b))
	require.NoError(t, os.WriteFile(b, []byte("changed"), 0o600))
	require.NoError(t, os.Chmod(b, 0o600))
	data, err := os.ReadFile(a) //nolint:gosec // the test's own file
	require.NoError(t, err)
	assert.Equal(t, script, string(data))
	info, err := os.Stat(a)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o500), info.Mode().Perm())
}

func TestScriptStoreCheck(t *testing.T) {
	t.Parallel()
	const script = "#!/bin/sh\necho kept\n"
	tests := []struct {
		name   string
		change func(t *testing.T, path string)
		want   string
	}{
		{"untouched", func(*testing.T, string) {}, ""},
		{"another content", func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Chmod(path, 0o700))                                    //nolint:gosec // to write into it
			require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o700)) //nolint:gosec // a script
			require.NoError(t, os.Chmod(path, 0o500))                                    //nolint:gosec // the mode it had
		}, `holds "#!/bin/sh\nexit 1\n"`},
		{"another mode", func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Chmod(path, 0o600))
		}, "-600 and holds"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var store scriptStore
			link := filepath.Join(t.TempDir(), "s")
			require.NoError(t, store.link(link, script, 0o700))
			t.Cleanup(func() { _ = os.RemoveAll(store.dir) })

			tc.change(t, link)

			err := store.close()
			assert.NoDirExists(t, store.dir)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), filepath.Join(store.dir, sha(script)+"-500"), "the file is named")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	t.Run("a stub that could not record", func(t *testing.T) {
		var store scriptStore
		strays := store.strays(t)
		writeFile(t, strays, "/somewhere/kind\n", 0o600)

		err := store.close()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "/somewhere/kind")
		assert.NoDirExists(t, filepath.Dir(strays))
	})
	t.Run("a store that wrote nothing makes nothing", func(t *testing.T) {
		var store scriptStore
		require.NoError(t, store.close())
		assert.Empty(t, store.dir)
	})
}

// TestHelperSharedScripts is no test of its own: TestRunFailsWhenSharingWentWrong runs it in a test binary of
// its own. It passes, and DRYDOCK_TEST_SCRIPTS says what it leaves for TestMain to find.
func TestHelperSharedScripts(t *testing.T) {
	left := os.Getenv("DRYDOCK_TEST_SCRIPTS")
	if left == "" {
		t.Skip("helper process for TestRunFailsWhenSharingWentWrong")
	}
	path := filepath.Join(t.TempDir(), "s")
	writeFile(t, path, "#!/bin/sh\nexit 0\n", 0o700)
	switch left {
	case "a changed script":
		require.NoError(t, os.Chmod(path, 0o600))
	case "a stray stub":
		writeFile(t, sharedScripts.strays(t), "/somewhere/kind\n", 0o600)
	}
}

// TestRunFailsWhenSharingWentWrong: TestMain turns what the store finds at the end into a failed run, although
// every test passed.
func TestRunFailsWhenSharingWentWrong(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)
	tests := []struct {
		left string
		want string // in the output of a run that must fail
	}{
		{"nothing wrong", ""},
		{"a changed script", "shared script "},
		{"a stray stub", "/somewhere/kind"},
	}
	for _, tc := range tests {
		t.Run(tc.left, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestHelperSharedScripts$", "-test.v")
			cmd.Env = append(os.Environ(), "DRYDOCK_TEST_SCRIPTS="+tc.left, "TMPDIR="+tmp)
			out, err := cmd.CombinedOutput()
			assert.Contains(t, string(out), "--- PASS: TestHelperSharedScripts")
			left, globErr := filepath.Glob(filepath.Join(tmp, "drydock-scripts-*"))
			require.NoError(t, globErr)
			assert.Empty(t, left, "the store is removed")
			if tc.want == "" {
				require.NoError(t, err, "%s", out)
				return
			}
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
			assert.Equal(t, 1, exit.ExitCode())
			assert.Contains(t, string(out), tc.want)
		})
	}
}

func TestStubReadsTheFileBesideIt(t *testing.T) {
	t.Parallel()
	const body = `printf '%s' "$WHO"` + "\n"
	a, b := t.TempDir(), t.TempDir()
	writeShared(t, filepath.Join(a, "stub"), "WHO=a\n", body)
	writeShared(t, filepath.Join(b, "stub"), "WHO=b\n", body)
	require.True(t, sameScript(t, filepath.Join(a, "stub"), filepath.Join(b, "stub")))
	elsewhere := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(b, "stub"), filepath.Join(elsewhere, "linked")))
	alone := t.TempDir()
	strays := filepath.Join(t.TempDir(), straysName) // not the shared one, which fails the run
	writeFile(t, filepath.Join(alone, "stub"), stubHead(strays)+body, 0o700)

	tests := []struct {
		name string
		dir  string
		argv []string
		want string // "" for a stub that must fail
	}{
		{"by its path", a, []string{filepath.Join(a, "stub")}, "a"},
		{"the other test's", a, []string{filepath.Join(b, "stub")}, "b"},
		{"by a relative path", a, []string{"./stub"}, "a"},
		{"by sh, with no slash", b, []string{"/bin/sh", "stub"}, "b"},
		{"through a link", a, []string{filepath.Join(elsewhere, "linked")}, "b"},
		{"under env -i", a, []string{"/usr/bin/env", "-i", filepath.Join(b, "stub")}, "b"},
		{"with no file beside it", a, []string{filepath.Join(alone, "stub")}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), tc.argv[0], tc.argv[1:]...) //nolint:gosec // the test's own stub
			cmd.Dir = tc.dir
			cmd.Env = []string{"WHO=caller"}
			out, err := combinedOutputRetrying(t, cmd)
			if tc.want == "" {
				require.Error(t, err, "%s", out)
				named, err := os.ReadFile(strays) //nolint:gosec // the test's own file
				require.NoError(t, err)
				assert.Equal(t, tc.argv[0]+"\n", string(named))
				return
			}
			require.NoError(t, err, "%s", out)
			assert.Equal(t, tc.want, string(out))
		})
	}
}

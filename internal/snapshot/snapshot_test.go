package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fixture = map[string]string{
	".gitignore":     "*.log\nbuild/\n",
	"README.md":      "hello\n",
	"src/main.go":    "package main\n",
	"src/.gitignore": "!keep.log\n",
	"src/keep.log":   "kept by the nearer rule\n",
}

// fixtureCommit pins the ID: a change of it breaks the promise that the same bytes, names and modes give the
// same commit on every computer.
const fixtureCommit = "d15321c6b3fe3353147505ed1aa2d43f4a4656b3"

func makeFixture(t *testing.T) string {
	t.Helper()
	root := folder(t, fixture)
	write(t, root, map[string]string{"run.sh": "#!/bin/sh\n"})
	require.NoError(t, os.Chmod(filepath.Join(root, "run.sh"), 0o700)) //nolint:gosec // the executable bit is under test
	require.NoError(t, os.Symlink("src/main.go", filepath.Join(root, "link")))
	return root
}

func TestTake_SameCommitEverywhere(t *testing.T) {
	t.Parallel()
	plain := makeFixture(t)
	first := take(t, plain)

	repo := makeFixture(t)
	gitIn(t, repo, "init", "-q")
	write(t, repo, map[string]string{
		"debug.log": "tracked, and an ignore rule matches it\n", "build/out.bin": "ignored\n",
		".git/info/exclude": "README.md\n",
	})
	gitIn(t, repo, "add", "-f", "debug.log")
	gitIn(t, repo, "commit", "-q", "-m", "history that does not travel")

	through := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.Symlink(plain, through))

	for _, tc := range []struct{ name, root string }{
		{"the same folder again", plain},
		{"through a link to it", through},
		{"a git work tree at another path", repo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, first.Commit, take(t, tc.root).Commit)
		})
	}
	assert.Equal(t, fixtureCommit, first.Commit)

	t.Run("one changed byte gives another commit", func(t *testing.T) {
		write(t, plain, map[string]string{"README.md": "hellO\n"})
		assert.NotEqual(t, first.Commit, take(t, plain).Commit)
	})
	t.Run("one changed mode gives another commit", func(t *testing.T) {
		require.NoError(t, os.Chmod(filepath.Join(repo, "run.sh"), 0o600))
		assert.NotEqual(t, first.Commit, take(t, repo).Commit)
	})
}

func TestTake_CommitIsFixed(t *testing.T) {
	t.Parallel()
	s := take(t, makeFixture(t))
	out, err := s.git.output(t.Context(), nil, "cat-file", "commit", s.Commit)
	require.NoError(t, err)
	who := "drydock snapshot <snapshot@drydock.invalid> 946684800 +0000"
	treeLine, rest, _ := strings.Cut(string(out), "\n")
	assert.True(t, strings.HasPrefix(treeLine, "tree "))
	assert.Equal(t, "author "+who+"\ncommitter "+who+"\n\ndrydock snapshot\n", rest)
}

func TestTake_WhatGoesIn(t *testing.T) {
	root := makeFixture(t)
	write(t, root, map[string]string{
		"a.log": "x", "build/deep/out": "x", "src/build/out": "x",
		":(exclude)weird": "x", "-dash": "x", "with space ": "x", "uni-é": "x", "back\\slash": "x", `quo"te*?[`: "x", //nolint:gocritic // the trailing space is under test
		"only-logs/a.log": "x",
	})
	require.NoError(t, os.Mkdir(filepath.Join(root, "empty"), 0o700))
	// Neither the caller's own git settings nor a git on PATH has a say.
	home := folder(t, map[string]string{
		".config/git/ignore": "README.md\n", ".gitconfig": "[core]\n\texcludesFile = " + filepath.Join(root, ".gitignore") + "\n\tautocrlf = true\n",
		"bin/git": "#!/bin/sh\nexit 1\n", "templates/info/exclude": "*\n",
	})
	require.NoError(t, os.Chmod(filepath.Join(home, "bin/git"), 0o700)) //nolint:gosec // it must be runnable to be a trap
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", filepath.Join(home, "bin")+":"+os.Getenv("PATH"))
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_TEMPLATE_DIR", filepath.Join(home, "templates"))

	s := take(t, root)
	assert.Equal(t, map[string]string{
		".gitignore": "100644", "README.md": "100644", "src/main.go": "100644", "src/.gitignore": "100644",
		"src/keep.log": "100644", "run.sh": "100755", "link": "120000", ":(exclude)weird": "100644", "-dash": "100644",
		"with space ": "100644", "uni-é": "100644", "back\\slash": "100644", `quo"te*?[`: "100644", //nolint:gocritic // the trailing space is under test
	}, tree(t, s))
	assert.Equal(t, []string{"a.log", "build/", "only-logs/a.log", "src/build/"}, s.ignored)
	assert.Equal(t, "src/main.go", blob(t, s, "link"))
}

func TestTake_BytesGoInUnchanged(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		".gitattributes": "* text=auto eol=crlf\n* ident\n*.enc working-tree-encoding=UTF-16\n*.bad working-tree-encoding=NONE\n" +
			"*.f filter=evil\n*.old crlf\n[attr]sneaky text ident\n*.m sneaky\n",
		"sub/.gitattributes": "* text eol=lf ident\n",
		"crlf.txt":           "a\r\nb\r\n",
		"lf.txt":             "a\nb\n",
		"mixed.old":          "a\r\nb\n",
		"ident.txt":          "$Id: 0123456789abcdef $\r\n$Id$\n",
		"wide.enc":           "\xff\xfea\x00\r\x00\n\x00",
		"other.bad":          "a\r\n",
		"x.f":                "a\r\n",
		"x.m":                "$Id: abc $\r\n",
		"sub/crlf.txt":       "$Id: abc $\r\n",
		"binary":             "\x00\x01\r\n\xff",
		"empty":              "",
	}
	s := take(t, folder(t, files))
	require.Len(t, s.files, len(files))
	for name, content := range files {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, content, blob(t, s, name))
		})
	}
}

func TestTake_Refuses(t *testing.T) {
	file := filepath.Join(folder(t, map[string]string{"f": "x"}), "f")
	home := folder(t, map[string]string{"f": "x"})
	t.Setenv("HOME", home)
	homeLink := filepath.Join(t.TempDir(), "h")
	require.NoError(t, os.Symlink(home, homeLink))
	inGit := folder(t, map[string]string{".git/refs/x": "x", "sub/.GIT/y": "x"})

	for _, tc := range []struct{ name, root, want string }{
		{"a file", file, "is not a folder"},
		{"a missing path", filepath.Join(home, "absent"), "is not a folder"},
		{"an empty argument", "", "is not a folder"},
		{"the home directory", home, "it is your home directory or holds it"},
		{"a link to the home directory", homeLink, "home directory"},
		{"inside .git", filepath.Join(inGit, ".git", "refs"), "inside a .git directory"},
		{"inside .GIT", filepath.Join(inGit, "sub", ".GIT"), "inside a .git directory"},
		{"an empty folder", t.TempDir(), "nothing to pack"},
		{"only ignored files", folder(t, map[string]string{".gitignore": "*\n", "a": "x"}), "nothing to pack"},
		{"only a .git", folder(t, map[string]string{".git/HEAD": "x"}), "nothing to pack"},
		{"a capitalised ignore file", folder(t, map[string]string{".GitIgnore": "a\n"}), `rename ".GitIgnore" to .gitignore`},
		{"a name git will not hold", folder(t, map[string]string{"git~1/x": "x"}), "git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			_, err := Take(t.Context(), tc.root, options())
			require.ErrorContains(t, err, tc.want)
			requireEmpty(t, tmp)
		})
	}

	t.Run("the root of the filesystem", func(t *testing.T) {
		// resolveFolder alone: nothing of a real folder is ever read.
		_, err := resolveFolder("/")
		assert.ErrorContains(t, err, "root of the filesystem")
	})
	t.Run("TMPDIR inside the folder by another capitalisation", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "project")
		write(t, root, map[string]string{"a": "x", "tmp/b": "x"})
		other := filepath.Join(parent, "PROJECT", "tmp")
		if _, err := os.Stat(other); err != nil {
			t.Skip("this filesystem keeps case apart")
		}
		t.Setenv("TMPDIR", other)
		refused(t, root, "temporary directory is inside the folder")
		assert.Equal(t, []string{"b"}, entries(t, filepath.Join(root, "tmp")), "nothing is made there")
	})
	t.Run("TMPDIR inside the folder", func(t *testing.T) {
		root := folder(t, map[string]string{"a": "x", "tmp/b": "x"})
		t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
		refused(t, root, "temporary directory is inside the folder")
		assert.Equal(t, []string{"b"}, entries(t, filepath.Join(root, "tmp")), "nothing is made there")
	})
	t.Run("a relative TMPDIR inside the folder", func(t *testing.T) {
		root := folder(t, map[string]string{"a": "x", "tmp/b": "x"})
		t.Chdir(root)
		t.Setenv("TMPDIR", "tmp")
		refused(t, root, "temporary directory is inside the folder")
		assert.Equal(t, []string{"b"}, entries(t, filepath.Join(root, "tmp")), "nothing is made there")
	})
}

func TestTake_RefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	for _, tc := range []struct {
		name, lock, want string
		mode             os.FileMode
	}{
		{"a directory", "sub", `cannot read the directory "sub"`, 0},
		{"a directory that cannot be entered", "sub", `cannot read the file "sub/b"`, 0o400},
		{"a file", "sub/b", `cannot read the file "sub/b"`, 0},
		{"an ignore file", ".gitignore", `cannot read the file ".gitignore"`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := folder(t, map[string]string{"a": "x", "sub/b": "x", ".gitignore": "nothing\n"})
			p := filepath.Join(root, tc.lock)
			require.NoError(t, os.Chmod(p, tc.mode))
			t.Cleanup(func() { _ = os.Chmod(p, 0o700) }) //nolint:gosec // gives the test directory back
			refused(t, root, tc.want)
		})
	}
	t.Run("an ignored directory is not opened", func(t *testing.T) {
		root := folder(t, map[string]string{"a": "x", "secret/b": "x", ".gitignore": "secret/\n"})
		p := filepath.Join(root, "secret")
		require.NoError(t, os.Chmod(p, 0))
		t.Cleanup(func() { _ = os.Chmod(p, 0o700) }) //nolint:gosec // gives the test directory back
		assert.Equal(t, []string{".gitignore", "a"}, paths(take(t, root)))
	})
}

func TestTake_RefusesControlFilesThatAreNotFiles(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(folder(t, map[string]string{"ignore": "a\n"}), "ignore")
	for _, control := range []string{".gitignore", ".gitattributes"} {
		for _, kind := range []string{"a link out of the folder", "a FIFO"} {
			t.Run(control+" is "+kind, func(t *testing.T) {
				root := folder(t, map[string]string{"a": "x", "sub/b": "x"})
				p := filepath.Join(root, "sub", control)
				if kind == "a FIFO" {
					require.NoError(t, syscall.Mkfifo(p, 0o600))
				} else {
					require.NoError(t, os.Symlink(outside, p))
				}
				// Its own deadline: a regression that opens the file would otherwise block the whole run.
				done := make(chan error, 1)
				go func() {
					_, err := Take(t.Context(), root, options())
					done <- err
				}()
				select {
				case err := <-done:
					require.ErrorContains(t, err, `"sub/`+control+`" is a link or a special file`)
				case <-time.After(30 * time.Second):
					t.Fatal("the control file was opened and blocks")
				}
			})
		}
	}
}

func TestTake_Cancelled(t *testing.T) {
	tmp := privateTMPDIR(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Take(ctx, folder(t, map[string]string{"a": "x"}), options())
	require.Error(t, err)
	requireEmpty(t, tmp)
}

func TestFindGit(t *testing.T) {
	found := gitDirs
	t.Cleanup(func() { gitDirs = found })
	fake := func(t *testing.T, script string) string {
		t.Helper()
		dir := t.TempDir()
		writeProgram(t, filepath.Join(dir, "git"), "#!/bin/sh\n"+script+"\n")
		return dir
	}
	stub := fake(t, "echo 'xcrun: error' >&2; exit 1")
	old := fake(t, "echo git version 2.25.9")
	ancient := fake(t, "echo git version 1.99.0")
	nonsense := fake(t, "echo hello")

	for _, tc := range []struct {
		name string
		dirs []string
		ok   bool
	}{
		{"a stub that fails to launch is passed over", append([]string{stub}, found...), true},
		{"a git that is too old is passed over", append([]string{old}, found...), true},
		{"2.26 is enough", []string{fake(t, "echo git version 2.26.0")}, true},
		{"2.25 reads ignore rules differently", []string{fake(t, "echo git version 2.25.1")}, false},
		{"3.0 is enough", []string{fake(t, "echo git version 3.0.0")}, true},
		{"only old ones", []string{old, ancient, nonsense, stub}, false},
		{"none", []string{t.TempDir()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitDirs = tc.dirs
			_, err := findGit(t.Context(), t.TempDir(), "/nonexistent")
			if tc.ok {
				require.NoError(t, err)
				return
			}
			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			assert.ErrorContains(t, err, "2.26 or newer")
		})
	}
	t.Run("one pack for the large files from 2.37", func(t *testing.T) {
		for version, want := range map[string]bool{"2.26.0": false, "2.36.9": false, "2.37.0": true, "3.0.0": true} {
			gitDirs = []string{fake(t, "echo git version "+version)}
			g, err := findGit(t.Context(), t.TempDir(), "/nonexistent")
			require.NoError(t, err)
			assert.Equal(t, want, g.batches, version)
		}
	})
	t.Run("never a git inside the folder", func(t *testing.T) {
		inside := fake(t, "echo git version 2.50.0")
		resolved, err := filepath.EvalSymlinks(inside)
		require.NoError(t, err)
		gitDirs = []string{inside}
		_, err = findGit(t.Context(), t.TempDir(), resolved)
		assert.Error(t, err)
	})
}

func TestShowAndQuote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, shown, quoted string }{
		{"plain", "src/a b-é", "src/a b-é", `"src/a b-é"`},
		{"trailing blanks", "a  ", "a  ", `"a  "`},
		{"a line of the command", "commit 0123", "commit 0123", `"commit 0123"`},
		{"newline", "a\nb", `"a\nb"`, `"a\nb"`},
		{"terminal escape", "a\x1b[2Jb", `"a\x1b[2Jb"`, `"a\x1b[2Jb"`},
		{"right-to-left override", "a\u202eb", `"a\u202eb"`, `"a\u202eb"`},
		{"isolate", "a\u2066b", `"a\u2066b"`, `"a\u2066b"`},
		{"Arabic letter mark", "a\u061cb", `"a\u061cb"`, `"a\u061cb"`},
		{"zero width", "a\u200bb", `"a\u200bb"`, `"a\u200bb"`},
		{"no-break space", "a\u00a0b", `"a\u00a0b"`, `"a\u00a0b"`},
		{"Hangul filler", "a\u3164b", `"a\u3164b"`, `"a\u3164b"`},
		{"braille blank", "a\u2800b", `"a\u2800b"`, `"a\u2800b"`},
		{"variation selector", "a\ufe0fb", `"a\ufe0fb"`, `"a\ufe0fb"`},
		{"supplementary variation selector", "a\U000e0100b", `"a\U000e0100b"`, `"a\U000e0100b"`},
		{"grapheme joiner", "a\u034fb", `"a\u034fb"`, `"a\u034fb"`},
		{"not UTF-8", "a\xffb", `"a\xffb"`, `"a\xffb"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.shown, Show(tc.in))
			assert.Equal(t, tc.quoted, quote(tc.in))
		})
	}
}

func TestSummary(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{".gitignore": "*.tmp\n", "big": strings.Repeat("x", 2<<20), "vendor/dep/.git/HEAD": "x"})
	for i := range 55 {
		write(t, root, map[string]string{
			"f" + strconv.Itoa(100+i):          strings.Repeat("x", 100+i),
			"i" + strconv.Itoa(100+i) + ".tmp": "x",
		})
	}
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	for name, target := range map[string]string{"in": "big", "up": "../x", "abs": "/etc/x"} {
		require.NoError(t, os.Symlink(target, filepath.Join(root, name)))
	}
	s := take(t, root)
	got := s.Summary()
	physical, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	for _, want := range []string{
		"folder: " + quote(physical) + "\n",
		"files: 60, about 2.2 MiB checked out\n",
		"by top-level entry:\n  2.0 MiB  \"big\"  1 file\n  0.2 KiB  \"f154\"  1 file\n",
		"  and 10 more (run with --list for every file)\nlargest files:\n  2.0 MiB  \"big\"\n  0.2 KiB  \"f154\"\n",
		"always: work that is not committed is included; ignore rules outside the folder do not apply (your " +
			"global ignore file, .git/info/exclude, a .gitignore in a directory above); a file that a .gitignore in " +
			"the folder excludes is left out even if the repository tracks it; empty directories are not included; " +
			"links are stored, not followed\n",
		"left out by .gitignore: 55 (a directory counts once)\n  \"i100.tmp\"\n",
		"  \"i149.tmp\"\n  and 5 more (run with --list for every one)\n",
		"nested repositories, not included: 1\n  \"vendor/dep\"\n",
		"special files, not included: 1\n  \"pipe\"\n",
		"symbolic links: 3, pointing outside the folder: 2\n  \"abs\" -> \"/etc/x\"\n  \"up\" -> \"../x\"\n",
		"secret scan: no hit\n",
	} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "i150.tmp")
	assert.Contains(t, got, "  \"f146\"\n")
	assert.NotContains(t, got, "  \"f145\"\n", "only ten largest")
	assert.Contains(t, got, "  \"f146\"\n  and 47 more (run with --list for every file)\nalways: ")
	assert.NotContains(t, got, "larger Git work tree")
	assert.NotContains(t, got, "--exclude")
	assert.NotContains(t, got, "own repository")
	assert.True(t, strings.HasSuffix(got, "\ncommit "+s.Commit+"\n"))
}

func TestSummary_EveryListIsCapped(t *testing.T) {
	t.Parallel()
	token := "gh" + "p_" + fill[:36]
	root := folder(t, map[string]string{"a": "x"})
	for i := range 53 {
		n := strconv.Itoa(100 + i)
		write(t, root, map[string]string{
			"nested" + n + "/.git/HEAD": "x", "hit" + n: token, "out" + n: "x",
		})
		require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"+n), 0o600))
		require.NoError(t, os.Symlink("../x", filepath.Join(root, "up"+n)))
	}
	exclude := make([]string, 53)
	for i := range exclude {
		exclude[i] = "out" + strconv.Itoa(100+i)
	}
	got := take(t, root, exclude...).Summary()
	for _, want := range []string{
		"nested repositories, not included: 53\n", "  \"nested149\"\n  and 3 more (run with --list for every one)\n",
		"special files, not included: 53\n", "  \"pipe149\"\n  and 3 more (run with --list for every one)\n",
		"  and 57 more (run with --list for every file)\nlargest files:\n",
		"symbolic links: 53, pointing outside the folder: 53\n", "  \"up149\" -> \"../x\"\n  and 3 more (run with --list for every file)\n",
		"secret scan: 53 hits\n", "  github-token  \"hit149\"  line 1\n  and 3 more\n",
		"left out by --exclude, not reviewed: 53\n", "  \"out152\"\n",
	} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "hit150")
}

func TestSummary_SaysTheOwnRepositoryIsLeftOut(t *testing.T) {
	t.Parallel()
	for _, name := range []string{".git", ".GIT"} {
		t.Run(name, func(t *testing.T) {
			s := take(t, folder(t, map[string]string{"a": "x", name + "/HEAD": "x"}))
			assert.Contains(t, s.Summary(), "left out: \""+name+"\", the folder's own repository\n")
		})
	}
}

// Two names that are one on a filesystem that folds case cannot be made there, so the names come from a list.
func TestSummary_NamesEveryOwnRepository(t *testing.T) {
	t.Parallel()
	list, err := fs.ReadDir(fstest.MapFS{".GIT": {}, ".git": {}, ".github": {}, "a": {}}, ".")
	require.NoError(t, err)
	assert.Equal(t, []string{".GIT", ".git"}, dotGits(list))
	s := &Snapshot{listing: listing{dotGit: dotGits(list)}}
	assert.Contains(t, s.Summary(), "left out: \".GIT\" and \".git\", the folder's own repository\n")
}

func TestSummary_ByTopLevelEntry(t *testing.T) {
	t.Parallel()
	got := take(t, folder(t, map[string]string{
		"big/a": strings.Repeat("x", 3000), "big/deep/b": strings.Repeat("x", 1000), "mid": strings.Repeat("x", 2048),
		"b": "x", "a": "x", "gone/c": "x", ".gitignore": "gone/\n",
	})).Summary()
	assert.Contains(t, got, "by top-level entry:\n  3.9 KiB  \"big/\"  2 files\n  2.0 KiB  \"mid\"  1 file\n"+
		"  0.0 KiB  \".gitignore\"  1 file\n  0.0 KiB  \"a\"  1 file\n  0.0 KiB  \"b\"  1 file\nlargest files:\n")
}

func TestList_NamesEveryFileThatGoesIn(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{".gitignore": "*.tmp\n", "x.tmp": "x", "out": "x", "d/e/f": "x", "new\nline": "x"})
	require.NoError(t, os.Symlink("../up", filepath.Join(root, "link")))
	want := []string{
		"every file that goes in:", `  ".gitignore"`, `  "d/e/f"`, `  "link"`, `  "new\nline"`,
	}
	for i := range 120 {
		write(t, root, map[string]string{"z/" + strconv.Itoa(100+i): "x"})
		want = append(want, `  "z/`+strconv.Itoa(100+i)+`"`)
	}
	want = append(want, "every name left out, and why:",
		`  "x.tmp"  ignored by .gitignore`, `  "out"  --exclude`)
	assert.Equal(t, strings.Join(want, "\n")+"\n", take(t, root, "out").List())
}

// The summary caps each list of names left out, so a .gitignore in the folder can push a name past what it
// prints. --list prints every one, once.
func TestList_NamesEveryNameThatIsLeftOut(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{".gitignore": "*.tmp\nbuild/\n", "a": "x", ".git/HEAD": "x"})
	var ignored, nested, special, excluded []string
	ignored = append(ignored, `  "build/"  ignored by .gitignore`)
	var exclude []string
	for i := range listed + 3 {
		n := strconv.Itoa(100 + i)
		write(t, root, map[string]string{
			"i" + n + ".tmp": "x", "build/" + n: "x", "n" + n + "/.git/HEAD": "x", "out" + n: "x",
		})
		require.NoError(t, syscall.Mkfifo(filepath.Join(root, "p"+n), 0o600))
		ignored = append(ignored, `  "i`+n+`.tmp"  ignored by .gitignore`)
		nested = append(nested, `  "n`+n+`"  nested repository`)
		special = append(special, `  "p`+n+`"  special file`)
		excluded = append(excluded, `  "out`+n+`"  --exclude`)
		exclude = append(exclude, "out"+n)
	}
	s := take(t, root, exclude...)

	want := []string{"every file that goes in:", `  ".gitignore"`, `  "a"`, "every name left out, and why:"}
	want = slices.Concat(want, ignored, nested, special, excluded, []string{`  ".git"  the folder's own repository`})
	assert.Equal(t, strings.Join(want, "\n")+"\n", s.List())

	// The summary does not reach the last of each.
	for _, name := range []string{`"i152.tmp"`, `"n152"`, `"p152"`} {
		assert.NotContains(t, s.Summary(), name)
	}
}

func TestList_SaysThatNothingIsLeftOut(t *testing.T) {
	t.Parallel()
	got := take(t, folder(t, map[string]string{"a": "x"})).List()
	assert.Equal(t, "every file that goes in:\n  \"a\"\nevery name left out, and why:\n  none\n", got)
}

// What the repository around the folder ignores goes in, and the summary says that there is one.
func TestSummary_InsideALargerWorkTree(t *testing.T) {
	t.Parallel()
	for name, dotGit := range map[string]map[string]string{
		"a repository":       {".git/info/exclude": "by-exclude\n"},
		"a linked work tree": {".git": "gitdir: /nonexistent\n"},
		"no repository":      {},
	} {
		t.Run(name, func(t *testing.T) {
			outer := folder(t, dotGit)
			write(t, outer, map[string]string{
				".gitignore": "by-parent\n", "sub/project/by-exclude": "x", "sub/project/by-parent": "x",
			})
			s := take(t, filepath.Join(outer, "sub", "project"))
			assert.Equal(t, []string{"by-exclude", "by-parent"}, paths(s))
			physical, err := filepath.EvalSymlinks(outer)
			require.NoError(t, err)
			line := "inside a larger Git work tree, at " + quote(physical) + ": only this folder goes in, without " +
				"history; that repository's ignore rules above the folder do not apply, so files it ignores may go in\n"
			if len(dotGit) > 0 {
				assert.Contains(t, s.Summary(), line)
			} else {
				assert.NotContains(t, s.Summary(), "larger Git work tree")
			}
		})
	}
}

func TestTake_Exclude(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"a": "x", "testdata/key": "-----BEGIN " + "RSA PRIVATE" + " KEY-----", "testdata/deep/b": "x",
		"testdata-not": "x", "keep/c": "x", "keep/d": "y",
	}
	s := take(t, folder(t, files), "./testdata/", "keep/c")
	assert.Equal(t, []string{"a", "keep/d", "testdata-not"}, paths(s))
	assert.Equal(t, []string{"keep/c", "testdata/deep/b", "testdata/key"}, s.excluded)
	assert.Empty(t, s.Hits, "what is left out is not scanned")
	assert.Contains(t, s.Summary(), "left out by --exclude, not reviewed: 3\n  \"keep/c\"\n  \"testdata/deep/b\"\n  \"testdata/key\"\n")
	assert.Equal(t, take(t, folder(t, map[string]string{"a": "x", "keep/d": "y", "testdata-not": "x"})).Commit, s.Commit)

	t.Run("an unreadable file can be left out", func(t *testing.T) {
		skipAsRoot(t)
		root := folder(t, map[string]string{"a": "x", "locked": "x"})
		require.NoError(t, os.Chmod(filepath.Join(root, "locked"), 0))
		assert.Equal(t, []string{"a"}, paths(take(t, root, "locked")))
	})
}

func TestTake_ExcludeRefuses(t *testing.T) {
	root := folder(t, map[string]string{
		"a": "x", "dir/b": "x", "ignored/c": "x", "only/x.tmp": "x", ".gitignore": "ignored/\n*.tmp\n", "nested/.git/HEAD": "x",
	})
	require.NoError(t, os.Mkdir(filepath.Join(root, "empty"), 0o700))
	for name, path := range map[string]string{
		"a missing path": "absent", "nothing": "", "the folder itself": ".", "an absolute path": filepath.Join(root, "a"),
		"a pattern": "di*", "part of a name": "di", "another capitalisation": "A", "a file as a directory": "a/",
		"an ignored directory": "ignored", "a file in it": "ignored/c", "a directory with only ignored files": "only",
		"an empty directory": "empty", "a nested repository": "nested", "a way out": "dir/../a",
	} {
		t.Run(name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			refused(t, root, "--exclude "+quote(path)+" names no file or directory that would go in", path)
			requireEmpty(t, tmp)
		})
	}
	t.Run("all of it", func(t *testing.T) {
		refused(t, folder(t, map[string]string{"a": "x"}), "nothing to pack", "a")
	})
}

func TestTake_RefusesTheDirectoriesAboveHome(t *testing.T) {
	top := folder(t, map[string]string{"users/me/f": "x", "users/other/f": "x"})
	link := filepath.Join(t.TempDir(), "l")
	require.NoError(t, os.Symlink(filepath.Join(top, "users"), link))
	homeLink := filepath.Join(t.TempDir(), "h")
	require.NoError(t, os.Symlink(filepath.Join(top, "users", "me"), homeLink))
	for _, home := range []string{filepath.Join(top, "users", "me"), homeLink} {
		t.Setenv("HOME", home)
		for _, root := range []string{filepath.Join(top, "users"), top, link} {
			refused(t, root, "it is your home directory or holds it")
		}
		take(t, filepath.Join(top, "users", "other"))
	}
}

func TestTake_SizeLimit(t *testing.T) {
	half := strings.Repeat("x", 512<<10)
	for _, tc := range []struct {
		name    string
		files   map[string]string
		exclude []string
		ok      bool
	}{
		{"exactly the limit", map[string]string{"a": half, "b": half}, nil, true},
		{"one byte over", map[string]string{"a": half, "b": half, "c": "x"}, nil, false},
		{"ignored files do not count", map[string]string{"a": half, "b.big": half + half, ".gitignore": "*.big\n"}, nil, true},
		{"excluded files do not count", map[string]string{"a": half, "b": half + half}, []string{"b"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			s, err := Take(t.Context(), folder(t, tc.files), Options{MaxMiB: 1, Exclude: tc.exclude})
			if tc.ok {
				require.NoError(t, err)
				require.NoError(t, s.Close())
				return
			}
			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			require.EqualError(t, err, "the files that would go in hold at least 1.0 MiB, over the limit of 1 MiB; leave some out "+
				"with --exclude or a .gitignore in the folder, or raise the limit with --max-mib")
			requireEmpty(t, tmp)
		})
	}
}

// Sizes whose sum passes the largest int64 and comes back under the limit.
func TestCheck_SizesDoNotOverflow(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"a": "x", "b": "x", "c": "x", "d": "x"})
	var files []entry
	for _, name := range []string{"a", "b", "c", "d"} {
		files = append(files, entry{path: name, size: 1 << 62})
	}
	require.ErrorContains(t, check(root, files, DefaultMaxMiB), "over the limit of 1024 MiB")
	files[0].size, files[1].size = 1, math.MaxInt64
	require.ErrorContains(t, check(root, files, DefaultMaxMiB), "over the limit of 1024 MiB")
}

// A file may grow between the walk, which adds up its size, and the commit.
func TestTake_AFileThatGrowsAfterItIsListed(t *testing.T) {
	root := folder(t, map[string]string{"grows": "x"})
	g, err := findGit(t.Context(), t.TempDir(), root)
	require.NoError(t, err)
	dir := t.TempDir()
	writeProgram(t, filepath.Join(dir, "git"), "#!/bin/sh\ncase \"$*\" in *' update-index '*) "+
		"head -c 2097152 /dev/zero >>'"+filepath.Join(root, "grows")+"';; esac\nexec "+g.bin+" \"$@\"\n")
	was := gitDirs
	t.Cleanup(func() { gitDirs = was })
	gitDirs = []string{dir}
	tmp := privateTMPDIR(t)

	_, err = Take(t.Context(), root, Options{MaxMiB: 1})
	var refusal *Refusal
	require.ErrorAs(t, err, &refusal)
	require.ErrorContains(t, err, "hold at least 2.0 MiB, over the limit of 1 MiB")
	requireEmpty(t, tmp)
}

func TestTake_Deadline(t *testing.T) {
	was := takeTimeout
	t.Cleanup(func() { takeTimeout = was })
	assert.Equal(t, 10*time.Minute, was)
	takeTimeout = time.Nanosecond
	tmp := privateTMPDIR(t)
	refused(t, folder(t, map[string]string{"a": "x"}), "packing the folder took longer than 1ns; leave files out with --exclude")
	requireEmpty(t, tmp)

	t.Run("a caller's own end is not a refusal", func(t *testing.T) {
		takeTimeout = was
		ctx, cancel := context.WithDeadline(t.Context(), time.Now())
		defer cancel()
		_, err := Take(ctx, folder(t, map[string]string{"a": "x"}), options())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var refusal *Refusal
		assert.NotErrorAs(t, err, &refusal)
	})
}

// The name of a listed file may stand for something else by the time it is opened.
func TestReadable_AChangedName(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"file": "x"})
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	require.NoError(t, os.Symlink("file", filepath.Join(root, "link")))
	require.NoError(t, readable(root, "file"))
	for name, want := range map[string]string{"pipe": `"pipe" changed while it was read`, "link": `cannot read the file "link"`} {
		done := make(chan error, 1)
		go func() { done <- readable(root, name) }()
		select {
		case err := <-done:
			require.ErrorContains(t, err, want)
		case <-time.After(30 * time.Second):
			t.Fatalf("opening %s blocks", name)
		}
	}
}

// A name may turn into a link between the walk and the commit: the tree says what it is.
func TestCommit_LinkModeAndTargetComeFromTheTree(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"file": "x"})
	require.NoError(t, os.Symlink("../elsewhere", filepath.Join(root, "was-a-file")))
	tmp := t.TempDir()
	g, err := findGit(t.Context(), tmp, root)
	require.NoError(t, err)
	require.NoError(t, g.open(t.Context(), tmp, root))
	files := []entry{{path: "file", mode: 0o600}, {path: "was-a-file", mode: 0o600, size: 1}}
	_, err = g.commit(t.Context(), files)
	require.NoError(t, err)
	_, err = g.scan(t.Context(), files)
	require.NoError(t, err)
	assert.False(t, files[0].link)
	assert.True(t, files[1].link)
	assert.Equal(t, "../elsewhere", files[1].target)
	assert.True(t, pointsOutside(files[1]))
}

// Where the filesystem folds case, git init tells the repository to ignore it; an ignore rule must not.
func TestTake_IgnoreRulesKeepTheirCase(t *testing.T) {
	t.Parallel()
	s := take(t, folder(t, map[string]string{".gitignore": "A.LOG\nBuild/\n", "a.log": "x", "build/f": "x"}))
	assert.Equal(t, []string{".gitignore", "a.log", "build/f"}, paths(s))
}

// git protects against names that HFS+ takes for .git by default on macOS only. The repository is told not
// to, so that the setting is what refuses the name on every system.
func TestCommit_RefusesAnHFSNameForDotGit(t *testing.T) {
	t.Parallel()
	const name = ".g\u200cit"
	root := folder(t, map[string]string{name + "/x": "x"})
	tmp := t.TempDir()
	g, err := findGit(t.Context(), tmp, root)
	require.NoError(t, err)
	require.NoError(t, g.open(t.Context(), tmp, root))
	_, err = g.output(t.Context(), nil, "config", "core.protectHFS", "false")
	require.NoError(t, err)
	_, err = g.commit(t.Context(), []entry{{path: name + "/x", mode: 0o600}})
	require.Error(t, err)
}

// deltas packs the snapshot and counts the objects that git stored as deltas.
func deltas(t *testing.T, s *Snapshot) int {
	t.Helper()
	written, err := s.pack(t.Context())
	require.NoError(t, err)
	// A directory for each call, so that index-pack never meets the index of an earlier pack.
	stem := filepath.Join(t.TempDir(), "sent")
	require.NoError(t, os.Rename(written, stem+".pack"))
	_, err = s.git.output(t.Context(), nil, "index-pack", stem+".pack")
	require.NoError(t, err)
	listed, err := s.git.output(t.Context(), nil, "verify-pack", "-v", stem+".idx")
	require.NoError(t, err)
	n := 0
	for line := range strings.SplitSeq(string(listed), "\n") {
		if len(strings.Fields(line)) == 7 {
			n++
		}
	}
	return n
}

// withoutPackSetting takes one of packSettings away until the test ends.
func withoutPackSetting(t *testing.T, name string) {
	t.Helper()
	settings := packSettings
	t.Cleanup(func() { packSettings = settings })
	i := slices.Index(settings, name)
	require.GreaterOrEqual(t, i, 0)
	packSettings = slices.Delete(slices.Clone(settings), i, i+1)
}

// The store refuses a pack that holds a delta (has_delta): packSettings are what keep this command from
// sending one.
func TestTake_PackingSettings(t *testing.T) {
	// Files that differ in a few bytes, small and large, and two directories that differ in one file: git
	// would pack one of each pair as a delta of the other.
	random := make([]byte, 2<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(random)
	other := slices.Clone(random)
	other[100] ^= 1
	text := strings.Repeat("a line that both files hold\n", 100)
	files := map[string]string{"one": string(random), "two": string(other), "small": text + "1\n", "alike": text + "2\n"}
	for i := range 20 {
		name := fmt.Sprintf("file-%02d", i)
		files["a/"+name], files["b/"+name] = name, name
	}
	files["b/file-19"] = "another"
	root := folder(t, files)
	s := take(t, root)
	assert.Zero(t, deltas(t, s))

	t.Run("large files are staged into one pack", func(t *testing.T) {
		if !s.git.batches {
			t.Skip("this git writes a pack for each file")
		}
		counts, err := s.git.output(t.Context(), nil, "count-objects", "-v")
		require.NoError(t, err)
		assert.Contains(t, string(counts), "packs: 1\n")
	})
	t.Run("without a window git makes deltas", func(t *testing.T) {
		withoutPackSetting(t, "--window=0")
		assert.Positive(t, deltas(t, s), "the files are ones git would pack as a delta")
	})
	t.Run("a delta that the repository holds is not carried over", func(t *testing.T) {
		stored := take(t, root)
		_, err := stored.git.output(t.Context(), nil, "repack", "-a", "-d", "-f", "-q")
		require.NoError(t, err)
		assert.Zero(t, deltas(t, stored))
		withoutPackSetting(t, "--no-reuse-delta")
		assert.Positive(t, deltas(t, stored), "the repository holds deltas")
	})
	// A git before 2.37 stages each file by itself, without the threshold of 1 that batches them.
	t.Run("no delta without batching", func(t *testing.T) {
		old := t.TempDir()
		writeProgram(t, filepath.Join(old, "git"), "#!/bin/sh\ncase \"$*\" in *' version') echo git version 2.36.0;; "+
			"*) exec "+s.git.bin+" \"$@\";; esac\n")
		dirs := gitDirs
		t.Cleanup(func() { gitDirs = dirs })
		gitDirs = []string{old}
		without := take(t, root)
		require.False(t, without.git.batches)
		assert.Equal(t, s.Commit, without.Commit)
		assert.Zero(t, deltas(t, without))
		// The two large files are streamed into packs, not held whole and written as loose objects.
		counts, err := without.git.output(t.Context(), nil, "count-objects", "-v")
		require.NoError(t, err)
		assert.Contains(t, string(counts), "in-pack: 2\n")
	})
}

func TestCheckPaths(t *testing.T) {
	t.Parallel()
	long := func(bytes int) string { return "top/" + strings.Repeat("a", bytes-4) }
	require.NoError(t, checkPaths([]entry{{path: long(4095)}}))
	const way = "; rename it, or leave it or a directory above it out with --exclude"
	for _, tc := range []struct {
		name, want string
		file       entry
	}{
		{"one byte over", `the path "top/` + strings.Repeat("a", 56) + "..." + strings.Repeat("a", 60) +
			`" is 4096 bytes, over the limit of 4095` + way, entry{path: long(4096)}},
		{"bytes count, and no character is cut", `the path "x` + strings.Repeat("é", 29) + "..." +
			strings.Repeat("é", 30) + `" is 4097 bytes, over the limit of 4095` + way, entry{path: "x" + strings.Repeat("é", 2048)}},
		{"a name this computer cannot open", `the path "deep" is 4 bytes, more than this computer can open` + way,
			entry{path: "deep", long: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPaths([]entry{{path: "short"}, tc.file})
			var refusal *Refusal
			require.ErrorAs(t, err, &refusal)
			assert.EqualError(t, err, tc.want)
		})
	}
}

// A tree can hold paths that no call can name whole. It is built one directory at a time.
func TestTake_APathTooLongToOpen(t *testing.T) {
	t.Parallel()
	root := folder(t, map[string]string{"keep": "x"})
	name, file := strings.Repeat("d", 200), strings.Repeat("f", 250)
	dir, err := os.OpenRoot(root)
	require.NoError(t, err)
	for range 22 {
		require.NoError(t, dir.Mkdir(name, 0o700))
		below, err := dir.OpenRoot(name)
		require.NoError(t, err)
		require.NoError(t, dir.Close())
		dir = below
		f, err := dir.Create(file)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	require.NoError(t, dir.Close())

	refused(t, root, "rename it, or leave it or a directory above it out with --exclude")
	assert.Equal(t, []string{"keep"}, paths(take(t, root, name)))
	assert.Equal(t, []string{name + "/" + file, "keep"}, paths(take(t, root, name+"/"+name)))
}

// aged sets the last change of each path below dir to two hours ago.
func aged(t *testing.T, dir string, paths ...string) {
	t.Helper()
	then := time.Now().Add(-2 * staleAge)
	for _, p := range paths {
		require.NoError(t, os.Chtimes(filepath.Join(dir, p), then, then))
	}
}

func TestSweep(t *testing.T) {
	t.Parallel()
	const stale, fresh = tmpPrefix + "1111", tmpPrefix + "2222"
	mine := os.Geteuid()
	// Everything is older than later, so what stays under it stays for what it is, not for its age.
	later := time.Now().Add(staleAge)
	hourAgo := time.Now().Add(-staleAge)

	for _, tc := range []struct {
		name   string
		files  []string // made below the temporary directory, each with its directories
		links  map[string]string
		old    []string
		before time.Time
		uid    int
		gone   []string
		kept   []string
	}{
		{
			name: "an old directory with all it holds", files: []string{stale + "/repo/.git/objects/ab/cd", stale + "/pack"},
			old: []string{stale}, before: hourAgo, uid: mine, gone: []string{stale},
		},
		{name: "a fresh directory", files: []string{fresh + "/pack"}, before: hourAgo, uid: mine, kept: []string{fresh + "/pack"}},
		{
			name: "a link of that name, and its target", files: []string{"target/a"},
			links: map[string]string{tmpPrefix + "3333": "target"}, before: later, uid: mine,
			kept: []string{tmpPrefix + "3333", "target/a"},
		},
		{name: "a file of that name", files: []string{tmpPrefix + "4444"}, before: later, uid: mine, kept: []string{tmpPrefix + "4444"}},
		{
			name: "a name no run makes", before: later, uid: mine,
			files: []string{"other-1111/a", "drydock-snapshot/a", "x-" + stale + "/a", tmpPrefix + "demo/a", tmpPrefix + "12x/a", tmpPrefix + "/a", stale + ".bak/a"},
			kept:  []string{"other-1111/a", "drydock-snapshot/a", "x-" + stale + "/a", tmpPrefix + "demo/a", tmpPrefix + "12x/a", tmpPrefix + "/a", stale + ".bak/a"},
		},
		{name: "one inside a subdirectory", files: []string{"sub/" + stale + "/a"}, before: later, uid: mine, kept: []string{"sub/" + stale + "/a"}},
		{name: "a directory of another user", files: []string{stale + "/a"}, before: later, uid: mine + 1, kept: []string{stale + "/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			for _, f := range tc.files {
				write(t, tmp, map[string]string{f: "x"})
			}
			for link, target := range tc.links {
				require.NoError(t, os.Symlink(target, filepath.Join(tmp, link)))
			}
			aged(t, tmp, tc.old...)
			sweep(tmp, lstat(t, tmp), tc.before, tc.uid)
			for _, p := range tc.gone {
				assert.NoDirExists(t, filepath.Join(tmp, p))
			}
			for _, p := range tc.kept {
				_, err := os.Lstat(filepath.Join(tmp, p))
				assert.NoError(t, err, p)
			}
		})
	}
}

func TestSweep_WhatItCannotReachIsLeftAlone(t *testing.T) {
	t.Parallel()
	skipAsRoot(t)
	t.Run("an entry that cannot be removed does not stop the others", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		stuck, other := tmpPrefix+"1", tmpPrefix+"2"
		write(t, tmp, map[string]string{stuck + "/shut/a": "x", stuck + "/b": "x", other + "/a": "x"})
		shut := filepath.Join(tmp, stuck, "shut")
		require.NoError(t, os.Chmod(shut, 0o500))                      //nolint:gosec // a directory nothing can be removed from
		t.Cleanup(func() { assert.NoError(t, os.Chmod(shut, 0o700)) }) //nolint:gosec // so the test can clean up
		aged(t, tmp, stuck, other)
		sweep(tmp, lstat(t, tmp), time.Now().Add(-staleAge), os.Geteuid())
		assert.FileExists(t, filepath.Join(shut, "a"))
		assert.NoFileExists(t, filepath.Join(tmp, stuck, "b"))
		assert.NoDirExists(t, filepath.Join(tmp, other))
	})
	t.Run("a temporary directory that is not there", func(t *testing.T) {
		t.Parallel()
		tmp := filepath.Join(t.TempDir(), "absent")
		sweep(tmp, lstat(t, t.TempDir()), time.Now(), os.Geteuid())
		assert.NoDirExists(t, tmp)
	})
}

// A directory that took the name after the check is not the one that was checked.
func TestRemoveChecked_AnotherDirectoryUnderTheName(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	const name = tmpPrefix + "7"
	write(t, tmp, map[string]string{name + "/first": "x", "second/kept": "x"})
	root, err := os.OpenRoot(tmp)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	checked, err := root.Lstat(name)
	require.NoError(t, err)
	require.NoError(t, root.Rename(name, "moved"))
	for _, tc := range []struct {
		name    string
		replace func() error
	}{
		{"another directory", func() error { return root.Rename("second", name) }},
		{"a link to another directory", func() error {
			if err := root.Rename(name, "second"); err != nil {
				return err
			}
			return root.Symlink("second", name)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.replace())
			removeChecked(root, name, checked)
			assert.FileExists(t, filepath.Join(tmp, name, "kept"))
			assert.FileExists(t, filepath.Join(tmp, "moved", "first"))
		})
	}
}

func lstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return info
}

// A directory that took the path after the check is not the one that was checked, so nothing in it is removed.
func TestSweep_AnotherDirectoryUnderThePath(t *testing.T) {
	t.Parallel()
	const stale = tmpPrefix + "9"
	for _, tc := range []struct {
		name    string
		replace func(other, path string) error
		removed bool
	}{
		{name: "nothing takes it", removed: true},
		{name: "another directory", replace: os.Rename},
		{name: "a link to another directory", replace: os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			dir, other := filepath.Join(tmp, "dir"), filepath.Join(tmp, "other")
			for _, d := range []string{dir, other} {
				write(t, d, map[string]string{stale + "/a": "x"})
				aged(t, d, stale)
			}
			checked, left := lstat(t, dir), filepath.Join(dir, stale, "a")
			if tc.replace != nil {
				require.NoError(t, os.Rename(dir, filepath.Join(tmp, "moved")))
				require.NoError(t, tc.replace(other, dir))
			}
			sweep(dir, checked, time.Now().Add(-staleAge), os.Geteuid())
			if tc.removed {
				assert.NoFileExists(t, left)
				return
			}
			assert.FileExists(t, left)
			assert.FileExists(t, filepath.Join(tmp, "moved", stale, "a"))
		})
	}
}

// A run removes what killed runs left, once it is an hour old.
func TestTake_SweepsItsOwnDirectory(t *testing.T) {
	tmp := privateTMPDIR(t)
	parent := parentOf(tmp)
	old, young := tmpPrefix+"1", tmpPrefix+"2"
	write(t, parent, map[string]string{old + "/a": "x", young + "/a": "x"})
	for name, age := range map[string]time.Duration{old: staleAge + time.Minute, young: staleAge - time.Minute} {
		then := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(filepath.Join(parent, name), then, then))
	}
	take(t, folder(t, map[string]string{"a": "x"}))
	assert.NoDirExists(t, filepath.Join(parent, old))
	assert.DirExists(t, filepath.Join(parent, young))
}

// A run holds its copy for as long as it goes on, however old the directory looks.
func TestSweep_ARunningCopyStays(t *testing.T) {
	tmp := privateTMPDIR(t)
	root := folder(t, map[string]string{"a": "x"})
	s := take(t, root)
	require.NotNil(t, s.lock)
	require.Equal(t, parentOf(tmp), filepath.Dir(s.tmp))
	aged(t, parentOf(tmp), filepath.Base(s.tmp))

	take(t, root)
	assert.FileExists(t, filepath.Join(s.tmp, "repo", ".git", "HEAD"))

	require.NoError(t, s.lock.Close()) // as when a run ends and could not remove its copy
	take(t, root)
	assert.NoDirExists(t, s.tmp)
}

// Another run may take a copy's lock only once the copy is gone, so that it never removes one that is still
// being removed.
func TestClose_RemovesThenReleases(t *testing.T) {
	tmp := privateTMPDIR(t)
	s := take(t, folder(t, map[string]string{"a": "x"}))
	// Enough files that the removal takes far longer than one try of the lock.
	for i := range 4000 {
		require.NoError(t, os.WriteFile(filepath.Join(s.tmp, strconv.Itoa(i)), nil, 0o600))
	}
	other, err := os.Open(s.tmp)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, other.Close()) })
	require.Error(t, lock(other), "the run holds it")

	trying, atRelease := make(chan struct{}), make(chan error, 1)
	go func() {
		close(trying)
		for deadline := time.Now().Add(time.Minute); lock(other) != nil && time.Now().Before(deadline); {
			runtime.Gosched()
		}
		_, err := os.Lstat(s.tmp)
		atRelease <- err
	}()
	<-trying
	require.NoError(t, s.Close())
	require.ErrorIs(t, <-atRelease, os.ErrNotExist, "the copy was there when its lock came free")

	requireEmpty(t, tmp)
	info, err := os.Lstat(parentOf(tmp))
	require.NoError(t, err, "the directory of the copies stays")
	assert.Equal(t, os.ModeDir|0o700, info.Mode())
	assert.ErrorIs(t, s.lock.Close(), os.ErrClosed)
}

func TestTake_RefusesADirectoryThatIsNotPrivate(t *testing.T) {
	const left = tmpPrefix + "1"
	// inside makes parent as a directory with a mode, with an old copy in it.
	inside := func(mode os.FileMode) func(t *testing.T, parent string) string {
		return func(t *testing.T, parent string) string {
			t.Helper()
			write(t, parent, map[string]string{left + "/a": "x"})
			aged(t, parent, left)
			require.NoError(t, os.Chmod(parent, mode))
			return filepath.Join(parent, left, "a")
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, parent string) string // returns a file that has to stay
	}{
		{"writable by its group", inside(0o770)},
		{"writable by others", inside(0o702)},
		{"a link to a private directory", func(t *testing.T, parent string) string {
			t.Helper()
			target := t.TempDir()
			kept := inside(0o700)(t, target)
			require.NoError(t, os.Symlink(target, parent))
			return kept
		}},
		{"a link to nothing", func(t *testing.T, parent string) string {
			t.Helper()
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "absent"), parent))
			return parent
		}},
		{"a file", func(t *testing.T, parent string) string {
			t.Helper()
			require.NoError(t, os.WriteFile(parent, []byte("x"), 0o600))
			return parent
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			parent := parentOf(tmp)
			kept := tc.prepare(t, parent)
			before, err := os.Lstat(parent)
			require.NoError(t, err)
			refused(t, folder(t, map[string]string{"a": "x"}), quote(parent)+" must be a directory, not a link")
			after, err := os.Lstat(parent)
			require.NoError(t, err)
			assert.Equal(t, before.Mode(), after.Mode())
			assert.True(t, os.SameFile(before, after))
			_, err = os.Lstat(kept)
			assert.NoError(t, err)
		})
	}
}

func TestPrivateDir(t *testing.T) {
	t.Parallel()
	mine := os.Geteuid()
	for _, tc := range []struct {
		name    string
		path    string // below a fresh directory
		mode    os.FileMode
		uid     int
		refused bool
		fails   bool
	}{
		{name: "one that is not there", path: "d", uid: mine},
		{name: "one that others can read", path: "d", mode: 0o755, uid: mine},
		{name: "one of another user", path: "d", mode: 0o700, uid: mine + 1, refused: true},
		{name: "one that cannot be made", path: "absent/d", uid: mine, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), filepath.FromSlash(tc.path))
			if tc.mode != 0 {
				require.NoError(t, os.Mkdir(dir, 0o700))
				require.NoError(t, os.Chmod(dir, tc.mode))
			}
			info, err := privateDir(dir, tc.uid)
			var refusal *Refusal
			switch {
			case tc.refused:
				require.ErrorAs(t, err, &refusal)
			case tc.fails:
				require.ErrorIs(t, err, os.ErrNotExist)
				assert.NotErrorAs(t, err, &refusal)
			default:
				require.NoError(t, err)
				assert.True(t, info.IsDir())
				assert.Zero(t, info.Mode().Perm()&0o022)
			}
		})
	}
}

func TestPrivateDir_MadeByTwoRunsAtOnce(t *testing.T) {
	t.Parallel()
	for range 50 {
		dir := filepath.Join(t.TempDir(), "d")
		errs := make([]error, 8)
		start := make(chan struct{})
		var all sync.WaitGroup
		for i := range errs {
			all.Go(func() {
				<-start
				_, errs[i] = privateDir(dir, os.Geteuid())
			})
		}
		close(start)
		all.Wait()
		require.NoError(t, errors.Join(errs...))
	}
}

func TestTake_RefusesAFolderAmongTheCopies(t *testing.T) {
	const copyName = tmpPrefix + "12"
	for _, tc := range []struct {
		name string
		path string // the folder that is named, below the directory of the copies
		link bool
	}{
		{"the directory of the copies", ".", false},
		{"a folder named as a copy is", copyName, false},
		{"a folder further down", copyName + "/project", false},
		{"a folder of another name", "mine", false},
		{"a link to one", copyName, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := privateTMPDIR(t)
			parent := parentOf(tmp)
			write(t, parent, map[string]string{copyName + "/project/a": "x", "mine/a": "x"})
			aged(t, parent, copyName, "mine")
			named := filepath.Join(parent, filepath.FromSlash(tc.path))
			if tc.link {
				link := filepath.Join(t.TempDir(), "l")
				require.NoError(t, os.Symlink(named, link))
				named = link
			}
			refused(t, named, "where drydock-snapshot keeps its copies")
			assert.FileExists(t, filepath.Join(parent, copyName, "project", "a"))
			assert.FileExists(t, filepath.Join(parent, "mine", "a"))
		})
	}
}

func TestHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dir string) string
		held    bool
	}{
		{"a directory nobody holds", func(_ *testing.T, dir string) string { return dir }, true},
		{"one that is held already", func(t *testing.T, dir string) string {
			t.Helper()
			first := hold(dir)
			require.NotNil(t, first)
			t.Cleanup(func() { assert.NoError(t, first.Close()) })
			return dir
		}, false},
		{"one that is not there", func(_ *testing.T, dir string) string { return filepath.Join(dir, "absent") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := hold(tc.prepare(t, t.TempDir()))
			assert.Equal(t, tc.held, got != nil)
			if got != nil {
				assert.NoError(t, got.Close())
			}
		})
	}
}

// A program that a run starts, as git is, does not keep the lock once the run has let go of it.
func TestHold_AStartedProgramDoesNotKeepTheLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first := hold(dir)
	require.NotNil(t, first)
	child := exec.CommandContext(t.Context(), "/bin/sleep", "600")
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		assert.NoError(t, child.Process.Kill())
		_ = child.Wait()
	})
	require.NoError(t, first.Close())
	// A program that another test is starting has every descriptor until it is running, so the lock can take a
	// moment to come free. The one started here would keep it for as long as it runs.
	require.Eventually(t, func() bool {
		second := hold(dir)
		if second == nil {
			return false
		}
		return second.Close() == nil
	}, 10*time.Second, 10*time.Millisecond)
}

func TestSweep_AtTheSameTime(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	var copies []string
	for i := range 50 {
		name := tmpPrefix + strconv.Itoa(i)
		write(t, tmp, map[string]string{name + "/repo/a": "x", name + "/repo/b": "x", name + "/pack": "x"})
		copies = append(copies, name)
	}
	aged(t, tmp, copies...)
	checked := lstat(t, tmp)
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() { sweep(tmp, checked, time.Now().Add(-staleAge), os.Geteuid()) })
	}
	all.Wait()
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left)
}

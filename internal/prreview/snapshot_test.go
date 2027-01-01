package prreview

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gitFixture struct {
	dir      string
	criteria string
}

func fixture(t *testing.T, format string, bare bool) gitFixture {
	t.Helper()
	g := gitFixture{dir: t.TempDir(), criteria: filepath.Join(t.TempDir(), "criteria.txt")}
	init := []string{"init", "--quiet", "--template=", "--object-format=" + format}
	if bare {
		init = append(init, "--bare")
	}
	g.git(t, "", init...)
	require.NoError(t, os.WriteFile(g.criteria, []byte("Check error handling.\n"), 0o600))
	return g
}

func (g gitFixture) git(t *testing.T, input string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...) //nolint:gosec // Test commands act only on synthetic Git objects in a temporary directory.
	cmd.Dir = g.dir
	cmd.Env = []string{"LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	cmd.Stdin = strings.NewReader(input)
	data, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s: %s", args, data)
	return strings.TrimSpace(string(data))
}

type fixtureFile struct {
	name string
	text string
	mode string
}

func (g gitFixture) commit(t *testing.T, parent string, files ...fixtureFile) string {
	t.Helper()
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b fixtureFile) int { return strings.Compare(a.name, b.name) })
	var entries strings.Builder
	for _, file := range files {
		mode := file.mode
		if mode == "" {
			mode = "100644"
		}
		sha := g.git(t, file.text, "hash-object", "-w", "--stdin")
		fmt.Fprintf(&entries, "%s blob %s\t%s\n", mode, sha, file.name)
	}
	tree := g.git(t, entries.String(), "mktree")
	message := "tree " + tree + "\n"
	if parent != "" {
		message += "parent " + parent + "\n"
	}
	message += "author Test <test@example.invalid> 1 +0000\ncommitter Test <test@example.invalid> 1 +0000\n\nFixture\n"
	return g.git(t, message, "hash-object", "-w", "-t", "commit", "--stdin")
}

func TestPrepareUsesOnlySelectedObjects(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	base := g.commit(t, "", fixtureFile{name: "service.go", text: "old\nline\n"},
		fixtureFile{name: "ignored.md", text: "unchosen base"})
	head := g.commit(t, base, fixtureFile{name: "service.go", text: "first\nline"},
		fixtureFile{name: "added.md", text: "added"},
		fixtureFile{name: "ignored.md", text: "unchosen head"})
	require.NoError(t, os.WriteFile(filepath.Join(g.dir, "service.go"), []byte("dirty content"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(g.dir, ".gitattributes"), []byte("* diff=alternate\n"), 0o600))
	require.NoError(t, os.Symlink("service.go", filepath.Join(g.dir, "added.md")))
	g.git(t, "", "config", "diff.external", "command-should-not-run")
	g.git(t, "", "config", "diff.alternate.textconv", "command-should-not-run")
	inputPaths := []string{"service.go", "added.md"}
	first, err := Prepare(g.dir, base, head, g.criteria, inputPaths)
	require.NoError(t, err)
	second, err := Prepare(g.dir, base, head, g.criteria, []string{"added.md", "service.go"})
	require.NoError(t, err)
	prompt, err := first.Prompt()
	require.NoError(t, err)
	again, err := second.Prompt()
	require.NoError(t, err)
	assert.Equal(t, prompt, again)
	var input reviewInput
	require.NoError(t, json.Unmarshal([]byte(prompt), &input))
	assert.Equal(t, base, input.Base)
	assert.Equal(t, head, input.Head)
	require.Len(t, input.Files, 2)
	assert.Equal(t, "added.md", input.Files[0].Path)
	assert.Equal(t, "1 | first\n2 | line\n", input.Files[1].Lines)
	assert.Equal(t, []string{"service.go", "added.md"}, inputPaths)
	assert.Equal(t, map[string]int{"service.go": 2, "added.md": 1}, first.Paths)
	for _, want := range []string{base, head, "Check error handling.", "diff --git a/service.go b/service.go",
		"-old", "+first", "1 | first", "2 | line", "1 | added"} {
		assert.Contains(t, prompt, want)
	}
	for _, unwanted := range []string{"unchosen", "dirty content", "alternate", "command-should-not-run"} {
		assert.NotContains(t, prompt, unwanted)
	}
}

func TestPrepareSupportsGitLayouts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		format string
		bare   bool
		linked bool
	}{
		{name: "bare", format: "sha1", bare: true},
		{name: "sha256", format: "sha256"},
		{name: "linked", format: "sha1", linked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := fixture(t, tt.format, tt.bare)
			base := g.commit(t, "", fixtureFile{name: "file.txt", text: "first\n"})
			head := g.commit(t, base, fixtureFile{name: "file.txt", text: "last\n\n"})
			repo := g.dir
			if tt.linked {
				repo = filepath.Join(t.TempDir(), "checkout")
				g.git(t, "", "worktree", "add", "--quiet", "--detach", repo, head)
			}
			snapshot, err := Prepare(repo, base, head, g.criteria, []string{"file.txt"})
			require.NoError(t, err)
			assert.Equal(t, map[string]int{"file.txt": 2}, snapshot.Paths)
		})
	}
}

func TestPrepareRejectsUnsafeSelection(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	base := g.commit(t, "", fixtureFile{name: "deleted.txt", text: "old"},
		fixtureFile{name: "before.txt", text: "base binary\000"})
	head := g.commit(t, base, fixtureFile{name: "ok.txt", text: "ok"},
		fixtureFile{name: "before.txt", text: "now text"},
		fixtureFile{name: "binary.txt", text: "binary\000"},
		fixtureFile{name: "encoding.txt", text: "\xff"},
		fixtureFile{name: "link.txt", text: "ok.txt", mode: "120000"},
		fixtureFile{name: "large.txt", text: strings.Repeat("a", maxBlobBytes+1)})
	blob := g.git(t, "text", "hash-object", "-w", "--stdin")
	for _, tt := range []struct {
		name  string
		base  string
		paths []string
		match string
	}{
		{name: "branch", base: "HEAD", paths: []string{"ok.txt"}, match: "full lowercase"},
		{name: "short", base: base[:12], paths: []string{"ok.txt"}, match: "full lowercase"},
		{name: "uppercase", base: strings.ToUpper(base), paths: []string{"ok.txt"}, match: "full lowercase"},
		{name: "not a commit", base: blob, paths: []string{"ok.txt"}, match: "not a commit"},
		{name: "missing object", base: strings.Repeat("0", len(base)), paths: []string{"ok.txt"}, match: "read commit"},
		{name: "empty selection", match: "explicit paths"},
		{name: "many paths", paths: make([]string, maxPaths+1), match: "explicit paths"},
		{name: "repeat", paths: []string{"ok.txt", "ok.txt"}, match: "is repeated"},
		{name: "unsafe absolute", paths: []string{"/file.txt"}, match: "safe repo-relative"},
		{name: "unsafe traversal", paths: []string{"../file.txt"}, match: "safe repo-relative"},
		{name: "unsafe pathspec", paths: []string{":(glob)*"}, match: "safe repo-relative"},
		{name: "unsafe env", paths: []string{"directory/.env.local"}, match: "safe repo-relative"},
		{name: "unsafe kube", paths: []string{".kube/config"}, match: "safe repo-relative"},
		{name: "unsafe key", paths: []string{"key.pem"}, match: "safe repo-relative"},
		{name: "literal wildcard", paths: []string{"*.txt"}, match: "absent from HEAD"},
		{name: "deleted", paths: []string{"deleted.txt"}, match: "absent from HEAD"},
		{name: "link", paths: []string{"link.txt"}, match: "not a regular file"},
		{name: "binary", paths: []string{"binary.txt"}, match: "plain UTF-8"},
		{name: "binary in base", paths: []string{"before.txt"}, match: "plain UTF-8"},
		{name: "invalid encoding", paths: []string{"encoding.txt"}, match: "plain UTF-8"},
		{name: "oversized", paths: []string{"large.txt"}, match: "source byte limit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selectedBase := tt.base
			if selectedBase == "" {
				selectedBase = base
			}
			_, err := Prepare(g.dir, selectedBase, head, g.criteria, tt.paths)
			assert.ErrorContains(t, err, tt.match)
		})
	}
}

func TestPrepareBoundsEntireInput(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	empty := g.commit(t, "")
	largeLine := strings.Repeat("q", maxBlobBytes)
	big := g.commit(t, empty, fixtureFile{name: "one.txt", text: largeLine},
		fixtureFile{name: "two.txt", text: largeLine},
		fixtureFile{name: "three.txt", text: largeLine},
		fixtureFile{name: "four.txt", text: "extra"})
	for _, tt := range []struct {
		name  string
		base  string
		paths []string
		match string
	}{
		{name: "source bound", base: empty, paths: []string{"one.txt", "two.txt", "three.txt", "four.txt"}, match: "source byte limit"},
		{name: "diff bound", base: empty, paths: []string{"one.txt", "two.txt"}, match: "git diff exceeded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Prepare(g.dir, tt.base, big, g.criteria, tt.paths)
			assert.ErrorContains(t, err, tt.match)
		})
	}
	verbose := g.commit(t, empty, fixtureFile{name: "lines.txt", text: strings.Repeat("\n", maxBlobBytes)})
	_, err := Prepare(g.dir, verbose, verbose, g.criteria, []string{"lines.txt"})
	assert.ErrorContains(t, err, "prompt exceeds")
}

func TestCriteriaFileRules(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, tt := range []struct {
		name  string
		data  string
		match string
	}{
		{name: "empty", data: "\t\n", match: "nonempty"},
		{name: "binary", data: "\000", match: "plain UTF-8"},
		{name: "oversized", data: strings.Repeat("q", maxCriteriaBytes+1), match: "byte limit"},
		{name: "private key marker", data: "-----BEGIN " + "PRIVATE KEY-----\n", match: "private key material"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			name := filepath.Join(dir, "criteria.txt")
			require.NoError(t, os.WriteFile(name, []byte(tt.data), 0o600))
			_, err := readCriteria(name)
			assert.ErrorContains(t, err, tt.match)
		})
	}
	_, err := readCriteria(filepath.Join(dir, "credentials"))
	require.ErrorContains(t, err, "reserved for credentials")
	_, err = readCriteria("")
	require.ErrorContains(t, err, "required")
	_, err = readCriteria(dir)
	require.ErrorContains(t, err, "regular file")
	target := filepath.Join(dir, "criteria.txt")
	require.NoError(t, os.WriteFile(target, []byte("review these files"), 0o600))
	link := filepath.Join(dir, "linked.txt")
	require.NoError(t, os.Symlink("criteria.txt", link))
	_, err = readCriteria(link)
	require.ErrorContains(t, err, "openat")
	linkDir := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, os.Symlink(dir, linkDir))
	_, err = readCriteria(filepath.Join(linkDir, "criteria.txt"))
	assert.ErrorContains(t, err, "symlinks")
}

// commitNested commits files whose names contain directories, which mktree in commit cannot express.
func (g gitFixture) commitNested(t *testing.T, parent string, files ...fixtureFile) string {
	t.Helper()
	g.git(t, "", "read-tree", "--empty")
	for _, file := range files {
		sha := g.git(t, file.text, "hash-object", "-w", "--stdin")
		g.git(t, "", "update-index", "--add", "--cacheinfo", "100644,"+sha+","+file.name)
	}
	tree := g.git(t, "", "write-tree")
	message := "tree " + tree + "\n"
	if parent != "" {
		message += "parent " + parent + "\n"
	}
	message += "author Test <test@example.invalid> 1 +0000\ncommitter Test <test@example.invalid> 1 +0000\n\nFixture\n"
	return g.git(t, message, "hash-object", "-w", "-t", "commit", "--stdin")
}

func TestPrepareDrydockConfigSelection(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	base := g.commitNested(t, "")
	head := g.commitNested(t, base,
		fixtureFile{name: ".config/drydock/values.yaml", text: "synthetic"},
		fixtureFile{name: "sub/.config/drydock/nested/values.yaml", text: "synthetic"},
		fixtureFile{name: ".Config/Drydock/values.yaml", text: "synthetic"},
		fixtureFile{name: ".config/other/ok.txt", text: "ok"},
		fixtureFile{name: ".config/drydockish/ok.txt", text: "ok"},
		fixtureFile{name: "drydock/.config/ok.txt", text: "ok"},
		fixtureFile{name: "config/drydock/ok.txt", text: "ok"},
		fixtureFile{name: "ok.txt", text: "ok"})
	for _, tt := range []struct {
		name  string
		paths []string
		match string
	}{
		{name: "top level", paths: []string{".config/drydock/values.yaml"}, match: ".config/drydock directory"},
		{name: "nested directory", paths: []string{"sub/.config/drydock/nested/values.yaml"}, match: ".config/drydock directory"},
		{name: "other case", paths: []string{".Config/Drydock/values.yaml"}, match: ".config/drydock directory"},
		{name: "file named like the directory", paths: []string{".config/drydock"}, match: ".config/drydock directory"},
		{name: "mixed with ordinary file", paths: []string{"ok.txt", ".config/drydock/values.yaml"}, match: ".config/drydock directory"},
		{name: "dot segment", paths: []string{"./.config/drydock/values.yaml"}, match: "safe repo-relative"},
		{name: "double separator", paths: []string{".config//drydock/values.yaml"}, match: "safe repo-relative"},
		{name: "parent segment", paths: []string{".config/other/../drydock/values.yaml"}, match: "safe repo-relative"},
		{name: "backslash", paths: []string{".config\\drydock\\values.yaml"}, match: "safe repo-relative"},
		{name: "other config directory", paths: []string{".config/other/ok.txt"}},
		{name: "similar directory name", paths: []string{".config/drydockish/ok.txt"}},
		{name: "reversed names", paths: []string{"drydock/.config/ok.txt"}},
		{name: "without leading dot", paths: []string{"config/drydock/ok.txt"}},
		{name: "ordinary file", paths: []string{"ok.txt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshot, err := Prepare(g.dir, base, head, g.criteria, tt.paths)
			if tt.match != "" {
				assert.ErrorContains(t, err, tt.match)
				return
			}
			require.NoError(t, err)
			assert.Len(t, snapshot.Paths, len(tt.paths))
		})
	}
}

func TestCriteriaRejectsDrydockConfigDirectory(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{".config/drydock/sub", "nested/.config/drydock", ".config/other", ".config/drydockish"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(home, dir, "criteria.txt"), []byte("Check error handling.\n"), 0o600))
	}
	t.Chdir(home)
	for _, tt := range []struct {
		name string
		file string
		deny bool
	}{
		{name: "top level", file: filepath.Join(home, ".config/drydock/criteria.txt"), deny: true},
		{name: "nested directory", file: filepath.Join(home, ".config/drydock/sub/criteria.txt"), deny: true},
		{name: "under another directory", file: filepath.Join(home, "nested/.config/drydock/criteria.txt"), deny: true},
		{name: "relative", file: ".config/drydock/criteria.txt", deny: true},
		{name: "parent segment", file: filepath.Join(home, ".config/other/../drydock/criteria.txt"), deny: true},
		{name: "double separator", file: home + "/.config//drydock/criteria.txt", deny: true},
		{name: "dot segment", file: home + "/.config/drydock/./criteria.txt", deny: true},
		{name: "other case", file: filepath.Join(home, ".CONFIG/Drydock/criteria.txt"), deny: true},
		{name: "other config directory", file: filepath.Join(home, ".config/other/criteria.txt")},
		{name: "similar directory name", file: filepath.Join(home, ".config/drydockish/criteria.txt")},
		{name: "relative other directory", file: ".config/other/criteria.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCriteria(tt.file)
			if tt.deny {
				require.ErrorContains(t, err, ".config/drydock directory")
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "Check error handling.\n", got)
		})
	}
}

func TestPGPPrivateKeyBlocksAreRefused(t *testing.T) {
	t.Parallel()
	private := "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----\n"
	legacy := "-----BEGIN PGP " + "SECRET KEY BLOCK-----\n"
	public := "-----BEGIN PGP PUBLIC KEY BLOCK-----\n"
	const bom = "\uFEFF"
	for _, tt := range []struct {
		name string
		text string
		deny bool
	}{
		{name: "block", text: private, deny: true},
		{name: "indented in prose", text: "notes\n  " + private + "more", deny: true},
		{name: "carriage return", text: "notes\r\n" + strings.TrimSuffix(private, "\n") + "\r\n", deny: true},
		{name: "legacy secret block", text: legacy, deny: true},
		{name: "byte order mark", text: bom + private, deny: true},
		{name: "byte order mark before indentation", text: "notes\n" + bom + "  " + private, deny: true},
		{name: "byte order mark after indentation", text: "notes\n  " + bom + private, deny: true},
		{name: "byte order mark on legacy block", text: "notes\n" + bom + legacy, deny: true},
		{name: "byte order mark on public block", text: bom + public},
		{name: "public block", text: public},
		{name: "mentioned inline", text: "a " + strings.TrimSuffix(private, "\n") + " marker in prose\n"},
		{name: "legacy mentioned inline", text: "a " + strings.TrimSuffix(legacy, "\n") + " marker in prose\n"},
		{name: "byte order mark inline", text: "a " + bom + strings.TrimSuffix(private, "\n") + " marker in prose\n"},
		{name: "ordinary text", text: "no key here\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.deny, containsPrivateKey([]byte(tt.text)))

			criteria := filepath.Join(t.TempDir(), "criteria.txt")
			require.NoError(t, os.WriteFile(criteria, []byte("Check this.\n"+tt.text), 0o600))
			_, err := readCriteria(criteria)

			g := fixture(t, "sha1", false)
			base := g.commit(t, "")
			head := g.commit(t, base, fixtureFile{name: "notes.txt", text: tt.text})
			_, prepareErr := Prepare(g.dir, base, head, g.criteria, []string{"notes.txt"})
			if tt.deny {
				require.ErrorContains(t, err, "private key material")
				assert.ErrorContains(t, prepareErr, "private key material")
				return
			}
			require.NoError(t, err)
			require.NoError(t, prepareErr)
		})
	}
}

func TestCriteriaRejectsFilesystemFoldedConfigDirectory(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "drydock")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "criteria.txt"), []byte("Check error handling.\n"), 0o600))
	for _, dir := range []string{"caf\u00e9", ".config/dr\u00fcdock", ".con\u00e9fig/drydock"} {
		require.NoError(t, os.MkdirAll(filepath.Join(home, dir), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(home, dir, "criteria.txt"), []byte("Check error handling.\n"), 0o600))
	}

	t.Run("ligature spelling of config", func(t *testing.T) {
		folded := filepath.Join(home, ".con\uFB01g", "drydock", "criteria.txt")
		if _, err := os.Stat(folded); err != nil {
			t.Skipf("the filesystem does not fold the ligature spelling: %v", err)
		}
		got, err := readCriteria(folded)
		require.ErrorIs(t, err, errCriteriaInConfig)
		assert.Empty(t, got)
	})
	for _, tt := range []struct {
		name string
		file string
	}{
		{name: "ordinary directory", file: filepath.Join(home, "criteria.txt")},
		{name: "other non-ASCII directory", file: filepath.Join(home, "caf\u00e9", "criteria.txt")},
		{name: "non-ASCII drydock lookalike", file: filepath.Join(home, ".config", "dr\u00fcdock", "criteria.txt")},
		{name: "non-ASCII config lookalike", file: filepath.Join(home, ".con\u00e9fig", "drydock", "criteria.txt")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "ordinary directory" {
				require.NoError(t, os.WriteFile(tt.file, []byte("Check error handling.\n"), 0o600))
			}
			got, err := readCriteria(tt.file)
			require.NoError(t, err)
			assert.Equal(t, "Check error handling.\n", got)
		})
	}
}

func TestPrepareRefusesPathsUnderConfigRoot(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	files := []fixtureFile{
		{name: "values.yaml", text: "synthetic"},
		{name: "sub/x.yaml", text: "synthetic"},
		{name: "drydock/values.yaml", text: "synthetic"},
		{name: "other/values.yaml", text: "synthetic"},
		{name: ".config/drydock/x", text: "synthetic"},
		{name: "ok.txt", text: "ok"},
	}
	repoAt := func(t *testing.T, root string) gitFixture {
		t.Helper()
		require.NoError(t, os.MkdirAll(root, 0o700))
		g := gitFixture{dir: root, criteria: filepath.Join(t.TempDir(), "criteria.txt")}
		g.git(t, "", "init", "--quiet", "--template=", "--object-format=sha1")
		require.NoError(t, os.WriteFile(g.criteria, []byte("Check error handling.\n"), 0o600))
		return g
	}
	linkTarget := filepath.Join(tmp, "linked-target", ".config", "drydock")
	for i, tt := range []struct {
		name  string
		root  string
		paths []string
		link  bool
		deny  bool
	}{
		{name: "root is .config", root: ".config", paths: []string{"drydock/values.yaml"}, deny: true},
		{name: "root is .config/drydock", root: ".config/drydock", paths: []string{"values.yaml"}, deny: true},
		{name: "root inside .config/drydock", root: ".config/drydock", paths: []string{"sub/x.yaml"}, deny: true},
		{name: "ordinary file next to a denied one", root: ".config", paths: []string{"ok.txt", "drydock/values.yaml"}, deny: true},
		{name: "root is .config, other directory", root: ".config", paths: []string{"other/values.yaml"}},
		{name: "root is .config, ordinary file", root: ".config", paths: []string{"ok.txt"}},
		{name: "ordinary root, relative config path", root: "proj", paths: []string{".config/drydock/x"}, deny: true},
		{name: "ordinary root, ordinary file", root: "proj", paths: []string{"ok.txt"}},
		{name: "look-alike root", root: "drydock-src/.config-x", paths: []string{"drydock/values.yaml"}},
		{name: "look-alike root name", root: ".config/drydockish", paths: []string{"values.yaml"}},
		{name: "root reached through a symlink", root: "link", paths: []string{"values.yaml"}, link: true, deny: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rootDir := filepath.Join(tmp, "case-"+strconv.Itoa(i), filepath.FromSlash(tt.root))
			if tt.link {
				rootDir = linkTarget
			}
			g := repoAt(t, rootDir)
			base := g.commitNested(t, "")
			head := g.commitNested(t, base, files...)
			repo := rootDir
			if tt.link {
				repo = filepath.Join(tmp, "link")
				if err := os.Symlink(filepath.Join(tmp, "linked-target", ".config", "drydock"), repo); err != nil {
					t.Skipf("cannot create a symlink: %v", err)
				}
			}
			_, err := Prepare(repo, base, head, g.criteria, tt.paths)
			if tt.deny {
				require.ErrorIs(t, err, errConfigPath)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestPrepareRefusesFilesystemFoldedConfigRoot(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	files := []fixtureFile{{name: "drydock/values.yaml", text: "synthetic"}, {name: "ok.txt", text: "ok"}}
	repoAt := func(t *testing.T, root string) (gitFixture, string, string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(root, 0o700))
		g := gitFixture{dir: root, criteria: filepath.Join(t.TempDir(), "criteria.txt")}
		g.git(t, "", "init", "--quiet", "--template=", "--object-format=sha1")
		require.NoError(t, os.WriteFile(g.criteria, []byte("Check error handling.\n"), 0o600))
		base := g.commitNested(t, "")
		return g, base, g.commitNested(t, base, files...)
	}

	t.Run("ligature spelling of .config", func(t *testing.T) {
		g, base, head := repoAt(t, filepath.Join(tmp, ".config"))
		folded := filepath.Join(tmp, ".con\uFB01g")
		if _, err := os.Stat(folded); err != nil {
			t.Skipf("the filesystem does not fold the ligature spelling: %v", err)
		}
		_, err := Prepare(folded, base, head, g.criteria, []string{"drydock/values.yaml"})
		require.ErrorIs(t, err, errConfigPath)
	})
	t.Run("non-ASCII root", func(t *testing.T) {
		g, base, head := repoAt(t, filepath.Join(tmp, "caf\u00e9"))
		snapshot, err := Prepare(g.dir, base, head, g.criteria, []string{"drydock/values.yaml"})
		require.NoError(t, err)
		assert.Len(t, snapshot.Paths, 1)
	})
}

func TestPrepareFailsClosedWhenRepositoryCannotBeResolved(t *testing.T) {
	t.Parallel()
	g := fixture(t, "sha1", false)
	base := g.commit(t, "")
	head := g.commit(t, base, fixtureFile{name: "ok.txt", text: "ok"})
	snapshot, err := Prepare(filepath.Join(t.TempDir(), "missing"), base, head, g.criteria, []string{"ok.txt"})
	require.ErrorContains(t, err, "resolve review repository")
	assert.Equal(t, Snapshot{}, snapshot)
}

func TestFilesystemPathRefusesNonDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	for _, tt := range []struct {
		name string
		path string
	}{
		{name: "missing", path: filepath.Join(dir, "missing")},
		{name: "regular file", path: file},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := filesystemPath(tt.path)
			assert.Error(t, err)
		})
	}
	_, err := filesystemPath(dir)
	assert.NoError(t, err)
}

// configRootRepo builds a repository whose working tree is root, so the selected names are logically
// under root even when Prepare is given the administration directory instead of the working tree.
func configRootRepo(t *testing.T, root string, files []fixtureFile) (g gitFixture, base, head string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0o700))
	g = gitFixture{dir: root, criteria: filepath.Join(t.TempDir(), "criteria.txt")}
	g.git(t, "", "init", "--quiet", "--template=", "--object-format=sha1")
	require.NoError(t, os.WriteFile(g.criteria, []byte("Check error handling.\n"), 0o600))
	base = g.commitNested(t, "")
	return g, base, g.commitNested(t, base, files...)
}

func TestPrepareRefusesPathsUnderConfigRootOfObjectStore(t *testing.T) {
	t.Parallel()
	files := []fixtureFile{
		{name: "drydock/values.yaml", text: "synthetic"},
		{name: "other/values.yaml", text: "synthetic"},
		{name: "ok.txt", text: "ok"},
	}
	for _, tt := range []struct {
		name string
		// workTree is the repository's working tree below the temporary directory.
		workTree string
		// layout selects how the repository is handed to Prepare.
		layout string
		paths  []string
		deny   bool
	}{
		{name: "git dir of a .config repository", workTree: ".config", layout: "gitdir", paths: []string{"drydock/values.yaml"}, deny: true},
		{name: "git dir, ordinary file next to a denied one", workTree: ".config", layout: "gitdir", paths: []string{"ok.txt", "drydock/values.yaml"}, deny: true},
		{name: "git dir, other directory", workTree: ".config", layout: "gitdir", paths: []string{"other/values.yaml"}},
		{name: "git dir, ordinary file", workTree: ".config", layout: "gitdir", paths: []string{"ok.txt"}},
		{name: "git dir of an ordinary repository", workTree: "proj", layout: "gitdir", paths: []string{"drydock/values.yaml"}},
		{name: "git dir of a look-alike parent", workTree: ".config-x", layout: "gitdir", paths: []string{"drydock/values.yaml"}},
		{name: "linked worktree of a .config repository", workTree: ".config", layout: "linked", paths: []string{"drydock/values.yaml"}, deny: true},
		{name: "linked worktree, other directory", workTree: ".config", layout: "linked", paths: []string{"other/values.yaml"}},
		{name: "linked worktree of an ordinary repository", workTree: "proj", layout: "linked", paths: []string{"drydock/values.yaml"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, base, head := configRootRepo(t, filepath.Join(t.TempDir(), tt.workTree), files)
			repo := filepath.Join(g.dir, ".git")
			if tt.layout == "linked" {
				repo = filepath.Join(t.TempDir(), "checkout")
				g.git(t, "", "worktree", "add", "--quiet", "--detach", repo, head)
			}
			snapshot, err := Prepare(repo, base, head, g.criteria, tt.paths)
			if tt.deny {
				require.ErrorIs(t, err, errConfigPath)
				assert.Equal(t, Snapshot{}, snapshot)
				return
			}
			require.NoError(t, err)
			assert.Len(t, snapshot.Paths, len(tt.paths))
		})
	}
}

func TestPrepareRefusesConfigRootWhenGitDirIsNotNamedDotGit(t *testing.T) {
	t.Parallel()
	files := []fixtureFile{
		{name: "drydock/values.yaml", text: "synthetic"},
		{name: "other/values.yaml", text: "synthetic"},
	}
	// bareRepo moves the administration directory of a freshly built repository to dest, so the
	// repository handed to Prepare is a bare repository whose directory is not named .git.
	bareRepo := func(t *testing.T, dest string) (g gitFixture, base, head string) {
		t.Helper()
		g, base, head = configRootRepo(t, filepath.Join(t.TempDir(), "stage"), files)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o700))
		require.NoError(t, os.Rename(filepath.Join(g.dir, ".git"), dest))
		g.dir = dest
		g.git(t, "", "config", "core.bare", "true")
		return g, base, head
	}

	t.Run("git dir spelled in another case", func(t *testing.T) {
		g, base, head := configRootRepo(t, filepath.Join(t.TempDir(), ".config"), files)
		upper := filepath.Join(g.dir, ".GIT")
		if _, err := os.Stat(upper); err != nil {
			t.Skipf("the filesystem is case-sensitive, so .GIT does not name the git directory: %v", err)
		}
		// The administration path check already refuses a git directory spelled .GIT, so the repository
		// is never read; the point is that no snapshot comes back.
		snapshot, err := Prepare(upper, base, head, g.criteria, []string{"drydock/values.yaml"})
		require.Error(t, err)
		assert.Equal(t, Snapshot{}, snapshot)
	})

	for _, tt := range []struct {
		name   string
		parent string
		paths  []string
		deny   bool
	}{
		{name: "bare repository directly inside .config", parent: ".config", paths: []string{"drydock/values.yaml"}, deny: true},
		{name: "bare repository inside .config, ordinary file next to a denied one", parent: ".config", paths: []string{"other/values.yaml", "drydock/values.yaml"}, deny: true},
		{name: "bare repository inside .config, unrelated path", parent: ".config", paths: []string{"other/values.yaml"}},
		{name: "bare repository outside .config", parent: "proj", paths: []string{"drydock/values.yaml"}},
		{name: "bare repository inside a look-alike parent", parent: ".config-x", paths: []string{"drydock/values.yaml"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, base, head := bareRepo(t, filepath.Join(t.TempDir(), tt.parent, "dotfiles.git"))
			snapshot, err := Prepare(g.dir, base, head, g.criteria, tt.paths)
			if tt.deny {
				require.ErrorIs(t, err, errConfigPath)
				assert.Equal(t, Snapshot{}, snapshot)
				return
			}
			require.NoError(t, err)
			assert.Len(t, snapshot.Paths, len(tt.paths))
		})
	}
}

func TestSelectPathsRefusesDrydockConfigDirectories(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		paths []string
		deny  bool
	}{
		{name: "top level", paths: []string{".config/drydock/x"}, deny: true},
		{name: "nested", paths: []string{"a/.config/drydock/x/y"}, deny: true},
		{name: "file named like the directory", paths: []string{".config/drydock"}, deny: true},
		{name: "upper case", paths: []string{".CONFIG/DRYDOCK/x"}, deny: true},
		{name: "mixed case", paths: []string{".Config/Drydock/x"}, deny: true},
		{name: "beside an ordinary path", paths: []string{"ok.txt", ".config/drydock/x"}, deny: true},
		{name: "without leading dot", paths: []string{"config/drydock/x"}},
		{name: "longer directory name", paths: []string{".config/drydockx/y"}},
		{name: "longer parent name", paths: []string{"a.config/drydock"}},
		{name: "longer parent name with file", paths: []string{"a.config/drydock/x"}},
		{name: "reversed names", paths: []string{"drydock/.config/x"}},
		{name: "ordinary path", paths: []string{"ok.txt"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selected, err := selectPaths(tt.paths)
			if tt.deny {
				require.ErrorIs(t, err, errConfigPath)
				assert.Nil(t, selected)
				return
			}
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.paths, selected)
		})
	}
}

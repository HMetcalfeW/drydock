package prreview

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

package patch_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/patch"
)

const (
	notDiff = "the patch holds a line that is not git diff output"
	badPath = "the patch names a path that leaves the work tree or enters .git"
	link    = "the patch adds or changes a symbolic link or a submodule"
	moved   = "the patch renames or copies a file"

	noNewline = "\\ No newline at end of file\n"
)

var (
	zero = strings.Repeat("0", 40)
	one  = strings.Repeat("1", 40)
	two  = strings.Repeat("2", 40)
	ids  = "index " + one + ".." + two
)

func head(a, b string) string { return "diff --git a/" + a + " b/" + b + "\n" }

func labels(a, b string) string { return "--- " + a + "\n+++ " + b + "\n" }

const hunk = "@@ -1 +1 @@\n-a\n+b\n"

// modified is the diff of one changed line of name.
func modified(name string) string {
	return head(name, name) + ids + " 100644\n" + labels("a/"+name, "b/"+name) + hunk
}

func added(name, mode string) string {
	return head(name, name) + "new file mode " + mode + "\nindex " + zero + ".." + two + "\n" +
		labels("/dev/null", "b/"+name) + "@@ -0,0 +1 @@\n+b\n"
}

const binaryBody = "GIT binary patch\nliteral 7\nOcmZQzWJ=1+GXeku=mBp4\n\nliteral 6\nNcmZQzWJ=1+0{{Yf0X+Z!\n\n"

func binary(name string) string {
	return head(name, name) + ids + " 100644\n" + binaryBody
}

func names(paths []patch.Path) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = p.Name
	}
	return out
}

func TestParse_Accepted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, patch string
		want        []string
	}{
		{"a changed file", modified("a.txt"), []string{"a.txt"}},
		{"two files", modified("a") + modified("b"), []string{"a", "b"}},
		{"a new file", added("a", "100644"), []string{"a"}},
		{"a new executable", added("a", "100755"), []string{"a"}},
		{"a new empty file", head("a", "a") + "new file mode 100644\nindex " + zero + ".." + two + "\n", []string{"a"}},
		{"a removed file", head("a", "a") + "deleted file mode 100644\nindex " + one + ".." + zero + "\n" +
			labels("a/a", "/dev/null") + "@@ -1 +0,0 @@\n-a\n", []string{"a"}},
		{"a removed empty file", head("a", "a") + "deleted file mode 100644\nindex " + one + ".." + zero + "\n",
			[]string{"a"}},
		{"a mode change alone", head("a", "a") + "old mode 100644\nnew mode 100755\n", []string{"a"}},
		{"a mode change with new content", head("a", "a") + "old mode 100644\nnew mode 100755\n" + ids + "\n" +
			labels("a/a", "b/a") + hunk, []string{"a"}},
		{"a binary change", binary("blob"), []string{"blob"}},
		{"a binary delta", head("blob", "blob") + ids + " 100644\n" + strings.Replace(binaryBody, "literal 7",
			"delta 7", 1), []string{"blob"}},
		{"a name with a space", head("has space", "has space") + ids + " 100644\n" +
			labels("a/has space\t", "b/has space\t") + hunk, []string{"has space"}},
		{"a name with a space, mode only", head("x y", "x y") + "old mode 100644\nnew mode 100755\n", []string{"x y"}},
		{"a name that reads like two", head("p b/p", "p b/p") + "old mode 100644\nnew mode 100755\n",
			[]string{"p b/p"}},
		{"a quoted name", `diff --git "a/\303\251\"\\\a\b\f\n\r\t\v" "b/\303\251\"\\\a\b\f\n\r\t\v"` + "\n" +
			"old mode 100644\nnew mode 100755\n", []string{"é\"\\\a\b\f\n\r\t\v"}},
		{"a quoted name with a space", `diff --git "a/q\" x" "b/q\" x"` + "\n" + ids + " 100644\n" +
			"--- \"a/q\\\" x\"\t\n+++ \"b/q\\\" x\"\t\n" + hunk, []string{`q" x`}},
		{"a name left raw", modified("é.txt"), []string{"é.txt"}},
		{"context, more hunks and no newline", head("a", "a") + ids + " 100644\n" + labels("a/a", "b/a") +
			"@@ -1,3 +1,3 @@ func main() {\n x\n-a\n+b\n y\n@@ -9 +9 @@\n-c\n" + noNewline + "+d\n" + noNewline,
			[]string{"a"}},
		{"no newline after context", head("a", "a") + ids + " 100644\n" + labels("a/a", "b/a") +
			"@@ -1,2 +1,2 @@\n-a\n+b\n c\n" + noNewline, []string{"a"}},
		{"lines that read like headers", head("a", "a") + ids + " 100644\n" + labels("a/a", "b/a") +
			"@@ -1,2 +1,2 @@\n--- a/.git/config\n-diff --git a/x b/x\n+++ b/.git/config\n+new mode 120000\n",
			[]string{"a"}},
		{"a change of type, as git writes it", head("a", "a") + "deleted file mode 100644\nindex " + one + ".." + zero +
			"\n" + labels("a/a", "/dev/null") + "@@ -1 +0,0 @@\n-a\n" + added("a", "100755"), []string{"a"}},
		{"a name that only holds dots and git", modified("a..b/.github/..c/.gitignore/git"),
			[]string{"a..b/.github/..c/.gitignore/git"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(tc.patch))
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, names(paths))
		})
	}
}

func TestParse_NotGitDiffOutput(t *testing.T) {
	t.Parallel()
	a := head("a", "a")
	body := ids + " 100644\n" + labels("a/a", "b/a")
	for _, tc := range []struct{ name, patch string }{
		{"text before the first file", "note\n" + modified("a")},
		{"an empty line before the first file", "\n" + modified("a")},
		{"text between two files", modified("a") + "note\n" + modified("b")},
		{"an empty line between two files", modified("a") + "\n" + modified("b")},
		{"text after the last file", modified("a") + "note\n"},
		{"a patch with no diff line after one", modified("a") + labels("a/b", "b/b") + hunk},
		{"a patch with no diff line", labels("a/a", "b/a") + hunk},
		{"a hunk after the hunks are counted", modified("a") + " more\n"},
		{"no newline at the end", strings.TrimSuffix(modified("a"), "\n")},
		{"a diff line alone", a},
		{"another kind of diff", "diff --cc a\n"},
		{"an unknown header", a + "new mode 100644\n"},
		{"an old mode alone", a + "old mode 100644\n" + body + hunk},
		{"a mode git does not write", a + "old mode 100644\nnew mode 100664\n"},
		{"an old mode git does not write", a + "old mode 644\nnew mode 100755\n"},
		{"a new file of an unknown mode", added("a", "100600")},
		{"an index mode git does not write", a + ids + " 100666\n" + labels("a/a", "b/a") + hunk},
		{"an index of short ids", a + "index 1111111..2222222 100644\n" + labels("a/a", "b/a") + hunk},
		{"an index with no mode where none else is", a + ids + "\n" + labels("a/a", "b/a") + hunk},
		{"an index with a mode after a mode line", a + "old mode 100644\nnew mode 100755\n" + ids + " 100644\n" +
			labels("a/a", "b/a") + hunk},
		{"a new file with no index", a + "new file mode 100644\n"},
		{"a removed file with no index", a + "deleted file mode 100644\n"},
		{"a change with no content", a + ids + " 100644\n"},
		{"content with no index", a + labels("a/a", "b/a") + hunk},
		{"binary content with no index", a + "old mode 100644\nnew mode 100755\n" + binaryBody},
		{"labels with no hunk", a + body},
		{"one label", a + ids + " 100644\n--- a/a\n" + hunk},
		{"a second label for another file", a + ids + " 100644\n" + labels("a/a", "b/Makefile") + hunk},
		{"a first label for another file", a + ids + " 100644\n" + labels("a/Makefile", "b/a") + hunk},
		{"a label without its prefix", a + ids + " 100644\n" + labels("a", "b/a") + hunk},
		{"a null label for a file that stays", a + ids + " 100644\n" + labels("/dev/null", "b/a") + hunk},
		{"a name for a new file's old side", a + "new file mode 100644\n" + ids + "\n" + labels("a/a", "b/a") + hunk},
		{"a label with a tab and a time", a + ids + " 100644\n" + labels("a/a\t2000-01-01", "b/a") + hunk},
		{"a tab after a name with no space", a + ids + " 100644\n" + labels("a/a\t", "b/a") + hunk},
		{"no tab after a name with a space", head("x y", "x y") + ids + " 100644\n" + labels("a/x y", "b/x y") + hunk},
		{"two names for one file", head("a", "b") + ids + " 100644\n" + labels("a/a", "b/b") + hunk},
		{"other prefixes", "diff --git i/a w/a\nold mode 100644\nnew mode 100755\n"},
		{"one name", "diff --git a/a\nold mode 100644\nnew mode 100755\n"},
		{"no names", "diff --git \nold mode 100644\nnew mode 100755\n"},
		{"two names with no space between", "diff --git a/a-b/a\nold mode 100644\nnew mode 100755\n"},
		{"an unquoted name with a backslash", head(`a\b`, `a\b`) + "old mode 100644\nnew mode 100755\n"},
		{"an unquoted name with a control character", head("a\x1b", "a\x1b") + "old mode 100644\nnew mode 100755\n"},
		{"an unquoted name with a delete character", head("a\x7f", "a\x7f") + "old mode 100644\nnew mode 100755\n"},
		{"a quote that does not end", "diff --git \"a/a \"b/a\nold mode 100644\nnew mode 100755\n"},
		{"a quote at the end only", "diff --git a/a b/a\"\nold mode 100644\nnew mode 100755\n"},
		{"a quoted name and text", "diff --git \"a/a\"b/a\nold mode 100644\nnew mode 100755\n"},
		{"two quoted names that differ", "diff --git \"a/a\" \"b/b\"\nold mode 100644\nnew mode 100755\n"},
		{"a quoted name and more after it", "diff --git \"a/a\" \"b/a\" x\nold mode 100644\nnew mode 100755\n"},
		{"an escape git does not write", "diff --git \"a/\\x\" \"b/\\x\"\nold mode 100644\nnew mode 100755\n"},
		{"an escape at the end", "diff --git \"a/a\\\nold mode 100644\nnew mode 100755\n"},
		{"a short octal escape", "diff --git \"a/\\30\" \"b/\\30\"\nold mode 100644\nnew mode 100755\n"},
		{"an octal escape past a byte", "diff --git \"a/\\400\" \"b/\\400\"\nold mode 100644\nnew mode 100755\n"},
		{"an escaped NUL", "diff --git \"a/\\000\" \"b/\\000\"\nold mode 100644\nnew mode 100755\n"},
		{"a control character inside quotes", "diff --git \"a/\x1b\" \"b/\x1b\"\nold mode 100644\nnew mode 100755\n"},
		{"a rename as git used to write it", a + "rename old a\nrename new b\n"},
		{"a rename line after the index line", a + ids + " 100644\nrename from a\nrename to b\n"},
		{"a rename line after a new file", a + "new file mode 100644\nindex " + zero + ".." + two + "\nrename to b\n"},
		{"two quoted names with no space between", "diff --git \"a/a\"\"b/a\"\nold mode 100644\nnew mode 100755\n"},
		{"a quote on the second name only", "diff --git a/a \"b/a\"\nold mode 100644\nnew mode 100755\n"},
		{"a raw control character after a quoted name", "diff --git \"a/\\t\" b/\t\nold mode 100644\nnew mode 100755\n"},
		{"a hunk header that is not one", a + body + "@@ -x +1 @@\n-a\n+b\n"},
		{"a combined hunk", a + body + "@@@ -1 -1 +1 @@@\n-a\n+b\n"},
		{"a hunk of nothing", a + body + "@@ -0,0 +0,0 @@\n"},
		{"a hunk cut short", a + body + "@@ -1,2 +1,2 @@\n-a\n+b\n"},
		{"a removed line too many", a + body + "@@ -1 +1,2 @@\n-a\n-a\n+b\n+b\n"},
		{"an added line too many", a + body + "@@ -1,2 +1 @@\n+b\n+b\n-a\n-a\n"},
		{"a context line too many", a + body + "@@ -1 +0,0 @@\n a\n"},
		{"an empty line in a hunk", a + body + "@@ -1,2 +1,2 @@\n\n-a\n+b\n"},
		{"another line in a hunk", a + body + "@@ -1,2 +1,2 @@\nx\n-a\n+b\n"},
		{"a note before any line", a + body + "@@ -1 +1 @@\n" + noNewline + "-a\n+b\n"},
		{"two notes", a + body + "@@ -1 +1 @@\n-a\n" + noNewline + noNewline + "+b\n"},
		{"two notes at the end", modified("a") + noNewline + noNewline},
		{"another note", a + body + "@@ -1 +1 @@\n-a\n\\ other\n+b\n"},
		{"a binary note", a + "index " + one + ".." + two + " 100644\nBinary files a/a and b/a differ\n"},
		{"one binary part", a + ids + " 100644\nGIT binary patch\nliteral 7\nOcmZQzWJ=1+GXeku=mBp4\n\n"},
		{"a binary part of no kind", strings.Replace(binary("a"), "literal 7", "copy 7", 1)},
		{"a binary part with no data", a + ids + " 100644\nGIT binary patch\nliteral 0\n\nliteral 0\n\n"},
		{"a binary part with no end", strings.TrimSuffix(binary("a"), "\n")},
		{"binary data cut before its end", a + ids + " 100644\nGIT binary patch\nliteral 7\nOcmZQzWJ=1+GXeku=mBp4\n"},
		{"a binary line of another length", strings.Replace(binary("a"), "OcmZQ", "TcmZQ", 1)},
		{"a binary line with no length", strings.Replace(binary("a"), "OcmZQ", "9cmZQ", 1)},
		{"a binary line with another character", strings.Replace(binary("a"), "OcmZQ", "Ocm Q", 1)},
		{"a short binary line", a + ids + " 100644\nGIT binary patch\nliteral 1\nA\n\nliteral 1\nA\n\n"},
		{"a submodule line outside a hunk", a + "Submodule a 111..222:\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(tc.patch))
			require.EqualError(t, err, notDiff)
			assert.Nil(t, paths)
		})
	}
	t.Run("an empty patch", func(t *testing.T) {
		t.Parallel()
		_, err := patch.Parse(nil)
		require.EqualError(t, err, "the patch changes no file")
	})
}

func TestParse_Paths(t *testing.T) {
	t.Parallel()
	mode := "old mode 100644\nnew mode 100755\n"
	for _, tc := range []struct{ name, patch string }{
		{"absolute", modified("/etc/passwd")},
		{"up", modified("../x")},
		{"up in the middle", modified("a/../../x")},
		{"up at the end", modified("a/..")},
		{"the work tree itself", modified(".")},
		{"a dot part", modified("a/./b")},
		{"an empty part", modified("a//b")},
		{"a trailing slash", head("a/", "a/") + mode},
		{"git's directory", modified(".git/config")},
		{"git's directory in another case", modified(".GiT/config")},
		{"git's directory below", modified("a/.GIT/hooks/pre-commit")},
		{"a file named .git", added("a/.git", "100644")},
		{"quoted", `diff --git "a/\056\056/x" "b/\056\056/x"` + "\n" + mode},
		{"a binary file", binary("../x")},
		{"a mode change", head(".git/x", ".git/x") + mode},
		{"the second file", modified("a") + modified("../x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(tc.patch))
			require.EqualError(t, err, badPath)
			assert.Nil(t, paths)
		})
	}
}

// A rename alone says nothing of the file's mode, so a moved symbolic link or submodule would pass unseen.
func TestParse_RenamesAndCopies(t *testing.T) {
	t.Parallel()
	pure := head("old", "new") + "similarity index 100%\nrename from old\nrename to new\n"
	content := func(mode string) string {
		return head("old", "new") + "similarity index 88%\nrename from old\nrename to new\n" + ids + " " + mode + "\n" +
			labels("a/old", "b/new") + hunk
	}
	for _, tc := range []struct{ name, patch string }{
		{"a rename alone", pure},
		{"a rename with new content", content("100644")},
		{"a rename of a symbolic link", content("120000")},
		{"a rename of a submodule", content("160000")},
		{"a rename with a mode change", head("old", "new") + "old mode 100644\nnew mode 100755\n" +
			"similarity index 100%\nrename from old\nrename to new\n"},
		{"a copy", head("old", "new") + "similarity index 100%\ncopy from old\ncopy to new\n"},
		{"a new quoted name", "diff --git a/old \"b/new\\tname\"\nsimilarity index 100%\nrename from old\n" +
			"rename to \"new\\tname\"\n"},
		{"an old quoted name", "diff --git \"a/o\\\"d\" b/new\nsimilarity index 100%\nrename from \"o\\\"d\"\n" +
			"rename to new\n"},
		{"a copy between quoted names", "diff --git \"a/\\303\\251\" \"b/\\303\\251 2\"\nsimilarity index 100%\n" +
			"copy from \"\\303\\251\"\ncopy to \"\\303\\251 2\"\n"},
		{"a similarity line alone", head("a", "a") + "similarity index 100%\n"},
		{"a dissimilarity line", head("a", "a") + "dissimilarity index 90%\n" + ids + " 100644\n" +
			labels("a/a", "b/a") + hunk},
		{"rename from alone", head("o", "n") + "rename from o\n"},
		{"rename to alone", head("o", "n") + "rename to n\n"},
		{"copy from alone", head("o", "n") + "copy from o\n"},
		{"copy to alone", head("o", "n") + "copy to n\n"},
		{"after another file", modified("a") + pure},
		{"a name that leaves the tree", head("x", "y") + "similarity index 100%\nrename from ../x\nrename to y\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(tc.patch))
			require.EqualError(t, err, moved)
			assert.Nil(t, paths)
		})
	}
}

// What git writes for a moved or copied file is refused when it looks for renames. Without that, as the
// sandbox runs it, the file arrives as one removed and one added, and a moved link shows that it is one.
func TestParse_WhatGitWritesForAMove(t *testing.T) {
	t.Parallel()
	const lines = "1\n2\n3\n4\n5\n6\n7\n8\n"
	write := func(t *testing.T, dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	move := func(t *testing.T, dir, from, to string) {
		t.Helper()
		require.NoError(t, os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)))
	}
	for _, tc := range []struct {
		name, header string
		change       func(t *testing.T, dir string)
		unsplit      string // the refusal without renames, or none
	}{
		{"a rename alone", "rename from a.txt", func(t *testing.T, dir string) {
			t.Helper()
			move(t, dir, "a.txt", "b.txt")
		}, ""},
		{"a rename with new content", "rename from a.txt", func(t *testing.T, dir string) {
			t.Helper()
			move(t, dir, "a.txt", "b.txt")
			write(t, dir, "b.txt", lines+"9\n")
		}, ""},
		{"a copy", "copy from a.txt", func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, "c.txt", lines)
		}, ""},
		{"a rename to a quoted name", `rename to "\303\251\"b"`, func(t *testing.T, dir string) {
			t.Helper()
			move(t, dir, "a.txt", `é"b`)
		}, ""},
		{"a rename of a symbolic link", "rename from link", func(t *testing.T, dir string) {
			t.Helper()
			move(t, dir, "link", "other")
		}, link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git(t, dir, "init", "-q")
			write(t, dir, "a.txt", lines)
			require.NoError(t, os.Symlink("../outside", filepath.Join(dir, "link")))
			git(t, dir, "add", "-A")
			git(t, dir, "commit", "-qm", "base")
			tc.change(t, dir)
			git(t, dir, "add", "-A")
			diff := func(renames ...string) string {
				return git(t, dir, append([]string{"diff", "--cached", "--binary", "--full-index"}, renames...)...)
			}

			found := diff("--find-renames", "--find-copies-harder")
			require.Contains(t, found, tc.header)
			require.NotContains(t, found, "120000", "a rename alone hides the mode")
			_, err := patch.Parse([]byte(found))
			require.EqualError(t, err, moved, found)

			split := diff("--no-renames")
			_, err = patch.Parse([]byte(split))
			if tc.unsplit == "" {
				require.NoError(t, err, split)
				return
			}
			require.EqualError(t, err, tc.unsplit, split)
		})
	}
}

func TestParse_LinksAndSubmodules(t *testing.T) {
	t.Parallel()
	a := head("a", "a")
	content := labels("a/a", "b/a") + hunk
	gone := func(mode string) string {
		return a + "deleted file mode " + mode + "\nindex " + one + ".." + zero + "\n" + labels("a/a", "/dev/null") +
			"@@ -1 +0,0 @@\n-a\n"
	}
	for _, mode := range []string{"120000", "160000"} {
		for _, tc := range []struct{ name, patch string }{
			{"new", added("a", mode)},
			{"removed", gone(mode)},
			{"changed", a + ids + " " + mode + "\n" + content},
			{"becomes one", a + "old mode 100644\nnew mode " + mode + "\n"},
			{"was one", a + "old mode " + mode + "\nnew mode 100644\n"},
			{"after another file", modified("b") + added("a", mode)},
		} {
			t.Run(mode+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				paths, err := patch.Parse([]byte(tc.patch))
				require.EqualError(t, err, link)
				assert.Nil(t, paths)
			})
		}
	}
}

func TestParse_SensitiveFirst(t *testing.T) {
	t.Parallel()
	sensitive := []string{
		"Makefile", "sub/makefile", "GNUmakefile", "build/rules.mk", "a.sh", "x/b.PY", "Dockerfile",
		"images/a/Dockerfile.dev", "api.Dockerfile", ".github/workflows/ci.yml", "a/.github/x", "go.mod", "sub/go.sum",
		"CLAUDE.md", "docs/claude.md", "AGENTS.md", ".claude/settings.json", "a/.Codex/x", ".githooks/pre-commit",
		"githooks/pre-push", ".git-hooks/x", "git-hooks/x", ".husky/pre-commit", ".gitattributes", "a/.gitmodules",
		"pkg/a_test.go", ".mcp.json", "a/.MCP.json", ".envrc", "sub/.envrc", ".pre-commit-config.yaml", "package.json",
		"web/Package.json", "CLAUDE.local.md", "a/claude.local.md", ".vscode/tasks.json", ".VSCode/x",
		".cursor/rules/x.mdc", "a/.devcontainer/devcontainer.json", ".devcontainer.json",
		"go.work", "sub/go.work.sum", "Jenkinsfile", "ci/jenkinsfile.release", ".circleci/config.yml", ".gitlab-ci.yml",
		"CMakeLists.txt", "x/rules.cmake", "Cargo.toml", "crates/a/build.rs", "Procfile", ".npmrc", "web/.yarnrc.yml",
		"pyproject.toml", "Taskfile.yml", "justfile",
	}
	plain := []string{
		"main.go", "README.md", "Makefile.md", "a.mkv", "shell.go", "dockerfiles/x", "github/x", "go.works",
		"claude/x.md", "hooks.go", "a_test.golden", "test.go", "githooks", "mcp.json", "envrc", ".envrc.example",
		"packages.json", "package.json5", "vscode/x", "cursor/x", "devcontainer/x",
		"circleci/x", "gitlab-ci.yml", "jenkins.md", "cargo.lock.md", "rebuild.rs", "npmrc", "CMakeLists.md",
	}
	var diffs strings.Builder
	for i := range max(len(sensitive), len(plain)) {
		if i < len(plain) {
			diffs.WriteString(modified(plain[i]))
		}
		if i < len(sensitive) {
			diffs.WriteString(modified(sensitive[i]))
		}
	}
	paths, err := patch.Parse([]byte(diffs.String()))
	require.NoError(t, err)
	want := make([]patch.Path, 0, len(sensitive)+len(plain))
	for _, name := range sensitive {
		want = append(want, patch.Path{Name: name, Sensitive: true})
	}
	for _, name := range plain {
		want = append(want, patch.Path{Name: name})
	}
	assert.Equal(t, want, paths)
}

// A path whose patch says it can be run, or could before, is listed first whatever its name. The mode is the
// patch's own claim: a patch can give a false one, and git keeps the file's.
func TestParse_Executables(t *testing.T) {
	t.Parallel()
	for name, diffs := range map[string]string{
		"new":                  added("tool", "100755"),
		"changed":              head("tool", "tool") + ids + " 100755\n" + labels("a/tool", "b/tool") + hunk,
		"made executable":      head("tool", "tool") + "old mode 100644\nnew mode 100755\n",
		"no longer executable": head("tool", "tool") + "old mode 100755\nnew mode 100644\n",
		"removed":              head("tool", "tool") + "deleted file mode 100755\nindex " + one + ".." + zero + "\n",
		"listed twice": head("tool", "tool") + "deleted file mode 100755\nindex " + one + ".." + zero + "\n" +
			added("tool", "100644"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(modified("z") + diffs))
			require.NoError(t, err)
			assert.Equal(t, []patch.Path{{Name: "tool", Sensitive: true}, {Name: "z"}}, paths)
		})
	}
}

// A binary section cannot be read in the patch, so its path says so.
func TestParse_Binary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, patch string
		want        []patch.Path
	}{
		{"a binary change", binary("blob"), []patch.Path{{Name: "blob", Binary: true}}},
		{"a text change", modified("a"), []patch.Path{{Name: "a"}}},
		{"one of each", modified("a") + binary("blob"), []patch.Path{{Name: "a"}, {Name: "blob", Binary: true}}},
		{"a binary file that can run code", binary("x.sh"),
			[]patch.Path{{Name: "x.sh", Sensitive: true, Binary: true}}},
		{"a path listed twice", modified("a") + binary("a"), []patch.Path{{Name: "a", Binary: true}}},
		{"a path listed twice, binary first", binary("a") + modified("a"), []patch.Path{{Name: "a", Binary: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paths, err := patch.Parse([]byte(tc.patch))
			require.NoError(t, err)
			assert.Equal(t, tc.want, paths)
		})
	}
}

func TestControlLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, patch string
		want        []int
	}{
		{"nothing", "", nil},
		{"plain text", "+a\n+\u00e9 \u2192 \u8a9e\n", nil},
		{"tabs and CRLF", "+\ta\r\n+b\r\n", nil},
		{"the neighbours of the ranges", "\u00a0\u061b\u061d\u200d\u2010\u2029\u202f\u2065\u206a", nil},
		{"an escape", "a\nb\n+\x1b[8m\n", []int{3}},
		{"a backspace", "a\n+b\b\n", []int{2}},
		{"a NUL", "\x00", []int{1}},
		{"a DEL", "\n\x7f", []int{2}},
		{"a C1 control in UTF-8", "a\n\u009b\n", []int{2}},
		{"the Arabic letter mark", "a\n\u061c", []int{2}},
		{"the left-to-right mark", "a\n\u200e", []int{2}},
		{"the right-to-left mark", "a\n\u200f", []int{2}},
		{"the first embedding", "a\n\u202a", []int{2}},
		{"the last override", "a\n\u202e", []int{2}},
		{"the first isolate", "a\n\u2066", []int{2}},
		{"the last isolate", "a\n\u2069", []int{2}},
		{"every such line", "a\n\x1b\nb\n\u202e\n+\b\n", []int{2, 4, 5}},
		{"a line with several is listed once", "\x1b\x1b\u202e\n\x1b", []int{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, patch.ControlLines([]byte(tc.patch)))
		})
	}
}

// git writes a control character in a file's name as an escape and binary data as printable ASCII, so
// neither counts. A patch with such a name left raw does.
func TestControlLines_WhatGitWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	every := make([]byte, 256)
	for i := range every {
		every[i] = byte(i)
	}
	for name, content := range map[string]string{"a\x1bb": "x\n", "c\u202ed": "x\n", "e.bin": string(every)} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	git(t, dir, "add", "-A")
	diff := func(quotePath string) []byte {
		return []byte(git(t, dir, "-c", "core.quotePath="+quotePath, "diff", "--cached", "--binary", "--full-index"))
	}

	quoted := diff("true")
	require.Contains(t, string(quoted), `a\033b`)
	require.Contains(t, string(quoted), `c\342\200\256d`)
	require.Contains(t, string(quoted), "GIT binary patch")
	assert.Empty(t, patch.ControlLines(quoted), string(quoted))
	assert.NotEmpty(t, patch.ControlLines(diff("false")), "a bidirectional control left raw in a name")
}

// git runs with none of the caller's settings, in dir.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	args = append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"-c", "core.fileMode=true", "-c", "core.precomposeUnicode=false"}, args...)
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // arguments of this test
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull}
	out, err := cmd.Output()
	require.NoError(t, err, "git %v", args)
	return string(out)
}

func TestParse_WhatGitWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	}
	git(t, dir, "init", "-q")
	write("changed.txt", "a\nb\nc\n")
	write("gone.txt", "gone\n")
	write("old-name.txt", "1\n2\n3\n4\n5\n6\n7\n8\n")
	write("moved-as-is.txt", "as it was\nand stays\n")
	write("run", "x\n")
	write("blob.bin", "\x00\x01\x02bin")
	write("emptied.txt", "text\n")
	write("has space.txt", "q\n")
	write(`has"quote.txt`, "q\n")
	write("é dir/é.txt", "q\n")
	write("gone-empty", "")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "base")

	write("changed.txt", "a\nB\nc") // no newline at the end
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))
	require.NoError(t, os.Remove(filepath.Join(dir, "gone-empty")))
	require.NoError(t, os.Remove(filepath.Join(dir, "old-name.txt")))
	write("new-name.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	require.NoError(t, os.Rename(filepath.Join(dir, "moved-as-is.txt"), filepath.Join(dir, "moved to.txt")))
	require.NoError(t, os.Chmod(filepath.Join(dir, "run"), 0o700)) //nolint:gosec // the mode change under test
	write("blob.bin", "\x00\x01\x02other")
	write("new.bin", strings.Repeat("\x00\xff\x10", 200))
	write("emptied.txt", "")
	write("has space.txt", "q2\n")
	write(`has"quote.txt`, "q2\n")
	write("é dir/é.txt", "q2\n")
	write("new empty", "")
	write("dashes.txt", "-- a/.git/config\n++ b/x\n@@ -1 +1 @@\ndiff --git a/x b/x\n\n")
	git(t, dir, "add", "-A")

	want := []string{
		"blob.bin", "changed.txt", "dashes.txt", "emptied.txt", "gone-empty", "gone.txt", `has"quote.txt`,
		"has space.txt", "moved-as-is.txt", "moved to.txt", "new empty", "new.bin", "new-name.txt", "old-name.txt", "run",
		"é dir/é.txt",
	}
	for name, args := range map[string][]string{
		"quoted as the sandbox writes it": {"-c", "core.quotePath=true"},
		"names left raw":                  {"-c", "core.quotePath=false"},
	} {
		out := git(t, dir, append(args, "diff", "--cached", "--binary", "--full-index", "--no-renames")...)
		t.Run(name, func(t *testing.T) {
			for _, form := range []string{"new file mode", "deleted file mode", "old mode", "GIT binary patch",
				"\\ No newline at end of file", "\t\n"} {
				require.Contains(t, out, form)
			}
			require.NotContains(t, out, "\nrename from ")
			paths, err := patch.Parse([]byte(out))
			require.NoError(t, err, out)
			assert.ElementsMatch(t, want, names(paths))
			assert.Equal(t, patch.Path{Name: "run", Sensitive: true}, paths[0])
			for _, p := range paths {
				assert.Equal(t, strings.HasSuffix(p.Name, ".bin"), p.Binary, p.Name)
			}
		})
	}
}

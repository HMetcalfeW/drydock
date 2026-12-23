package hack_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readmeDirs are the directories, relative to hack/, whose files hack/README.md must list.
var readmeDirs = []string{".", "crdschemas"}

// readmeRows returns the file names that the README lists: the first cell of each table row, when that cell is
// one name in backticks, as in "| `lib.sh` | Shared code. | ... |". A name in a sentence, in a later cell, or
// next to other text in the first cell is not a listing.
func readmeRows(readme string) map[string]bool {
	rows := map[string]bool{}
	for _, line := range strings.Split(readme, "\n") {
		cells := strings.Split(strings.TrimSpace(line), "|")
		// A row starts with a pipe, so cells[0] is empty and the first cell is cells[1]. One more cell must follow.
		if len(cells) < 3 || cells[0] != "" {
			continue
		}
		name, ok := strings.CutPrefix(strings.TrimSpace(cells[1]), "`")
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, "`")
		if !ok || name == "" || strings.Contains(name, "`") {
			continue
		}
		rows[name] = true
	}
	return rows
}

func missingFromReadme(readme string, names []string) []string {
	rows := readmeRows(readme)
	var missing []string
	for _, name := range names {
		if !rows[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func readmeSkipped(name string) bool {
	return strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_test.py") ||
		name == "README.md" || strings.HasPrefix(name, ".")
}

// readmeFiles lists the files that git tracks directly under each of readmeDirs in hackDir and that the
// README must list, as slash paths relative to hackDir. It asks git, not the file system, so an untracked
// stray such as profile.sh.orig or task.sh~ is not a file the README has to name.
func readmeFiles(t *testing.T, hackDir string) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", hackDir, "ls-files", "-z", "--", ".") //nolint:gosec // fixed tool, repository directory
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "git ls-files in %s: %s", hackDir, stderr.String())

	var names []string
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" || !slices.Contains(readmeDirs, path.Dir(rel)) || readmeSkipped(path.Base(rel)) {
			continue
		}
		names = append(names, rel)
	}
	return names
}

// skipOutsideCheckout says why a test that asks git about the tree at root is to be skipped, or "". A checkout
// has a .git, a directory or, in a linked worktree, a file. An exported tree has none. CI always checks out, so
// with ci set nothing is skipped and the test fails instead.
func skipOutsideCheckout(root, ci string) string {
	if _, err := os.Lstat(filepath.Join(root, ".git")); !errors.Is(err, fs.ErrNotExist) || ci != "" {
		return ""
	}
	return "not a git checkout (no .git at the repository root): git cannot say which files hack/README.md must list"
}

func TestSkipOutsideCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, git, ci string
		skips         bool
	}{
		{name: "an exported tree", skips: true},
		{name: "an exported tree in CI", ci: "true"},
		{name: "an exported tree with CI set to anything", ci: "0"},
		{name: "a checkout", git: "dir"},
		{name: "a linked worktree", git: "file"},
		{name: "a checkout in CI", git: "dir", ci: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			switch tc.git {
			case "dir":
				require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
			case "file":
				writeFile(t, filepath.Join(root, ".git"), "gitdir: elsewhere\n", 0o600)
			}
			assert.Equal(t, tc.skips, skipOutsideCheckout(root, tc.ci) != "")
		})
	}
}

func TestHackReadmeListsEveryScript(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	if why := skipOutsideCheckout(root, os.Getenv("CI")); why != "" {
		t.Skip(why)
	}
	hackDir := filepath.Join(root, "hack")
	readme, err := os.ReadFile(filepath.Join(hackDir, "README.md")) //nolint:gosec // fixed path under the repository
	require.NoError(t, err)
	names := readmeFiles(t, hackDir)
	require.NotEmpty(t, names, "git tracks no files to check in hack/")

	missing := missingFromReadme(string(readme), names)
	assert.Empty(t, missing, "hack/README.md has no table row for %s: add each file to the table that fits it, with its name in backticks in the first cell", strings.Join(missing, ", "))
}

func TestMissingFromReadme(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		readme string
		names  []string
		want   []string
	}{
		{name: "name in the first cell", readme: "| `lib.sh` | shared code |", names: []string{"lib.sh"}},
		{name: "row without spaces", readme: "|`lib.sh`|shared code|", names: []string{"lib.sh"}},
		{name: "row without a closing pipe", readme: "| `lib.sh` | shared code", names: []string{"lib.sh"}},
		{name: "indented row", readme: "  | `lib.sh` | shared code |", names: []string{"lib.sh"}},
		{name: "row in a table", readme: "| File | What |\n|---|---|\n| `lib.sh` | shared code |\n", names: []string{"lib.sh"}},
		{name: "subdirectory path in the first cell", readme: "| `crdschemas/main.go` | schemas |", names: []string{"crdschemas/main.go"}},
		{name: "name missing", readme: "| `task.sh` | runs a task |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "empty readme", readme: "", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "no names", readme: "| `lib.sh` | shared code |", names: nil},
		{name: "only in prose", readme: "Every script sources lib.sh.", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "only in prose, in backticks", readme: "Every script sources `lib.sh` first.", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "only in prose, after a path", readme: "see hack/lib.sh for details", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "only in a link", readme: "[lib](lib.sh)", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "only in a list item", readme: "- `lib.sh` shared code", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "in a later cell", readme: "| `task.sh` | Sources `lib.sh` | `make task` |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "in the last cell", readme: "| `task.sh` | runs a task | `lib.sh` |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "first cell holds two names", readme: "| `lib.sh` and `task.sh` | shared code |", names: []string{"lib.sh", "task.sh"}, want: []string{"lib.sh", "task.sh"}},
		{name: "first cell has other text", readme: "| The `lib.sh` file | shared code |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "first cell has no backticks", readme: "| lib.sh | shared code |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "first cell is empty", readme: "| | `lib.sh` |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "first cell is empty backticks", readme: "| `` | shared code |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "no leading pipe", readme: "`lib.sh` | shared code |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "one cell only", readme: "| `lib.sh`", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "substring of a longer name", readme: "| `mylib.sh` | not the library |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "prefix of a longer name", readme: "| `lib.sha256` | not the library |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "longer extension", readme: "| `lib.sh.bak` | not the library |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "dot is not a wildcard", readme: "| `libXsh` | not a file |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "subdirectory row does not list a top-level file", readme: "| `crdschemas/main.go` | schemas |", names: []string{"main.go"}, want: []string{"main.go"}},
		{name: "top-level row does not list a subdirectory file", readme: "| `main.go` | schemas |", names: []string{"crdschemas/main.go"}, want: []string{"crdschemas/main.go"}},
		{
			name:   "only the missing names come back, in order",
			readme: "| `b.sh` | b |\n| `d.py` | d |\n| `ab.sh` | not b |\n| `c.sh.old` | not c |\nSee a.sh and c.sh.\n",
			names:  []string{"a.sh", "b.sh", "c.sh", "d.py"},
			want:   []string{"a.sh", "c.sh"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, missingFromReadme(tc.readme, tc.names))
		})
	}
}

func TestReadmeFiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		tracked   []string
		untracked []string
		want      []string
	}{
		{
			name:    "scripts and the program",
			tracked: []string{"task.sh", "lint-chart.sh", "local-review-kind.py", "crdschemas/main.go"},
			want:    []string{"task.sh", "lint-chart.sh", "local-review-kind.py", "crdschemas/main.go"},
		},
		{
			name:    "tests are exempt",
			tracked: []string{"task.sh", "hack_test.go", "local_review_kind_test.py", "crdschemas/main_test.go"},
			want:    []string{"task.sh"},
		},
		{
			name:    "the README and hidden files are exempt",
			tracked: []string{"task.sh", "README.md", "crdschemas/README.md", ".DS_Store", "crdschemas/.keep"},
			want:    []string{"task.sh"},
		},
		{
			name:    "a directory that is not in readmeDirs is exempt",
			tracked: []string{"task.sh", "other/deep.sh", "crdschemas/nested/deep.go"},
			want:    []string{"task.sh"},
		},
		{
			name:      "untracked strays are not listed",
			tracked:   []string{"task.sh", "crdschemas/main.go"},
			untracked: []string{"profile.sh.orig", "task.sh~", "scratch.sh", "crdschemas/scratch.go"},
			want:      []string{"task.sh", "crdschemas/main.go"},
		},
		{
			name:      "only untracked files",
			untracked: []string{"profile.sh.orig", "task.sh~"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			gitIn(t, repo, "init", "-q")
			hackDir := filepath.Join(repo, "hack")
			require.NoError(t, os.MkdirAll(hackDir, 0o750))
			// A tracked file outside hack/, to show that the listing stops at the directory it is given.
			writeFile(t, filepath.Join(repo, "outside.sh"), "x\n", 0o600)
			gitIn(t, repo, "add", "outside.sh")
			for _, rel := range tc.tracked {
				writeFile(t, filepath.Join(hackDir, filepath.FromSlash(rel)), "x\n", 0o600)
				// -f: a global ignore file may list .DS_Store.
				gitIn(t, repo, "add", "-f", filepath.Join("hack", filepath.FromSlash(rel)))
			}
			for _, rel := range tc.untracked {
				writeFile(t, filepath.Join(hackDir, filepath.FromSlash(rel)), "x\n", 0o600)
			}

			assert.ElementsMatch(t, tc.want, readmeFiles(t, hackDir))
		})
	}
}

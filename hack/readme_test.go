package hack_test

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readmeDirs are the directories, relative to hack/, whose files hack/README.md must mention.
var readmeDirs = []string{".", "crdschemas"}

// missingFromReadme returns, in order, the names that the README never mentions. A name counts as
// mentioned only as a whole name: lib.sh is in "`lib.sh`", "hack/lib.sh" and "see lib.sh.", and is not
// in "mylib.sh", "lib.sha256" or "lib.sh.bak".
func missingFromReadme(readme string, names []string) []string {
	var missing []string
	for _, name := range names {
		// A character that can continue a file name, before or after, makes the match a part of a longer name.
		// One trailing dot is allowed so that a name at the end of a sentence still counts.
		whole := regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(name) + `(?:\.?$|\.?[^A-Za-z0-9_.-])`)
		if !whole.MatchString(readme) {
			missing = append(missing, name)
		}
	}
	return missing
}

// readmeSkipped reports whether a file name is exempt from the README: tests, the README itself and hidden
// files such as .DS_Store.
func readmeSkipped(name string) bool {
	return strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_test.py") ||
		name == "README.md" || strings.HasPrefix(name, ".")
}

// readmeFiles lists the regular files directly under each of readmeDirs in hackDir that the README must
// mention, as slash paths relative to hackDir.
func readmeFiles(t *testing.T, hackDir string) []string {
	t.Helper()
	var names []string
	for _, dir := range readmeDirs {
		entries, err := os.ReadDir(filepath.Join(hackDir, filepath.FromSlash(dir)))
		require.NoError(t, err)
		for _, entry := range entries {
			if !entry.Type().IsRegular() || readmeSkipped(entry.Name()) {
				continue
			}
			names = append(names, path.Join(dir, entry.Name()))
		}
	}
	return names
}

// TestHackReadmeListsEveryScript: a file added to hack/ or hack/crdschemas/ without a line in hack/README.md fails.
func TestHackReadmeListsEveryScript(t *testing.T) {
	t.Parallel()
	hackDir := filepath.Join(repoRoot(t), "hack")
	readme, err := os.ReadFile(filepath.Join(hackDir, "README.md")) //nolint:gosec // fixed path under the repository
	require.NoError(t, err)
	names := readmeFiles(t, hackDir)
	require.NotEmpty(t, names, "hack/ holds no files to check")

	missing := missingFromReadme(string(readme), names)
	assert.Empty(t, missing, "hack/README.md does not mention %s: add each file to the table that fits it", strings.Join(missing, ", "))
}

func TestMissingFromReadme(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		readme string
		names  []string
		want   []string
	}{
		{name: "name present", readme: "| `lib.sh` | shared code |", names: []string{"lib.sh"}},
		{name: "name missing", readme: "| `task.sh` | runs a task |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "empty readme", readme: "", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "no names", readme: "| `lib.sh` | shared code |", names: nil},
		{name: "substring of a longer name", readme: "| `mylib.sh` | not the library |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "prefix of a longer name", readme: "| `lib.sha256` | not the library |", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "longer extension", readme: "keep lib.sh.bak out of the tree", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "dot is not a wildcard", readme: "libXsh is not a file", names: []string{"lib.sh"}, want: []string{"lib.sh"}},
		{name: "after a path", readme: "see hack/lib.sh for details", names: []string{"lib.sh"}},
		{name: "relative link", readme: "[lib](lib.sh)", names: []string{"lib.sh"}},
		{name: "end of a sentence", readme: "Every script sources lib.sh.", names: []string{"lib.sh"}},
		{name: "whole text", readme: "lib.sh", names: []string{"lib.sh"}},
		{name: "start of a line", readme: "intro\nlib.sh runs first\n", names: []string{"lib.sh"}},
		{name: "subdirectory path present", readme: "| `crdschemas/main.go` | schemas |", names: []string{"crdschemas/main.go"}},
		{name: "subdirectory file named alone", readme: "| `main.go` | schemas |", names: []string{"crdschemas/main.go"}, want: []string{"crdschemas/main.go"}},
		{
			name:   "only the missing names come back, in order",
			readme: "`b.sh` and `d.py` are listed, `ab.sh` and `c.sh.old` are not the right files",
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
	dir := t.TempDir()
	for _, rel := range []string{
		"task.sh", "lint-chart.sh", "local-review-kind.py", "crdschemas/main.go", // listed
		"hack_test.go", "local_review_kind_test.py", "crdschemas/main_test.go", // tests
		"README.md", "crdschemas/README.md", ".DS_Store", // exempt
		"other/deep.sh", // a directory that is not in readmeDirs
	} {
		writeFile(t, filepath.Join(dir, filepath.FromSlash(rel)), "x\n", 0o600)
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0o750))
	require.NoError(t, os.Symlink("task.sh", filepath.Join(dir, "link.sh")))

	assert.ElementsMatch(t,
		[]string{"task.sh", "lint-chart.sh", "local-review-kind.py", "crdschemas/main.go"},
		readmeFiles(t, dir))
}

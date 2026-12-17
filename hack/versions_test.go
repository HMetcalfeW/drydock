package hack_test

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVersionsEnvIsData: lib.sh reads install/versions.env as KEY=VALUE data, never as shell.
func TestVersionsEnvIsData(t *testing.T) {
	t.Parallel()
	read := func(t *testing.T, content string) (result, string) {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		copyFile(t, filepath.Join(repoRoot(t), "hack", "lib.sh"), filepath.Join(root, "hack", "lib.sh"), 0o700)
		writeFile(t, filepath.Join(root, "install", "versions.env"), content, 0o600)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", `cd "$1" && . "$1/hack/lib.sh" && echo "go=$GO_VERSION image=$KIND_NODE_IMAGE"`, "bash", root) //nolint:gosec // fixed shell, test arguments
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		res := result{}
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			require.ErrorAs(t, err, &ee)
			res.code = ee.ExitCode()
		}
		res.stdout, res.stderr = out.String(), errb.String()
		return res, root
	}
	t.Run("plain data is exported", func(t *testing.T) {
		res, _ := read(t, "# a comment\n\nGO_VERSION=1.2.3\nKIND_NODE_IMAGE=kindest/node:v1@sha256:abc\nLAST=1")
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "go=1.2.3 image=kindest/node:v1@sha256:abc\n", res.stdout)
	})
	for name, line := range map[string]string{
		"a command substitution":   "GO_VERSION=$(touch pwned)",
		"a backtick":               "GO_VERSION=`touch pwned`",
		"a semicolon":              "GO_VERSION=1;touch pwned",
		"an ampersand":             "GO_VERSION=1&touch pwned",
		"a bare command":           "touch pwned",
		"a quote":                  `GO_VERSION="1"`,
		"a space":                  "GO_VERSION=1 2",
		"a lower case name":        "go_version=1",
		"an export prefix":         "export GO_VERSION=1",
		"a variable reference":     "GO_VERSION=$HOME",
		"a redirection":            "GO_VERSION=1>pwned",
		"a leading space":          " GO_VERSION=1",
		"a process substitution":   "GO_VERSION=<(touch pwned)",
		"a here-string":            "GO_VERSION=<<<x",
		"a name with a dash":       "GO-VERSION=1",
		"a carriage return ending": "GO_VERSION=1\r",
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			res, root := read(t, "GO_VERSION=1.0\n"+line+"\n")
			assert.Equal(t, 1, res.code, "stdout %q", res.stdout)
			assert.Contains(t, res.stderr, "install/versions.env line 2 is not KEY=VALUE")
			assert.NoFileExists(t, filepath.Join(root, "pwned"), "nothing in the file ran")
			assert.NoFileExists(t, "pwned")
		})
	}
}

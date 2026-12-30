package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerScript is a fake binary that leaves MARKER behind if it is run, and answers as the pinned kind.
func markerScript(tf *toolsFixture, marker string) string {
	return "#!/bin/sh\n: >'" + marker + "'\necho 'kind v" + tf.pins["KIND_VERSION"] + "'\n"
}

// TestToolsKeepsByDigest: tools.sh keeps .bin/<tool> only when it is a plain executable file with the
// digest install/binaries.sha256 holds for this platform, and never runs what it finds there.
func TestToolsKeepsByDigest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// arrange changes the installed .bin/kind at bin; marker is what a run of a planted script leaves.
		arrange func(t *testing.T, tf *toolsFixture, bin, marker string)
		kept    bool
	}{
		{"a file with the tracked digest is kept", func(t *testing.T, tf *toolsFixture, bin, marker string) {
			t.Helper()
			content := markerScript(tf, marker)
			writeFile(t, bin, content, 0o700)
			tf.registerBinary(t, "kind", sha(content))
		}, true},
		{"a script that reports the pinned version but has another digest is replaced", func(t *testing.T, tf *toolsFixture, bin, marker string) {
			t.Helper()
			writeFile(t, bin, markerScript(tf, marker), 0o700)
		}, false},
		{"a link to the right binary is replaced", func(t *testing.T, tf *toolsFixture, bin, _ string) {
			t.Helper()
			elsewhere := filepath.Join(tf.rec, "elsewhere")
			require.NoError(t, os.Rename(bin, elsewhere))
			require.NoError(t, os.Symlink(elsewhere, bin))
		}, false},
		{"a link to a directory is replaced", func(t *testing.T, tf *toolsFixture, bin, _ string) {
			t.Helper()
			dir := filepath.Join(tf.rec, "dir")
			require.NoError(t, os.Mkdir(dir, 0o750))
			require.NoError(t, os.Remove(bin))
			require.NoError(t, os.Symlink(dir, bin))
		}, false},
		{"the right binary without the executable bit is replaced", func(t *testing.T, _ *toolsFixture, bin, _ string) {
			t.Helper()
			require.NoError(t, os.Chmod(bin, 0o600))
		}, false},
		{"a missing tool is installed", func(t *testing.T, _ *toolsFixture, bin, _ string) {
			t.Helper()
			require.NoError(t, os.Remove(bin))
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tf := newToolsFixture(t)
			first := tf.run(t, "tools.sh", nil)
			require.Equal(t, 0, first.code, first.stderr)
			bin := filepath.Join(tf.root, ".bin", "kind")
			marker := filepath.Join(tf.rec, "ran")
			tc.arrange(t, tf, bin, marker)
			// With no cached asset, a reinstall has to download.
			require.NoError(t, os.RemoveAll(filepath.Join(tf.root, ".cache")))
			before := len(tf.urls(t))

			res := tf.run(t, "tools.sh", nil)

			require.Equal(t, 0, res.code, res.stderr)
			assert.NoFileExists(t, marker, "nothing in .bin is run")
			info, err := os.Lstat(bin)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular(), "a plain file")
			if tc.kept {
				assert.Len(t, tf.urls(t), before, "no download")
				assert.Equal(t, len(allTools), strings.Count(res.stderr, "already at the pinned version"))
				return
			}
			assert.Equal(t, []string{expectedURL(tf.pins, "kind", tf.plat)}, tf.urls(t)[before:])
			assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
			data, err := os.ReadFile(bin) //nolint:gosec // fixture file
			require.NoError(t, err)
			assert.Equal(t, tf.binaries[tf.plat+"/kind"], sha(string(data)))
		})
	}
}

func TestToolsDigestRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		arrange func(t *testing.T, tf *toolsFixture)
		want    func(tf *toolsFixture) string
	}{
		{"no tracked digest for this platform", func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			path := filepath.Join(tf.root, "install", "binaries.sha256")
			data, err := os.ReadFile(path) //nolint:gosec // fixture file
			require.NoError(t, err)
			var keep []string
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.Contains(line, tf.plat+"/kubectl ") {
					keep = append(keep, line)
				}
			}
			writeFile(t, path, strings.Join(keep, "\n"), 0o600)
		}, func(tf *toolsFixture) string {
			return "install/binaries.sha256 has no hash for " + tf.plat + "/kubectl; run hack/tools.sh --update-binaries"
		}},
		{"no digest file", func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tf.root, "install", "binaries.sha256")))
		}, func(*toolsFixture) string { return "run hack/tools.sh --update-binaries" }},
		{"a directory where the binary goes", func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(tf.root, ".bin", "kubectl"), 0o750))
		}, func(*toolsFixture) string { return "refusing directory destination" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tf := newToolsFixture(t)
			tc.arrange(t, tf)

			res := tf.run(t, "tools.sh", nil)

			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.want(tf))
			assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "kubectl"))
		})
	}
}

// TestToolsLooksNothingUpInBin: tools.sh runs no file of .bin, one named bash or like a system tool
// included, however the caller's PATH spells .bin, run by make or by itself.
func TestToolsLooksNothingUpInBin(t *testing.T) {
	t.Parallel()
	planted := []string{"bash", "dirname", "uname", "awk", "cut", "tr", "sha256sum", "shasum", "curl", "mktemp", "mkdir", "rm",
		"tar", "unzip", "install", "mv"}
	cases := []struct {
		name string
		// entry returns the PATH entry for .bin that the caller sets; nil runs `make tools`, which sets its own.
		entry func(t *testing.T, tf *toolsFixture) string
	}{
		{"the absolute path", func(_ *testing.T, tf *toolsFixture) string { return filepath.Join(tf.root, ".bin") }},
		{"a relative path", func(*testing.T, *toolsFixture) string { return ".bin" }},
		{"a trailing slash", func(_ *testing.T, tf *toolsFixture) string { return filepath.Join(tf.root, ".bin") + "/" }},
		{"through a link to the checkout", func(t *testing.T, tf *toolsFixture) string {
			t.Helper()
			link := filepath.Join(tf.rec, "checkout")
			require.NoError(t, os.Symlink(tf.root, link))
			return filepath.Join(link, ".bin")
		}},
		{"make tools", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tf := newToolsFixture(t)
			bin := filepath.Join(tf.root, ".bin")
			marker := filepath.Join(tf.rec, "ran")
			for _, name := range planted {
				writeFile(t, filepath.Join(bin, name), "#!/bin/sh\necho "+name+" >>'"+marker+"'\nexit 0\n", 0o700)
			}
			writeFile(t, filepath.Join(bin, "kind"), markerScript(tf, marker), 0o700)

			var res result
			if tc.entry == nil {
				for _, rel := range []string{"Makefile", "hack/make-shell.sh"} {
					copyFile(t, filepath.Join(repoRoot(t), rel), filepath.Join(tf.root, rel), 0o700)
				}
				res = tf.make(t, "tools")
			} else {
				entry := tc.entry(t, tf)
				cmd := exec.CommandContext(t.Context(), filepath.Join(tf.root, "hack", "tools.sh")) //nolint:gosec // fixture script
				cmd.Dir = tf.root
				cmd.Env = tf.env("PATH=" + entry + ":" + tf.stubs + ":" + entry + ":" + tf.sys)
				tf.writeTestEnv(t, cmd.Env)
				res = tf.finish(t, "tools.sh", cmd)
			}

			require.Equal(t, 0, res.code, res.stderr)
			assert.NoFileExists(t, marker)
			assert.Len(t, tf.urls(t), len(allTools))
			data, err := os.ReadFile(filepath.Join(bin, "kind")) //nolint:gosec // fixture file
			require.NoError(t, err)
			assert.Equal(t, tf.binaries[tf.plat+"/kind"], sha(string(data)), "the other kind is replaced")
		})
	}
}

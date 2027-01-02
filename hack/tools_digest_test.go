package hack_test

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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
				assert.Equal(t, len(allTools), strings.Count(res.stderr, "matches install/binaries.sha256"))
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

// TestToolsStaleAssetColumn: tools.sh stops before it installs anything when a line of
// install/binaries.sha256 for this platform was made from an asset other than the one pinned now.
func TestToolsStaleAssetColumn(t *testing.T) {
	t.Parallel()
	stale := func(tf *toolsFixture, tool string) string {
		return "install/binaries.sha256: " + tf.plat + "/" + tool +
			" was made from another asset than checksums.txt pins; run hack/tools.sh --update-binaries"
	}
	t.Run("a stale last line installs nothing", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		tool := allTools[len(allTools)-1]
		tf.setAssetColumn(t, tf.plat+"/"+tool, strings.Repeat("0", 64))

		res := tf.run(t, "tools.sh", nil)

		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, stale(tf, tool))
		assert.Empty(t, tf.urls(t), "nothing is downloaded")
		assert.NoDirExists(t, filepath.Join(tf.root, ".bin"))
	})
	t.Run("a current line keeps the tool", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		require.Equal(t, 0, tf.run(t, "tools.sh", nil).code)
		before := len(tf.urls(t))

		res := tf.run(t, "tools.sh", nil)

		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "helm matches install/binaries.sha256")
		assert.Len(t, tf.urls(t), before, "no download")
	})
	t.Run("a version bump stops until --update-binaries", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		require.Equal(t, 0, tf.run(t, "tools.sh", nil).code)
		bin := filepath.Join(tf.root, ".bin", "helm")
		old, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)

		// Bump HELM_VERSION and checksums.txt, and serve the new release for every platform.
		pins := tf.bumpPin(t, "HELM_VERSION")
		sums, err := os.ReadFile(filepath.Join(tf.root, "install", "checksums.txt"))
		require.NoError(t, err)
		var added strings.Builder
		added.Write(sums)
		var bumped string
		for _, p := range allPlatforms {
			inner := versionStub("v" + pins["HELM_VERSION"] + " " + p)
			content := tarGz(t, expectedMember(pins, "helm", p), inner)
			writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(pins, "helm", p))), content, 0o600)
			added.WriteString(sha(content) + "  " + expectedAsset(pins, "helm", p) + "\n")
			if p == tf.plat {
				bumped = inner
			}
		}
		tf.write(t, "install/checksums.txt", added.String())
		before := len(tf.urls(t))

		res := tf.run(t, "tools.sh", nil)

		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, stale(tf, "helm"))
		assert.NotContains(t, res.stderr, "matches install/binaries.sha256")
		assert.Len(t, tf.urls(t), before, "nothing is downloaded")
		kept, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, string(old), string(kept), "nothing is installed")

		for _, mode := range []string{"--verify-all", "--update-binaries"} {
			res = tf.run(t, "tools.sh", []string{mode})
			require.Equal(t, 0, res.code, "%s: %s", mode, res.stderr)
		}
		for _, args := range [][]string{nil, {"--check-binaries"}, {"--verify-binaries"}} {
			res = tf.run(t, "tools.sh", args)
			require.Equal(t, 0, res.code, "%v: %s", args, res.stderr)
		}
		got, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, bumped, string(got), "make tools installs the new version")
	})
	t.Run("a bump of versions.env alone keeps a tool with an unversioned asset name", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		require.Equal(t, 0, tf.run(t, "tools.sh", nil).code)
		bin := filepath.Join(tf.root, ".bin", "kubectl")
		old, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)
		tf.bumpPin(t, "KUBECTL_VERSION")
		// With no cached asset, a reinstall would have to download.
		require.NoError(t, os.RemoveAll(filepath.Join(tf.root, ".cache")))
		before := len(tf.urls(t))

		res := tf.run(t, "tools.sh", nil)

		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "kubectl matches install/binaries.sha256")
		assert.NotContains(t, res.stderr, "already at the pinned version")
		assert.Len(t, tf.urls(t), before, "no download")
		kept, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, string(old), string(kept), "the installed binary stays")
	})
}

// bumpPin appends 9 to the version of key in the fixture's install/versions.env alone, and returns the
// pins as they are then.
func (tf *toolsFixture) bumpPin(t *testing.T, key string) map[string]string {
	t.Helper()
	pins := maps.Clone(tf.pins)
	pins[key] += "9"
	env := filepath.Join(tf.root, "install", "versions.env")
	data, err := os.ReadFile(env) //nolint:gosec // fixture file
	require.NoError(t, err)
	from, to := key+"="+tf.pins[key]+"\n", key+"="+pins[key]+"\n"
	require.Contains(t, string(data), from)
	writeFile(t, env, strings.Replace(string(data), from, to, 1), 0o600)
	return pins
}

// TestToolsCheckBinariesLines: which lines of the two files --check-binaries reads as entries, and what it
// says, in order, about the ones it refuses. The files are the committed ones, edited.
func TestToolsCheckBinariesLines(t *testing.T) {
	t.Parallel()
	const (
		binaries  = "install/binaries.sha256"
		checksums = "install/checksums.txt"
		logged    = "tools.sh: install/binaries.sha256"
		jqEntry   = "  linux-amd64/jq  "
		jqAsset   = "  jq-linux-amd64\n"
	)
	// line returns the line of data that holds substr, with its newline.
	line := func(t *testing.T, data, substr string) string {
		t.Helper()
		for _, l := range strings.SplitAfter(data, "\n") {
			if strings.Contains(l, substr) && !strings.HasPrefix(l, "#") {
				return l
			}
		}
		require.Fail(t, "no line holds "+substr)
		return ""
	}
	appended := func(extra string) func(*testing.T, string) string {
		return func(_ *testing.T, data string) string { return data + extra }
	}
	noFinalNewline := func(_ *testing.T, data string) string { return strings.TrimSuffix(data, "\n") }
	without := func(substr string) func(*testing.T, string) string {
		return func(t *testing.T, data string) string {
			t.Helper()
			return strings.Replace(data, line(t, data, substr), "", 1)
		}
	}
	stale := logged + ": linux-amd64/jq was made from another asset than checksums.txt pins; run hack/tools.sh --update-binaries"
	bare := logged + ": linux-amd64/jq is a bare binary, so its digest is its asset's"
	problems := func(n string) string { return "tools.sh: error: " + n + " problem(s) in install/binaries.sha256" }
	ignored := "\n# a comment\n   # an indented one\n \t \n#x linux-amd64/jq y\n"
	replaced := func(from, to string) func(*testing.T, string) string {
		return func(t *testing.T, data string) string {
			t.Helper()
			require.Contains(t, data, from)
			return strings.Replace(data, from, to, 1)
		}
	}
	oddByte := func(rel string) []string {
		return []string{"tools.sh: error: " + rel + " holds a byte other than printable ASCII, tab, LF and CR"}
	}
	// A locale in which bytes outside ASCII can be printable characters.
	utf8Locale := []string{"LANG=en_US.UTF-8"}
	cases := []struct {
		name  string
		edits map[string]func(*testing.T, string) string
		env   []string
		want  []string // the whole of stderr; nil means the check passes
	}{
		{name: "the committed files"},
		{name: "an indented line is an entry", edits: map[string]func(*testing.T, string) string{
			binaries: appended("  \tlonely\n"),
		}, want: []string{logged + " has 37 entries, want 36", problems("1")}},
		{name: "a NUL inside a key of binaries.sha256", edits: map[string]func(*testing.T, string) string{
			binaries: replaced("linux-amd64/jq", "linux-am\x00d64/jq"),
		}, want: oddByte(binaries)},
		{name: "a NUL inside an asset of checksums.txt", edits: map[string]func(*testing.T, string) string{
			checksums: replaced(jqAsset, "  jq-linux-am\x00d64\n"),
		}, want: oddByte(checksums)},
		{name: "a byte that is not UTF-8 on a line of binaries.sha256", edits: map[string]func(*testing.T, string) string{
			binaries: appended("\xff\n"),
		}, env: utf8Locale, want: oddByte(binaries)},
		{name: "a byte that is not UTF-8 on a line of checksums.txt", edits: map[string]func(*testing.T, string) string{
			checksums: appended("\xff\n"),
		}, env: utf8Locale, want: oddByte(checksums)},
		{name: "a letter outside ASCII in a comment of binaries.sha256", edits: map[string]func(*testing.T, string) string{
			binaries: appended("# \u00e9\n"),
		}, env: utf8Locale, want: oddByte(binaries)},
		{name: "a letter outside ASCII in a comment of checksums.txt", edits: map[string]func(*testing.T, string) string{
			checksums: appended("# \u00e9\n"),
		}, env: utf8Locale, want: oddByte(checksums)},
		{name: "a control byte", edits: map[string]func(*testing.T, string) string{
			binaries: appended("# \x01\n"),
		}, want: oddByte(binaries)},
		{name: "comments and blank lines", edits: map[string]func(*testing.T, string) string{
			binaries: appended(ignored), checksums: appended(ignored),
		}},
		{name: "last lines with no newline", edits: map[string]func(*testing.T, string) string{
			binaries: noFinalNewline, checksums: noFinalNewline,
		}},
		{name: "a line of one field is an entry", edits: map[string]func(*testing.T, string) string{
			binaries: appended("lonely"),
		}, want: []string{logged + " has 37 entries, want 36", problems("1")}},
		{name: "a commented-out entry", edits: map[string]func(*testing.T, string) string{
			binaries: func(t *testing.T, data string) string {
				t.Helper()
				l := line(t, data, jqEntry)
				return strings.Replace(data, l, "# "+l, 1)
			},
		}, want: []string{
			logged + " has 0 entries for linux-amd64/jq, want 1",
			logged + " has 35 entries, want 36",
			problems("2"),
		}},
		{name: "a carriage return ends an entry", edits: map[string]func(*testing.T, string) string{
			binaries: func(t *testing.T, data string) string {
				t.Helper()
				l := line(t, data, jqEntry)
				return strings.Replace(data, l, strings.TrimSuffix(l, "\n")+"\r\n", 1)
			},
		}, want: []string{stale, problems("1")}},
		{name: "a checksum listed twice matches no entry", edits: map[string]func(*testing.T, string) string{
			checksums: func(t *testing.T, data string) string {
				t.Helper()
				return data + line(t, data, jqAsset)
			},
		}, want: []string{stale, bare, problems("2")}},
		{name: "an asset with no checksum stops the check there", edits: map[string]func(*testing.T, string) string{
			binaries: without("  darwin-arm64/helm  "), checksums: without(jqAsset),
		}, want: []string{
			logged + " has 0 entries for darwin-arm64/helm, want 1",
			"tools.sh: error: no checksum for jq-linux-amd64 in install/checksums.txt",
		}},
	}
	// committed is a fixture with the committed files: newFixture's binaries.sha256 names its kind stub.
	committed := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(t, "tools.sh")
		copyFile(t, filepath.Join(repoRoot(t), binaries), filepath.Join(f.root, binaries), 0o600)
		return f
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := committed(t)
			for rel, edit := range tc.edits {
				f.write(t, rel, edit(t, readFileString(t, filepath.Join(f.root, rel))))
			}

			res := f.run(t, "tools.sh", []string{"--check-binaries"}, tc.env...)

			if tc.want == nil {
				assert.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, logged+" is complete and matches install/checksums.txt\n", res.stderr)
				return
			}
			assert.Equal(t, 1, res.code)
			assert.Equal(t, strings.Join(tc.want, "\n")+"\n", res.stderr)
		})
	}
	t.Run("no checksums file", func(t *testing.T) {
		t.Parallel()
		f := committed(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, checksums)))

		res := f.run(t, "tools.sh", []string{"--check-binaries"})

		assert.Equal(t, 1, res.code)
		assert.Equal(t, "tools.sh: error: missing "+filepath.Join(f.root, checksums)+"\n", res.stderr)
	})
}

// TestToolsRunFromHack: bash tools.sh, with hack/ as the working directory, sources the lib.sh beside it,
// and stops when it cannot.
func TestToolsRunFromHack(t *testing.T) {
	t.Parallel()
	fromHack := func(t *testing.T, tf *toolsFixture) result {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "tools.sh")
		cmd.Dir = filepath.Join(tf.root, "hack")
		cmd.Env = tf.env()
		tf.writeTestEnv(t, cmd.Env)
		return tf.finish(t, "tools.sh", cmd)
	}
	t.Run("it installs the tools", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)

		res := fromHack(t, tf)

		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, tf.urls(t), len(allTools))
		for _, tool := range allTools {
			data, err := os.ReadFile(filepath.Join(tf.root, ".bin", tool)) //nolint:gosec // fixture file
			require.NoError(t, err)
			assert.Equal(t, tf.binaries[tf.plat+"/"+tool], sha(string(data)), tool)
		}
	})
	t.Run("a missing lib.sh stops the script", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.root, "hack", "lib.sh")))

		res := fromHack(t, tf)

		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "./lib.sh: No such file or directory")
		assert.NotContains(t, res.stderr, "command not found", "nothing after the source runs")
		assert.Empty(t, tf.urls(t), "nothing is downloaded")
		assert.NoDirExists(t, filepath.Join(tf.root, ".cache"))
	})
}

// TestToolsInstallReachesBin: tools.sh logs an install only when .bin/<tool> ends up as the binary
// install/binaries.sha256 tracks, whatever was at the temporary path it installs through.
func TestToolsInstallReachesBin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// arrange puts something at tmp; dir is an empty directory outside .bin.
		arrange func(t *testing.T, tmp, dir string)
	}{
		{"a directory at the temporary path is removed", func(t *testing.T, tmp, _ string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(tmp, 0o750))
		}},
		{"a link to a directory at the temporary path is removed", func(t *testing.T, tmp, dir string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Dir(tmp), 0o750))
			require.NoError(t, os.Symlink(dir, tmp))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tf := newToolsFixture(t)
			dir := filepath.Join(tf.rec, "dir")
			require.NoError(t, os.Mkdir(dir, 0o750))
			tc.arrange(t, filepath.Join(tf.root, ".bin", ".kubectl.new"), dir)

			res := tf.run(t, "tools.sh", nil)

			require.Equal(t, 0, res.code, res.stderr)
			bin := filepath.Join(tf.root, ".bin", "kubectl")
			info, err := os.Lstat(bin)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "a plain file, not %s", info.Mode())
			data, err := os.ReadFile(bin) //nolint:gosec // fixture file
			require.NoError(t, err)
			assert.Equal(t, tf.binaries[tf.plat+"/kubectl"], sha(string(data)))
			left, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, left, "nothing is written through the link")
		})
	}
	t.Run("a binary without the tracked digest is not reported as installed", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		tf.registerBinary(t, "kubectl", strings.Repeat("0", 64))

		res := tf.run(t, "tools.sh", nil)

		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, ".bin/kubectl is not the binary install/binaries.sha256 tracks for "+tf.plat+"/kubectl")
		assert.NotContains(t, res.stderr, "installed kubectl")
	})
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

// mainCheckout is a directory that stands for a main checkout: its .cache holds the host platform's assets
// of TOOLS, and the fixture's .git names it as a linked worktree's does.
func (tf *toolsFixture) mainCheckout(t *testing.T, tools ...string) string {
	t.Helper()
	main := filepath.Join(t.TempDir(), "main checkout")
	require.NoError(t, os.MkdirAll(filepath.Join(main, ".cache"), 0o750))
	for _, tool := range tools {
		asset := expectedAsset(tf.pins, tool, tf.plat)
		writeFile(t, filepath.Join(main, ".cache", asset), tf.served[asset], 0o600)
	}
	tf.write(t, ".git", "gitdir: "+main+"/.git/worktrees/wt\n")
	return main
}

// stubCopy makes cp write other bytes and then run end when it copies out of the directory of src. The curl
// stub runs cp too, and that copy works.
func (tf *toolsFixture) stubCopy(t *testing.T, src, end string) {
	t.Helper()
	tf.stub(t, "cp", `case "$1" in
  '`+filepath.Dir(src)+`'/*) echo partial >"$2"; `+end+` ;;
esac
exec '`+filepath.Join(tf.sys, "cp")+`' "$@"`)
}

// hostURLs are the downloads of a full install.
func (tf *toolsFixture) hostURLs() []string {
	var out []string
	for _, tool := range allTools {
		out = append(out, expectedURL(tf.pins, tool, tf.plat))
	}
	return out
}

// requireCacheHoldsOnlyAssets fails when .cache holds anything but the host platform's assets, each a plain
// file with the served content: no temporary file and nothing rejected.
func (tf *toolsFixture) requireCacheHoldsOnlyAssets(t *testing.T) {
	t.Helper()
	var want []string
	for _, tool := range allTools {
		want = append(want, expectedAsset(tf.pins, tool, tf.plat))
	}
	entries, err := os.ReadDir(filepath.Join(tf.root, ".cache"))
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
		require.True(t, e.Type().IsRegular(), "%s is %s", e.Name(), e.Type())
		assert.Equal(t, tf.served[e.Name()], readFileString(t, filepath.Join(tf.root, ".cache", e.Name())), e.Name())
	}
	assert.ElementsMatch(t, want, got)
}

// TestToolsCopiesFromMainCheckout: in a linked worktree an asset the main checkout's .cache holds is copied,
// not downloaded, and only a copy with the pinned digest is used.
func TestToolsCopiesFromMainCheckout(t *testing.T) {
	t.Parallel()
	t.Run("the right assets are copied and the sources stay", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		main := tf.mainCheckout(t, allTools...)
		before := map[string]os.FileInfo{}
		for _, tool := range allTools {
			asset := expectedAsset(tf.pins, tool, tf.plat)
			info, err := os.Lstat(filepath.Join(main, ".cache", asset))
			require.NoError(t, err)
			before[asset] = info
		}

		res := tf.run(t, "tools.sh", nil)

		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, tf.urls(t), "no download")
		tf.requireCacheHoldsOnlyAssets(t)
		for asset, was := range before {
			assert.Contains(t, res.stderr, "copied "+asset+" from the main checkout")
			source := filepath.Join(main, ".cache", asset)
			info, err := os.Lstat(source)
			require.NoError(t, err)
			assert.True(t, os.SameFile(was, info), "the source is not replaced")
			assert.Equal(t, was.Mode(), info.Mode())
			assert.Equal(t, was.ModTime(), info.ModTime())
			assert.Equal(t, tf.served[asset], readFileString(t, source))
			copied, err := os.Lstat(filepath.Join(tf.root, ".cache", asset))
			require.NoError(t, err)
			assert.False(t, os.SameFile(info, copied), "a copy, not a hard link")
		}
		entries, err := os.ReadDir(filepath.Join(main, ".cache"))
		require.NoError(t, err)
		assert.Len(t, entries, len(allTools), "nothing is added to the main checkout")
		for _, tool := range allTools {
			assert.Equal(t, tf.binaries[tf.plat+"/"+tool], sha(readFileString(t, filepath.Join(tf.root, ".bin", tool))), tool)
		}
	})

	// A source that cannot be used costs the download of that asset and nothing else.
	rejected := []struct {
		name string
		// arrange changes the main checkout's copy of kind at src, whose right content is content.
		arrange func(t *testing.T, tf *toolsFixture, src, content string)
		skip    bool
	}{
		{name: "a wrong digest", arrange: func(t *testing.T, _ *toolsFixture, src, content string) {
			t.Helper()
			writeFile(t, src, content+"more", 0o600)
		}},
		{name: "a truncated file", arrange: func(t *testing.T, _ *toolsFixture, src, content string) {
			t.Helper()
			writeFile(t, src, content[:len(content)/2], 0o600)
		}},
		{name: "a link to the right file", arrange: func(t *testing.T, tf *toolsFixture, src, content string) {
			t.Helper()
			elsewhere := filepath.Join(tf.rec, "elsewhere")
			writeFile(t, elsewhere, content, 0o600)
			require.NoError(t, os.Remove(src))
			require.NoError(t, os.Symlink(elsewhere, src))
		}},
		{name: "a directory", arrange: func(t *testing.T, _ *toolsFixture, src, _ string) {
			t.Helper()
			require.NoError(t, os.Remove(src))
			require.NoError(t, os.Mkdir(src, 0o750))
		}},
		{name: "a named pipe", arrange: func(t *testing.T, _ *toolsFixture, src, content string) {
			t.Helper()
			require.NoError(t, os.Remove(src))
			require.NoError(t, syscall.Mkfifo(src, 0o600))
			// The right content waits for a reader, so a script that opens the pipe uses it and does not hang.
			done := make(chan struct{})
			go func() {
				defer close(done)
				if w, err := os.OpenFile(src, os.O_WRONLY, 0); err == nil { //nolint:gosec // the test's own pipe
					_, _ = w.WriteString(content)
					_ = w.Close()
				}
			}()
			t.Cleanup(func() {
				// With a reader the writer's open returns.
				r, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the same
				if assert.NoError(t, err) {
					<-done
					_ = r.Close()
				}
			})
		}},
		{name: "an unreadable file", arrange: func(t *testing.T, _ *toolsFixture, src, _ string) {
			t.Helper()
			require.NoError(t, os.Chmod(src, 0))
		}, skip: os.Geteuid() == 0},
		{name: "a copy that fails part of the way", arrange: func(t *testing.T, tf *toolsFixture, src, _ string) {
			t.Helper()
			tf.stubCopy(t, src, `echo "cp: no space left on device" >&2; exit 1`)
		}},
		{name: "a wrong copy of the right file", arrange: func(t *testing.T, tf *toolsFixture, src, _ string) {
			t.Helper()
			tf.stubCopy(t, src, "exit 0")
		}},
	}
	for _, tc := range rejected {
		t.Run(tc.name+" is downloaded instead", func(t *testing.T) {
			t.Parallel()
			if tc.skip {
				t.Skip("root reads every file")
			}
			tf := newToolsFixture(t)
			main := tf.mainCheckout(t, "kind")
			asset := expectedAsset(tf.pins, "kind", tf.plat)
			tc.arrange(t, tf, filepath.Join(main, ".cache", asset), tf.served[asset])

			res := tf.run(t, "tools.sh", nil)

			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tf.hostURLs(), tf.urls(t))
			assert.Contains(t, res.stderr, "downloading "+asset)
			assert.NotContains(t, res.stderr, "copied ")
			tf.requireCacheHoldsOnlyAssets(t)
		})
	}

	t.Run("the local cache wins", func(t *testing.T) {
		t.Parallel()
		tf := newToolsFixture(t)
		tf.mainCheckout(t, allTools...)
		asset := expectedAsset(tf.pins, "kind", tf.plat)
		writeFile(t, filepath.Join(tf.root, ".cache", asset), tf.served[asset], 0o600)

		res := tf.run(t, "tools.sh", nil)

		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "cached "+asset)
		assert.NotContains(t, res.stderr, "copied "+asset)
		assert.Empty(t, tf.urls(t), "no download")
	})

	// A copy of the old version would hide a bump that forgot install/checksums.txt.
	for mode, code := range map[string]int{
		"--verify-all":      0,
		"--update-binaries": 0,
		"--verify-binaries": 1, // the fixture tracks the binaries of the host's platform only
	} {
		t.Run(mode+" downloads all the same", func(t *testing.T) {
			t.Parallel()
			tf := newToolsFixture(t)
			tf.mainCheckout(t, allTools...)

			res := tf.run(t, "tools.sh", []string{mode})

			require.Equal(t, code, res.code, res.stderr)
			assert.NotContains(t, res.stderr, "copied ")
			assert.Len(t, tf.urls(t), 36)
		})
	}
}

// TestToolsLooksOnlyFromALinkedWorktree: only a .git file of the one form names a main checkout. Each case
// here leads to a main checkout that holds every asset, for a reader that is looser than that.
func TestToolsLooksOnlyFromALinkedWorktree(t *testing.T) {
	t.Parallel()
	gitFile := func(content func(main string) string) func(*testing.T, *toolsFixture, string) {
		return func(t *testing.T, tf *toolsFixture, main string) {
			t.Helper()
			tf.write(t, ".git", content(main))
		}
	}
	cases := []struct {
		name    string
		arrange func(t *testing.T, tf *toolsFixture, main string)
	}{
		{"no .git", func(t *testing.T, tf *toolsFixture, _ string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tf.root, ".git")))
		}},
		{"the main checkout itself", func(t *testing.T, tf *toolsFixture, _ string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tf.root, ".git")))
			require.NoError(t, os.MkdirAll(filepath.Join(tf.root, ".git", "worktrees", "wt"), 0o750))
		}},
		{"a link to a well-formed file", func(t *testing.T, tf *toolsFixture, _ string) {
			t.Helper()
			git := filepath.Join(tf.root, ".git")
			elsewhere := filepath.Join(tf.rec, "gitfile")
			require.NoError(t, os.Rename(git, elsewhere))
			require.NoError(t, os.Symlink(elsewhere, git))
		}},
		{"a relative path", func(t *testing.T, tf *toolsFixture, main string) {
			t.Helper()
			// The script runs in the test's working directory, so this path does lead there.
			wd, err := os.Getwd()
			require.NoError(t, err)
			rel, err := filepath.Rel(wd, main)
			require.NoError(t, err)
			tf.write(t, ".git", "gitdir: "+rel+"/.git/worktrees/wt\n")
		}},
		{"a submodule", gitFile(func(main string) string { return "gitdir: " + main + "/.git/modules/wt\n" })},
		{"a worktree of a bare repository", gitFile(func(main string) string { return "gitdir: " + main + "/worktrees/wt\n" })},
		{"no /worktrees/", gitFile(func(main string) string { return "gitdir: " + main + "/.git\n" })},
		{"no worktree name", gitFile(func(main string) string { return "gitdir: " + main + "/.git/worktrees/\n" })},
		{"more after the worktree name", gitFile(func(main string) string { return "gitdir: " + main + "/.git/worktrees/wt/x\n" })},
		{"no gitdir: prefix", gitFile(func(main string) string { return main + "/.git/worktrees/wt\n" })},
		{"an empty file", gitFile(func(string) string { return "" })},
		{"a NUL and more", gitFile(func(main string) string { return "gitdir: " + main + "/.git/worktrees/wt\x00more\n" })},
		{"several lines", gitFile(func(main string) string { return "gitdir: " + main + "/.git/worktrees/wt\nmore\n" })},
		{"a blank second line", gitFile(func(main string) string { return "gitdir: " + main + "/.git/worktrees/wt\n\n" })},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tf := newToolsFixture(t)
			main := tf.mainCheckout(t, allTools...)
			tc.arrange(t, tf, main)

			res := tf.run(t, "tools.sh", nil)

			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, res.stderr, "copied ")
			assert.Equal(t, tf.hostURLs(), tf.urls(t))
		})
	}
}

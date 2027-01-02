package hack_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- trusted_tool in hack/lib.sh -------------------------------------------------------------------

func TestTrustedTool(t *testing.T) {
	t.Parallel()
	bin := func(f *fixture) string { return filepath.Join(f.root, ".bin", "kubectl") }

	t.Run("the binary make tools verified is accepted", func(t *testing.T) {
		f := newFixture(t)
		f.trusted(t, "kubectl", "exit 0")
		res := f.bash(t, "trusted_tool kubectl")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, bin(f)+"\n", res.stdout)
	})
	refusals := []struct {
		name    string
		breakIt func(t *testing.T, f *fixture)
		want    string
	}{
		{"a modified binary", func(t *testing.T, f *fixture) {
			t.Helper()
			writeFile(t, bin(f), "#!/bin/sh\nexit 0\n# changed\n", 0o700)
		}, "is not the verified binary"},
		{"a binary with no tracked hash", func(t *testing.T, f *fixture) {
			t.Helper()
			path := filepath.Join(f.root, "install", "binaries.sha256")
			data, err := os.ReadFile(path) //nolint:gosec // fixture file
			require.NoError(t, err)
			var keep []string
			for _, line := range strings.Split(string(data), "\n") {
				if !strings.Contains(line, "/kubectl ") {
					keep = append(keep, line)
				}
			}
			writeFile(t, path, strings.Join(keep, "\n"), 0o600)
		}, "has no hash for"},
		{"a missing binary", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(bin(f)))
		}, "is missing from .bin"},
		{"a symlink to a binary with the right content", func(t *testing.T, f *fixture) {
			t.Helper()
			data, err := os.ReadFile(bin(f))
			require.NoError(t, err)
			elsewhere := filepath.Join(f.rec, "elsewhere")
			writeFile(t, elsewhere, string(data), 0o700)
			require.NoError(t, os.Remove(bin(f)))
			require.NoError(t, os.Symlink(elsewhere, bin(f)))
		}, "is missing from .bin or is not a plain executable file"},
		{"a binary that is not executable", func(t *testing.T, f *fixture) {
			t.Helper()
			ownScript(t, bin(f))
			require.NoError(t, os.Chmod(bin(f), 0o600))
		}, "is missing from .bin or is not a plain executable file"},
	}
	for _, tc := range refusals {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			f := newFixture(t)
			f.trusted(t, "kubectl", "exit 0")
			tc.breakIt(t, f)
			res := f.bash(t, "trusted_tool kubectl")
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "make tools")
			assert.Empty(t, res.stdout)
		})
	}
	t.Run("use_system_path leaves no .bin and no caller directory", func(t *testing.T) {
		f := newFixture(t)
		res := f.bash(t, `PATH="/elsewhere:$PATH"; use_system_path; printf '%s' "$PATH"`)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, f.stubs+":"+f.sys, res.stdout, "the fixture's SYSTEM_PATH; /usr/bin:/bin:/usr/sbin:/sbin in the real file")
		assert.NotContains(t, res.stdout, filepath.Join(f.root, ".bin"))
	})
	t.Run("the real lib.sh names only system directories", func(t *testing.T) {
		assert.Contains(t, readRepoFile(t, "hack", "lib.sh"), `SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"`)
	})
}

// --- install/binaries.sha256 ----------------------------------------------------------------------

type binaryEntry struct{ digest, key, asset string }

func parseBinaries(t *testing.T, data string) map[string]binaryEntry {
	t.Helper()
	out := map[string]binaryEntry{}
	for _, line := range strings.Split(data, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 3, line)
		_, dup := out[fields[1]]
		require.False(t, dup, "duplicate entry %s", fields[1])
		out[fields[1]] = binaryEntry{fields[0], fields[1], fields[2]}
	}
	return out
}

// TestBinariesFileMatchesTheChecksums: the tracked expected hashes cover every tool on every platform,
// were made from the assets install/checksums.txt pins now, and equal the asset's digest for a bare
// binary. A pin bump without hack/tools.sh --update-binaries fails here and in make lint.
func TestBinariesFileMatchesTheChecksums(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	entries := parseBinaries(t, readRepoFile(t, "install", "binaries.sha256"))
	checksums := map[string]string{}
	for _, line := range strings.Split(readRepoFile(t, "install", "checksums.txt"), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && !strings.HasPrefix(line, "#") {
			checksums[fields[1]] = fields[0]
		}
	}
	assert.Len(t, entries, len(allPlatforms)*len(allTools))
	for _, plat := range allPlatforms {
		for _, tool := range allTools {
			key := plat + "/" + tool
			e, ok := entries[key]
			require.True(t, ok, "no entry for %s", key)
			asset := expectedAsset(pins, tool, plat)
			assert.Equal(t, checksums[asset], e.asset, "%s was made from another asset than checksums.txt pins", key)
			assert.Regexp(t, `^[0-9a-f]{64}$`, e.digest, key)
			if expectedMember(pins, tool, plat) == "" {
				assert.Equal(t, checksums[asset], e.digest, "%s is a bare binary: its digest is its asset's", key)
			}
		}
	}
}

func TestToolsBinariesModes(t *testing.T) {
	t.Parallel()
	t.Run("update writes every platform and tool, and check and verify then pass", func(t *testing.T) {
		tf := newToolsFixture(t)
		res := tf.run(t, "tools.sh", []string{"--update-binaries"})
		require.Equal(t, 0, res.code, res.stderr)
		data, err := os.ReadFile(filepath.Join(tf.root, "install", "binaries.sha256"))
		require.NoError(t, err)
		entries := parseBinaries(t, string(data))
		require.Len(t, entries, 36)
		for key, digest := range tf.binaries {
			assert.Equal(t, digest, entries[key].digest, key)
		}
		res = tf.run(t, "tools.sh", []string{"--check-binaries"})
		assert.Equal(t, 0, res.code, res.stderr)
		res = tf.run(t, "tools.sh", []string{"--verify-binaries"})
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "verified the binaries of all assets on every platform")
	})

	appendChecksums := func(extra string) func(*testing.T, *toolsFixture) {
		return func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			tf.write(t, "install/checksums.txt", readFileString(t, filepath.Join(tf.root, "install", "checksums.txt"))+extra)
		}
	}
	// failHashing puts a sha256sum in front of the system one that fails for a file matching pattern.
	failHashing := func(pattern string) func(*testing.T, *toolsFixture) {
		return func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			tf.stub(t, "sha256sum", `case "$1" in `+pattern+`) exit 1 ;; esac
exec /usr/bin/shasum -a 256 "$@"`)
		}
	}
	// failMoving puts an mv in front of the system one that fails for a destination matching pattern.
	failMoving := func(pattern string) func(*testing.T, *toolsFixture) {
		return func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			tf.stub(t, "mv", `case "$2" in `+pattern+`) exit 1 ;; esac
exec /bin/mv "$@"`)
		}
	}
	nothingLeft := func(t *testing.T, tf *toolsFixture) {
		t.Helper()
		for _, pattern := range []string{".cache/binaries.*", ".cache/extract.*", ".cache/fetch.*", ".bin/.*.new"} {
			left, err := filepath.Glob(filepath.Join(tf.root, pattern))
			require.NoError(t, err)
			assert.Empty(t, left, "nothing is left behind")
		}
	}
	dropChecksum := func(t *testing.T, tf *toolsFixture) {
		t.Helper()
		path := filepath.Join(tf.root, "install", "checksums.txt")
		line := "  " + expectedAsset(tf.pins, "jq", "linux-amd64") + "\n"
		lines := strings.SplitAfter(readFileString(t, path), "\n")
		kept := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return strings.HasSuffix(l, line) })
		require.Len(t, kept, len(lines)-1)
		tf.write(t, "install/checksums.txt", strings.Join(kept, ""))
	}
	noChecksum := func(tf *toolsFixture) string {
		return "no checksum for " + expectedAsset(tf.pins, "jq", "linux-amd64") + " in install/checksums.txt"
	}
	oddByte := func(*toolsFixture) string {
		return "install/checksums.txt holds a byte other than printable ASCII, tab, LF and CR"
	}
	refused := []struct {
		name    string
		arrange func(t *testing.T, tf *toolsFixture)
		want    func(tf *toolsFixture) string
		// offline: it stops before the first download.
		offline bool
	}{
		{name: "an asset with no checksum", arrange: dropChecksum, want: noChecksum},
		{name: "a letter outside ASCII in checksums.txt", arrange: appendChecksums("# \u00e9\n"), want: oddByte, offline: true},
		{name: "a NUL in checksums.txt", arrange: appendChecksums("# \x00\n"), want: oddByte, offline: true},
		{name: "an asset that cannot be downloaded", arrange: func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, "jq", "linux-amd64")))))
		}, want: func(tf *toolsFixture) string {
			return "download failed: " + expectedURL(tf.pins, "jq", "linux-amd64")
		}},
		{name: "a bare binary that cannot be hashed", arrange: failHashing("*/.cache/kubectl-*"), want: func(tf *toolsFixture) string {
			return "could not hash " + expectedAsset(tf.pins, "kubectl", "darwin-arm64")
		}},
		{name: "an extracted binary that cannot be hashed", arrange: failHashing("*/.cache/extract.*"), want: func(tf *toolsFixture) string {
			return "could not hash " + expectedMember(tf.pins, "helm", "darwin-arm64") + " from " + expectedAsset(tf.pins, "helm", "darwin-arm64")
		}},
		{name: "a zip archive without unzip", arrange: func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			tf.useMutableSystemBin(t)
			require.NoError(t, os.Remove(filepath.Join(tf.sys, "unzip")))
		}, want: func(*toolsFixture) string { return "unzip not found on PATH; install unzip" }},
		{name: "a download that cannot be moved into place", arrange: failMoving("*/.cache/kubectl-*"), want: func(tf *toolsFixture) string {
			return "could not write " + filepath.Join(tf.root, ".cache", expectedAsset(tf.pins, "kubectl", "darwin-arm64"))
		}},
		{name: "a download that cannot be hashed", arrange: failHashing("*/.cache/fetch.*"), want: func(tf *toolsFixture) string {
			return "could not hash the download of " + expectedURL(tf.pins, "kubectl", "darwin-arm64")
		}},
		{name: "a temporary file that cannot be written", arrange: func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			if os.Geteuid() == 0 {
				t.Skip("root writes a read-only file")
			}
			tf.stub(t, "mktemp", `path="$(/usr/bin/mktemp "$@")" || exit 1
case "$path" in */.cache/binaries.*) chmod 400 "$path" ;; esac
printf '%s\n' "$path"`)
		}, want: func(tf *toolsFixture) string {
			return "could not write " + filepath.Join(tf.root, "install", "binaries.sha256")
		}},
		{name: "a file that cannot be moved into place", arrange: failMoving("*/binaries.sha256"), want: func(tf *toolsFixture) string {
			return "could not write " + filepath.Join(tf.root, "install", "binaries.sha256")
		}},
	}
	for _, tc := range refused {
		t.Run("update refuses "+tc.name, func(t *testing.T) {
			tf := newToolsFixture(t)
			path := filepath.Join(tf.root, "install", "binaries.sha256")
			before := readFileString(t, path)
			tc.arrange(t, tf)

			res := tf.run(t, "tools.sh", []string{"--update-binaries"})

			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.want(tf))
			assert.Equal(t, before, readFileString(t, path), "the file is unchanged")
			nothingLeft(t, tf)
			if tc.offline {
				assert.Empty(t, tf.urls(t), "nothing is downloaded")
			}
		})
	}

	t.Run("verify-all refuses a cached asset with no checksum that cannot be hashed", func(t *testing.T) {
		tf := newToolsFixture(t)
		asset := expectedAsset(tf.pins, "jq", "linux-amd64")
		dropChecksum(t, tf)
		failHashing("*/.cache/"+asset)(t, tf)
		tf.write(t, ".cache/"+asset, "never verified")

		res := tf.run(t, "tools.sh", []string{"--verify-all"})

		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, noChecksum(tf))
		assert.NotContains(t, res.stderr, "cached "+asset)
		assert.NotContains(t, res.stderr, "verified")
	})

	for _, tc := range []struct {
		name, want string
		arrange    func(t *testing.T, tf *toolsFixture)
		args       []string
	}{
		{"an install that cannot copy the binary", "could not install .bin/kubectl", func(t *testing.T, tf *toolsFixture) {
			t.Helper()
			tf.stub(t, "install", "exit 1")
		}, nil},
		{"an install that cannot move the binary", "could not install .bin/kubectl", failMoving("*/.bin/.kubectl.new"), nil},
		{"an install that cannot hash the download", "could not hash the download of ", failHashing("*/.cache/fetch.*"), nil},
		{"a verification that cannot hash the download", "could not hash the download of ", failHashing("*/.cache/fetch.*"), []string{"--verify-all"}},
	} {
		t.Run("nothing is left by "+tc.name, func(t *testing.T) {
			tf := newToolsFixture(t)
			tc.arrange(t, tf)
			res := tf.run(t, "tools.sh", tc.args)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.want)
			assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "kubectl"))
			nothingLeft(t, tf)
		})
	}

	writeBinaries := func(t *testing.T, tf *toolsFixture, edit func(lines []string) []string) {
		t.Helper()
		res := tf.run(t, "tools.sh", []string{"--update-binaries"})
		require.Equal(t, 0, res.code, res.stderr)
		path := filepath.Join(tf.root, "install", "binaries.sha256")
		data, err := os.ReadFile(path) //nolint:gosec // fixture file
		require.NoError(t, err)
		writeFile(t, path, strings.Join(edit(strings.Split(strings.TrimRight(string(data), "\n"), "\n")), "\n")+"\n", 0o600)
	}
	badDigest := strings.Repeat("0", 64)
	drift := []struct {
		name string
		edit func(lines []string) []string
		want string
	}{
		{"a missing entry", func(l []string) []string {
			return slices.DeleteFunc(l, func(s string) bool { return strings.Contains(s, "/jq ") && strings.Contains(s, "linux-amd64") })
		}, "has 0 entries for linux-amd64/jq"},
		{"a repeated entry", func(l []string) []string { return append(l, l[len(l)-1]) }, "has 2 entries"},
		{"an entry made from another asset", func(l []string) []string {
			for i, s := range l {
				if strings.Contains(s, "darwin-arm64/helm ") {
					f := strings.Fields(s)
					l[i] = f[0] + "  " + f[1] + "  " + badDigest
				}
			}
			return l
		}, "was made from another asset"},
		{"a bare binary whose digest is not its asset's", func(l []string) []string {
			for i, s := range l {
				if strings.Contains(s, "darwin-arm64/kubectl ") {
					f := strings.Fields(s)
					l[i] = badDigest + "  " + f[1] + "  " + f[2]
				}
			}
			return l
		}, "is a bare binary"},
		{"an extra entry", func(l []string) []string {
			return append(l, badDigest+"  darwin-arm64/terraform  "+badDigest)
		}, "has 37 entries, want 36"},
	}
	for _, tc := range drift {
		t.Run("check refuses "+tc.name, func(t *testing.T) {
			tf := newToolsFixture(t)
			writeBinaries(t, tf, tc.edit)
			res := tf.run(t, "tools.sh", []string{"--check-binaries"})
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.want)
		})
	}
	t.Run("check refuses a pin that moved on", func(t *testing.T) {
		tf := newToolsFixture(t)
		writeBinaries(t, tf, func(l []string) []string { return l })
		asset := expectedAsset(tf.pins, "tofu", tf.plat)
		tf.write(t, "install/checksums.txt", replaceDigest(t, tf, asset, strings.Repeat("1", 64)))
		res := tf.run(t, "tools.sh", []string{"--check-binaries"})
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, tf.plat+"/tofu was made from another asset")
	})
	t.Run("verify refuses a binary digest that drifted", func(t *testing.T) {
		tf := newToolsFixture(t)
		writeBinaries(t, tf, func(l []string) []string {
			for i, s := range l {
				if strings.Contains(s, tf.plat+"/tofu ") {
					f := strings.Fields(s)
					l[i] = badDigest + "  " + f[1] + "  " + f[2]
				}
			}
			return l
		})
		res := tf.run(t, "tools.sh", []string{"--verify-binaries"})
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "does not hold")
		assert.Contains(t, res.stderr, tf.plat+"/tofu")
	})
	t.Run("check without the file says how to make it", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.root, "install", "binaries.sha256")))
		res := tf.run(t, "tools.sh", []string{"--check-binaries"})
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "--update-binaries")
	})
}

// --- the scripts that hand a secret to a tool ------------------------------------------------------

// secretScript is a script under test with a fixture whose kubectl (and helm, jq) are registered
// binaries, the arguments and environment that make it use kubectl, and what shows that the secret
// reached kubectl.
type secretScript struct {
	name    string
	build   func(t *testing.T) *fixture
	script  string
	args    []string
	env     func(f *fixture) []string
	reached string // file in the recorder directory that holds what kubectl received, or "" for none
	want    string // what that file holds
	// alsoReached is further files kubectl wrote and what each holds: a script that stores two Secrets shows
	// which value reached which in secret-<name>.stdin.
	alsoReached map[string]string
	// tools names the .bin tools the script must verify before it uses a secret.
	tools []string
	// nonKind is true when the entry exercises a non-kind platform and does not run kind.
	nonKind bool
}

// The one question profile.sh asks the cluster about models, after Helm (every AgentgatewayModel in the
// namespace, to find one the values do not declare), is answered with the one model the stub's dry run declares.
// A Secret's stdin is in
// secret-<name>.stdin, and in secret.stdin too (the last Secret a run stored). Every `apply --server-side` is
// appended to apply.stdin, in the order they ran (the Namespace, then each Secret that a script applies itself),
// so a run that applies two Secrets shows each manifest and a later apply cannot hide an earlier one.
const kubectlStubBody = `case "$*" in
  *"create secret"*)
    all="$*"
    secret="${all#*create secret generic }"
    secret="${secret%% *}"
    cat > "$REC/secret-$secret.stdin"
    cat "$REC/secret-$secret.stdin" > "$REC/secret.stdin"
    echo "kind: Secret" ;;
  *"apply --server-side"*) cat >> "$REC/apply.stdin" ;;
  *"get gateway inference-gateway"*) echo "1 True 1" ;;
  *"get svc inference-gateway -o jsonpath="*) printf 'ClusterIP\n8080\n\nEND\n' ;;
  *"get agentgatewaymodel -o jsonpath={range"*) printf 'claude-opus-5-6\n' ;;
  *"jsonpath={.status.parents"*) printf True ;;
esac`

// helmReleaseBody is the body of a helm stub that answers the two calls profile.sh makes before it changes
// anything: `get values`, the release's user-supplied values, JSON as Helm prints them (null: none), and the
// offline dry run `install ... --dry-run=client -o json`, whose output holds the chart's defaults and the user
// values (here one model, on the mock, which every selection may serve). It does nothing else.
const helmReleaseBody = `case "$*" in
  "get values "*) printf '%s\n' null ;;
  "install drydock "*) printf '%s\n' '{"chart":{"values":{"providers":{"mock":{"type":"mock"}},"models":{"claude-opus-5-6":{"provider":"mock"}}}},"config":{}}' ;;
esac
exit 0`

// withProfileTools registers what profile.sh runs besides kubectl: helm, which answers `get values` and the dry
// run, and the pinned jq, which reads both answers. The tests run the repository's own jq, as the other scripts'
// do.
func withProfileTools(t *testing.T, f *fixture) {
	t.Helper()
	f.trusted(t, "helm", helmReleaseBody)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
}

// withDeploymentFile gives every run of the fixture a deployment file in DRYDOCK_VALUES, outside the repository and
// every work tree: a selection that names openrouter exits 2 without one, the profile declaring no host and no
// model. A test that wants another value, or none, sets DRYDOCK_VALUES itself, which comes after this one.
func withDeploymentFile(t *testing.T, f *fixture) {
	t.Helper()
	path := filepath.Join(f.rec, "deployment.yaml")
	writeFile(t, path, "providers: {}\n", 0o600)
	f.pre = append(f.pre, "DRYDOCK_VALUES="+path)
}

func withSecretScripts(t *testing.T, f *fixture) {
	t.Helper()
	for _, s := range []string{"put-secret.sh", "put-aws-secret.sh"} {
		copyFile(t, filepath.Join(repoRoot(t), "profiles", "secrets", "k8s", s), filepath.Join(f.root, "profiles", "secrets", "k8s", s), 0o700)
	}
}

func secretScripts() []secretScript {
	return []secretScript{
		{
			name: "put-secret.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				return f
			},
			script:  "../profiles/secrets/k8s/put-secret.sh",
			args:    []string{"ns", "name", "Key", "SECRET_VALUE"},
			env:     func(*fixture) []string { return []string{"SECRET_VALUE=value-one"} },
			reached: "secret.stdin", want: "value-one",
			tools: []string{"kubectl"},
		},
		{
			name: "put-aws-secret.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				return f
			},
			script: "../profiles/secrets/k8s/put-aws-secret.sh",
			args:   []string{"ns", "name"},
			env: func(*fixture) []string {
				return []string{"AWS_ACCESS_KEY_ID=id-one", "AWS_SECRET_ACCESS_KEY=key-one", "AWS_SESSION_TOKEN=token-one"}
			},
			reached: "apply.stdin", want: "kind: Secret",
			tools: []string{"kubectl"},
		},
		{
			name: "profile.sh anthropic",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				return f
			},
			script:  "profile.sh",
			args:    []string{"anthropic"},
			env:     func(*fixture) []string { return []string{"ANTHROPIC_API_KEY=value-two"} },
			reached: "secret.stdin", want: "value-two",
			tools: []string{"kubectl", "helm", "jq"},
		},
		{
			name: "profile.sh openrouter",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				withDeploymentFile(t, f)
				return f
			},
			script:  "profile.sh",
			args:    []string{"openrouter"},
			env:     func(*fixture) []string { return []string{"OPENROUTER_API_KEY=value-three"} },
			reached: "secret.stdin", want: "value-three",
			tools: []string{"kubectl", "helm", "jq"},
		},
		{
			name: "profile.sh anthropic,openrouter",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				withDeploymentFile(t, f)
				return f
			},
			script: "profile.sh",
			args:   []string{"anthropic,openrouter"},
			env: func(*fixture) []string {
				return []string{"ANTHROPIC_API_KEY=value-four", "OPENROUTER_API_KEY=value-five"}
			},
			reached:     "secret-openrouter-api-key.stdin",
			want:        "value-five",
			alsoReached: map[string]string{"secret-anthropic-api-key.stdin": "value-four"},
			tools:       []string{"kubectl", "helm", "jq"},
		},
		{
			name: "profile.sh bedrock,openrouter",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				writeFile(t, filepath.Join(f.rec, "values.yaml"), "providers: {}\n", 0o600)
				return f
			},
			script: "profile.sh",
			args:   []string{"bedrock,openrouter"},
			env: func(f *fixture) []string {
				return []string{"DRYDOCK_VALUES=" + filepath.Join(f.rec, "values.yaml"), "OPENROUTER_API_KEY=value-six",
					"AWS_ACCESS_KEY_ID=id-three", "AWS_SECRET_ACCESS_KEY=key-three", "AWS_SESSION_TOKEN=token-three"}
			},
			reached: "secret-openrouter-api-key.stdin",
			want:    "value-six",
			// The AWS Secret is applied by put-aws-secret.sh, before the OpenRouter Secret's own apply: its manifest
			// and the three values (base64, as the manifest holds them) must be among the applies kubectl received.
			alsoReached: map[string]string{"apply.stdin": "name: bedrock-credentials\n  namespace: drydock-inference\ntype: Opaque\ndata:\n" +
				"  accessKey: " + base64.StdEncoding.EncodeToString([]byte("id-three")) + "\n" +
				"  secretKey: " + base64.StdEncoding.EncodeToString([]byte("key-three")) + "\n" +
				"  sessionToken: " + base64.StdEncoding.EncodeToString([]byte("token-three")) + "\n"},
			tools: []string{"kubectl", "helm", "jq"},
		},
		{
			name: "profile.sh bedrock",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				writeFile(t, filepath.Join(f.rec, "values.yaml"), "providers: {}\n", 0o600)
				return f
			},
			script: "profile.sh",
			args:   []string{"bedrock"},
			env: func(f *fixture) []string {
				return []string{"DRYDOCK_VALUES=" + filepath.Join(f.rec, "values.yaml"),
					"AWS_ACCESS_KEY_ID=id-two", "AWS_SECRET_ACCESS_KEY=key-two", "AWS_SESSION_TOKEN=token-two"}
			},
			reached: "apply.stdin", want: "kind: Secret",
			tools: []string{"kubectl", "helm", "jq"},
		},
		{
			name: "profile.sh mock",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f := newFixture(t, "profile.sh")
				f.gitInit(t)
				withSecretScripts(t, f)
				f.trusted(t, "kubectl", kubectlStubBody)
				withProfileTools(t, f)
				return f
			},
			script: "profile.sh",
			args:   []string{"mock"},
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl", "helm", "jq"},
		},
		{
			name: "subscription-image.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return subscriptionFixture(t)
			},
			script: "subscription-image.sh",
			env:    func(*fixture) []string { return []string{"REG_STATE=running"} },
			tools:  []string{"helm"},
		},
		{
			name: "bedrock-live.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return liveFixture(t)
			},
			script: "bedrock-live.sh",
			env:    func(*fixture) []string { return []string{"DRYDOCK_LIVE=bedrock"} },
			tools:  []string{"kubectl", "jq"},
		},
		{
			name: "orchestrator.sh header",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return orchFixture(t)
			},
			script: "orchestrator.sh",
			args:   []string{"header"},
			env:    func(f *fixture) []string { return f.orchEnv() },
			tools:  []string{"kubectl"},
		},
		{
			name: "task.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return taskFixture(t)
			},
			script: "task.sh",
			args:   []string{"hello"},
			env:    func(f *fixture) []string { return f.taskEnv() },
			tools:  []string{"kubectl", "jq"},
		},
		{
			name: "local-gateway.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return localGatewayFixture(t)
			},
			script: "local-gateway.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl", "helm", "kind", "jq"},
		},
		{
			name: "pr-review.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return prReviewFixture(t, 0)
			},
			script: "pr-review.sh",
			args:   []string{"get"},
			env:    func(*fixture) []string { return prReviewEnv() },
			tools:  []string{"kubectl"},
		},
		{
			name: "install-kagent.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return installKagentFixture(t, false)
			},
			script: "install-kagent.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kagent", "helm", "kubectl"},
		},
		{
			name: "install-gateway.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f, _ := installGatewayFixture(t)
				return f
			},
			script: "install-gateway.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl", "helm"},
		},
		{
			name: "install-metrics-server.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				f, _ := installMetricsServerFixture(t)
				return f
			},
			script: "install-metrics-server.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl"},
		},
		{
			name: "cluster-check.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return clusterCheckFixture(t)
			},
			script: "cluster-check.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl"},
		},
		{
			name: "verify-mock-models.sh",
			build: func(t *testing.T) *fixture {
				t.Helper()
				return verifyMockModelsFixture(t)
			},
			script: "verify-mock-models.sh",
			env:    func(*fixture) []string { return nil },
			tools:  []string{"kubectl", "helm", "jq"},
		},
	}
}

// plant replaces .bin/NAME with a program that records that it ran, and what it was given in its
// environment, in the recorder directory. It is terminal: shell builtins and redirections only, never
// a command looked up by name, so a lookup that wrongly finds it cannot make it call itself (a planted
// cat, env or touch that ran `cat` or `env` through a PATH starting at .bin would fork without end).
func plant(t *testing.T, f *fixture, name string) {
	t.Helper()
	f.writeStub(t, filepath.Join(f.root, ".bin", name),
		"set > \"$REC/planted-env-"+name+"\"\n: > \"$REC/planted-ran-"+name+"\"\nexit 0\n")
}

func (f *fixture) plantedRuns(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(f.rec, "planted-*"))
	require.NoError(t, err)
	return found
}

func TestSecretScriptsUseOnlyVerifiedTools(t *testing.T) {
	t.Parallel()
	for _, sc := range secretScripts() {
		t.Run(sc.name+": the verified binaries work", func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, sc.env(f)...)
			require.Equal(t, 0, res.code, res.stderr)
			if sc.reached != "" {
				got, err := os.ReadFile(filepath.Join(f.rec, sc.reached))
				require.NoError(t, err)
				assert.Contains(t, string(got), sc.want)
			}
			for file, want := range sc.alsoReached {
				got, err := os.ReadFile(filepath.Join(f.rec, file)) //nolint:gosec // the test's own recorder directory
				require.NoError(t, err)
				assert.Contains(t, string(got), want, file)
			}
		})
		for _, tool := range sc.tools {
			t.Run(sc.name+": a modified "+tool+" is refused before a secret is used", func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				plant(t, f, tool)
				res := f.run(t, sc.script, sc.args, sc.env(f)...)
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, tool+" in .bin is not the verified binary")
				assert.Contains(t, res.stderr, "make tools")
				assert.Empty(t, f.plantedRuns(t), "the planted %s never ran, so it never read stdin or the environment", tool)
				assert.Empty(t, f.callsTo(t, "curl"), "no request was made")
			})
			t.Run(sc.name+": a "+tool+" with no tracked hash is refused", func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				path := filepath.Join(f.root, "install", "binaries.sha256")
				data, err := os.ReadFile(path) //nolint:gosec // fixture file
				require.NoError(t, err)
				var keep []string
				for _, line := range strings.Split(string(data), "\n") {
					if !strings.Contains(line, "/"+tool+" ") {
						keep = append(keep, line)
					}
				}
				writeFile(t, path, strings.Join(keep, "\n"), 0o600)
				res := f.run(t, sc.script, sc.args, sc.env(f)...)
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, "has no hash for")
				assert.Empty(t, f.callsTo(t, "curl"))
			})
		}
		t.Run(sc.name+": nothing in .bin, no exported function and no BASH_ENV file is used", func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			hijacked := []string{"base64", "tr", "sed", "grep", "head", "tail", "cat", "seq", "sleep", "kill", "rm", "mktemp", "date",
				"dirname", "basename", "env", "uname", "awk", "shasum", "sha256sum", "id", "cut", "wc", "stat", "readlink", "bash", "sh", "curl", "docker", "python3"}
			for _, name := range hijacked {
				plant(t, f, name)
			}
			// The caller's PATH starts with .bin, as make's does.
			env := append(sc.env(f), "PATH="+filepath.Join(f.root, ".bin")+":"+f.stubs+":"+f.sys)
			marker := filepath.Join(f.rec, "planted-env-file-ran")
			writeFile(t, filepath.Join(f.rec, "bash-env"), ": > '"+marker+"'\n", 0o600)
			env = append(env, "BASH_ENV="+filepath.Join(f.rec, "bash-env"), "ENV="+filepath.Join(f.rec, "bash-env"),
				"BASH_FUNC_base64%%=() { : > '"+filepath.Join(f.rec, "planted-function-ran")+"'; }")
			res := f.run(t, sc.script, sc.args, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.plantedRuns(t))
		})
	}
}

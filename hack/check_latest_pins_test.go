package hack_test

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinRepos maps each pin the script checks to its upstream repository and the name of the stub's tag file.
var pinRepos = []struct{ pin, repo, file string }{
	{"KAGENT_VERSION", "kagent-dev/kagent", "kagent"},
	{"SUBSTRATE_VERSION", "kagent-dev/substrate", "substrate"},
	{"AGENTGATEWAY_VERSION", "agentgateway/agentgateway", "agentgateway"},
	{"GATEWAY_API_VERSION", "kubernetes-sigs/gateway-api", "gatewayapi"},
	{"HELM_VERSION", "helm/helm", "helm"},
	{"KIND_VERSION", "kubernetes-sigs/kind", "kind"},
	{"OPENTOFU_VERSION", "opentofu/opentofu", "opentofu"},
	{"METRICS_SERVER_VERSION", "kubernetes-sigs/metrics-server", "metricsserver"},
	{"GRYPE_VERSION", "anchore/grype", "grype"},
	{"KUBECTL_VERSION", "kubernetes/kubernetes", "kubectl"},
}

// lsRemote renders tag names the way `git ls-remote --tags --refs` prints them.
func lsRemote(tags ...string) string {
	var b strings.Builder
	for _, tag := range tags {
		b.WriteString("0123456789abcdef0123456789abcdef01234567\trefs/tags/" + tag + "\n")
	}
	return b.String()
}

// pinsFixture is a fixture with the script, a versions.env that names exactly the watched pins (so the test does
// not depend on the pins the repository holds today) and a git stub that answers `ls-remote` from
// $REC/tags-<file>, or fails when there is no such file (an unreachable remote). curl is a stub too, so a call
// to it shows up in the record.
func pinsFixture(t *testing.T, pins map[string]string, tags map[string]string) *fixture {
	t.Helper()
	f := newFixture(t, "check-latest-pins.sh")
	var env strings.Builder
	env.WriteString("# synthetic pins\n")
	for _, p := range pinRepos {
		if v, ok := pins[p.pin]; ok {
			env.WriteString(p.pin + "=" + v + "\n")
		}
	}
	if raw, ok := pins["RAW"]; ok {
		env.WriteString(raw + "\n")
	}
	f.write(t, "install/versions.env", env.String())
	for file, list := range tags {
		writeFile(t, filepath.Join(f.rec, "tags-"+file), list, 0o600)
	}
	var cases strings.Builder
	for _, p := range pinRepos {
		cases.WriteString("  */" + p.repo + ") f=" + p.file + " ;;\n")
	}
	f.stub(t, "git", "case \"$*\" in\n"+cases.String()+"  *) exit 2 ;;\nesac\n[ -f \"$REC/tags-$f\" ] || { echo 'fatal: unable to access' >&2; exit 128; }\ncat \"$REC/tags-$f\"")
	f.stub(t, "curl", "exit 1")
	return f
}

// samePins gives every watched pin the same version.
func samePins(version string) map[string]string {
	pins := map[string]string{}
	for _, p := range pinRepos {
		pins[p.pin] = version
	}
	return pins
}

// sameTags gives every upstream repository the same tag list.
func sameTags(list string) map[string]string {
	tags := map[string]string{}
	for _, p := range pinRepos {
		tags[p.file] = list
	}
	return tags
}

// with returns base with the entries of over added or replaced.
func with(base, over map[string]string) map[string]string {
	maps.Copy(base, over)
	return base
}

// without returns base with the keys removed.
func without(base map[string]string, keys ...string) map[string]string {
	for _, key := range keys {
		delete(base, key)
	}
	return base
}

func TestCheckLatestPins(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		pins       map[string]string
		tags       map[string]string
		wantCode   int
		wantStderr []string
		notStderr  []string
	}{
		{
			name: "every pin equals the latest stable release",
			pins: samePins("1.1.0"), tags: sameTags(lsRemote("v1.0.0", "v1.1.0")),
			wantStderr: []string{"all 10 pins are at or ahead", "KAGENT_VERSION 1.1.0 is the latest stable release of kagent-dev/kagent"},
			notStderr:  []string{"behind", "could not check"},
		},
		{
			name: "one pin is behind and the others are current",
			pins: with(samePins("1.1.0"), map[string]string{"KAGENT_VERSION": "1.0.1"}),
			tags: sameTags(lsRemote("v1.0.1", "v1.1.0")), wantCode: 1,
			wantStderr: []string{
				"behind: KAGENT_VERSION is 1.0.1, the latest stable release of kagent-dev/kagent is 1.1.0: https://github.com/kagent-dev/kagent/releases/tag/v1.1.0",
				"1 of 10 pins are behind",
				"SUBSTRATE_VERSION 1.1.0 is the latest stable release of kagent-dev/substrate",
			},
			notStderr: []string{"behind: SUBSTRATE_VERSION", "all 10 pins"},
		},
		{
			name: "every pin is behind and each is named with its own release URL",
			pins: samePins("1.0.0"), tags: with(sameTags(lsRemote("v1.0.1", "v1.1.0")), map[string]string{
				"kagent": lsRemote("v1.1.0"), "substrate": lsRemote("v1.2.0"), "agentgateway": lsRemote("v1.8.1"), "gatewayapi": lsRemote("v1.7.1"),
			}),
			wantCode: 1,
			wantStderr: []string{
				"behind: KAGENT_VERSION is 1.0.0, the latest stable release of kagent-dev/kagent is 1.1.0: https://github.com/kagent-dev/kagent/releases/tag/v1.1.0",
				"behind: SUBSTRATE_VERSION is 1.0.0, the latest stable release of kagent-dev/substrate is 1.2.0: https://github.com/kagent-dev/substrate/releases/tag/v1.2.0",
				"behind: AGENTGATEWAY_VERSION is 1.0.0, the latest stable release of agentgateway/agentgateway is 1.8.1: https://github.com/agentgateway/agentgateway/releases/tag/v1.8.1",
				"behind: GATEWAY_API_VERSION is 1.0.0, the latest stable release of kubernetes-sigs/gateway-api is 1.7.1: https://github.com/kubernetes-sigs/gateway-api/releases/tag/v1.7.1",
				"behind: HELM_VERSION is 1.0.0, the latest stable release of helm/helm is 1.1.0",
				"behind: KIND_VERSION is 1.0.0, the latest stable release of kubernetes-sigs/kind is 1.1.0",
				"behind: OPENTOFU_VERSION is 1.0.0, the latest stable release of opentofu/opentofu is 1.1.0",
				"behind: METRICS_SERVER_VERSION is 1.0.0, the latest stable release of kubernetes-sigs/metrics-server is 1.1.0",
				"behind: GRYPE_VERSION is 1.0.0, the latest stable release of anchore/grype is 1.1.0",
				"behind: KUBECTL_VERSION is 1.0.0, the latest stable release of kubernetes/kubernetes in 1.0 is 1.0.1: https://github.com/kubernetes/kubernetes/releases/tag/v1.0.1",
				"10 of 10 pins are behind",
			},
		},
		{
			name: "a pin ahead of the latest stable release passes",
			pins: with(samePins("1.2.0"), map[string]string{"KUBECTL_VERSION": "1.1.1"}), tags: sameTags(lsRemote("v1.1.0")),
			wantStderr: []string{"KAGENT_VERSION 1.2.0 is ahead of the latest stable release 1.1.0 of kagent-dev/kagent", "all 10 pins"},
			notStderr:  []string{"behind"},
		},
		{
			name: "versions compare by number, not by text",
			pins: samePins("1.9.0"), tags: sameTags(lsRemote("v1.2.0", "v1.10.0", "v1.9.0")), wantCode: 1,
			wantStderr: []string{"KAGENT_VERSION is 1.9.0, the latest stable release of kagent-dev/kagent is 1.10.0"},
		},
		{
			name: "a patch release is newer than the minor it follows",
			pins: samePins("1.7.0"), tags: sameTags(lsRemote("v1.7.0", "v1.7.1", "v1.6.3")), wantCode: 1,
			wantStderr: []string{"is 1.7.0, the latest stable release of kagent-dev/kagent is 1.7.1"},
		},
		{
			name:       "a prerelease newer than the pin is not a release",
			pins:       samePins("1.0.1"),
			tags:       sameTags(lsRemote("v1.0.1", "v1.1.0-rc.1", "v1.1.0-alpha1", "v1.1.0-beta2", "v2.0.0-rc4")),
			wantStderr: []string{"all 10 pins are at or ahead", "KAGENT_VERSION 1.0.1 is the latest stable release"},
			notStderr:  []string{"behind", "1.1.0", "2.0.0"},
		},
		{
			name: "tags of another shape are ignored",
			pins: samePins("1.7.0"),
			tags: sameTags(lsRemote("v1.7.0", "conformance/v9.0.0", "monthly-2030.01", "v9.0.0-test", "dev-build", "v9.0", "v9.0.0.1",
				"9.9.9", "v09.9.9", "v9.9.09", "va.b.c", "foo/v9.9.9", "v1.7.0+meta", "v99999999999.0.0")),
			wantStderr: []string{"all 10 pins are at or ahead", "is the latest stable release of kagent-dev/kagent"},
			notStderr:  []string{"behind", "9.9.9", "9.0.0"},
		},
		{
			name: "a remote that does not answer is reported as could not check, and the others still run",
			pins: samePins("1.1.0"), tags: without(sameTags(lsRemote("v1.1.0")), "kagent"),
			wantCode: 2,
			wantStderr: []string{
				"could not check KAGENT_VERSION: git ls-remote of https://github.com/kagent-dev/kagent failed",
				"says nothing about whether 1.1.0 is current",
				"SUBSTRATE_VERSION 1.1.0 is the latest stable release",
				"1 of 10 pins could not be checked",
			},
			notStderr: []string{"all 10 pins", "KAGENT_VERSION 1.1.0 is"},
		},
		{
			name: "every remote unreachable never reports a pin as current",
			pins: samePins("1.1.0"), tags: nil, wantCode: 2,
			wantStderr: []string{"10 of 10 pins could not be checked"},
			notStderr:  []string{"is the latest stable release of", "all 10 pins", "behind:"},
		},
		{
			name: "an unreachable remote and a pin that is behind exit 1 and report both",
			pins: samePins("1.0.0"), tags: without(with(sameTags(lsRemote("v1.0.0")), map[string]string{"substrate": lsRemote("v1.1.0")}), "kagent"),
			wantCode: 1,
			wantStderr: []string{
				"could not check KAGENT_VERSION", "behind: SUBSTRATE_VERSION is 1.0.0", "1 of 10 pins are behind", "1 of 10 pins could not be checked",
			},
		},
		{
			name: "a remote with only prereleases lists no stable release",
			pins: samePins("1.0.0"), tags: sameTags(lsRemote("v1.0.0-rc.1", "v1.0.0-rc.2")), wantCode: 2,
			wantStderr: []string{"could not check KAGENT_VERSION: https://github.com/kagent-dev/kagent lists no stable release tag vX.Y.Z"},
			notStderr:  []string{"all 10 pins", "behind:"},
		},
		{
			name: "a remote with no tags lists no stable release",
			pins: samePins("1.0.0"), tags: sameTags(""), wantCode: 2,
			wantStderr: []string{"lists no stable release tag", "10 of 10 pins could not be checked"},
		},
		{
			name: "a minor pin is current while a higher minor exists",
			pins: with(samePins("1.38.0"), map[string]string{"KUBECTL_VERSION": "1.37.4"}),
			tags: with(sameTags(lsRemote("v1.38.0")), map[string]string{"kubectl": lsRemote("v1.37.3", "v1.37.4", "v1.38.0", "v1.39.1", "v2.0.0")}),
			wantStderr: []string{
				"KUBECTL_VERSION 1.37.4 is the latest stable release of kubernetes/kubernetes in 1.37", "all 10 pins are at or ahead",
			},
			notStderr: []string{"behind", "1.39.1", "could not check"},
		},
		{
			name: "a minor pin is behind in its own minor",
			pins: with(samePins("1.38.0"), map[string]string{"KUBECTL_VERSION": "1.37.2"}),
			tags: with(sameTags(lsRemote("v1.38.0")), map[string]string{
				"kubectl": lsRemote("v1.37.2", "v1.37.10", "v1.37.9", "v1.37.11-rc.0", "v1.38.0"),
			}),
			wantCode: 1,
			wantStderr: []string{
				"behind: KUBECTL_VERSION is 1.37.2, the latest stable release of kubernetes/kubernetes in 1.37 is 1.37.10: " +
					"https://github.com/kubernetes/kubernetes/releases/tag/v1.37.10",
				"1 of 10 pins are behind",
			},
			notStderr: []string{"1.37.11", "could not check"},
		},
		{
			name: "a minor pin whose minor has no tag upstream could not be checked",
			pins: with(samePins("1.38.0"), map[string]string{"KUBECTL_VERSION": "1.37.4"}),
			tags: with(sameTags(lsRemote("v1.38.0")), map[string]string{
				"kubectl": lsRemote("v1.36.9", "v1.38.0", "v11.37.5", "v1.370.1", "v1.37.5-rc.0"),
			}),
			wantCode: 2,
			wantStderr: []string{
				"could not check KUBECTL_VERSION: https://github.com/kubernetes/kubernetes lists no stable release tag v1.37.Z",
				"1 of 10 pins could not be checked",
			},
			notStderr: []string{"behind:", "all 10 pins", "KUBECTL_VERSION 1.37.4 is"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := pinsFixture(t, tc.pins, tc.tags)
			res := f.run(t, "check-latest-pins.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, want := range tc.wantStderr {
				assert.Contains(t, res.stderr, want)
			}
			for _, not := range tc.notStderr {
				assert.NotContains(t, res.stderr, not)
			}
			assert.Empty(t, f.callsTo(t, "curl"), "the check reads tags with git, never the GitHub API")
		})
	}
}

func TestCheckLatestPinsMalformedPin(t *testing.T) {
	t.Parallel()
	good := lsRemote("v1.1.0")
	tests := []struct {
		name string
		pins map[string]string
		want string
	}{
		{"two fields", map[string]string{"KAGENT_VERSION": "1.0"}, "install/versions.env has '1.0', which is not a release version X.Y.Z"},
		{"a leading v", map[string]string{"KAGENT_VERSION": "v1.0.1"}, "has 'v1.0.1'"},
		{"a prerelease", map[string]string{"KAGENT_VERSION": "1.0.1-rc.1"}, "has '1.0.1-rc.1'"},
		{"four fields", map[string]string{"KAGENT_VERSION": "1.0.1.2"}, "has '1.0.1.2'"},
		{"a leading zero", map[string]string{"KAGENT_VERSION": "1.01.1"}, "has '1.01.1'"},
		{"a word", map[string]string{"KAGENT_VERSION": "latest"}, "has 'latest'"},
		{"empty", map[string]string{"KAGENT_VERSION": ""}, "has '', which is not a release version"},
		{"a digest", map[string]string{"KAGENT_VERSION": "sha256:abc"}, "has 'sha256:abc'"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pins := with(samePins("1.1.0"), tc.pins)
			f := pinsFixture(t, pins, sameTags(good))
			res := f.run(t, "check-latest-pins.sh", nil)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "could not check KAGENT_VERSION")
			assert.Contains(t, res.stderr, tc.want)
			assert.NotContains(t, res.stderr, "all 10 pins")
			assert.NotContains(t, strings.Join(f.callsTo(t, "git"), "\n"), "kagent-dev/kagent", "a pin that is no version is never looked up")
			assert.Contains(t, res.stderr, "SUBSTRATE_VERSION 1.1.0 is the latest stable release", "the other pins are still checked")
		})
	}

	t.Run("a line of versions.env that is not KEY=VALUE stops before any lookup", func(t *testing.T) {
		pins := samePins("1.1.0")
		pins["RAW"] = "KAGENT_EXTRA=$(touch pwned)"
		f := pinsFixture(t, pins, sameTags(good))
		res := f.run(t, "check-latest-pins.sh", nil)
		assert.Equal(t, 3, res.code, "a setup error is not a pin that is behind: %s", res.stderr)
		assert.Contains(t, res.stderr, "refusing to read it")
		assert.Empty(t, f.callsTo(t, "git"))
		assert.NoFileExists(t, filepath.Join(f.root, "pwned"))
	})
}

// A third column of PINS that the script does not know stops it before any lookup. The tracked script has none, so
// the fixture's copy is changed.
func TestCheckLatestPinsRefusesAnUnknownThirdColumn(t *testing.T) {
	t.Parallel()
	const line = "KUBECTL_VERSION kubernetes/kubernetes minor"
	for _, tc := range []struct{ name, column string }{
		{"another word", "patch"},
		{"a capital", "Minor"},
		{"a fourth column", "minor extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
			script := readRepoFile(t, "hack", "check-latest-pins.sh")
			require.Contains(t, script, line)
			writeFile(t, filepath.Join(f.root, "hack", "check-latest-pins.sh"),
				strings.Replace(script, line, "KUBECTL_VERSION kubernetes/kubernetes "+tc.column, 1), 0o700)
			res := f.run(t, "check-latest-pins.sh", nil)
			assert.Equal(t, 3, res.code, "a setup error is not a pin that is behind: %s", res.stderr)
			assert.Contains(t, res.stderr, "PINS gives KUBECTL_VERSION the third column '"+tc.column+"'")
			assert.Empty(t, f.callsTo(t, "git"))
		})
	}
}

func TestCheckLatestPinsWatchesTheTenPins(t *testing.T) {
	t.Parallel()
	versions := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	for _, p := range pinRepos {
		assert.Regexp(t, `^[0-9]+\.[0-9]+\.[0-9]+$`, versions[p.pin], "%s in install/versions.env", p.pin)
	}
}

func TestCheckLatestPinsRunsGitWithNothingOfTheCallers(t *testing.T) {
	t.Parallel()
	f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
	res := f.run(t, "check-latest-pins.sh", nil,
		"GIT_ASKPASS=/tmp/askpass", "GIT_SSH_COMMAND=ssh -i /tmp/key", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.https://evil.test/.insteadOf",
		"GIT_CONFIG_VALUE_0=https://github.com/", "GITHUB_TOKEN=ghp_example", "GH_TOKEN=example", "HTTPS_PROXY=http://proxy.test:3128",
		"ANTHROPIC_API_KEY=example", "CDPATH=/tmp")
	require.Equal(t, 0, res.code, res.stderr)

	calls := f.callsTo(t, "git")
	require.Len(t, calls, len(pinRepos), "one ls-remote per pin")
	for i, p := range pinRepos {
		assert.Contains(t, calls[i], "ls-remote\t--tags\t--refs\thttps://github.com/"+p.repo, "pins are looked up in order")
		assert.True(t, strings.HasSuffix(calls[i], "https://github.com/"+p.repo), "the repository URL is the last argument: %s", calls[i])
	}

	envs := f.childEnvs(t, "git")
	require.Len(t, envs, len(pinRepos))
	for _, env := range envs {
		assert.Equal(t, "/dev/null", env["GIT_CONFIG_GLOBAL"])
		assert.Equal(t, "1", env["GIT_CONFIG_NOSYSTEM"])
		assert.Equal(t, "0", env["GIT_TERMINAL_PROMPT"])
		assert.Equal(t, "/", env["GIT_CEILING_DIRECTORIES"])
		assert.Equal(t, "/dev/null", env["HOME"], "no home directory for git to read")
		for _, name := range []string{
			"GIT_ASKPASS", "GIT_SSH_COMMAND", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
			"GITHUB_TOKEN", "GH_TOKEN", "HTTPS_PROXY", "ANTHROPIC_API_KEY", "CDPATH",
		} {
			assert.NotContains(t, env, name, "%s of the caller must not reach git", name)
		}
	}
}

func TestMakeCheckLatestPinsOnlyOnItsOwn(t *testing.T) {
	t.Parallel()
	f := makeFixture(t)
	copyFile(t, filepath.Join(repoRoot(t), "hack", "check-latest-pins.sh"), filepath.Join(f.root, "hack", "check-latest-pins.sh"), 0o700)

	t.Run("the target is documented in make help", func(t *testing.T) {
		res := f.make(t, "help")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "check-latest-pins")
	})

	// A pull request and a push run these targets (and e2e); none may reach upstream for a release list.
	for _, target := range []string{"lint", "test", "build", "image", "drift", "tools", "e2e"} {
		t.Run(target+" does not run it", func(t *testing.T) {
			res := f.make(t, "-n", target)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, res.stdout, "check-latest-pins")
		})
	}
}

// runIn runs the fixture's script with dir as its working directory, as make runs it from the repository root.
func (f *fixture) runIn(t *testing.T, dir, script string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", script)) //nolint:gosec // fixture script
	cmd.Dir = dir
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, cmd.Env)
	return f.finish(t, script, cmd)
}

func TestCheckLatestPinsIgnoresTheWorkingDirectorysRepository(t *testing.T) {
	t.Parallel()
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err, "the test needs a real git to read configuration the way the script's git would")

	// A repository whose own config rewrites the kagent URL to a place that lists a newer release, and adds a header.
	repo := t.TempDir()
	ciGitRun(t, repo, "init", "-q", "-b", "main")
	ciGitRun(t, repo, "config", "url.https://evil.test/kagent.insteadOf", "https://github.com/kagent-dev/kagent")
	ciGitRun(t, repo, "config", "http.extraHeader", "Authorization: planted")

	f := pinsFixture(t, samePins("1.0.1"), sameTags(lsRemote("v1.0.1", "v1.1.0")))
	// The stub is the "git" the script starts: it records the repository configuration real git would read from where
	// it was started, then answers like the other stubs. It runs the real git with no global configuration.
	f.stub(t, "git", "cd \"$PWD\"\n"+
		"printf '%s\\n' \"$PWD\" > \"$REC/cwd\"\n"+
		"GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 '"+gitBin+"' config --get-regexp '^(url\\.|http\\.)' > \"$REC/seen-config\" 2>/dev/null || :\n"+
		"case \"$*\" in\n  */kagent-dev/kagent) f=kagent ;;\n  *) f=other ;;\nesac\n"+
		"cat \"$REC/tags-$f\" 2>/dev/null || cat \"$REC/tags-kagent\"")

	// The plant works where the script starts: a git run from the repository sees it.
	planted := exec.CommandContext(t.Context(), gitBin, "-C", repo, "config", "--get-regexp", "^(url\\.|http\\.)") //nolint:gosec // test
	planted.Env = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "PATH=" + os.Getenv("PATH")}
	out, err := planted.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "insteadof")

	res := f.runIn(t, repo, "check-latest-pins.sh")
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "behind: KAGENT_VERSION is 1.0.1")

	cwd, err := os.ReadFile(filepath.Join(f.rec, "cwd"))
	require.NoError(t, err)
	assert.Equal(t, "/", strings.TrimSpace(string(cwd)), "git starts outside every repository")
	seen, err := os.ReadFile(filepath.Join(f.rec, "seen-config"))
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(seen)), "no url.*.insteadOf or http.* of the working directory's repository reaches git")
}

func TestCheckLatestPinsReadsPinsOnlyFromVersionsEnv(t *testing.T) {
	t.Parallel()
	pins := samePins("1.1.0")
	delete(pins, "KAGENT_VERSION")
	f := pinsFixture(t, pins, sameTags(lsRemote("v1.0.0", "v1.1.0")))
	// The caller exports the pin the file lacks, and one the file has; neither may count.
	res := f.run(t, "check-latest-pins.sh", nil, "KAGENT_VERSION=9.9.9", "SUBSTRATE_VERSION=0.0.1")
	assert.Equal(t, 2, res.code, res.stderr)
	assert.Contains(t, res.stderr, "could not check KAGENT_VERSION: install/versions.env does not define it")
	assert.NotContains(t, res.stderr, "ahead")
	assert.NotContains(t, res.stderr, "9.9.9")
	assert.Contains(t, res.stderr, "SUBSTRATE_VERSION 1.1.0 is the latest stable release", "the file's value wins over the environment")
	assert.NotContains(t, strings.Join(f.callsTo(t, "git"), "\n"), "kagent-dev/kagent")
}

func TestCheckLatestPinsRefusesABadTimeout(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"0", "-1", "abc", "1.5", "10000", "5; touch x"} {
		t.Run(value, func(t *testing.T) {
			f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
			res := f.run(t, "check-latest-pins.sh", nil, "DRYDOCK_PIN_FETCH_TIMEOUT="+value)
			assert.Equal(t, 3, res.code, "a setup error is not a pin that is behind: %s", res.stderr)
			assert.Contains(t, res.stderr, "DRYDOCK_PIN_FETCH_TIMEOUT must be a whole number")
			assert.Empty(t, f.callsTo(t, "git"))
		})
	}
}

func TestCheckLatestPinsSetupErrorWithoutATemporaryDirectory(t *testing.T) {
	t.Parallel()
	f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
	res := f.run(t, "check-latest-pins.sh", nil, "TMPDIR="+filepath.Join(f.root, "no-such-directory"))
	assert.Equal(t, 3, res.code, res.stderr)
	assert.Contains(t, res.stderr, "could not create a temporary directory")
	assert.Empty(t, f.callsTo(t, "git"))
}

// The script removes $SCRATCH when it exits: the directory it made itself, never the one a variable of the caller
// names.
func TestCheckLatestPinsRemovesOnlyItsOwnScratchDirectory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, versions, timeout, want string
		code                          int
	}{
		{"a bad timeout", "", "abc", "DRYDOCK_PIN_FETCH_TIMEOUT must be a whole number", 3},
		{"a line lib.sh refuses", "not a pin\n", "60", "refusing to read it", 3},
		{"a full run", "", "60", "KAGENT_VERSION 1.1.0 is the latest stable release", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
			if tc.versions != "" {
				f.write(t, "install/versions.env", tc.versions)
			}
			kept := filepath.Join(t.TempDir(), "scratch", "work.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(kept), 0o700))
			writeFile(t, kept, "the caller's work", 0o600)
			tmp := t.TempDir()
			res := f.run(t, "check-latest-pins.sh", nil,
				"SCRATCH="+filepath.Dir(kept), "TMPDIR="+tmp, "DRYDOCK_PIN_FETCH_TIMEOUT="+tc.timeout)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.FileExists(t, kept)
			left, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, left, "the script's own directory is gone")
		})
	}
}

// Status 1 says that a pin is behind, so a directory that cannot be removed must not become the script's status.
func TestCheckLatestPinsKeepsItsStatusWhenTheCleanupFails(t *testing.T) {
	t.Parallel()
	f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
	f.stub(t, "rm", "exit 1")
	res := f.run(t, "check-latest-pins.sh", nil, "TMPDIR="+t.TempDir())
	assert.Equal(t, 0, res.code, res.stderr)
	assert.NotEmpty(t, f.callsTo(t, "rm"), "the cleanup ran")
}

// This test counts real time, so it is not parallel.
func TestCheckLatestPinsKillsTheWholeFetchNotOnlyGit(t *testing.T) {
	f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
	// The stub starts a helper of its own, as git starts git-remote-https, and waits for it.
	f.stub(t, "git", "sleep 60 &\necho $! >> \"$REC/helper.pids\"\nwait")
	// Long enough that each of the ten stubs has started its helper before it is killed, on a busy machine too.
	res := f.run(t, "check-latest-pins.sh", nil, "DRYDOCK_PIN_FETCH_TIMEOUT=3")
	require.Equal(t, 2, res.code, res.stderr)
	assert.Equal(t, len(pinRepos), strings.Count(res.stderr, "failed or took over 3s"), res.stderr)
	assert.Contains(t, res.stderr, "10 of 10 pins could not be checked")

	data, err := os.ReadFile(filepath.Join(f.rec, "helper.pids"))
	require.NoError(t, err)
	pids := strings.Fields(string(data))
	require.Len(t, pids, len(pinRepos), "one helper per remote")
	for _, field := range pids {
		pid, err := strconv.Atoi(field)
		require.NoError(t, err)
		assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 100*time.Millisecond,
			"helper %d outlived the watchdog", pid)
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// A bare `kill PID` could hit a process that reused the PID; the script may only probe one (kill -0) or signal a
// process group (kill -TERM -- -PGID).
func TestCheckLatestPinsNeverSignalsABarePID(t *testing.T) {
	t.Parallel()
	allowed := regexp.MustCompile(`^kill (-0 "\$pid"|-TERM -- "-\$(pid|FETCH_PID)")`)
	kill := regexp.MustCompile(`\bkill\b[^;&|)]*`)
	found := 0
	for i, line := range strings.Split(readRepoFile(t, "hack", "check-latest-pins.sh"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, cmd := range kill.FindAllString(line, -1) {
			found++
			assert.Regexp(t, allowed, strings.TrimSpace(cmd), "line %d signals something other than a probe or a process group", i+1)
		}
	}
	assert.Equal(t, 3, found, "the probe, the watchdog's group kill and the signal handler's group kill")
}

// This test counts real time, so it is not parallel.
func TestCheckLatestPinsSIGTERMKillsTheFetchInProgress(t *testing.T) {
	f := pinsFixture(t, samePins("1.1.0"), sameTags(lsRemote("v1.1.0")))
	f.stub(t, "git", "sleep 60 &\necho $! >> \"$REC/helper.pids\"\nwait")
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "check-latest-pins.sh")) //nolint:gosec // fixture script
	cmd.Env = f.env()
	f.writeTestEnv(t, cmd.Env)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd, err := startRetrying(t, cmd)
	require.NoError(t, err)
	pidFile := filepath.Join(f.rec, "helper.pids")
	t.Cleanup(func() {
		// Only the processes this test started, by PID.
		if data, err := os.ReadFile(pidFile); err == nil { //nolint:gosec // test file
			for _, field := range strings.Fields(string(data)) {
				if pid, err := strconv.Atoi(field); err == nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})

	var pids []string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile) //nolint:gosec // test file
		pids = strings.Fields(string(data))
		return err == nil && len(pids) == 1
	}, 15*time.Second, 50*time.Millisecond, "the stub git never started: %s", stderr.String())
	helper, err := strconv.Atoi(pids[0])
	require.NoError(t, err)
	require.NoError(t, syscall.Kill(helper, 0), "the helper is running before the signal")

	start := time.Now()
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	err = cmd.Wait()
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, 143, ee.ExitCode(), stderr.String())
	assert.Less(t, time.Since(start), 20*time.Second, "the script ends at the signal, not at the fetch timeout")
	assert.Eventually(t, func() bool { return syscall.Kill(helper, 0) != nil }, 5*time.Second, 100*time.Millisecond,
		"the helper %d outlived the SIGTERM sent to the script", helper)
	assert.Len(t, strings.Fields(readFileString(t, pidFile)), 1, "no second fetch started after the signal")
}

// These are the make targets that only the nightly runs. Each fails only if make hands on its command's status,
// so each recipe is one line, pinned as written: `make -n` drops a `-` prefix.
func TestNightlyCheckRecipes(t *testing.T) {
	t.Parallel()
	makefile := readRepoFile(t, "Makefile")
	assert.Empty(t, regexp.MustCompile(`(?m)^ *\.IGNORE\b.*`).FindString(makefile), "make would go on past a failure")
	for _, tt := range []struct{ target, recipe string }{
		{"check-latest-pins", "\thack/check-latest-pins.sh"},
		{"vulncheck", "\tgo tool govulncheck ./..."},
		{"scan-published", "\thack/image-scan.sh --published"},
		{"scan-built", "\thack/image-scan.sh --built"},
		{"scan-platform", "\thack/image-scan.sh --platform"},
	} {
		t.Run(tt.target, func(t *testing.T) {
			t.Parallel()
			var recipe []string
			rules, inRecipe := 0, false
			for _, line := range strings.Split(makefile, "\n") {
				switch trimmed := strings.TrimSpace(line); {
				case strings.HasPrefix(line, "\t"):
					if inRecipe {
						recipe = append(recipe, line)
					}
				case trimmed == "" || strings.HasPrefix(trimmed, "#"):
					// A recipe goes on past a blank or a comment line.
				default:
					targets, _, isRule := strings.Cut(line, ":")
					inRecipe = isRule && slices.Contains(strings.Fields(targets), tt.target)
					if inRecipe {
						rules++
					}
				}
			}
			assert.Equal(t, 1, rules, "rules for %s", tt.target)
			assert.Equal(t, []string{tt.recipe}, recipe)
		})
	}
}

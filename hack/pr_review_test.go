package hack_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prReviewGoStub stands in for the Go toolchain in the fixture's GO_DIRS. `list` names the packages the build
// would compile: two in the repository and one in the module cache; `build` checks the environment go is
// given and copies the client stub to the output path.
const prReviewGoStub = `
[ -z "${DRYDOCK_GATEWAY_TOKEN+x}${KUBECONFIG+x}${SSL_CERT_FILE+x}" ] || exit 98
[ "$GOFLAGS" = "" ] && [ "$GOWORK" = off ] && [ "$GOENV" = off ] && [ "$GOTOOLCHAIN" = local ] || exit 97
ROOT="$FIXTURE_ROOT"
[ "$1" = -C ] && [ "$2" = "$ROOT" ] || exit 99
case "$3" in
  list)
    [ "$4 $5" = "-mod=readonly -deps" ] || exit 96
    printf '%s\n' "$ROOT/internal/gatewayreview" "$GOMODCACHE/example.com/dep@v1.0.0" "$ROOT/cmd/pr-review" ;;
  build)
    [ "$4" = -mod=readonly ] && [ "$5" = -o ] && [ "$7" = ./cmd/pr-review ] || exit 95
    cp "$REC/client" "$6"
    printf '%s\n' "$6" > "$REC/executable" ;;
  *) exit 64 ;;
esac`

// prReviewClient is the built client: it reads the bearer from stdin and records what it was given.
const prReviewClient = `#!/bin/sh
/usr/bin/env > "$REC_DIR/childenv-client-$$" 2>/dev/null || true
IFS= read -r bearer
[ "$bearer" = "` + fixtureGatewayToken + `" ] || exit 96
: > "$REC_DIR/client-bearer"
printf '%s\n' "$PWD" "$@" > "$REC_DIR/client-args"
exit "$(cat "$REC_DIR/client-code")"
`

func prReviewFixture(t *testing.T, code int) *fixture {
	t.Helper()
	f := gatewayFixture(t, "pr-review.sh")
	f.gitInit(t)
	f.write(t, "go.mod", fixtureGoMod)
	for _, rel := range []string{"go.sum", "cmd/pr-review/main.go", "internal/gatewayreview/review.go"} {
		f.write(t, rel, "// tracked\n")
	}
	gitRun(t, f.root, "add", "go.mod", "go.sum", "cmd", "internal")
	gitRun(t, f.root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "-m", "fixture")
	f.goStub(t, f.goDir(), "1.27.4", prReviewGoStub)
	// The client gets no REC from the script; the path is in the stub itself.
	writeFile(t, filepath.Join(f.rec, "client"), strings.ReplaceAll(prReviewClient, "$REC_DIR", f.rec), 0o700)
	writeFile(t, filepath.Join(f.rec, "client-code"), strconv.Itoa(code)+"\n", 0o600)
	return f
}

const prReviewLocalOrigin = "https://localhost:28444"

func prReviewEnv(extra ...string) []string {
	return append([]string{"DRYDOCK_GATEWAY_URL=" + prReviewLocalOrigin}, extra...)
}

func TestPRReviewWrapper(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		code int
	}{
		{name: "hands the minted bearer to the client on stdin only"},
		{name: "propagates the client's failure", code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := prReviewFixture(t, tc.code)
			f.write(t, "inherited.sh", "printf '%s\n' 'tracing fixture' >&2\n")
			receipt := "review receipt.json"
			ca := filepath.Join(f.root, "gateway-ca.pem")
			writeFile(t, ca, "-----BEGIN CERTIFICATE-----\n", 0o600)
			res := f.run(t, "pr-review.sh", []string{"get", "--receipt", receipt}, prReviewEnv(
				"KUBECONFIG=/ambient/config", "DRYDOCK_GATEWAY_TOKEN=stale.environment.value",
				"DRYDOCK_GATEWAY_CA="+ca, "DRYDOCK_GATEWAY_ACCEPTANCE_ID=drydock-acceptance-fixture",
				"GOFLAGS=-toolexec=/planted", "GOWORK=/planted/go.work", "GOTOOLCHAIN=go1.99.0", "SSL_CERT_FILE=/planted/ca.pem",
				"BASH_ENV="+filepath.Join(f.root, "inherited.sh"), "SHELLOPTS=xtrace")...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Empty(t, res.stderr)
			assert.Empty(t, res.stdout)

			assert.FileExists(t, filepath.Join(f.rec, "client-bearer"), "the client read the minted bearer on stdin")
			args, err := os.ReadFile(filepath.Join(f.rec, "client-args"))
			require.NoError(t, err)
			cwd, err := os.Getwd()
			require.NoError(t, err)
			pwd, err := filepath.EvalSymlinks(cwd)
			require.NoError(t, err)
			assert.Equal(t, []string{pwd, "get", "--receipt", receipt}, strings.Split(strings.TrimSpace(string(args)), "\n"))

			assert.Equal(t, []string{gatewayMintArgs + "10m"}, f.callsTo(t, "kubectl"))
			clients := f.childEnvs(t, "client")
			require.Len(t, clients, 1)
			names := make([]string, 0, len(clients[0]))
			for name := range clients[0] {
				switch name {
				case "PWD", "OLDPWD", "SHLVL", "_": // set by the stub's own shell
				default:
					names = append(names, name)
				}
			}
			assert.ElementsMatch(t, []string{"PATH", "HOME", "LANG", "LC_ALL", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "KUBERC",
				"DRYDOCK_GATEWAY_URL", "DRYDOCK_GATEWAY_CA", "DRYDOCK_GATEWAY_ACCEPTANCE_ID"}, names)
			assert.Equal(t, ca, clients[0]["DRYDOCK_GATEWAY_CA"])
			assert.Equal(t, prReviewLocalOrigin, clients[0]["DRYDOCK_GATEWAY_URL"])
			for _, env := range f.childEnvs(t, "go") {
				assert.Empty(t, env["GOFLAGS"], "a caller's GOFLAGS never reaches go")
				assert.Equal(t, "off", env["GOWORK"])
				assert.Equal(t, "local", env["GOTOOLCHAIN"])
				assert.NotContains(t, env, "KUBECONFIG")
			}
			assertTokenOnlyInStdout(t, f, fixtureGatewayToken)

			executable, err := os.ReadFile(filepath.Join(f.rec, "executable"))
			require.NoError(t, err)
			assert.NoDirExists(t, filepath.Dir(strings.TrimSpace(string(executable))), "the built client is removed")
		})
	}
}

func TestPRReviewRefusesFilesGitDoesNotTrack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		rel    string
		ignore bool
		ok     bool
	}{
		{name: "untracked file in the client package", rel: "cmd/pr-review/zz_planted.go"},
		{name: "untracked file in a package the client imports", rel: "internal/gatewayreview/init.go"},
		{name: "ignored file in the client package", rel: "cmd/pr-review/zz_planted.go", ignore: true},
		{name: "untracked go.work beside go.mod has no effect on a GOWORK=off build", rel: "go.work", ok: true},
		{name: "untracked file in a package the build does not compile", rel: "cmd/other/main.go", ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := prReviewFixture(t, 0)
			f.write(t, tc.rel, "package main\n")
			if tc.ignore {
				f.write(t, ".git/info/exclude", "zz_planted.go\n")
			}
			res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv()...)
			if tc.ok {
				require.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code)
			assert.Contains(t, res.stderr, "hold files git does not track")
			assert.Contains(t, res.stderr, tc.rel)
			assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted")
			for _, call := range f.callsTo(t, "go") {
				assert.NotContains(t, call, "\tbuild\t", "nothing is built")
			}
		})
	}
	t.Run("an untracked go.sum", func(t *testing.T) {
		f := prReviewFixture(t, 0)
		gitRun(t, f.root, "rm", "-q", "--cached", "go.sum")
		res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv()...)
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "go.sum")
	})
}

func TestPRReviewGoComesFromFixedDirectories(t *testing.T) {
	t.Parallel()
	t.Run("a planted .bin/go never runs", func(t *testing.T) {
		f := prReviewFixture(t, 0)
		plant(t, f, "go")
		f.stub(t, "go", ": > '"+f.rec+"/path-go-ran'\nexit 0")
		// A workstation: CI would take the go on the PATH (TestUseGoChoosesAGoAsNewAsGoMod).
		res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv("KEYRING_PLATFORM=macos", "GITHUB_ACTIONS=false")...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.plantedRuns(t))
		assert.NoFileExists(t, filepath.Join(f.rec, "path-go-ran"), "go on the PATH never runs")
		assert.Len(t, f.callsTo(t, "go"), 2, "list, then build, with the go of GO_DIRS")
	})
	t.Run("no go in the fixed directories", func(t *testing.T) {
		f := prReviewFixture(t, 0)
		require.NoError(t, os.Remove(filepath.Join(f.goDir(), "go")))
		f.stub(t, "go", ": > '"+f.rec+"/path-go-ran'\nexit 0")
		res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv("KEYRING_PLATFORM=macos", "GITHUB_ACTIONS=false")...)
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "go not found in")
		assert.NoFileExists(t, filepath.Join(f.rec, "path-go-ran"))
		assert.Empty(t, f.calls(t))
	})
}

// TestUseGoChoosesAGoAsNewAsGoMod: use_go takes the first candidate whose `go version` meets go.mod's go
// line. In CI (GitHub Actions on Linux) the directory of the go on the job's PATH and GOROOT/bin come first,
// which is where actions/setup-go puts the pinned release; on a workstation only the fixed directories are
// candidates, so a newer go on the PATH or in .bin is never used.
func TestUseGoChoosesAGoAsNewAsGoMod(t *testing.T) {
	t.Parallel()
	newer := func(t *testing.T, f *fixture) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "setup-go", "bin")
		f.goStub(t, dir, "1.27.4", prReviewGoStub)
		return dir
	}
	workstation := []string{"KEYRING_PLATFORM=macos", "GITHUB_ACTIONS=false"}
	for _, tc := range []struct {
		name  string
		fixed string // the version of the go in the fixed directories
		setup func(t *testing.T, f *fixture) []string
		want  string // the refusal; empty means the client was built and ran
	}{
		{name: "a go as new as go.mod in the fixed directories", fixed: "1.27.4"},
		{name: "a newer patch release", fixed: "1.27.9"},
		{name: "a newer minor release", fixed: "1.28.0"},
		{name: "only a too-old go is refused, naming both versions", fixed: "1.26.11",
			want: "go.mod requires go >= 1.27.4, and no go in"},
		{name: "an older patch release is refused", fixed: "1.27.3", want: "(go1.27.3)"},
		{name: "a prerelease of the required minor is refused", fixed: "1.27rc1", want: "(go1.27rc1)"},
		{name: "CI: the setup-go directory on the job's PATH is used", fixed: "1.26.11",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				return []string{"PATH=" + newer(t, f) + ":" + f.stubs + ":" + f.sys}
			}},
		{name: "CI: GOROOT/bin is used", fixed: "1.26.11",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				return []string{"GOROOT=" + filepath.Dir(newer(t, f))}
			}},
		{name: "workstation: a newer go on the PATH is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				return append([]string{"PATH=" + newer(t, f) + ":" + f.stubs + ":" + f.sys}, workstation...)
			}},
		{name: "workstation: GOROOT is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				return append([]string{"GOROOT=" + filepath.Dir(newer(t, f))}, workstation...)
			}},
		{name: "workstation: a newer go in .bin is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				f.goStub(t, filepath.Join(f.root, ".bin"), "1.27.4", prReviewGoStub)
				return append([]string{"PATH=" + filepath.Join(f.root, ".bin") + ":" + f.stubs + ":" + f.sys}, workstation...)
			}},
		// The go of these two is in the repository but not in .bin, which lib.sh puts first on PATH by its
		// resolved name: they reach use_go only through the link or the .. in the job's PATH.
		{name: "CI: a link into the repository on the job's PATH is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				f.goStub(t, filepath.Join(f.root, "tools", "bin"), "1.27.4", prReviewGoStub)
				link := filepath.Join(t.TempDir(), "setup-go")
				require.NoError(t, os.Symlink(filepath.Join(f.root, "tools", "bin"), link))
				return []string{"PATH=" + link + ":" + f.stubs + ":" + f.sys}
			}},
		{name: "CI: a path through .. into the repository is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				f.goStub(t, filepath.Join(f.root, "tools", "bin"), "1.27.4", prReviewGoStub)
				// Counted on the resolved name: .. climbs the physical tree (/var is a link on macOS).
				outside, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				up := strings.Repeat("../", strings.Count(outside, "/"))
				return []string{"GOROOT=" + outside + "/" + up + strings.TrimPrefix(f.root, "/") + "/tools"}
			}},
		{name: "a forged CI marker on macOS: the go directories it names are not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				return []string{"KEYRING_PLATFORM=macos", "_DRYDOCK_CI_GO_DIRS=" + newer(t, f)}
			}},
		{name: "CI: a go in .bin on the job's PATH is not used", fixed: "1.26.11", want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) []string {
				t.Helper()
				f.goStub(t, filepath.Join(f.root, ".bin"), "1.27.4", prReviewGoStub)
				return []string{"PATH=" + filepath.Join(f.root, ".bin") + ":" + f.stubs + ":" + f.sys}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := prReviewFixture(t, 0)
			f.goStub(t, f.goDir(), tc.fixed, prReviewGoStub)
			var env []string
			if tc.setup != nil {
				env = tc.setup(t, f)
			}
			res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv(env...)...)
			if tc.want != "" {
				assert.Equal(t, 1, res.code)
				assert.Contains(t, res.stderr, tc.want)
				assert.Contains(t, res.stderr, "1.27.4", "the message names the version go.mod requires")
				assert.Empty(t, f.callsTo(t, "go"), "no go builds")
				assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			envs := f.childEnvs(t, "go")
			require.Len(t, envs, 2, "list and build")
			// The CI go directories are the script's own: no child is handed them.
			for _, tool := range []string{"go", "kubectl", "jq", "git"} {
				for _, env := range f.childEnvs(t, tool) {
					assert.NotContains(t, env, "_DRYDOCK_CI_GO_DIRS", "%s was handed the CI go directories", tool)
				}
			}
			// In the CI cases the fixed go is too old, so the build that ran was the setup-go one.
			assert.FileExists(t, filepath.Join(f.rec, "client-bearer"))
		})
	}
}

func TestPRReviewValidatesBeforeBuilding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		env      []string
		want     string
		wantCode int
	}{
		{name: "missing origin", env: []string{"DRYDOCK_GATEWAY_URL="}, want: "DRYDOCK_GATEWAY_URL is required"},
		{name: "plaintext origin", env: []string{"DRYDOCK_GATEWAY_URL=http://gateway.example.invalid"}, want: "bare HTTPS origin"},
		{name: "unenrolled non-loopback origin fails closed", env: []string{"DRYDOCK_GATEWAY_URL=https://gateway.example.invalid"}, want: "remote trust", wantCode: 2},
		{name: "relative CA", env: []string{"DRYDOCK_GATEWAY_CA=ca.pem"}, want: "absolute path"},
		{name: "kubectl cannot mint", env: []string{"ORCH_TOKEN_FAIL=1"}, want: "could not mint a token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := prReviewFixture(t, 0)
			res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv(tc.env...)...)
			wantCode := tc.wantCode
			if wantCode == 0 {
				wantCode = 1
			}
			assert.Equal(t, wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.NoFileExists(t, filepath.Join(f.rec, "client-args"), "the client never runs")
		})
	}
}

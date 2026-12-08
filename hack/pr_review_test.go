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
	for _, rel := range []string{"go.mod", "go.sum", "cmd/pr-review/main.go", "internal/gatewayreview/review.go"} {
		f.write(t, rel, "// tracked\n")
	}
	gitRun(t, f.root, "add", "go.mod", "go.sum", "cmd", "internal")
	gitRun(t, f.root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "-m", "fixture")
	writeFile(t, filepath.Join(f.root, "go-bin", "go"),
		"#!/bin/sh\nREC='"+f.rec+"'\nFIXTURE_ROOT='"+f.root+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+childEnvDump+prReviewGoStub+"\n", 0o700)
	// The client gets no REC from the script; the path is in the stub itself.
	writeFile(t, filepath.Join(f.rec, "client"), strings.ReplaceAll(prReviewClient, "$REC_DIR", f.rec), 0o700)
	writeFile(t, filepath.Join(f.rec, "client-code"), strconv.Itoa(code)+"\n", 0o600)
	return f
}

func prReviewEnv(extra ...string) []string {
	return append([]string{"DRYDOCK_GATEWAY_URL=https://gateway.example.invalid"}, extra...)
}

func TestPRReviewWrapper(t *testing.T) {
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
			assert.Equal(t, "https://gateway.example.invalid", clients[0]["DRYDOCK_GATEWAY_URL"])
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
	t.Run("a planted .bin/go never runs", func(t *testing.T) {
		f := prReviewFixture(t, 0)
		plant(t, f, "go")
		f.stub(t, "go", ": > '"+f.rec+"/path-go-ran'\nexit 0")
		res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv()...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.plantedRuns(t))
		assert.NoFileExists(t, filepath.Join(f.rec, "path-go-ran"), "go on the PATH never runs")
		assert.Len(t, f.callsTo(t, "go"), 2, "list, then build, with the go of GO_DIRS")
	})
	t.Run("no go in the fixed directories", func(t *testing.T) {
		f := prReviewFixture(t, 0)
		require.NoError(t, os.Remove(filepath.Join(f.root, "go-bin", "go")))
		f.stub(t, "go", ": > '"+f.rec+"/path-go-ran'\nexit 0")
		res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv()...)
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "go not found in")
		assert.NoFileExists(t, filepath.Join(f.rec, "path-go-ran"))
		assert.Empty(t, f.calls(t))
	})
}

func TestPRReviewValidatesBeforeBuilding(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{name: "missing origin", env: []string{"DRYDOCK_GATEWAY_URL="}, want: "DRYDOCK_GATEWAY_URL is required"},
		{name: "plaintext origin", env: []string{"DRYDOCK_GATEWAY_URL=http://gateway.example.invalid"}, want: "bare HTTPS origin"},
		{name: "relative CA", env: []string{"DRYDOCK_GATEWAY_CA=ca.pem"}, want: "absolute path"},
		{name: "kubectl cannot mint", env: []string{"ORCH_TOKEN_FAIL=1"}, want: "could not mint a token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := prReviewFixture(t, 0)
			res := f.run(t, "pr-review.sh", []string{"get"}, prReviewEnv(tc.env...)...)
			assert.Equal(t, 1, res.code)
			assert.Contains(t, res.stderr, tc.want)
			assert.NoFileExists(t, filepath.Join(f.rec, "client-args"), "the client never runs")
		})
	}
}

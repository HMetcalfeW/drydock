package hack_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	orchToken = "header.payload.signature-not-a-real-token"
	//nolint:gosec // the kubectl argv the script records, not a credential
	orchTokenArgsFmt = "kubectl\t-n\tkagent\tcreate\ttoken\tdrydock-orchestrator\t--audience\tkagent-invocation\t--duration\t"
	orchGetArgs      = "kubectl\t-n\tkagent\tget\tsvc/kagent-controller\t-o\tname"
	orchPFArgsFmt    = "kubectl\t-n\tkagent\tport-forward\t--address\t127.0.0.1\tsvc/kagent-controller\t"
)

// orchFixture stubs kubectl. ORCH_TOKEN is what `create token` prints; ORCH_TOKEN_FAIL, ORCH_TOKEN_WARN,
// ORCH_GET_FAIL and ORCH_PF_FAIL make the stub fail or warn on stderr. The port-forward stub records
// its pid and then sleeps, like a real one that keeps running.
func orchFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "orchestrator.sh")
	f.trusted(t, "kubectl", `case " $* " in
  *" create token "*)
    [ -z "${ORCH_TOKEN_FAIL:-}" ] || { echo 'error: serviceaccounts "drydock-orchestrator" not found' >&2; exit 1; }
    [ -z "${ORCH_TOKEN_WARN:-}" ] || echo 'Warning: a deprecation notice from kubectl' >&2
    printf '%s\n' "$ORCH_TOKEN" ;;
  *" get "*)
    [ -z "${ORCH_GET_FAIL:-}" ] || { echo 'The connection to the server was refused' >&2; exit 1; }
    echo service/kagent-controller ;;
  *" port-forward "*)
    echo $$ > "$REC/pf.pid"
    [ -z "${ORCH_PF_FAIL:-}" ] || { echo "boom: lost the pod" >&2; exit 1; }
    exec sleep 60 ;;
esac`)
	return f
}

func (f *fixture) orchEnv(extra ...string) []string {
	return append([]string{"ORCH_TOKEN=" + orchToken}, extra...)
}

// readPID waits for the pid file the port-forward stub writes.
func readPID(t *testing.T, path string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path) //nolint:gosec // test fixture path
		if err != nil || !strings.HasSuffix(string(data), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "the port-forward never started")
	return pid
}

func TestOrchestratorHeader(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        []string
		wantCode   int
		wantStdout string
		wantStderr string // exact when wantCode is 0, a substring otherwise
		wantKubect []string
	}{
		{
			name:       "prints exactly the Authorization JSON",
			wantStdout: `{"Authorization":"Bearer ` + orchToken + `"}` + "\n",
			wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{
			name: "a kubectl warning does not reach stderr on success", env: []string{"ORCH_TOKEN_WARN=1"},
			wantStdout: `{"Authorization":"Bearer ` + orchToken + `"}` + "\n",
			wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{
			name: "no token: non-zero, empty stdout", env: []string{"ORCH_TOKEN_FAIL=1"}, wantCode: 1,
			wantStderr: "could not mint a token for kagent/drydock-orchestrator",
			wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{
			name: "empty token", env: []string{"ORCH_TOKEN="}, wantCode: 1,
			wantStderr: "could not mint a token", wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{
			name: "a quote in the output is not a token", env: []string{`ORCH_TOKEN=abc","x":"y`}, wantCode: 1,
			wantStderr: "not a token", wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{
			name: "whitespace in the output is not a token", env: []string{"ORCH_TOKEN=two words"}, wantCode: 1,
			wantStderr: "not a token", wantKubect: []string{orchTokenArgsFmt + "10m"},
		},
		{name: "an extra argument is a usage error", args: []string{"now"}, wantCode: 2, wantStderr: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"header"}, tc.args...), f.orchEnv(tc.env...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			if tc.wantCode == 0 {
				assert.Empty(t, res.stderr, "nothing on stderr on success")
			} else {
				assert.Contains(t, res.stderr, tc.wantStderr)
			}
			assert.Equal(t, tc.wantKubect, f.callsTo(t, "kubectl"))
			assert.NotContains(t, res.stderr, orchToken, "a message never carries the token")
			assert.NotContains(t, res.stderr, "x\":\"y", "a message never echoes the bad output")
		})
	}
}

// TestOrchestratorIgnoresShellTracing: an inherited SHELLOPTS=xtrace or a BASH_ENV file that turns
// tracing on must not print the token (the script runs under bash -p).
func TestOrchestratorIgnoresShellTracing(t *testing.T) {
	for _, cmd := range []string{"header", "token"} {
		t.Run(cmd, func(t *testing.T) {
			f := orchFixture(t)
			f.write(t, "trace.sh", "set -x\n")
			res := f.run(t, "orchestrator.sh", []string{cmd},
				f.orchEnv("SHELLOPTS=xtrace", "BASHOPTS=extdebug", "BASH_ENV="+filepath.Join(f.root, "trace.sh"),
					// An exported printf that traces or copies its arguments is not imported (-p), and the
					// re-execution under env -i drops it anyway.
					"BASH_FUNC_printf%%=() { builtin printf 'LEAK %s\\n' \"$@\" >&2; }")...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, orchToken)
			assert.Empty(t, res.stderr, "nothing is traced to stderr")
			assert.NotContains(t, res.stderr, orchToken)
		})
	}
}

func TestOrchestratorHeaderIsValidJSON(t *testing.T) {
	f := orchFixture(t)
	res := f.run(t, "orchestrator.sh", []string{"header"}, f.orchEnv()...)
	require.Equal(t, 0, res.code, res.stderr)
	var got map[string]string
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &got), res.stdout)
	assert.Equal(t, map[string]string{"Authorization": "Bearer " + orchToken}, got)
}

func TestOrchestratorToken(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantDuration string // empty means the script refuses before calling kubectl
		wantStderr   string
	}{
		{name: "default is 1h", wantDuration: "1h"},
		{name: "10m, the least the API server issues", args: []string{"10m"}, wantDuration: "10m"},
		{name: "90m", args: []string{"90m"}, wantDuration: "90m"},
		{name: "1h30m", args: []string{"1h30m"}, wantDuration: "1h30m"},
		{name: "exactly 2h is the cap", args: []string{"2h"}, wantDuration: "2h"},
		{name: "120m is the cap", args: []string{"120m"}, wantDuration: "120m"},
		{name: "7200s is the cap", args: []string{"7200s"}, wantDuration: "7200s"},
		{name: "one second over 2h", args: []string{"7201s"}, wantStderr: "over the 2h limit"},
		{name: "2h1m", args: []string{"2h1m"}, wantStderr: "over the 2h limit"},
		{name: "3h", args: []string{"3h"}, wantStderr: "over the 2h limit"},
		{name: "24h", args: []string{"24h"}, wantStderr: "over the 2h limit"},
		{name: "the largest allowed part is over the cap, not wrapped", args: []string{"99999h"}, wantStderr: "over the 2h limit"},
		// 3600 * (2^60 + 1) wraps to 3600 in 64-bit arithmetic, which would pass the 2h cap.
		{name: "2^60+1 hours would wrap to one hour", args: []string{"1152921504606846977h"}, wantStderr: "is not like"},
		{name: "2^64+1 seconds would wrap to one second", args: []string{"18446744073709551617s"}, wantStderr: "is not like"},
		{name: "2^63 minutes", args: []string{"9223372036854775808m"}, wantStderr: "is not like"},
		{name: "six digits", args: []string{"100000h"}, wantStderr: "is not like"},
		{name: "leading zeros past the digit bound", args: []string{"0000000000000000000001h"}, wantStderr: "is not like"},
		{name: "an overflowing part after a valid one", args: []string{"1h99999999999999999999m"}, wantStderr: "is not like"},
		{name: "under 10m", args: []string{"9m"}, wantStderr: "under 10m"},
		{name: "zero", args: []string{"0s"}, wantStderr: "under 10m"},
		{name: "empty string", args: []string{""}, wantStderr: "is not like"},
		{name: "not a duration", args: []string{"soon"}, wantStderr: "is not like"},
		{name: "wrong unit order", args: []string{"30m1h"}, wantStderr: "is not like"},
		{name: "a negative duration", args: []string{"-1h"}, wantStderr: "is not like"},
		{name: "a fraction", args: []string{"1.5h"}, wantStderr: "is not like"},
		{name: "a flag smuggled in", args: []string{"1h --audience x"}, wantStderr: "is not like"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"token"}, tc.args...), f.orchEnv()...)
			assert.NotContains(t, res.stderr, orchToken)
			if tc.wantDuration == "" {
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Empty(t, res.stdout)
				assert.Contains(t, res.stderr, tc.wantStderr)
				assert.Empty(t, f.callsTo(t, "kubectl"), "a refused duration never reaches the cluster")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, orchToken+"\n", res.stdout, "a bare token and nothing else")
			assert.Empty(t, res.stderr)
			assert.Equal(t, []string{orchTokenArgsFmt + tc.wantDuration}, f.callsTo(t, "kubectl"))
		})
	}
}

func TestOrchestratorTokenFailures(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  []string
		code int
		want string
	}{
		{name: "kubectl cannot mint a token", env: []string{"ORCH_TOKEN_FAIL=1"}, code: 1, want: "could not mint a token"},
		{name: "kubectl prints nothing", env: []string{"ORCH_TOKEN="}, code: 1, want: "could not mint a token"},
		{name: "two arguments", args: []string{"1h", "2h"}, code: 2, want: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"token"}, tc.args...), f.orchEnv(tc.env...)...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.NotContains(t, res.stderr, orchToken)
		})
	}
}

// TestOrchestratorKeepsTheTokenOutOfEverythingButStdout covers both token-printing commands: no
// child process argv, no file under the fixture root and no stderr carries the token.
func TestOrchestratorKeepsTheTokenOutOfEverythingButStdout(t *testing.T) {
	for _, cmd := range []string{"header", "token"} {
		t.Run(cmd, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{cmd}, f.orchEnv("ORCH_TOKEN_WARN=1")...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, orchToken)
			assert.NotContains(t, res.stderr, orchToken)

			log, err := os.ReadFile(filepath.Join(f.rec, "calls.log"))
			require.NoError(t, err)
			assert.NotContains(t, string(log), orchToken, "no command line carries the token")

			for _, dir := range []string{f.root, f.rec} {
				require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}
					// The stub's own settings (ORCH_TOKEN is what it prints) and its environment dumps hold the token.
					if d.Name() == ".test-env" || strings.HasPrefix(d.Name(), "childenv-") {
						return nil
					}
					data, rerr := os.ReadFile(path) //nolint:gosec // test paths
					if rerr != nil {
						return rerr
					}
					assert.NotContains(t, string(data), orchToken, path)
					return nil
				}))
			}
		})
	}
}

func TestOrchestratorForwardRefusals(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "all interfaces", args: []string{"--address", "0.0.0.0"}, want: "refusing to listen on 0.0.0.0"},
		{name: "IPv6 any", args: []string{"--address", "::"}, want: "refusing to listen on ::"},
		{name: "IPv6 loopback is not the one allowed address", args: []string{"--address", "::1"}, want: "refusing to listen on ::1"},
		{name: "a LAN address", args: []string{"--address", "192.168.1.5"}, want: "refusing to listen on 192.168.1.5"},
		{name: "localhost by name", args: []string{"--address", "localhost"}, want: "refusing to listen on localhost"},
		{name: "empty address", args: []string{"--address", ""}, want: "refusing to listen on "},
		{name: "address then a port", args: []string{"--address", "0.0.0.0", "18083"}, want: "refusing to listen on 0.0.0.0"},
		{name: "a host in the port", args: []string{"0.0.0.0:18083"}, want: "is not a number"},
		{name: "a privileged port", args: []string{"80"}, want: "is not a number from 1024 to 65535"},
		{name: "a port too large", args: []string{"70000"}, want: "is not a number from 1024 to 65535"},
		{name: "a word", args: []string{"abc"}, want: "is not a number"},
		{name: "a flag", args: []string{"--bind-all"}, want: "usage"},
		{name: "two ports", args: []string{"18083", "18084"}, want: "usage"},
		{name: "address without a value", args: []string{"--address"}, want: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"forward"}, tc.args...), f.orchEnv()...)
			assert.NotEqual(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.callsTo(t, "kubectl"), "a refused forward never reaches the cluster")
		})
	}
}

func TestOrchestratorForwardPreflight(t *testing.T) {
	f := orchFixture(t)
	res := f.run(t, "orchestrator.sh", []string{"forward"}, f.orchEnv("ORCH_GET_FAIL=1")...)
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "cannot reach kagent/kagent-controller")
	assert.Contains(t, res.stderr, "make up")
	assert.Equal(t, []string{orchGetArgs}, f.callsTo(t, "kubectl"), "no port-forward when the service is unreachable")
}

func TestOrchestratorForwardEnds(t *testing.T) {
	f := orchFixture(t)
	res := f.run(t, "orchestrator.sh", []string{"forward"}, f.orchEnv("ORCH_PF_FAIL=1")...)
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "boom: lost the pod")
	assert.Contains(t, res.stderr, "the port-forward ended")
}

// syncBuffer is a bytes.Buffer that the test can read while the script is still writing to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startForward runs `orchestrator.sh forward args` in the background and returns the command and the
// port-forward stub's pid once it is up.
func startForward(t *testing.T, f *fixture, args ...string) (cmd *exec.Cmd, stderr *syncBuffer, pfPID int) {
	t.Helper()
	cmd = exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "orchestrator.sh"), append([]string{"forward"}, args...)...) //nolint:gosec // fixture script
	cmd.Env = f.env(f.orchEnv()...)
	stderr = &syncBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, stderr, readPID(t, filepath.Join(f.rec, "pf.pid"))
}

func TestOrchestratorForwardArgvAndStop(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantPort string
		signal   syscall.Signal
	}{
		{name: "default port, Ctrl-C", wantPort: "18083:8083", signal: syscall.SIGINT},
		{name: "custom port, Ctrl-C", args: []string{"19000"}, wantPort: "19000:8083", signal: syscall.SIGINT},
		{name: "explicit loopback address", args: []string{"--address", "127.0.0.1", "19001"}, wantPort: "19001:8083", signal: syscall.SIGINT},
		{name: "SIGTERM stops it too", wantPort: "18083:8083", signal: syscall.SIGTERM},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			cmd, stderr, pfPID := startForward(t, f, tc.args...)

			assert.Equal(t, []string{orchGetArgs, orchPFArgsFmt + tc.wantPort}, f.callsTo(t, "kubectl"),
				"the forward always binds 127.0.0.1")
			assert.Eventually(t, func() bool {
				return strings.Contains(stderr.String(), "http://127.0.0.1:"+strings.TrimSuffix(tc.wantPort, ":8083")+"/mcp")
			}, 3*time.Second, 20*time.Millisecond, "the script says where the endpoint is")

			require.NoError(t, cmd.Process.Signal(tc.signal))
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				var ee *exec.ExitError
				assert.NotErrorAs(t, err, &ee, "a stop by signal exits 0")
			case <-time.After(5 * time.Second):
				t.Fatal("the script did not stop")
			}
			assert.Eventually(t, func() bool { return processGone(pfPID) }, 3*time.Second, 50*time.Millisecond,
				"the port-forward dies with the script")
		})
	}
}

func TestOrchestratorPrintConfig(t *testing.T) {
	tests := []struct {
		name string
		args []string
		port string
	}{
		{name: "default port", port: "18083"},
		{name: "custom port", args: []string{"19000"}, port: "19000"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"print-config"}, tc.args...), f.orchEnv()...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stderr)
			assert.NotContains(t, res.stdout, orchToken)
			assert.Empty(t, f.calls(t), "print-config runs no tool at all")
			for _, dir := range []string{".claude", ".codex", ".claude.json"} {
				_, err := os.Stat(filepath.Join(f.rec, dir))
				assert.True(t, os.IsNotExist(err), "print-config never writes ~/%s", dir)
			}

			url := "http://127.0.0.1:" + tc.port + "/mcp"
			helper := filepath.Join(f.home, ".config", "drydock", "bin", "drydock")
			require.True(t, filepath.IsAbs(helper))
			assert.Contains(t, res.stdout,
				"claude mcp add-json --scope local drydock '"+
					`{"type":"http","url":"`+url+`","headersHelper":"\"`+helper+`\" header"}'`+"\n")
			assert.Contains(t, res.stdout,
				"codex mcp add drydock --url "+url+" --bearer-token-env-var DRYDOCK_MCP_TOKEN\n")
			assert.Contains(t, res.stdout, "t=$(make -s orchestrator-token) && DRYDOCK_MCP_TOKEN=$t codex")
			// The primary Codex route: a config.toml table whose helper Codex runs itself.
			assert.Contains(t, res.stdout, "[mcp_servers.drydock]\nurl = \""+url+"\"\nhttp_headers_helper = \""+helper+" header\"\n")
			assert.Contains(t, res.stdout, "the Codex app, which never sees terminal")
			assert.Less(t, strings.Index(res.stdout, "[mcp_servers.drydock]"), strings.Index(res.stdout, "codex mcp add drydock"),
				"the helper route comes first and the environment route is the fallback")
			assert.Contains(t, res.stdout, "Codex, fallback")
			assert.NotContains(t, res.stdout, "Bearer")
		})
	}
}

// orchRootAt copies the script into a root whose directory name is chosen by the test.
// orchRootAt is a checkout at a plain path whose user has a home directory named dir: the helper command the
// config names is the launcher in that home, so that is the path whose characters matter.
func orchRootAt(t *testing.T, dir string) (root, home string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir()) // ROOT is the physical path
	require.NoError(t, err)
	root = filepath.Join(base, "checkout")
	home = filepath.Join(base, dir)
	repo := repoRoot(t)
	for _, s := range []string{"lib.sh", "orchestrator.sh"} {
		copyFile(t, filepath.Join(repo, "hack", s), filepath.Join(root, "hack", s), 0o700)
	}
	lib := filepath.Join(root, "hack", "lib.sh")
	data, err := os.ReadFile(lib) //nolint:gosec // the fixture's own copy
	require.NoError(t, err)
	// The user's home directory is the fixture's, as in every other fixture.
	writeFile(t, lib, string(data)+"\npasswd_home() { printf '%s\\n' '"+strings.ReplaceAll(home, "'", `'\''`)+"'; }\n", 0o700)
	copyFile(t, filepath.Join(repo, "install", "versions.env"), filepath.Join(root, "install", "versions.env"), 0o600)
	return root, home
}

// quotedHelper is the headersHelper value for a script path: always in double quotes.
func quotedHelper(script string) string { return `"` + script + `" header` }

func TestOrchestratorPrintConfigPaths(t *testing.T) {
	tests := []struct {
		name       string
		dir        string
		wantCode   int
		wantHelper func(script string) string // the headersHelper value after JSON decoding
	}{
		{name: "plain path", dir: "checkout", wantHelper: quotedHelper},
		{name: "a path with a space", dir: "my checkout", wantHelper: quotedHelper},
		{name: "a semicolon stays part of the path", dir: "a;touch pwned;b", wantHelper: quotedHelper},
		{name: "an ampersand", dir: "a&b", wantHelper: quotedHelper},
		{name: "a pipe", dir: "a|b", wantHelper: quotedHelper},
		{name: "an asterisk", dir: "a*b", wantHelper: quotedHelper},
		{name: "a question mark", dir: "a?b", wantHelper: quotedHelper},
		{name: "parentheses", dir: "a(b)", wantHelper: quotedHelper},
		{name: "angle brackets", dir: "a<b>c", wantHelper: quotedHelper},
		{name: "a backslash is refused", dir: `a\b`, wantCode: 1},
		{name: "a single quote is refused", dir: "it's", wantCode: 1},
		{name: "a dollar sign is refused", dir: "a$b", wantCode: 1},
		{name: "a double quote is refused", dir: `a"b`, wantCode: 1},
		{name: "a backtick is refused", dir: "a`b", wantCode: 1},
		{name: "a tab is refused (it would break the JSON string)", dir: "a\tb", wantCode: 1},
		{name: "a newline is refused", dir: "a\nb", wantCode: 1},
		{name: "a carriage return is refused", dir: "a\rb", wantCode: 1},
		{name: "an escape character is refused", dir: "a\x1bb", wantCode: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, home := orchRootAt(t, tc.dir)
			f := orchFixture(t)
			cmd := exec.CommandContext(t.Context(), filepath.Join(root, "hack", "orchestrator.sh"), "print-config") //nolint:gosec // fixture script
			cmd.Env = f.env()
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			err := cmd.Run()
			if tc.wantCode != 0 {
				var ee *exec.ExitError
				require.ErrorAs(t, err, &ee)
				assert.Equal(t, tc.wantCode, ee.ExitCode())
				assert.Empty(t, out.String(), "nothing is printed for an unsafe path")
				assert.Contains(t, errb.String(), "no helper command can name it")
				return
			}
			require.NoError(t, err, errb.String())
			var claudeLine string
			for _, line := range strings.Split(out.String(), "\n") {
				if strings.HasPrefix(line, "claude ") {
					claudeLine = line
				}
			}
			arg := strings.TrimSuffix(strings.SplitN(claudeLine, "'", 2)[1], "'")
			var cfg struct {
				Type          string `json:"type"`
				URL           string `json:"url"`
				HeadersHelper string `json:"headersHelper"`
			}
			require.NoError(t, json.Unmarshal([]byte(arg), &cfg), arg)
			assert.Equal(t, "http", cfg.Type)
			assert.Equal(t, "http://127.0.0.1:18083/mcp", cfg.URL)
			assert.Equal(t, tc.wantHelper(filepath.Join(home, ".config", "drydock", "bin", "drydock")), cfg.HeadersHelper)
		})
	}
}

// TestOrchestratorCodexSnippetNeedsAPlainPath: the config.toml snippet is printed only when the script
// path has nothing Codex could split a command on; otherwise the fallback is all that is printed for
// Codex, and the Claude line is unaffected.
func TestOrchestratorCodexSnippetNeedsAPlainPath(t *testing.T) {
	for _, tc := range []struct {
		dir      string
		wantTOML bool
	}{{"checkout", true}, {"my-checkout_1.2+x", true}, {"my checkout", false}, {"a;b", false}, {"a&b", false}, {"a(b)", false}} {
		t.Run(tc.dir, func(t *testing.T) {
			root, home := orchRootAt(t, tc.dir)
			f := orchFixture(t)
			cmd := exec.CommandContext(t.Context(), filepath.Join(root, "hack", "orchestrator.sh"), "print-config") //nolint:gosec // fixture script
			cmd.Env = f.env()
			out, err := cmd.Output()
			require.NoError(t, err)
			assert.Equal(t, tc.wantTOML, strings.Contains(string(out), "[mcp_servers.drydock]"), string(out))
			assert.Contains(t, string(out), "claude mcp add-json")
			assert.Contains(t, string(out), "codex mcp add drydock --url http://127.0.0.1:18083/mcp --bearer-token-env-var DRYDOCK_MCP_TOKEN")
			if tc.wantTOML {
				assert.Contains(t, string(out), `http_headers_helper = "`+filepath.Join(home, ".config", "drydock", "bin", "drydock")+` header"`)
			}
		})
	}
}

func TestOrchestratorUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "no command"},
		{name: "unknown command", args: []string{"serve"}},
		{name: "print-config with two ports", args: []string{"print-config", "18083", "18084"}},
		{name: "print-config with a bad port", args: []string{"print-config", "22"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", tc.args, f.orchEnv()...)
			assert.NotEqual(t, 0, res.code)
			assert.Empty(t, res.stdout)
			assert.NotEmpty(t, res.stderr)
			assert.Empty(t, f.callsTo(t, "kubectl"))
		})
	}
}

func TestOrchestratorMissingKubectl(t *testing.T) {
	for _, cmd := range []string{"header", "token", "forward"} {
		t.Run(cmd, func(t *testing.T) {
			f := orchFixture(t)
			require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
			res := f.run(t, "orchestrator.sh", []string{cmd}, f.orchEnv()...)
			assert.NotEqual(t, 0, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "kubectl is missing from .bin")
			assert.Contains(t, res.stderr, "make tools")
		})
	}
}

// TestOrchestratorTargets pins the make targets and keeps CI from running any of them: they open a
// listener and mint tokens, which only a person at a terminal should do.
func TestOrchestratorTargets(t *testing.T) {
	root := repoRoot(t)
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile")) //nolint:gosec // repo file
	require.NoError(t, err)
	for _, target := range []string{"orchestrator", "orchestrator-token", "orchestrator-config"} {
		assert.Regexp(t, `(?m)^`+target+`: .*## .+`, string(makefile), "%s has help text", target)
	}
	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*"))
	require.NoError(t, err)
	for _, w := range workflows {
		data, rerr := os.ReadFile(w) //nolint:gosec // repo files
		require.NoError(t, rerr)
		assert.NotContains(t, string(data), "orchestrator", w)
	}
}

// makeStubFixture is a make fixture whose orchestrator.sh and profile.sh only record their argv and
// exit, so every recipe is terminal and nothing real runs.
func makeStubFixture(t *testing.T) *fixture {
	t.Helper()
	f := makeFixture(t)
	for _, name := range []string{"orchestrator.sh", "profile.sh"} {
		writeFile(t, filepath.Join(f.root, "hack", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
	}
	return f
}

func (f *fixture) makeEnv(t *testing.T, env []string, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "make", args...) //nolint:gosec // fixed tool, test arguments
	cmd.Dir = f.root
	cmd.Env = f.env(env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("make %v: %v", args, err)
	}
	return res
}

// TestMakeVariablesAreData: a value from the environment or the command line reaches the script as
// one argument and is never read by a shell as code; a variable of the old name has no effect.
func TestMakeVariablesAreData(t *testing.T) {
	const evil = "18083; touch pwned"
	tests := []struct {
		name   string
		target string
		env    []string
		args   []string
		want   []string
	}{
		{name: "config default", target: "orchestrator-config", want: []string{"orchestrator.sh\tprint-config"}},
		{name: "config port from the environment", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=19000"},
			want: []string{"orchestrator.sh\tprint-config\t19000"}},
		{name: "config port from the command line", target: "orchestrator-config", args: []string{"ORCHESTRATOR_PORT=19000"},
			want: []string{"orchestrator.sh\tprint-config\t19000"}},
		{name: "a plain PORT in the environment has no effect", target: "orchestrator-config", env: []string{"PORT=3000"},
			want: []string{"orchestrator.sh\tprint-config"}},
		{name: "a plain PORT on the command line has no effect", target: "orchestrator-config", args: []string{"PORT=3000"},
			want: []string{"orchestrator.sh\tprint-config"}},
		{name: "shell code in the port, environment", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=" + evil},
			want: []string{"orchestrator.sh\tprint-config\t" + evil}},
		{name: "shell code in the port, command line", target: "orchestrator-config", args: []string{"ORCHESTRATOR_PORT=" + evil},
			want: []string{"orchestrator.sh\tprint-config\t" + evil}},
		{name: "command substitution in the port", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=$(touch pwned)"},
			want: []string{"orchestrator.sh\tprint-config\t$(touch pwned)"}},
		{name: "backticks in the port", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=`touch pwned`"},
			want: []string{"orchestrator.sh\tprint-config\t`touch pwned`"}},
		{name: "make functions in the port", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=$(shell touch pwned)"},
			want: []string{"orchestrator.sh\tprint-config\t$(shell touch pwned)"}},
		{name: "a port with spaces stays one argument", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=1 2"},
			want: []string{"orchestrator.sh\tprint-config\t1 2"}},
		{name: "orchestrator runs print-config then forward", target: "orchestrator", env: []string{"ORCHESTRATOR_PORT=" + evil},
			want: []string{"orchestrator.sh\tprint-config\t" + evil, "orchestrator.sh\tforward\t" + evil}},
		{name: "orchestrator default", target: "orchestrator",
			want: []string{"orchestrator.sh\tprint-config", "orchestrator.sh\tforward"}},
		{name: "token default", target: "orchestrator-token", want: []string{"orchestrator.sh\ttoken"}},
		{name: "token duration", target: "orchestrator-token", env: []string{"ORCHESTRATOR_TOKEN_TTL=90m"},
			want: []string{"orchestrator.sh\ttoken\t90m"}},
		{name: "the old TOKEN_TTL has no effect", target: "orchestrator-token", env: []string{"TOKEN_TTL=5h"},
			want: []string{"orchestrator.sh\ttoken"}},
		{name: "shell code in the duration", target: "orchestrator-token", args: []string{"ORCHESTRATOR_TOKEN_TTL=1h; touch pwned"},
			want: []string{"orchestrator.sh\ttoken\t1h; touch pwned"}},
		{name: "profile default", target: "profile", want: []string{"profile.sh\tmock"}},
		{name: "profile from the command line", target: "profile", args: []string{"INFERENCE_PROFILE=bedrock"},
			want: []string{"profile.sh\tbedrock"}},
		{name: "profile from the environment", target: "profile", env: []string{"INFERENCE_PROFILE=anthropic"},
			want: []string{"profile.sh\tanthropic"}},
		{name: "shell code in the profile", target: "profile", env: []string{"INFERENCE_PROFILE=mock; touch pwned"},
			want: []string{"profile.sh\tmock; touch pwned"}},
		{name: "shell code in the profile, command line", target: "profile", args: []string{"INFERENCE_PROFILE=mock && touch pwned"},
			want: []string{"profile.sh\tmock && touch pwned"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := makeStubFixture(t)
			res := f.makeEnv(t, tc.env, append([]string{tc.target}, tc.args...)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tc.want, f.calls(t))
			_, err := os.Stat(filepath.Join(f.root, "pwned"))
			assert.True(t, os.IsNotExist(err), "nothing in the value ran as a command")
		})
	}
}

// TestRealScriptsRefuseShellValues: a value with shell metacharacters reaches the real scripts as one
// argument, and they refuse it without running anything.
func TestRealScriptsRefuseShellValues(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "forward port", args: []string{"forward", "18083; touch pwned"}},
		{name: "forward port with a substitution", args: []string{"forward", "$(touch pwned)"}},
		{name: "print-config port", args: []string{"print-config", "18083 && touch pwned"}},
		{name: "token duration", args: []string{"token", "1h; touch pwned"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", tc.args, f.orchEnv()...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Empty(t, f.callsTo(t, "kubectl"))
			_, err := os.Stat(filepath.Join(f.root, "pwned"))
			assert.True(t, os.IsNotExist(err))
		})
	}
}

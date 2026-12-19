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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fixtureGatewayOrigin          = "https://localhost:28443"
	fixtureUnenrolledRemoteOrigin = "https://gateway.example.test:8443"
)

// fixtureGatewayToken is what the verified kubectl stub mints for `create token`.
const fixtureGatewayToken = "header.payload.signature-not-a-real-token"

// gatewayMintArgs is the kubectl argv of every gateway client's mint, without the duration's value.
const gatewayMintArgs = "kubectl\t-n\tkagent\tcreate\ttoken\tdrydock-orchestrator\t--audience\tkagent-invocation\t--duration\t"

// gatewayKubectlStub mints fixtureGatewayToken. ORCH_TOKEN replaces what it prints; ORCH_TOKEN_FAIL and
// ORCH_TOKEN_WARN make it fail or warn on stderr. It also serves the local gateway make up installs: the
// listener's TLS Secret (absent with ORCH_NO_GATEWAY), whose tls.crt is local-chain.pem in the recorder
// directory (serveLocalChain; nothing with ORCH_NO_CERT), and a port-forward that prints its loopback port
// (ORCH_FORWARD_PORT, else 40123), writes its pid to forward.pid and runs ORCH_FORWARD_SECONDS (else 60)
// until stopped; ORCH_FORWARD_FAIL makes it fail.
const gatewayKubectlStub = `case " $* " in
  *" create token "*)
    [ -z "${ORCH_TOKEN_FAIL:-}" ] || { echo 'error: serviceaccounts "drydock-orchestrator" not found' >&2; exit 1; }
    [ -z "${ORCH_TOKEN_WARN:-}" ] || echo 'Warning: a deprecation notice from kubectl' >&2
    printf '%s\n' "${ORCH_TOKEN-` + fixtureGatewayToken + `}" ;;
  *" get gateway orchestration -o jsonpath="*)
    [ -z "${ORCH_NO_GATEWAY:-}" ] || { echo 'Error from server (NotFound): gateways "orchestration" not found' >&2; exit 1; }
    printf '%s' drydock-orchestration-tls ;;
  *" get secret drydock-orchestration-tls -o go-template="*)
    [ -z "${ORCH_NO_CERT:-}" ] || exit 0
    cat "$REC/local-chain.pem" ;;
  *" port-forward "*)
    [ -z "${ORCH_FORWARD_FAIL:-}" ] || { echo 'error: unable to forward port' >&2; exit 1; }
    echo "$$" > "$REC/forward.pid"
    printf 'Forwarding from 127.0.0.1:%s -> 8443\n' "${ORCH_FORWARD_PORT:-40123}"
    exec sleep "${ORCH_FORWARD_SECONDS:-60}" ;;
  *) exit 64 ;;
esac`

// serveLocalChain makes the gateway kubectl stub serve chain as the TLS Secret's tls.crt.
func (f *fixture) serveLocalChain(t *testing.T, chain string) {
	t.Helper()
	writeFile(t, filepath.Join(f.rec, "local-chain.pem"), chain, 0o600)
}

// gatewayFixture is the shared fixture (lib.sh with its seams, a verified kind that prints the loopback
// kubeconfig) with gateway-client.sh, the scripts named, and verified kubectl and jq stubs: kubectl mints,
// jq is the real one.
func gatewayFixture(t *testing.T, scripts ...string) *fixture {
	t.Helper()
	f := newFixture(t, append([]string{"gateway-client.sh", "orchestrator-bridge.py"}, scripts...)...)
	f.trusted(t, "kubectl", gatewayKubectlStub)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	chain, _ := goodLocalChain(t)
	f.serveLocalChain(t, chain)
	return f
}

// orchFixture is the fixture of hack/orchestrator.sh.
func orchFixture(t *testing.T) *fixture {
	t.Helper()
	return gatewayFixture(t, "orchestrator.sh")
}

func gatewayEnv(extra ...string) []string {
	return append([]string{"DRYDOCK_GATEWAY_URL=" + fixtureGatewayOrigin}, extra...)
}

func (f *fixture) orchEnv(extra ...string) []string {
	return gatewayEnv(extra...)
}

type claudeMCPConfig struct {
	Type          string `json:"type"`
	URL           string `json:"url"`
	HeadersHelper string `json:"headersHelper"`
}

func parseClaudeMCPConfig(t *testing.T, out string) claudeMCPConfig {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		raw, ok := strings.CutPrefix(line, "claude mcp add-json --scope local drydock '")
		if ok {
			var cfg claudeMCPConfig
			require.True(t, strings.HasSuffix(raw, "'"))
			require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(raw, "'")), &cfg))
			return cfg
		}
	}
	t.Fatal("missing Claude Code MCP registration")
	return claudeMCPConfig{}
}

func fmtHelper(root string) string {
	return `"` + filepath.Join(root, "hack", "orchestrator.sh") + `" header`
}

func TestOrchestratorPrintConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "approved loopback origin", raw: fixtureGatewayOrigin, want: fixtureGatewayOrigin},
		{name: "canonical loopback host with leading-zero port and root", raw: "HTTPS://Localhost:008443/", want: "https://localhost:8443"},
		{name: "localhost fixture", raw: "https://localhost:36525", want: "https://localhost:36525"},
		{name: "IPv4 loopback", raw: "https://127.0.0.1:28443", want: "https://127.0.0.1:28443"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv("DRYDOCK_GATEWAY_URL="+tc.raw)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stderr)
			assert.Empty(t, f.calls(t), "print-config mints nothing")

			cfg := parseClaudeMCPConfig(t, res.stdout)
			assert.Equal(t, "http", cfg.Type)
			assert.Equal(t, tc.want+"/mcp", cfg.URL)
			assert.Equal(t, fmtHelper(f.root), cfg.HeadersHelper)
			script := filepath.Join(f.root, "hack", "orchestrator.sh")
			assert.Contains(t, res.stdout, "# Claude Code: require per-call approval in .claude/settings.json:\n# {\"permissions\":{\"ask\":[\"mcp__drydock__invoke_agent\"]}}\n")
			assert.Contains(t, res.stdout, "[mcp_servers.drydock]\nurl = \""+cfg.URL+"\"\nhttp_headers_helper = \""+script+" header\"\n[mcp_servers.drydock.tools.invoke_agent]\napproval_mode = \"prompt\"\n")
			assert.NotContains(t, res.stdout, "bearer-token-env-var", "no token is read from an environment")
			assert.NotContains(t, res.stdout, "DRYDOCK_GATEWAY_TOKEN")
		})
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "unenrolled remote origin", raw: fixtureUnenrolledRemoteOrigin},
		{name: "canonical remote host with default port and root", raw: "HTTPS://Gateway.Example.Test:00443/"},
		{name: "unenrolled bracketed IPv6", raw: "https://[2001:db8::1]:8443"},
		{name: "unenrolled mapped IPv4", raw: "https://[::ffff:192.0.2.7]"},
	} {
		t.Run(tc.name+" fails closed", func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv("DRYDOCK_GATEWAY_URL="+tc.raw)...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.NotEmpty(t, res.stderr)
			assert.Empty(t, f.calls(t), "refused before any tool runs")
		})
	}
}

func TestOrchestratorRejectsInvalidGatewayOrigin(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, origin string }{
		{"plaintext", "http://gateway.example.test"},
		{"userinfo", "https://fixture@gateway.example.test"},
		{"password", "https://fixture:fixture@gateway.example.test"},
		{"MCP path", "https://gateway.example.test/mcp"},
		{"escaped root", "https://gateway.example.test/%2f"},
		{"query", "https://gateway.example.test/?"},
		{"fragment", "https://gateway.example.test/#"},
		{"shell syntax", "https://gateway.example.test:8443; touch pwned"},
		{"control characters", "https://gateway.example.test\r\n"},
		{"malformed host", "https://-gateway..example.test"},
		{"empty port", "https://gateway.example.test:"},
		{"zero port", "https://gateway.example.test:0"},
		{"port outside range", "https://gateway.example.test:65536"},
		{"invalid IPv6", "https://[2001:db8:0:0::0:0:0:1]"},
		{"zone ID", "https://[fe80::1%25eth0]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv("DRYDOCK_GATEWAY_URL="+tc.origin)...)
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "DRYDOCK_GATEWAY_URL")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestOrchestratorHeader(t *testing.T) {
	t.Parallel()
	const claudeEnv = "CLAUDE_CODE_MCP_SERVER_URL="
	tests := []struct {
		name     string
		args     []string
		env      []string
		want     string // the refusal; empty means a minted header
		wantCode int
	}{
		{name: "mints a token per call"},
		{name: "without DRYDOCK_GATEWAY_URL, as Codex runs it", env: []string{"DRYDOCK_GATEWAY_URL="}},
		{name: "Claude Code connecting to the gateway", env: []string{claudeEnv + fixtureGatewayOrigin + "/mcp"}},
		{name: "Claude Code loopback without DRYDOCK_GATEWAY_URL", env: []string{"DRYDOCK_GATEWAY_URL=", claudeEnv + "https://localhost:36525/mcp"}},
		{name: "a kubectl warning is not passed on", env: []string{"ORCH_TOKEN_WARN=1"}},
		{name: "Claude Code connecting elsewhere", env: []string{claudeEnv + "https://localhost:36525/mcp"}, want: "differs from DRYDOCK_GATEWAY_URL"},
		{name: "unenrolled non-loopback DRYDOCK_GATEWAY_URL fails closed", env: []string{"DRYDOCK_GATEWAY_URL=" + fixtureUnenrolledRemoteOrigin}, want: "loopback origins", wantCode: 2},
		{name: "Claude Code non-loopback without DRYDOCK_GATEWAY_URL fails closed", env: []string{"DRYDOCK_GATEWAY_URL=", claudeEnv + "https://other.example.test/mcp"}, want: "loopback origins", wantCode: 2},
		{name: "the old plain-HTTP bridge", env: []string{claudeEnv + "http://127.0.0.1:18083/mcp"}, want: "not an HTTPS gateway's /mcp"},
		{name: "a path that is not /mcp", env: []string{claudeEnv + fixtureGatewayOrigin + "/agents/kagent/sample"}, want: "not an HTTPS gateway's /mcp"},
		{name: "the origin argument of an older registration", args: []string{fixtureGatewayOrigin}, want: "usage", wantCode: 2},
		{name: "kubectl cannot mint", env: []string{"ORCH_TOKEN_FAIL=1"}, want: "could not mint a token for kagent/drydock-orchestrator"},
		{name: "kubectl prints an empty token", env: []string{"ORCH_TOKEN="}, want: "could not mint a token"},
		{name: "kubectl prints something that is not a token", env: []string{"ORCH_TOKEN=a b\"}"}, want: "not a token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", append([]string{"header"}, tc.args...), gatewayEnv(tc.env...)...)
			assert.NotContains(t, res.stderr, fixtureGatewayToken)
			if tc.want == "" {
				require.Equal(t, 0, res.code, res.stderr)
				assert.Empty(t, res.stderr)
				assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, res.stdout)
				assert.Equal(t, []string{gatewayMintArgs + "10m"}, f.callsTo(t, "kubectl"))
				return
			}
			wantCode := tc.wantCode
			if wantCode == 0 {
				wantCode = 1
			}
			assert.Equal(t, wantCode, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			if !strings.Contains(tc.want, "mint") && !strings.Contains(tc.want, "token") {
				assert.Empty(t, f.callsTo(t, "kubectl"), "refused before a token is minted")
			}
		})
	}
}

func TestOrchestratorPrintConfigPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		path  string
		ok    bool
		codex bool
	}{
		{name: "plain directory", path: "plain-checkout", ok: true, codex: true},
		{name: "shell metacharacters in directory", path: "work with spaces; & | * ( ) [ ]", ok: true},
		{name: "quote in checkout", path: "quote'"},
		{name: "variable in checkout", path: "work $PATH"},
		{name: "line break in checkout", path: "work\nbreak"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			moved := filepath.Join(f.root, tc.path)
			require.NoError(t, os.MkdirAll(moved, 0o700))
			for _, dir := range []string{"hack", "install", ".bin"} {
				require.NoError(t, os.Rename(filepath.Join(f.root, dir), filepath.Join(moved, dir)))
			}
			f.root = moved
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv()...)
			if !tc.ok {
				assert.Equal(t, 1, res.code)
				assert.Empty(t, res.stdout)
				assert.Contains(t, res.stderr, "checkout path")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			cfg := parseClaudeMCPConfig(t, res.stdout)
			assert.Equal(t, fmtHelper(f.root), cfg.HeadersHelper)
			assert.Contains(t, res.stdout, "# Claude Code: require per-call approval in .claude/settings.json:\n# {\"permissions\":{\"ask\":[\"mcp__drydock__invoke_agent\"]}}\n")
			if tc.codex {
				assert.Contains(t, res.stdout, "http_headers_helper = \""+filepath.Join(f.root, "hack", "orchestrator.sh")+" header\"\n[mcp_servers.drydock.tools.invoke_agent]\napproval_mode = \"prompt\"\n")
			} else {
				assert.Contains(t, res.stdout, "# Codex: the checkout path has a character Codex may split a command on")
				assert.NotContains(t, res.stdout, "http_headers_helper")
				assert.NotContains(t, res.stdout, "[mcp_servers.drydock.tools.invoke_agent]")
				assert.NotContains(t, res.stdout, "approval_mode")
			}
			// The shell that runs the helper reads the path as one word and the helper mints.
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", cfg.HeadersHelper) //nolint:gosec // generated helper under a synthetic checkout
			cmd.Env = f.env(gatewayEnv()...)
			f.writeTestEnv(t, cmd.Env)
			out, err := cmd.Output()
			require.NoError(t, err)
			assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, string(out))
		})
	}
}

func TestOrchestratorIgnoresInheritedTracing(t *testing.T) {
	t.Parallel()
	f := orchFixture(t)
	startup := filepath.Join(f.root, "startup.sh")
	writeFile(t, startup, "set -x\n", 0o600)
	res := f.run(t, "orchestrator.sh", []string{"header"}, gatewayEnv("SHELLOPTS=xtrace", "BASH_ENV="+startup)...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Empty(t, res.stderr)
	assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, res.stdout)
}

// TestOrchestratorHeaderTokenReachesOnlyStdout: the minted token is on the helper's stdout and nowhere else:
// in no argument list, no child's environment and no file the run leaves.
func TestOrchestratorHeaderTokenReachesOnlyStdout(t *testing.T) {
	t.Parallel()
	f := orchFixture(t)
	f.spy(t, systemTools...)
	tmp := shortTmp(t)
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	res := f.run(t, "orchestrator.sh", []string{"header"}, gatewayEnv("TMPDIR="+tmp)...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stdout, fixtureGatewayToken)
	assertTokenOnlyInStdout(t, f, fixtureGatewayToken)
	assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
}

// assertTokenOnlyInStdout checks every argument list and every child environment the run recorded, and
// every file left in the fixture root, for token. The verified kubectl stub and the fixture's own .test-env
// hold it as the stub's output and are skipped.
func assertTokenOnlyInStdout(t *testing.T, f *fixture, token string) {
	t.Helper()
	assert.NotContains(t, strings.Join(f.calls(t), "\n"), token, "no argument list carries the token")
	envs, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
	require.NoError(t, err)
	assert.NotEmpty(t, envs)
	for _, file := range envs {
		data, readErr := os.ReadFile(file) //nolint:gosec // the test's own recorder directory
		require.NoError(t, readErr)
		assert.NotContains(t, string(data), token, "%s received the token in its environment", filepath.Base(file))
	}
	require.NoError(t, filepath.WalkDir(f.root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || path == filepath.Join(f.root, ".bin", "kubectl") || d.Name() == ".test-env" {
			return walkErr
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // fixture files
		if readErr != nil {
			return nil //nolint:nilerr // sockets and the like are not files the script wrote
		}
		assert.NotContains(t, string(data), token, path)
		return nil
	}))
}

// localGatewayCAFile is where `make orchestrator` writes the local gateway's CA for the harnesses.
func localGatewayCAFile(root string) string {
	return filepath.Join(root, ".kube", "orchestration-ca.pem")
}

// TestOrchestratorPrintConfigLocal: with no DRYDOCK_GATEWAY_URL, print-config registers the loopback origin
// make orchestrator forwards, and tells each harness where the CA is; it reaches no cluster.
func TestOrchestratorPrintConfigLocal(t *testing.T) {
	t.Parallel()
	for name, env := range map[string][]string{"unset": nil, "empty": {"DRYDOCK_GATEWAY_URL="}} {
		t.Run(name, func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.calls(t), "print-config reaches no cluster")
			cfg := parseClaudeMCPConfig(t, res.stdout)
			assert.Equal(t, "https://localhost:18443/mcp", cfg.URL)
			assert.Equal(t, fmtHelper(f.root), cfg.HeadersHelper)
			ca := localGatewayCAFile(f.root)
			assert.Contains(t, res.stdout, "NODE_EXTRA_CA_CERTS='"+ca+"' claude")
			assert.Contains(t, res.stdout, "CODEX_CA_CERTIFICATE='"+ca+"' codex")
			assert.Contains(t, res.stdout, "keep make orchestrator running")
			assert.Contains(t, res.stdout, "# Claude Code: require per-call approval in .claude/settings.json:\n# {\"permissions\":{\"ask\":[\"mcp__drydock__invoke_agent\"]}}\n")
			assert.Contains(t, res.stdout, "[mcp_servers.drydock]\nurl = \"https://localhost:18443/mcp\"\n")
			assert.Contains(t, res.stdout, "[mcp_servers.drydock.tools.invoke_agent]\napproval_mode = \"prompt\"\n")
		})
	}
	t.Run("a deployed gateway gets no local CA hint", func(t *testing.T) {
		f := orchFixture(t)
		res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv()...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, res.stdout, "NODE_EXTRA_CA_CERTS")
		assert.NotContains(t, res.stdout, "CODEX_CA_CERTIFICATE")
		assert.NotContains(t, res.stdout, "18443")
	})
}

// TestOrchestratorForward: make orchestrator writes the CA, the last certificate of the gateway's TLS
// Secret, to .kube, prints the registration and forwards 127.0.0.1:18443 to the gateway's Service until it
// is stopped; it mints nothing.
func TestOrchestratorForward(t *testing.T) {
	t.Parallel()
	t.Run("writes the CA and forwards the fixed port", func(t *testing.T) {
		t.Parallel()
		f := orchFixture(t)
		res := f.run(t, "orchestrator.sh", []string{"forward"}, "ORCH_FORWARD_SECONDS=0")
		assert.Equal(t, 1, res.code, "the stub's forward ends at once, which is an error")
		assert.Contains(t, res.stderr, "the port-forward to the local orchestration gateway stopped")
		assert.Equal(t, "https://localhost:18443/mcp", parseClaudeMCPConfig(t, res.stdout).URL)
		ca, err := os.ReadFile(localGatewayCAFile(f.root))
		require.NoError(t, err)
		_, wantCA := goodLocalChain(t)
		assert.Equal(t, wantCA, string(ca), "only the CA, not the server certificate")
		requireOnlyTheConstrainedCA(t, ca)
		info, err := os.Stat(localGatewayCAFile(f.root))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		calls := f.callsTo(t, "kubectl")
		require.Len(t, calls, 3)
		assert.Contains(t, calls[0], "get\tgateway\torchestration")
		assert.Contains(t, calls[1], "get\tsecret\tdrydock-orchestration-tls")
		assert.Equal(t, "kubectl\t-n\tkagent\tport-forward\t--address\t127.0.0.1\tsvc/orchestration\t18443:443", calls[2])
		leftover, err := filepath.Glob(filepath.Join(f.root, ".kube", ".orchestration-ca.*"))
		require.NoError(t, err)
		assert.Empty(t, leftover)
	})
	t.Run("a link at the CA path is replaced, not followed", func(t *testing.T) {
		t.Parallel()
		f := orchFixture(t)
		target := filepath.Join(f.rec, "elsewhere.pem")
		writeFile(t, target, "unchanged\n", 0o600)
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, ".kube"), 0o700))
		require.NoError(t, os.Symlink(target, localGatewayCAFile(f.root)))
		res := f.run(t, "orchestrator.sh", []string{"forward"}, "ORCH_FORWARD_SECONDS=0")
		assert.Contains(t, res.stderr, "stopped")
		got, err := os.ReadFile(target) //nolint:gosec // the test's own recorder directory
		require.NoError(t, err)
		assert.Equal(t, "unchanged\n", string(got))
		info, err := os.Lstat(localGatewayCAFile(f.root))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
	})
	t.Run("a link to a directory at the CA path is replaced, the directory untouched", func(t *testing.T) {
		t.Parallel()
		f := orchFixture(t)
		target := filepath.Join(f.rec, "elsewhere")
		require.NoError(t, os.MkdirAll(target, 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(f.root, ".kube"), 0o700))
		require.NoError(t, os.Symlink(target, localGatewayCAFile(f.root)))
		res := f.run(t, "orchestrator.sh", []string{"forward"}, "ORCH_FORWARD_SECONDS=0")
		assert.Contains(t, res.stderr, "stopped")
		entries, err := os.ReadDir(target)
		require.NoError(t, err)
		assert.Empty(t, entries, "nothing was moved into the directory")
		info, err := os.Lstat(localGatewayCAFile(f.root))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
		_, wantCA := goodLocalChain(t)
		ca, err := os.ReadFile(localGatewayCAFile(f.root))
		require.NoError(t, err)
		assert.Equal(t, wantCA, string(ca))
	})
	t.Run("a directory at the CA path is refused", func(t *testing.T) {
		t.Parallel()
		f := orchFixture(t)
		dir := localGatewayCAFile(f.root)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		res := f.run(t, "orchestrator.sh", []string{"forward"}, "ORCH_FORWARD_SECONDS=0")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "is not a regular file")
		assert.Empty(t, res.stdout)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "nothing was moved into the directory")
		assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "port-forward")
	})
	t.Run("stopping it stops the port-forward", func(t *testing.T) {
		t.Parallel()
		f := orchFixture(t)
		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "orchestrator.sh"), "forward") //nolint:gosec // fixture script
		cmd.Env = f.env("ORCH_FORWARD_SECONDS=60")
		f.writeTestEnv(t, cmd.Env)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Start())
		pidFile := filepath.Join(f.rec, "forward.pid")
		require.Eventually(t, func() bool { _, err := os.Stat(pidFile); return err == nil }, 30*time.Second, 50*time.Millisecond)
		data, err := os.ReadFile(pidFile) //nolint:gosec // the test's own recorder directory
		require.NoError(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		require.NoError(t, err)
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		err = cmd.Wait()
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee, stderr.String())
		assert.Equal(t, 143, ee.ExitCode())
		assert.Eventually(t, func() bool { return processGone(pid) }, 10*time.Second, 50*time.Millisecond, "the port-forward was stopped")
	})
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"a deployed gateway is not forwarded", gatewayEnv(), "make orchestrator forwards only the local one"},
		{"no local gateway", []string{"ORCH_NO_GATEWAY=1"}, "no orchestration gateway on the local kind cluster"},
		{"a Secret without a certificate", []string{"ORCH_NO_CERT=1"}, "it holds 0 certificates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", []string{"forward"}, tc.env...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, res.stdout)
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "port-forward")
			assert.NoFileExists(t, localGatewayCAFile(f.root))
		})
	}
	// A CA the harnesses would trust for every connection is refused unless it is the constrained one
	// local-gateway.sh issues; a CA file an earlier run wrote is removed, so no harness keeps trusting it.
	for _, bad := range badLocalChains {
		t.Run("refuses "+bad.name, func(t *testing.T) {
			t.Parallel()
			f := orchFixture(t)
			chain, _, _, _ := bad.chain.issue(t)
			f.serveLocalChain(t, chain)
			writeFile(t, localGatewayCAFile(f.root), "an earlier CA\n", 0o644)
			res := f.run(t, "orchestrator.sh", []string{"forward"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "refusing the CA in the gateway's TLS Secret kagent/drydock-orchestration-tls")
			assert.Contains(t, res.stderr, bad.want)
			assert.Contains(t, res.stderr, "run make orchestration to reissue it")
			assert.Empty(t, res.stdout, "no registration is printed")
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "port-forward")
			assert.NoFileExists(t, localGatewayCAFile(f.root), "no CA file is left for a harness to trust")
		})
	}
}

func TestOrchestratorRemovedCommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"token", "10m"}, want: "orchestrator.sh token was removed"},
		{args: []string{"token"}, want: "orchestrator.sh token was removed"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", tc.args, gatewayEnv()...)
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.calls(t), "nothing is minted")
		})
	}
}

func TestOrchestratorUsage(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"serve"}, {"print-config", "18083"}, {"forward", "18083"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := orchFixture(t)
			res := f.run(t, "orchestrator.sh", args, gatewayEnv()...)
			assert.Equal(t, 2, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "usage")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestOrchestratorMissingKubectl(t *testing.T) {
	t.Parallel()
	f := orchFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
	res := f.run(t, "orchestrator.sh", []string{"header"}, gatewayEnv()...)
	assert.Equal(t, 1, res.code)
	assert.Empty(t, res.stdout)
	assert.Contains(t, res.stderr, "kubectl is missing from .bin")
	assert.Contains(t, res.stderr, "make tools")
}

// TestOrchestratorTargets runs the three make targets with the real script and keeps CI from running
// any of them.
func TestOrchestratorTargets(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	makefile, err := os.ReadFile(filepath.Join(root, "Makefile")) //nolint:gosec // repo file
	require.NoError(t, err)
	for _, target := range []string{"orchestrator", "orchestrator-token", "orchestrator-config"} {
		assert.Regexp(t, `(?m)^`+target+`: .*## .+`, string(makefile), "%s has help text", target)
	}
	for _, name := range []string{"orchestrator", "orchestrator-config", "orchestrator-token"} {
		t.Run(name, func(t *testing.T) {
			f := makeFixture(t)
			for _, script := range []string{"orchestrator.sh", "gateway-client.sh", "orchestrator-bridge.py"} {
				copyFile(t, filepath.Join(root, "hack", script), filepath.Join(f.root, "hack", script), 0o700)
			}
			f.trusted(t, "kubectl", gatewayKubectlStub)
			chain, _ := goodLocalChain(t)
			f.serveLocalChain(t, chain)
			env := gatewayEnv()
			if name == "orchestrator" {
				// The local gateway, whose port-forward the stub ends at once.
				env = []string{"ORCH_FORWARD_SECONDS=0"}
			}
			res := f.makeEnv(t, env, name)
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
			kubectl := strings.Join(f.callsTo(t, "kubectl"), "\n")
			assert.NotContains(t, kubectl, "create\ttoken", "no target mints a token")
			switch name {
			case "orchestrator-token":
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, "orchestrator.sh token was removed")
				assert.Empty(t, kubectl)
			case "orchestrator":
				assert.Contains(t, res.stderr, "the port-forward to the local orchestration gateway stopped")
				assert.Equal(t, "https://localhost:18443/mcp", parseClaudeMCPConfig(t, res.stdout).URL)
				assert.Contains(t, kubectl, "port-forward\t--address\t127.0.0.1\tsvc/orchestration\t18443:443")
			default:
				require.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, fixtureGatewayOrigin+"/mcp", parseClaudeMCPConfig(t, res.stdout).URL)
				assert.Empty(t, kubectl)
			}
		})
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
	f.writeTestEnv(t, cmd.Env)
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
// one argument and is never read by a shell as code.
func TestMakeVariablesAreData(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		target string
		env    []string
		args   []string
		want   []string
	}{
		{name: "config", target: "orchestrator-config", want: []string{"orchestrator.sh\tprint-config"}},
		{name: "orchestrator forwards the local gateway", target: "orchestrator", want: []string{"orchestrator.sh\tforward"}},
		{name: "a port from the old bridge has no effect", target: "orchestrator-config", env: []string{"ORCHESTRATOR_PORT=19000; touch pwned"},
			want: []string{"orchestrator.sh\tprint-config"}},
		{name: "token", target: "orchestrator-token", want: []string{"orchestrator.sh\ttoken"}},
		{name: "a duration from the old token has no effect", target: "orchestrator-token", env: []string{"ORCHESTRATOR_TOKEN_TTL=1h; touch pwned"},
			want: []string{"orchestrator.sh\ttoken"}},
		{name: "profile default", target: "profile", want: []string{"profile.sh\tmock"}},
		{name: "profile from the command line", target: "profile", args: []string{"INFERENCE_PROFILE=bedrock"},
			want: []string{"profile.sh\tbedrock"}},
		{name: "profile from the environment", target: "profile", env: []string{"INFERENCE_PROFILE=anthropic"},
			want: []string{"profile.sh\tanthropic"}},
		{name: "openrouter profile from the command line", target: "profile", args: []string{"INFERENCE_PROFILE=openrouter"},
			want: []string{"profile.sh\topenrouter"}},
		{name: "a selection of two backends from the command line", target: "profile", args: []string{"INFERENCE_PROFILE=anthropic,openrouter"},
			want: []string{"profile.sh\tanthropic,openrouter"}},
		{name: "a selection of two backends from the environment", target: "profile", env: []string{"INFERENCE_PROFILE=anthropic,openrouter"},
			want: []string{"profile.sh\tanthropic,openrouter"}},
		{name: "a selection of two backends, bedrock first", target: "profile", args: []string{"INFERENCE_PROFILE=bedrock,openrouter"},
			want: []string{"profile.sh\tbedrock,openrouter"}},
		{name: "shell code in a selection of two backends", target: "profile", env: []string{"INFERENCE_PROFILE=anthropic,openrouter; touch pwned"},
			want: []string{"profile.sh\tanthropic,openrouter; touch pwned"}},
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

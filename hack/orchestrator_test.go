package hack_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureGatewayOrigin = "https://gateway.example.test:8443"
const fixtureGatewayToken = "test-fixture-bearer"

func gatewayFixture(t *testing.T, scripts ...string) *fixture {
	t.Helper()
	f := &fixture{root: t.TempDir(), stubs: t.TempDir(), rec: t.TempDir(), sys: t.TempDir()}
	for _, name := range []string{"bash", "basename", "date", "dirname", "sleep", "touch", "tr"} {
		path, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(path, filepath.Join(f.sys, name)))
	}
	copyGatewayFixtureScripts(t, f.root, scripts...)
	writeFile(t, filepath.Join(f.rec, "rec.sh"), recorderLib, 0o600)
	return f
}

func copyGatewayFixtureScripts(t *testing.T, root string, scripts ...string) {
	t.Helper()
	for _, name := range append([]string{"lib.sh", "gateway-client.sh"}, scripts...) {
		copyFile(t, filepath.Join(repoRoot(t), "hack", name), filepath.Join(root, "hack", name), 0o700)
	}
	writeFile(t, filepath.Join(root, "install", "versions.env"), "# Synthetic fixture. These scripts need no version pins.\n", 0o600)
}

func gatewayEnv(extra ...string) []string {
	return append([]string{
		"DRYDOCK_GATEWAY_URL=" + fixtureGatewayOrigin,
		"DRYDOCK_GATEWAY_TOKEN=" + fixtureGatewayToken,
	}, extra...)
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

func TestOrchestratorPrintConfig(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "approved origin", raw: fixtureGatewayOrigin, want: fixtureGatewayOrigin},
		{name: "canonical host with default port and root", raw: "HTTPS://Gateway.Example.Test:00443/", want: "https://gateway.example.test"},
		{name: "localhost fixture", raw: "https://localhost:36525", want: "https://localhost:36525"},
		{name: "bracketed IPv6", raw: "https://[2001:db8::1]:8443", want: "https://[2001:db8::1]:8443"},
		{name: "mapped IPv4", raw: "https://[::ffff:192.0.2.7]", want: "https://[::ffff:192.0.2.7]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := gatewayFixture(t, "orchestrator.sh")
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv("DRYDOCK_GATEWAY_URL="+tc.raw)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stderr)
			assert.NotContains(t, res.stdout, fixtureGatewayToken)
			assert.Empty(t, f.calls(t))

			cfg := parseClaudeMCPConfig(t, res.stdout)
			assert.Equal(t, "http", cfg.Type)
			assert.Equal(t, tc.want+"/mcp", cfg.URL)
			assert.Equal(t, fmtHelper(f.root, tc.want), cfg.HeadersHelper)
			assert.Contains(t, res.stdout,
				"codex mcp add drydock --url '"+cfg.URL+"' --bearer-token-env-var DRYDOCK_GATEWAY_TOKEN\n")
		})
	}
}

func fmtHelper(root, origin string) string {
	return `"` + filepath.Join(root, "hack", "orchestrator.sh") + `" header "` + origin + `"`
}

func TestOrchestratorRejectsInvalidGatewayOrigin(t *testing.T) {
	tests := []struct{ name, origin string }{
		{"missing", ""},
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
			f := gatewayFixture(t, "orchestrator.sh")
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv("DRYDOCK_GATEWAY_URL="+tc.origin)...)
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "DRYDOCK_GATEWAY_URL")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestOrchestratorHeader(t *testing.T) {
	tests := []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{name: "configured endpoint", args: []string{fixtureGatewayOrigin}},
		{name: "Claude Code runtime endpoint", args: []string{fixtureGatewayOrigin}, env: []string{"CLAUDE_CODE_MCP_SERVER_URL=" + fixtureGatewayOrigin + "/mcp"}},
		{name: "stale registration", args: []string{"https://stale.example.test"}, want: "differs from DRYDOCK_GATEWAY_URL"},
		{name: "Claude Code server changed", args: []string{fixtureGatewayOrigin}, env: []string{"CLAUDE_CODE_MCP_SERVER_URL=https://stale.example.test/mcp"}, want: "differs from DRYDOCK_GATEWAY_URL"},
		{name: "old direct registration", want: "replace the old Claude Code registration"},
		{name: "empty credential", args: []string{fixtureGatewayOrigin}, env: []string{"DRYDOCK_GATEWAY_TOKEN="}, want: "required"},
		{name: "invalid credential", args: []string{fixtureGatewayOrigin}, env: []string{"DRYDOCK_GATEWAY_TOKEN=" + fixtureGatewayToken + "\r\nextra-header"}, want: "invalid bearer"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := gatewayFixture(t, "orchestrator.sh")
			res := f.run(t, "orchestrator.sh", append([]string{"header"}, tc.args...), gatewayEnv(tc.env...)...)
			assert.Empty(t, f.calls(t))
			assert.NotContains(t, res.stderr, fixtureGatewayToken)
			if tc.want == "" {
				require.Equal(t, 0, res.code, res.stderr)
				assert.Empty(t, res.stderr)
				assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, res.stdout)
				return
			}
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
		})
	}
}

func TestOrchestratorPrintConfigPaths(t *testing.T) {
	tests := []struct {
		name string
		path string
		ok   bool
	}{
		{name: "shell metacharacters in directory", path: "work with spaces; & | * ( ) [ ]", ok: true},
		{name: "quote in checkout", path: "quote'"},
		{name: "variable in checkout", path: "work $PATH"},
		{name: "line break in checkout", path: "work\nbreak"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := gatewayFixture(t)
			f.root = filepath.Join(f.root, tc.path)
			copyGatewayFixtureScripts(t, f.root, "orchestrator.sh")
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, gatewayEnv()...)
			if !tc.ok {
				assert.Equal(t, 1, res.code)
				assert.Empty(t, res.stdout)
				assert.Contains(t, res.stderr, "checkout path")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			cfg := parseClaudeMCPConfig(t, res.stdout)
			assert.Equal(t, fmtHelper(f.root, fixtureGatewayOrigin), cfg.HeadersHelper)
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", cfg.HeadersHelper) //nolint:gosec // generated helper under a synthetic checkout
			cmd.Env = f.env(gatewayEnv()...)
			out, err := cmd.Output()
			require.NoError(t, err)
			assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, string(out))
		})
	}
}

func TestOrchestratorIgnoresInheritedTracing(t *testing.T) {
	f := gatewayFixture(t, "orchestrator.sh")
	startup := filepath.Join(f.root, "startup.sh")
	writeFile(t, startup, "set -x\n", 0o600)
	res := f.run(t, "orchestrator.sh", []string{"header", fixtureGatewayOrigin},
		gatewayEnv("SHELLOPTS=xtrace", "BASH_ENV="+startup)...)
	require.Equal(t, 0, res.code)
	assert.Empty(t, res.stderr)
	assert.JSONEq(t, `{"Authorization":"Bearer `+fixtureGatewayToken+`"}`, res.stdout)
}

func TestOrchestratorObsoleteCommands(t *testing.T) {
	for _, args := range [][]string{{"forward", "18083"}, {"token", "10m"}} {
		t.Run(args[0], func(t *testing.T) {
			f := gatewayFixture(t, "orchestrator.sh")
			res := f.run(t, "orchestrator.sh", args, gatewayEnv()...)
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "operator-issued DRYDOCK_GATEWAY_TOKEN")
			assert.Empty(t, f.calls(t))
		})
	}
}

func TestOrchestratorTargets(t *testing.T) {
	for _, name := range []string{"orchestrator", "orchestrator-config", "orchestrator-token"} {
		t.Run(name, func(t *testing.T) {
			f := gatewayFixture(t, "orchestrator.sh")
			copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
			res := f.makeEnv(t, gatewayEnv("ORCHESTRATOR_PORT=18083"), name)
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
			assert.Empty(t, f.calls(t))
			if name == "orchestrator-token" {
				assert.NotEqual(t, 0, res.code)
				assert.Empty(t, res.stdout)
				assert.Contains(t, res.stderr, "operator-issued DRYDOCK_GATEWAY_TOKEN")
				return
			}
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, fixtureGatewayOrigin+"/mcp", parseClaudeMCPConfig(t, res.stdout).URL)
		})
	}
}

const orchToken = "header.payload.signature-not-a-real-token"

// orchFixture stubs kubectl. ORCH_TOKEN is what `create token` prints; ORCH_TOKEN_FAIL makes it fail.
func orchFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "orchestrator.sh")
	f.trusted(t, "kubectl", `case " $* " in
  *" create token "*)
    [ -z "${ORCH_TOKEN_FAIL:-}" ] || { echo 'error: serviceaccounts "drydock-orchestrator" not found' >&2; exit 1; }
    printf '%s\n' "$ORCH_TOKEN" ;;
esac`)
	return f
}

func (f *fixture) orchEnv(extra ...string) []string {
	return append([]string{"ORCH_TOKEN=" + orchToken}, extra...)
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

// TestMakeVariablesAreData keeps the profile recipe's data handling covered.
func TestMakeVariablesAreData(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{name: "profile default", want: "profile.sh\tmock"},
		{name: "profile from the command line", args: []string{"INFERENCE_PROFILE=bedrock"}, want: "profile.sh\tbedrock"},
		{name: "profile from the environment", env: []string{"INFERENCE_PROFILE=anthropic"}, want: "profile.sh\tanthropic"},
		{name: "shell syntax in the profile", env: []string{"INFERENCE_PROFILE=mock; touch pwned"}, want: "profile.sh\tmock; touch pwned"},
		{name: "shell syntax in the profile, command line", args: []string{"INFERENCE_PROFILE=mock && touch pwned"}, want: "profile.sh\tmock && touch pwned"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := gatewayFixture(t)
			copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
			writeFile(t, filepath.Join(f.root, "hack", "profile.sh"), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
			res := f.makeEnv(t, tc.env, append([]string{"profile"}, tc.args...)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, []string{tc.want}, f.calls(t))
			_, err := os.Stat(filepath.Join(f.root, "pwned"))
			assert.True(t, os.IsNotExist(err), "nothing in the value ran as a command")
		})
	}
}

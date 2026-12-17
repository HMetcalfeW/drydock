package hack_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stdioCurlStub is the gateway as curl sees it: it takes the bearer from the config on stdin (anything else
// is exit 98 and a marker), copies the request body and the CA it was given to the recorder directory and
// answers by method. CURL_CODE, CURL_BODY and CURL_RC replace the answer (a status, a body, a transport
// failure), CURL_ONLY limits the replacement to requests that contain that text, and CURL_SLEEP holds the
// request open after it wrote curl.started. A request with no id is a notification: 202 and no body.
const stdioCurlStub = `IFS= read -r auth
if [ "$auth" != 'header = "Authorization: Bearer ` + fixtureGatewayToken + `"' ]; then : > "$REC/curl.bad-auth"; exit 98; fi
data=""; out=""; prev=""
for arg; do
  case "$prev" in
    --data-binary) data="${arg#@}" ;;
    --output) out="$arg" ;;
    --cacert) cp "$arg" "$REC/curl.ca" ;;
  esac
  prev="$arg"
done
n=$(cat "$REC/n" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$REC/n"
req=$(cat "$data")
printf '%s' "$req" > "$REC/req-$n.json"
: > "$REC/curl.started"
if [ -n "${CURL_ONLY:-}" ]; then
  case "$req" in *"$CURL_ONLY"*) ;; *) unset CURL_CODE CURL_BODY CURL_RC ;; esac
fi
[ -z "${CURL_SLEEP:-}" ] || exec sleep "$CURL_SLEEP"
[ -z "${CURL_RC:-}" ] || exit "$CURL_RC"
id=$(printf '%s' "$req" | sed -nE 's/.*"id":("[^"]*"|[0-9]+).*/\1/p')
case "$req" in
  *'"method":"initialize"'*) body='{"jsonrpc":"2.0","id":'"$id"',"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"stub","version":"0"}}}' ;;
  *'"method":"tools/list"'*) body='{"jsonrpc":"2.0","id":'"$id"',"result":{"tools":[{"name":"list_agents"}]}}' ;;
  *'"method":"tools/call"'*) body='{"jsonrpc":"2.0","id":'"$id"',"result":{"content":[{"type":"text","text":"called"}]}}' ;;
  *) body='{"jsonrpc":"2.0","id":'"$id"',"result":{}}' ;;
esac
code=200
if [ -z "$id" ]; then code=202; body=""; fi
[ -z "${CURL_CODE:-}" ] || code="$CURL_CODE"
[ -z "${CURL_BODY+x}" ] || body="$CURL_BODY"
printf '%s' "$body" > "$out"
printf '%s' "$code"`

const (
	initializeLine  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	initializedLine = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	toolsListLine   = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	toolsCallLine   = `{"jsonrpc":"2.0","id":"call-3","method":"tools/call","params":{"name":"list_agents","arguments":{}}}`
	localForwardURL = "https://localhost:40123/mcp" // the kubectl stub's port-forward
)

// stdioFixture is the orchestrator fixture with the stub gateway as curl.
func stdioFixture(t *testing.T) *fixture {
	t.Helper()
	f := orchFixture(t)
	f.stub(t, "curl", stdioCurlStub)
	return f
}

func (f *fixture) stdioCmd(t *testing.T, env ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, filepath.Join(f.root, "hack", "orchestrator.sh"), "stdio") //nolint:gosec // fixture script
	cmd.Env = f.env(env...)
	f.writeTestEnv(t, cmd.Env)
	return cmd
}

// runStdio runs the bridge with stdin as the harness's messages and returns after it ends.
func (f *fixture) runStdio(t *testing.T, stdin string, env ...string) result {
	t.Helper()
	cmd := f.stdioCmd(t, env...)
	cmd.Stdin = strings.NewReader(stdin)
	return f.finish(t, "orchestrator.sh stdio", cmd)
}

// jsonLines returns the lines of out, each decoded; every one must be a single JSON object.
func jsonLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	if out == "" {
		return nil
	}
	require.True(t, strings.HasSuffix(out, "\n"), "stdout ends with a newline: %q", out)
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		var msg map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &msg), "stdout carries only JSON-RPC: %q", line)
		assert.Equal(t, "2.0", msg["jsonrpc"])
		lines = append(lines, msg)
	}
	return lines
}

// rpcError asserts msg is an error answer with this id (as decoded JSON) and code, and returns its message.
func rpcError(t *testing.T, msg map[string]any, id any, code float64) string {
	t.Helper()
	assert.Equal(t, id, msg["id"])
	assert.NotContains(t, msg, "result")
	errObj, ok := msg["error"].(map[string]any)
	require.True(t, ok, "an error object: %v", msg)
	assert.InDelta(t, code, errObj["code"], 0)
	text, _ := errObj["message"].(string)
	return text
}

// requests returns the bodies the stub gateway received, in order.
func (f *fixture) requests(t *testing.T) []string {
	t.Helper()
	var out []string
	for n := 1; ; n++ {
		data, err := os.ReadFile(filepath.Join(f.rec, "req-"+strconv.Itoa(n)+".json"))
		if os.IsNotExist(err) {
			return out
		}
		require.NoError(t, err)
		out = append(out, string(data))
	}
}

func TestOrchestratorStdioRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   []string
		url   string
		local bool
	}{
		{name: "the local gateway through a port-forward of its own", url: localForwardURL, local: true},
		{name: "DRYDOCK_GATEWAY_URL", env: gatewayEnv(), url: fixtureGatewayOrigin + "/mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			f.spy(t, systemTools...)
			tmp := shortTmp(t)
			input := []string{initializeLine, initializedLine, toolsListLine, toolsCallLine}
			res := f.runStdio(t, strings.Join(input, "\n")+"\n", append([]string{"TMPDIR=" + tmp}, tc.env...)...)
			require.Equal(t, 0, res.code, res.stderr)

			// initialize, tools/list and tools/call each get one line; the notification gets none.
			lines := jsonLines(t, res.stdout)
			require.Len(t, lines, 3, res.stdout)
			assert.EqualValues(t, 1, lines[0]["id"])
			assert.Equal(t, "2025-06-18", lines[0]["result"].(map[string]any)["protocolVersion"])
			assert.EqualValues(t, 2, lines[1]["id"])
			assert.Equal(t, "list_agents", lines[1]["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)["name"])
			assert.Equal(t, "call-3", lines[2]["id"])
			assert.Contains(t, res.stderr, "bridging MCP on stdin and stdout to "+tc.url)

			// The gateway got every message, notification included, as the harness sent it.
			assert.Equal(t, input, f.requests(t))

			// One token per message, never more than the 10 minute one, and curl is the system's, with -q first.
			kubectl := f.callsTo(t, "kubectl")
			var mints int
			for _, c := range kubectl {
				if strings.Contains(c, "\tcreate\ttoken\t") {
					mints++
					assert.Equal(t, gatewayMintArgs+"10m", c)
				}
			}
			assert.Equal(t, len(input), mints, "a token minted for each message")
			curl := f.callsTo(t, "curl")
			require.Len(t, curl, len(input))
			for i, c := range curl {
				assert.True(t, strings.HasPrefix(c, "curl\t-q\t"), "no .curlrc is read: %s", c)
				for _, want := range []string{"\t--noproxy\t*\t", "\t--proto\t=https\t", "\t--max-redirs\t0\t", "\tContent-Type: application/json\t",
					"\tAccept: application/json, text/event-stream\t", "\t--data-binary\t@", "\t--max-time\t300\t"} {
					assert.Contains(t, c, want)
				}
				assert.True(t, strings.HasSuffix(c, "\t"+tc.url), "the request goes to %s: %s", tc.url, c)
				// An initialize carries no protocol version; the rest carry the one it negotiated.
				assert.Equal(t, i != 0, strings.Contains(c, "\tMCP-Protocol-Version: 2025-06-18\t"), "request %d: %s", i, c)
			}
			assert.NoFileExists(t, filepath.Join(f.rec, "curl.bad-auth"), "curl read the bearer from its stdin")

			if tc.local {
				// The CA is the checked one, and the forward is the script's own.
				_, wantCA := goodLocalChain(t)
				got, err := os.ReadFile(filepath.Join(f.rec, "curl.ca"))
				require.NoError(t, err)
				assert.Equal(t, wantCA, string(got))
				assert.Contains(t, strings.Join(curl, "\n"), "\t--cacert\t")
				assert.Contains(t, strings.Join(kubectl, "\n"), "port-forward\t--address\t127.0.0.1\tsvc/orchestration\t:443")
			} else {
				assert.NoFileExists(t, filepath.Join(f.rec, "curl.ca"))
				assert.NotContains(t, strings.Join(curl, "\n"), "--cacert")
				assert.NotContains(t, strings.Join(kubectl, "\n"), "port-forward")
				assert.NotContains(t, strings.Join(kubectl, "\n"), "get\tgateway")
			}

			// The token is in no argument list, no child's environment, no file, and neither stream.
			assertTokenOnlyInStdout(t, f)
			assert.NotContains(t, res.stdout, fixtureGatewayToken)
			assert.NotContains(t, res.stderr, fixtureGatewayToken)
			assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
		})
	}
}

// TestOrchestratorStdioMessages: what the bridge answers locally, before any token is minted or request sent.
func TestOrchestratorStdioMessages(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":99,"method":"ping"}`
	for _, tc := range []struct {
		name  string
		line  string
		id    any
		code  float64
		quiet bool // answered with nothing
	}{
		{name: "not JSON", line: `not json`, code: -32700},
		{name: "a truncated request", line: `{"jsonrpc":"2.0","id":1,"method":"ping"`, code: -32700},
		{name: "a batch", line: `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, code: -32600},
		{name: "a string", line: `"ping"`, code: -32600},
		{name: "two messages on a line", line: ping + ` ` + ping, code: -32600},
		{name: "a request with no method", line: `{"jsonrpc":"2.0","id":7}`, id: 7.0, code: -32600},
		{name: "another JSON-RPC version", line: `{"jsonrpc":"1.0","id":"x","method":"ping"}`, id: "x", code: -32600},
		{name: "a method that is not a string", line: `{"jsonrpc":"2.0","id":1,"method":5}`, id: 1.0, code: -32600},
		{name: "an id with spaces and quotes", line: `{"jsonrpc":"2.0","id":"a b \"q\" \\","method":5}`, id: `a b "q" \`, code: -32600},
		{name: "a null id", line: `{"jsonrpc":"2.0","id":null,"method":"ping"}`, code: -32600},
		{name: "a boolean id", line: `{"jsonrpc":"2.0","id":true,"method":"ping"}`, code: -32600},
		{name: "an object id", line: `{"jsonrpc":"2.0","id":{"a":1},"method":"ping"}`, code: -32600},
		{name: "an empty line", line: ``, quiet: true},
		{name: "a line of spaces", line: " \t ", quiet: true},
		{name: "a response from the harness", line: `{"jsonrpc":"2.0","id":1,"result":{}}`, quiet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			res := f.runStdio(t, tc.line+"\n"+ping+"\n")
			require.Equal(t, 0, res.code, res.stderr)
			lines := jsonLines(t, res.stdout)
			if tc.quiet {
				require.Len(t, lines, 1, res.stdout)
			} else {
				require.Len(t, lines, 2, res.stdout)
				assert.NotEmpty(t, rpcError(t, lines[0], tc.id, tc.code))
			}
			last := lines[len(lines)-1]
			assert.EqualValues(t, 99, last["id"], "the bridge goes on after it")
			assert.Equal(t, []string{ping}, f.requests(t), "only the valid request reached the gateway")
			assert.Len(t, f.callsTo(t, "curl"), 1)
		})
	}
	t.Run("a CRLF line and a last line with no newline", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, toolsListLine+"\r\n"+ping)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, jsonLines(t, res.stdout), 2)
		assert.Equal(t, []string{toolsListLine, ping}, f.requests(t), "no carriage return reaches the gateway")
	})
	t.Run("nothing at all", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, "")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Empty(t, f.callsTo(t, "curl"))
	})
}

func TestOrchestratorStdioProtocolVersionHeader(t *testing.T) {
	const metaKey = `io.modelcontextprotocol/protocolVersion`
	for _, tc := range []struct {
		name string
		line string
		want string // the MCP-Protocol-Version of the request; empty for none
	}{
		{name: "the version in the message's _meta", line: `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"_meta":{"` + metaKey + `":"2026-07-28"}}}`, want: "2026-07-28"},
		{name: "a _meta version that is not a date is ignored", line: `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"_meta":{"` + metaKey + `":"x; id"}}}`, want: "2025-06-18"},
		{name: "the negotiated version otherwise", line: `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, want: "2025-06-18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			res := f.runStdio(t, initializeLine+"\n"+tc.line+"\n")
			require.Equal(t, 0, res.code, res.stderr)
			curl := f.callsTo(t, "curl")
			require.Len(t, curl, 2)
			assert.NotContains(t, curl[0], "MCP-Protocol-Version")
			assert.Contains(t, curl[1], "\tMCP-Protocol-Version: "+tc.want+"\t")
			assert.Equal(t, 1, strings.Count(curl[1], "MCP-Protocol-Version"))
		})
	}
	t.Run("none before an initialize", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, toolsListLine+"\n")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, strings.Join(f.callsTo(t, "curl"), "\n"), "MCP-Protocol-Version")
	})
}

// TestOrchestratorStdioGatewayFailures: a failed request is answered with a JSON-RPC error for its id, the
// bridge goes on, and the answer holds neither the token nor anything the gateway sent that is not JSON-RPC.
func TestOrchestratorStdioGatewayFailures(t *testing.T) {
	const failing = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_agents"}}`
	body := func(id, extra string) string { return `{"jsonrpc":"2.0","id":` + id + `,` + extra + `}` }
	for _, tc := range []struct {
		name string
		env  []string
		code float64
		want string
	}{
		{name: "HTTP 401", env: []string{"CURL_CODE=401", "CURL_BODY=Unauthorized"}, code: -32001, want: "rejected this caller (HTTP 401)"},
		{name: "HTTP 403", env: []string{"CURL_CODE=403", "CURL_BODY=Forbidden"}, code: -32001, want: "rejected this caller (HTTP 403)"},
		{name: "HTTP 500", env: []string{"CURL_CODE=500", "CURL_BODY=oops"}, code: -32000, want: "answered HTTP 500"},
		{name: "HTTP 502 with a page", env: []string{"CURL_CODE=502", "CURL_BODY=<html>bad gateway</html>"}, code: -32000, want: "answered HTTP 502"},
		{name: "HTTP 413", env: []string{"CURL_CODE=413", "CURL_BODY=Request Entity Too Large"}, code: -32000, want: "answered HTTP 413"},
		{name: "a request curl could not make", env: []string{"CURL_RC=7"}, code: -32000, want: "could not reach the orchestration gateway"},
		{name: "a TLS failure", env: []string{"CURL_RC=60"}, code: -32000, want: "TLS trust"},
		{name: "200 with something that is not JSON", env: []string{"CURL_BODY=<html>"}, code: -32603, want: "HTTP 200 without a valid JSON-RPC reply"},
		{name: "200 with nothing", env: []string{"CURL_BODY="}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 with another id", env: []string{"CURL_BODY=" + body("99", `"result":{}`)}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 with a batch", env: []string{"CURL_BODY=[" + body("1", `"result":{}`) + "]"}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 with two replies", env: []string{"CURL_BODY=" + body("1", `"result":{}`) + body("1", `"result":{}`)}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 with a result and an error", env: []string{"CURL_BODY=" + body("1", `"result":{},"error":{"code":1,"message":"m"}`)}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 with an error that is not an object", env: []string{"CURL_BODY=" + body("1", `"error":"boom"`)}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "200 that echoes the token", env: []string{"CURL_BODY=" + body("1", `"result":{"leak":"`+fixtureGatewayToken+`"}`)}, code: -32603, want: "without a valid JSON-RPC reply"},
		{name: "a token that cannot be minted", env: []string{"ORCH_TOKEN_FAIL=1"}, code: -32000, want: "could not mint a token for kagent/drydock-orchestrator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			// The failure is for the first request; the second goes through.
			env := append([]string{`CURL_ONLY="id":1,`}, tc.env...)
			res := f.runStdio(t, failing+"\n"+toolsListLine+"\n", env...)
			require.Equal(t, 0, res.code, res.stderr)
			lines := jsonLines(t, res.stdout)
			require.NotEmpty(t, lines)
			assert.Contains(t, rpcError(t, lines[0], 1.0, tc.code), tc.want)
			assert.NotContains(t, res.stdout, fixtureGatewayToken)
			assert.NotContains(t, res.stderr, fixtureGatewayToken)
			if slices.Contains(tc.env, "ORCH_TOKEN_FAIL=1") {
				require.Len(t, lines, 2)
				assert.InDelta(t, 2, lines[1]["id"], 0)
				assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent without a token")
				assert.Contains(t, res.stderr, "could not mint a token")
				return
			}
			require.Len(t, lines, 2, res.stdout)
			assert.NotNil(t, lines[1]["result"], "the next request is answered")
			assert.EqualValues(t, 2, lines[1]["id"])
		})
	}
	t.Run("a JSON-RPC error the gateway sent with a 4xx status is passed on", func(t *testing.T) {
		f := stdioFixture(t)
		reply := body("1", `"error":{"code":-32602,"message":"Invalid params"}`)
		res := f.runStdio(t, failing+"\n", "CURL_CODE=400", "CURL_BODY="+reply)
		require.Equal(t, 0, res.code, res.stderr)
		require.Len(t, jsonLines(t, res.stdout), 1)
		assert.JSONEq(t, reply, strings.TrimSpace(res.stdout))
	})
	t.Run("a pretty-printed reply is one line", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, failing+"\n", "CURL_BODY={\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"result\": {}\n}")
		require.Equal(t, 0, res.code, res.stderr)
		assert.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{}}`, strings.TrimSuffix(res.stdout, "\n"))
		assert.Len(t, jsonLines(t, res.stdout), 1)
	})
	t.Run("a notification the gateway refuses gets no answer", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, initializedLine+"\n", "CURL_CODE=500")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "did not accept a notification (HTTP 500)")
	})
	t.Run("a notification with no token gets no answer", func(t *testing.T) {
		f := stdioFixture(t)
		res := f.runStdio(t, initializedLine+"\n", "ORCH_TOKEN_FAIL=1")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Empty(t, f.callsTo(t, "curl"))
	})
	t.Run("a port-forward that died ends the bridge after it answers", func(t *testing.T) {
		f := stdioFixture(t)
		// The stub's forward ends at once, so the first request is the last the bridge answers.
		res := f.runStdio(t, failing+"\n"+toolsListLine+"\n", "ORCH_FORWARD_SECONDS=0", "CURL_RC=7")
		assert.Equal(t, 1, res.code, res.stderr)
		lines := jsonLines(t, res.stdout)
		require.Len(t, lines, 1)
		assert.Contains(t, rpcError(t, lines[0], 1.0, -32000), "could not reach")
		assert.Contains(t, res.stderr, "the port-forward to the local orchestration gateway stopped")
	})
}

// TestOrchestratorStdioEnds: end of input ends the bridge with status 0, the port-forward it opened stopped,
// and nothing of its in TMPDIR.
func TestOrchestratorStdioEnds(t *testing.T) {
	f := stdioFixture(t)
	tmp := shortTmp(t)
	res := f.runStdio(t, initializeLine+"\n", "TMPDIR="+tmp, "ORCH_FORWARD_SECONDS=60")
	require.Equal(t, 0, res.code, res.stderr)
	require.Len(t, jsonLines(t, res.stdout), 1)
	data, err := os.ReadFile(filepath.Join(f.rec, "forward.pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return processGone(pid) }, 10*time.Second, 50*time.Millisecond, "the port-forward was stopped")
	assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
}

// TestOrchestratorStdioSignals: SIGTERM and SIGINT end the bridge, idle or with a request in flight, with the
// port-forward stopped and the private directory removed.
func TestOrchestratorStdioSignals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sig      syscall.Signal
		code     int
		inFlight bool
	}{
		{name: "SIGTERM while idle", sig: syscall.SIGTERM, code: 143},
		{name: "SIGINT while idle", sig: syscall.SIGINT, code: 130},
		{name: "SIGTERM with a request in flight", sig: syscall.SIGTERM, code: 143, inFlight: true},
		{name: "SIGINT with a request in flight", sig: syscall.SIGINT, code: 130, inFlight: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			tmp := shortTmp(t)
			env := []string{"TMPDIR=" + tmp, "ORCH_FORWARD_SECONDS=60"}
			if tc.inFlight {
				env = append(env, "CURL_SLEEP=60")
			}
			cmd := f.stdioCmd(t, env...)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			_, err = stdin.Write([]byte(initializeLine + "\n"))
			require.NoError(t, err)
			if tc.inFlight {
				started := filepath.Join(f.rec, "curl.started")
				require.Eventually(t, func() bool { _, statErr := os.Stat(started); return statErr == nil }, 30*time.Second, 20*time.Millisecond)
			} else {
				// An answer means the bridge is back at its read.
				reply, readErr := bufio.NewReader(stdout).ReadString('\n')
				require.NoError(t, readErr)
				assert.Contains(t, reply, `"id":`)
			}
			pid := forwardPID(t, f)
			require.NoError(t, cmd.Process.Signal(tc.sig))
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			var waitErr error
			select {
			case waitErr = <-waited:
			case <-time.After(20 * time.Second):
				t.Fatal("the bridge did not end on the signal")
			}
			var ee *exec.ExitError
			require.ErrorAs(t, waitErr, &ee)
			assert.Equal(t, tc.code, ee.ExitCode())
			assert.Eventually(t, func() bool { return processGone(pid) }, 10*time.Second, 50*time.Millisecond, "the port-forward was stopped")
			assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
		})
	}
}

func forwardPID(t *testing.T, f *fixture) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "forward.pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return pid
}

// TestOrchestratorStdioRefusals: a bridge that cannot be configured safely ends before it reads a message,
// so no request is sent and stdout stays empty.
func TestOrchestratorStdioRefusals(t *testing.T) {
	assertNothingSent := func(t *testing.T, f *fixture, res result) {
		t.Helper()
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Empty(t, res.stdout)
		assert.Empty(t, f.callsTo(t, "curl"), "no request was sent")
		assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "create\ttoken", "no token was minted")
		assert.NotContains(t, res.stderr, fixtureGatewayToken)
	}
	// A CA the harnesses would trust for every connection is refused unless it is the constrained one
	// local-gateway.sh issues.
	for _, bad := range badLocalChains {
		t.Run("refuses "+bad.name, func(t *testing.T) {
			f := stdioFixture(t)
			chain, _, _, _ := bad.chain.issue(t)
			f.serveLocalChain(t, chain)
			res := f.runStdio(t, initializeLine+"\n")
			assertNothingSent(t, f, res)
			assert.Contains(t, res.stderr, "refusing the CA in the gateway's TLS Secret kagent/drydock-orchestration-tls")
			assert.Contains(t, res.stderr, bad.want)
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "port-forward", "nothing is forwarded for a CA that is refused")
		})
	}
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"no local gateway", []string{"ORCH_NO_GATEWAY=1"}, "no orchestration gateway on the local kind cluster"},
		{"a Secret without a certificate", []string{"ORCH_NO_CERT=1"}, "it holds 0 certificates"},
		{"a port-forward that fails", []string{"ORCH_FORWARD_FAIL=1"}, "could not forward a loopback port"},
		{"a plain HTTP origin", gatewayEnv("DRYDOCK_GATEWAY_URL=http://127.0.0.1:18083"), "DRYDOCK_GATEWAY_URL"},
		{"an origin with a path", gatewayEnv("DRYDOCK_GATEWAY_URL=" + fixtureGatewayOrigin + "/mcp"), "DRYDOCK_GATEWAY_URL"},
		{"a relative CA path", gatewayEnv("DRYDOCK_GATEWAY_CA=ca.pem"), "absolute path"},
		{"a CA that is not a file", gatewayEnv("DRYDOCK_GATEWAY_CA=/nonexistent/ca.pem"), "not a readable file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stdioFixture(t)
			res := f.runStdio(t, initializeLine+"\n", tc.env...)
			assertNothingSent(t, f, res)
			assert.Contains(t, res.stderr, tc.want)
		})
	}
	t.Run("an argument", func(t *testing.T) {
		f := stdioFixture(t)
		cmd := f.stdioCmd(t)
		cmd.Args = append(cmd.Args, "18083")
		cmd.Stdin = strings.NewReader(initializeLine + "\n")
		res := f.finish(t, "orchestrator.sh stdio", cmd)
		assert.Equal(t, 2, res.code)
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "usage")
		assert.Empty(t, f.calls(t))
	})
}

// TestOrchestratorStdioNamedCA: DRYDOCK_GATEWAY_CA is curl's trust anchor for a deployed gateway.
func TestOrchestratorStdioNamedCA(t *testing.T) {
	f := stdioFixture(t)
	ca := filepath.Join(t.TempDir(), "gateway-ca.pem")
	writeFile(t, ca, "-----BEGIN CERTIFICATE-----\nnamed\n-----END CERTIFICATE-----\n", 0o600)
	res := f.runStdio(t, initializeLine+"\n", gatewayEnv("DRYDOCK_GATEWAY_CA="+ca)...)
	require.Equal(t, 0, res.code, res.stderr)
	curl := f.callsTo(t, "curl")
	require.Len(t, curl, 1)
	assert.Contains(t, curl[0], "\t--cacert\t"+ca+"\t")
	got, err := os.ReadFile(filepath.Join(f.rec, "curl.ca"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "named")
}

// TestOrchestratorStdioHostileEnvironment: a planted tool, an inherited SHELLOPTS or BASH_ENV and the like
// have no effect on a bridge that holds a token (the shared lists in trusted_test.go and cleanenv_test.go
// run it empty-handed; this one sends a request).
func TestOrchestratorStdioHostileEnvironment(t *testing.T) {
	f := stdioFixture(t)
	hostile, markers := hostileEnv(t, f)
	f.spy(t, systemTools...)
	res := f.runStdio(t, initializeLine+"\n", append(gatewayEnv(), hostile...)...)
	require.Equal(t, 0, res.code, res.stderr)
	for _, m := range markers {
		assert.NoFileExists(t, m, "a planted file ran")
	}
	assert.NotContains(t, res.stderr, "+ ", "SHELLOPTS=xtrace did not trace the script")
	require.Len(t, jsonLines(t, res.stdout), 1)
	for _, got := range f.childEnvs(t, "curl") {
		for _, name := range []string{"CDPATH", "BASH_ENV", "SHELLOPTS", "STRAY_VARIABLE", "SSL_CERT_FILE", "CURL_CA_BUNDLE"} {
			assert.NotContains(t, got, name)
		}
		assert.NotContains(t, got["PATH"], ".bin")
	}
	assertTokenOnlyInStdout(t, f)
}

// TestOrchestratorStdioPlantedCurl: curl is the system's. A curl in .bin is never run, so a token never reaches it.
func TestOrchestratorStdioPlantedCurl(t *testing.T) {
	f := stdioFixture(t)
	plant(t, f, "curl")
	res := f.runStdio(t, initializeLine+"\n", gatewayEnv()...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Empty(t, f.plantedRuns(t), "the planted curl never ran")
	assert.Len(t, f.callsTo(t, "curl"), 1, "the system's curl did")
}

func TestOrchestratorPrintConfigStdio(t *testing.T) {
	type kiroConfig struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	kiro := func(t *testing.T, out string) kiroConfig {
		t.Helper()
		_, rest, ok := strings.Cut(out, "\n{\n")
		require.True(t, ok, "a Kiro mcp.json object:\n%s", out)
		raw, _, ok := strings.Cut(rest, "\n}\n")
		require.True(t, ok)
		var cfg kiroConfig
		require.NoError(t, json.Unmarshal([]byte("{\n"+raw+"\n}"), &cfg))
		return cfg
	}
	for _, tc := range []struct {
		name    string
		env     []string
		wantEnv map[string]string
		toml    string
	}{
		{name: "the local gateway", wantEnv: nil, toml: "args = [\"stdio\"]\n"},
		{name: "a deployed gateway", env: gatewayEnv(), wantEnv: map[string]string{"DRYDOCK_GATEWAY_URL": fixtureGatewayOrigin},
			toml: "args = [\"stdio\"]\nenv = { DRYDOCK_GATEWAY_URL = \"" + fixtureGatewayOrigin + "\" }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := orchFixture(t)
			before := listTree(t, f.home)
			res := f.run(t, "orchestrator.sh", []string{"print-config"}, tc.env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.calls(t), "print-config runs nothing")
			script := filepath.Join(f.root, "hack", "orchestrator.sh")

			cfg := kiro(t, res.stdout)
			require.Contains(t, cfg.MCPServers, "drydock")
			server := cfg.MCPServers["drydock"]
			assert.Equal(t, script, server.Command)
			assert.Equal(t, []string{"stdio"}, server.Args)
			assert.Equal(t, tc.wantEnv, server.Env)
			assert.Contains(t, res.stdout, "~/.kiro/settings/mcp.json")
			assert.Contains(t, res.stdout, "--no-interactive --trust-all-tools")

			assert.Contains(t, res.stdout, "~/.codex/config.toml")
			assert.Contains(t, res.stdout, "[mcp_servers.drydock]\ncommand = \""+script+"\"\n"+tc.toml)
			assert.NotContains(t, res.stdout, fixtureGatewayToken)

			// It prints; it writes nothing under ~/.kiro, ~/.codex or anywhere else.
			for _, dir := range []string{f.home, f.rec, f.root} {
				assert.NoDirExists(t, filepath.Join(dir, ".kiro"))
				assert.NoDirExists(t, filepath.Join(dir, ".codex"))
			}
			assert.Equal(t, before, listTree(t, f.home), "the home directory is left as it was")
		})
	}
}

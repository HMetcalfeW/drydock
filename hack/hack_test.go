package hack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// m0KagentDarwinArm64 is the kagent v1.0.1 darwin-arm64 digest verified in M0 (plan section 5).
const m0KagentDarwinArm64 = "3df94240b78feac0af6ae1b8fe5c452a68daa72ed41ef0c500015ed03ca9e375"

// recorderLib appends a whole invocation as one line in a single write. Stubs in a pipeline
// (kagent | jq) run concurrently, so per-argument appends would interleave.
const recorderLib = `record() {
  tab=$(printf '\t')
  line=$(basename "$0")
  for a in "$@"; do line="$line$tab$a"; done
  printf '%s\n' "$line" >> "$REC/calls.log"
}
`

var allTools = []string{"kubectl", "helm", "kind", "kagent", "jq", "gitleaks"}

var allPlatforms = []string{"darwin-arm64", "linux-amd64", "linux-arm64"}

// fixture is a throwaway repo root holding copies of the scripts under test, so ROOT (derived from
// the script location by hack/lib.sh) points at a temp directory and .bin, .cache and .kube never
// touch the real tree. Stub executables live in stubs, first on PATH after .bin.
type fixture struct {
	root  string
	stubs string
	rec   string
	sys   string // symlinks to the host's basic utilities, minus hostTools
}

// hostTools are the project tools the scripts look for. They never reach a test through the host
// PATH: a runner image that ships a real kubectl would otherwise run it where a test expects the
// tool to be missing. A test gets one only as a stub in fixture.stubs.
var hostTools = map[string]bool{
	"kubectl": true, "helm": true, "kind": true, "kagent": true, "jq": true, "gitleaks": true,
	"terraform": true, "tflint": true, "docker": true, "shellcheck": true, "golangci-lint": true,
	"kubeconform": true,
}

// systemBin returns a directory of symlinks to every executable in the host's /usr/bin and /bin
// except hostTools, so coreutils, bash and curl work and nothing else can leak in.
func systemBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, src := range []string{"/usr/bin", "/bin"} {
		entries, err := os.ReadDir(src)
		require.NoError(t, err)
		for _, e := range entries {
			name := e.Name()
			if hostTools[name] {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				continue
			}
			// A dangling or unreadable entry is skipped rather than failing every test.
			if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
				t.Fatalf("symlink %s: %v", name, err)
			}
		}
	}
	return dir
}

type result struct {
	stdout string
	stderr string
	code   int
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Dir(wd)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), mode)) //nolint:gosec // test fixture, scripts must be executable
}

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(src) //nolint:gosec // paths are repo files chosen by the tests
	require.NoError(t, err)
	writeFile(t, dst, string(data), mode)
}

func newFixture(t *testing.T, scripts ...string) *fixture {
	t.Helper()
	repo := repoRoot(t)
	f := &fixture{root: t.TempDir(), stubs: t.TempDir(), rec: t.TempDir(), sys: systemBin(t)}
	for _, s := range append([]string{"lib.sh"}, scripts...) {
		copyFile(t, filepath.Join(repo, "hack", s), filepath.Join(f.root, "hack", s), 0o700)
	}
	for _, s := range []string{"versions.env", "checksums.txt", "kagent-config.yaml"} {
		copyFile(t, filepath.Join(repo, "install", s), filepath.Join(f.root, "install", s), 0o600)
	}
	writeFile(t, filepath.Join(f.rec, "rec.sh"), recorderLib, 0o600)
	return f
}

// stub writes an executable that first records its argv to calls.log, then runs body.
func (f *fixture) stub(t *testing.T, name, body string) {
	t.Helper()
	writeFile(t, filepath.Join(f.stubs, name),
		"#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+body+"\n", 0o700)
}

func (f *fixture) write(t *testing.T, rel, content string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, rel), content, 0o600)
}

func (f *fixture) env(extra ...string) []string {
	// Stubs first, then the host's basic utilities without any project tool (see hostTools).
	return append([]string{
		"PATH=" + f.stubs + ":" + f.sys,
		"REC=" + f.rec,
		"HOME=" + f.rec,
	}, extra...)
}

func (f *fixture) run(t *testing.T, script string, args []string, extra ...string) result {
	t.Helper()
	cmd := exec.Command(filepath.Join(f.root, "hack", script), args...) //nolint:gosec // fixture script
	cmd.Env = f.env(extra...)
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
		t.Fatalf("running %s: %v", script, err)
	}
	return res
}

// bash runs a snippet that sources the fixture's lib.sh.
func (f *fixture) bash(t *testing.T, snippet string, args ...string) result {
	t.Helper()
	argv := append([]string{"-c", `. "$1/hack/lib.sh"; ` + snippet, "bash", f.root}, args...)
	cmd := exec.Command("bash", argv...) //nolint:gosec // fixed shell wrapper
	cmd.Env = f.env()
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
		t.Fatalf("bash: %v", err)
	}
	return res
}

func (f *fixture) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "calls.log")) //nolint:gosec // temp dir
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func (f *fixture) callsTo(t *testing.T, name string) []string {
	t.Helper()
	var out []string
	for _, c := range f.calls(t) {
		if strings.HasPrefix(c, name+"\t") || c == name {
			out = append(out, c)
		}
	}
	return out
}

func sha(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func parseEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // repo file
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		require.True(t, ok, "bad line in %s: %q", path, line)
		out[k] = v
	}
	return out
}

// --- lib.sh: verify_sha256 and fetch_verified -------------------------------------------------

func TestVerifySHA256(t *testing.T) {
	f := newFixture(t)
	data := filepath.Join(f.root, "data.bin")
	writeFile(t, data, "payload", 0o600)

	tests := []struct {
		name     string
		hex      string
		wantCode int
	}{
		{"matching digest", sha("payload"), 0},
		{"uppercase digest", strings.ToUpper(sha("payload")), 0},
		{"wrong digest", sha("other"), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := f.bash(t, `verify_sha256 "$2" "$3"`, data, tc.hex)
			assert.Equal(t, tc.wantCode, res.code)
			if tc.wantCode != 0 {
				assert.Contains(t, res.stderr, "sha256 mismatch")
				assert.Contains(t, res.stderr, sha("payload"), "reports the actual digest")
				assert.Contains(t, res.stderr, tc.hex, "reports the expected digest")
			}
		})
	}
}

func TestFetchVerified(t *testing.T) {
	f := newFixture(t)
	src := filepath.Join(f.rec, "src.bin")
	writeFile(t, src, "payload", 0o600)
	url := "file://" + src

	tests := []struct {
		name     string
		url      string
		hex      string
		wantCode int
		wantFile bool
	}{
		{"matching digest installs the file", url, sha("payload"), 0, true},
		{"wrong digest is rejected", url, sha("other"), 1, false},
		{"missing source is rejected", "file://" + src + ".missing", sha("payload"), 1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(f.root, "out", strings.ReplaceAll(tc.name, " ", "-"))
			res := f.bash(t, `fetch_verified "$2" "$3" "$4"`, tc.url, dest, tc.hex)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			_, err := os.Stat(dest)
			assert.Equal(t, tc.wantFile, err == nil, "destination presence")
			if tc.wantFile {
				got, rerr := os.ReadFile(dest) //nolint:gosec // temp dir
				require.NoError(t, rerr)
				assert.Equal(t, "payload", string(got))
			}
			left, _ := filepath.Glob(filepath.Join(f.root, ".cache", "fetch.*"))
			assert.Empty(t, left, "no temp download left in .cache")
		})
	}
}

// --- hack/task.sh -----------------------------------------------------------------------------

const (
	taskToken  = "header.payload.signature-not-a-real-token"
	taskPFPort = "43210"
	//nolint:gosec // the kubectl argv the script records, not a credential
	taskTokenArgs = "kubectl\t-n\tkagent\tcreate\ttoken\tdrydock-orchestrator\t--audience\tkagent-invocation\t--duration\t10m"
	taskPFArgs    = "kubectl\t-n\tkagent\tport-forward\t--address\t127.0.0.1\tsvc/kagent-controller\t:8083"

	completedBody = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","status":{"state":"TASK_STATE_COMPLETED"},` +
		`"artifacts":[{"artifactId":"a1","parts":[{"text":"DRYDOCK-MOCK-OK model=claude-opus-5-5"}]}]}}}`
	messageBody = `{"jsonrpc":"2.0","id":"1","result":{"message":{"messageId":"m","role":"ROLE_AGENT","parts":[{"text":"direct reply"}]}}}`
	failedBody  = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","status":{"state":"TASK_STATE_FAILED",` +
		`"message":{"parts":[{"text":"OpenAI API error: 503 Service Unavailable"}]}}}}}`
	inputBody = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","status":{"state":"TASK_STATE_INPUT_REQUIRED"}}}}`
	errorBody = `{"jsonrpc":"2.0","id":"1","error":{"code":-32001,"message":"task not found"}}`
)

// realJQ finds the pinned jq (make tools) or a host jq, so the tests run the script's real filters.
func realJQ(t *testing.T) string {
	t.Helper()
	pinned := filepath.Join(repoRoot(t), ".bin", "jq")
	if _, err := os.Stat(pinned); err == nil {
		return pinned
	}
	host, err := exec.LookPath("jq")
	require.NoError(t, err, "jq not found; run make tools")
	return host
}

// taskFixture stubs kubectl and curl and wraps the real jq. The kubectl stub mints a token and
// prints the ephemeral port a real port-forward would choose; TASK_TOKEN_FAIL and TASK_PF_FAIL
// make it fail. The curl stub saves its stdin (the config that carries the token) and answers
// with CURL_BODY then CURL_CODE, the shape of `-w '\n%{http_code}'`.
func taskFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "task.sh")
	f.stub(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.stub(t, "kubectl", `case " $* " in
  *" create token "*)
    [ -z "$TASK_TOKEN_FAIL" ] || { echo 'error: serviceaccounts "drydock-orchestrator" not found' >&2; exit 1; }
    printf '%s\n' "$TASK_TOKEN" ;;
  *" port-forward "*)
    echo $$ > "$REC/pf.pid"
    [ -z "$TASK_PF_FAIL" ] || { echo "boom: no cluster" >&2; exit 1; }
    echo "Forwarding from 127.0.0.1:`+taskPFPort+` -> 8083"
    echo "Forwarding from [::1]:`+taskPFPort+` -> 8083"
    exec sleep 60 ;;
esac`)
	f.stub(t, "curl", `cat > "$REC/curl.stdin"
[ -z "$CURL_RC" ] || { echo "curl: (7) Failed to connect" >&2; exit "$CURL_RC"; }
printf '%s\n%s' "$CURL_BODY" "${CURL_CODE:-200}"`)
	return f
}

func (f *fixture) taskEnv(extra ...string) []string {
	return append([]string{"TASK_TOKEN=" + taskToken, "CURL_BODY=" + completedBody}, extra...)
}

func TestTaskSh(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        []string
		wantCode   int
		wantStdout string
		wantStderr string
		wantURL    string // URL of the curl call; empty means curl is never called
	}{
		{
			name: "completed task prints the artifact text", args: []string{"say hello"},
			wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-5\n",
			wantURL:    "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "named agent is the URL path", args: []string{"--agent", "e2e-claude-haiku-5-5", "do it"},
			wantStdout: "DRYDOCK-MOCK-OK",
			wantURL:    "http://127.0.0.1:" + taskPFPort + "/agents/kagent/e2e-claude-haiku-5-5",
		},
		{
			name: "a direct message reply is printed", args: []string{"hi"}, env: []string{"CURL_BODY=" + messageBody},
			wantStdout: "direct reply\n", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "failed task exits 1 and names the state", args: []string{"fail please"}, env: []string{"CURL_BODY=" + failedBody},
			wantCode: 1, wantStderr: "TASK_STATE_FAILED: OpenAI API error: 503 Service Unavailable",
			wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "a task that wants input is not a success", args: []string{"hi"}, env: []string{"CURL_BODY=" + inputBody},
			wantCode: 1, wantStderr: "TASK_STATE_INPUT_REQUIRED", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "JSON-RPC error exits 1", args: []string{"hi"}, env: []string{"CURL_BODY=" + errorBody},
			wantCode: 1, wantStderr: "task not found", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "no task state in a 200 is not a success", args: []string{"hi"}, env: []string{"CURL_BODY={}"},
			wantCode: 1, wantStderr: "no task state", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "a 200 with a non-JSON body exits 1 with an excerpt", args: []string{"hi"}, env: []string{"CURL_BODY=<html>oops, not json</html>"},
			wantCode: 1, wantStderr: "not JSON: <html>oops", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "HTTP 401 means the token was rejected", args: []string{"hi"}, env: []string{"CURL_CODE=401", "CURL_BODY=Unauthorized"},
			wantCode: 1, wantStderr: "rejected the token (HTTP 401)", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "other HTTP status exits 1 with the body", args: []string{"hi"}, env: []string{"CURL_CODE=502", "CURL_BODY=bad gateway"},
			wantCode: 1, wantStderr: "HTTP 502: bad gateway", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{
			name: "curl failure exits 1", args: []string{"hi"}, env: []string{"CURL_RC=7"},
			wantCode: 1, wantStderr: "request to the controller failed", wantURL: "http://127.0.0.1:" + taskPFPort + "/agents/kagent/sample",
		},
		{name: "no arguments is a usage error", args: nil, wantCode: 2, wantStderr: "usage"},
		{name: "empty task is a usage error", args: []string{""}, wantCode: 2, wantStderr: "usage"},
		{name: "agent without a task is a usage error", args: []string{"--agent", "x"}, wantCode: 2, wantStderr: "usage"},
		{name: "agent flag without a value is a usage error", args: []string{"--agent"}, wantCode: 2, wantStderr: "usage"},
		{name: "two task arguments is a usage error", args: []string{"a", "b"}, wantCode: 2, wantStderr: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			res := f.run(t, "task.sh", tc.args, f.taskEnv(tc.env...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stdout, tc.wantStdout)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.NotContains(t, res.stdout+res.stderr, taskToken, "the token is never printed")

			curls := f.callsTo(t, "curl")
			if tc.wantURL == "" {
				assert.Empty(t, curls)
				assert.Empty(t, f.callsTo(t, "kubectl"), "usage errors happen before any cluster call")
				return
			}
			require.Len(t, curls, 1)
			assert.True(t, strings.HasSuffix(curls[0], "\t"+tc.wantURL), "curl URL: %s", curls[0])
			assert.Equal(t, []string{taskTokenArgs, taskPFArgs}, f.callsTo(t, "kubectl"))
		})
	}
}

func TestTaskShKeepsTheTokenOffCommandLines(t *testing.T) {
	f := taskFixture(t)
	res := f.run(t, "task.sh", []string{"hello"}, f.taskEnv()...)
	require.Equal(t, 0, res.code, res.stderr)

	log, err := os.ReadFile(filepath.Join(f.rec, "calls.log")) //nolint:gosec // temp dir
	require.NoError(t, err)
	assert.NotContains(t, string(log), taskToken, "no command line carries the token")

	cfg, err := os.ReadFile(filepath.Join(f.rec, "curl.stdin")) //nolint:gosec // temp dir
	require.NoError(t, err)
	assert.Equal(t, `header = "Authorization: Bearer `+taskToken+`"`+"\n", string(cfg), "the token reaches curl on stdin only")

	entries, err := os.ReadDir(f.root)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(f.root, e.Name())) //nolint:gosec // temp dir
		require.NoError(t, rerr)
		assert.NotContains(t, string(data), taskToken, e.Name())
	}
}

func TestTaskShRequest(t *testing.T) {
	f := taskFixture(t)
	const task = `say "hi" \ and 'bye'` + "\nsecond line"
	res := f.run(t, "task.sh", []string{task}, f.taskEnv()...)
	require.Equal(t, 0, res.code, res.stderr)

	curls := f.callsTo(t, "curl")
	require.Len(t, curls, 1)
	fields := strings.Split(curls[0], "\t")
	assert.Contains(t, fields, "A2A-Version: 1.0")
	assert.Contains(t, fields, "Content-Type: application/json")
	assert.Contains(t, fields, "-K", "the config with the token is read from stdin")
	assert.Contains(t, fields, "-", "the config with the token is read from stdin")

	i := slices.Index(fields, "--data-binary")
	require.GreaterOrEqual(t, i, 0, curls[0])
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  struct {
			Message struct {
				MessageID string `json:"messageId"`
				Role      string `json:"role"`
				Parts     []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(fields[i+1]), &req), fields[i+1])
	assert.Equal(t, "2.0", req.JSONRPC)
	assert.Equal(t, "SendMessage", req.Method)
	assert.Equal(t, "ROLE_USER", req.Params.Message.Role)
	assert.NotEmpty(t, req.Params.Message.MessageID)
	require.Len(t, req.Params.Message.Parts, 1)
	assert.Equal(t, task, req.Params.Message.Parts[0].Text, "the task survives quoting")
}

func processGone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return p.Signal(syscall.Signal(0)) != nil
}

func TestTaskShStopsItsPortForward(t *testing.T) {
	tests := []struct {
		name     string
		env      []string
		wantCode int
	}{
		{name: "after success", wantCode: 0},
		{name: "after a failed task", env: []string{"CURL_BODY=" + failedBody}, wantCode: 1},
		{name: "after an HTTP error", env: []string{"CURL_CODE=401"}, wantCode: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			res := f.run(t, "task.sh", []string{"hello"}, f.taskEnv(tc.env...)...)
			require.Equal(t, tc.wantCode, res.code, res.stderr)

			pidData, err := os.ReadFile(filepath.Join(f.rec, "pf.pid")) //nolint:gosec // temp dir
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
			require.NoError(t, err)
			assert.Eventually(t, func() bool { return processGone(pid) }, 3*time.Second, 50*time.Millisecond,
				"the port-forward is killed when the script exits")
		})
	}
}

func TestTaskShNoToken(t *testing.T) {
	tests := []struct {
		name       string
		env        []string
		wantStderr string
	}{
		{
			name: "kubectl cannot mint a token", env: []string{"TASK_TOKEN_FAIL=1"},
			wantStderr: "could not mint a token for kagent/drydock-orchestrator",
		},
		{name: "kubectl prints an empty token", env: []string{"TASK_TOKEN="}, wantStderr: "empty token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			res := f.run(t, "task.sh", []string{"hello"}, f.taskEnv(tc.env...)...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Equal(t, []string{taskTokenArgs}, f.callsTo(t, "kubectl"), "no port-forward without a token")
			assert.Empty(t, f.callsTo(t, "curl"), "the controller is never called without a token")
		})
	}
}

func TestTaskShPortForwardFailure(t *testing.T) {
	f := taskFixture(t)
	res := f.run(t, "task.sh", []string{"hello"}, f.taskEnv("TASK_PF_FAIL=1")...)
	assert.Equal(t, 1, res.code)
	assert.Contains(t, res.stderr, "port-forward exited early")
	assert.Contains(t, res.stderr, "boom: no cluster")
	assert.Empty(t, f.callsTo(t, "curl"), "curl is not called without a port-forward")
}

func TestTaskShMissingTool(t *testing.T) {
	f := taskFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.stubs, "kubectl")))
	res := f.run(t, "task.sh", []string{"hello"}, f.taskEnv()...)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "kubectl not found")
	assert.Contains(t, res.stderr, "hack/tools.sh")
	assert.Empty(t, f.callsTo(t, "curl"))
}

// --- hack/install-kagent.sh -------------------------------------------------------------------

func TestInstallKagent(t *testing.T) {
	tests := []struct {
		name       string
		kubeconfig bool
		env        []string
		wantCode   int
		wantKey    string
		wantStderr string
	}{
		{name: "no kubeconfig fails before kagent runs", kubeconfig: false, wantCode: 1, wantStderr: "not found"},
		{name: "placeholder key when unset", kubeconfig: true, wantCode: 0, wantKey: "not-a-secret"},
		{name: "caller key is kept", kubeconfig: true, env: []string{"OLLAMA_API_KEY=caller-value"}, wantCode: 0, wantKey: "caller-value"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "install-kagent.sh")
			f.stub(t, "kagent", `echo "KEY=$OLLAMA_API_KEY KUBECONFIG=$KUBECONFIG" >> "$REC/env.log"`)
			if tc.kubeconfig {
				f.write(t, ".kube/config", "apiVersion: v1\n")
			}
			res := f.run(t, "install-kagent.sh", nil, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			if tc.wantCode != 0 {
				assert.Empty(t, f.callsTo(t, "kagent"))
				return
			}
			assert.Equal(t, []string{
				"kagent\t--config\t" + filepath.Join(f.root, "install", "kagent-config.yaml") + "\t--timeout\t20m\tinstall",
			}, f.callsTo(t, "kagent"))
			env, err := os.ReadFile(filepath.Join(f.rec, "env.log")) //nolint:gosec // temp dir
			require.NoError(t, err)
			assert.Contains(t, string(env), "KEY="+tc.wantKey+" ")
			assert.Contains(t, string(env), "KUBECONFIG="+filepath.Join(f.root, ".kube", "config"))
		})
	}
}

func TestInstallKagentRequiresCLI(t *testing.T) {
	f := newFixture(t, "install-kagent.sh")
	f.write(t, ".kube/config", "apiVersion: v1\n")
	res := f.run(t, "install-kagent.sh", nil)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "kagent not found")
}

// --- hack/check-versions.sh -------------------------------------------------------------------

const (
	goModOK      = "module example.com/m\n\ngo 1.27.4\n"
	dockerfileOK = "FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:abc AS build\nFROM scratch\n"
	versionsTFOK = "terraform {\n  required_version = \"~> 1.17.3\"\n  required_providers {\n" +
		"    kind = {\n      source  = \"tehcyx/kind\"\n      version = \"0.13.0\"\n    }\n  }\n}\n"
)

func TestCheckVersions(t *testing.T) {
	tests := []struct {
		name       string
		goMod      string
		dockerfile string
		tf         string
		wantCode   int
		wantStderr []string
	}{
		{name: "all consistent", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK, wantStderr: []string{"versions consistent"}},
		{name: "plain tag form", goMod: goModOK, dockerfile: "FROM golang:1.27.4 AS b\n", tf: versionsTFOK},
		{
			name: "go.mod differs", goMod: "module m\n\ngo 1.26.0\n", dockerfile: dockerfileOK, tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"go.mod has go '1.26.0'", "1 version mismatch"},
		},
		{
			name: "go.mod has no go line", goMod: "module m\n", dockerfile: dockerfileOK, tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"go.mod has go '<none>'"},
		},
		{
			name: "dockerfile minor tag only", goMod: goModOK, dockerfile: "FROM golang:1.27 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.4'"},
		},
		{
			name: "dockerfile longer patch number", goMod: goModOK, dockerfile: "FROM golang:1.27.40 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.4'"},
		},
		{
			name: "dockerfile other version", goMod: goModOK, dockerfile: "FROM golang:1.26.0@sha256:abc AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.4'"},
		},
		{
			name: "dockerfile version only in a comment", goMod: goModOK, dockerfile: "# golang:1.27.4\nFROM golang:1.26.0 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.4'"},
		},
		{
			name: "terraform constraint differs", goMod: goModOK, dockerfile: dockerfileOK,
			tf:       strings.Replace(versionsTFOK, "~> 1.17.3", "~> 1.13.0", 1),
			wantCode: 1, wantStderr: []string{"lacks '~> 1.17.3'"},
		},
		{
			name: "kind provider differs", goMod: goModOK, dockerfile: dockerfileOK,
			tf:       strings.Replace(versionsTFOK, "0.13.0", "0.12.0", 1),
			wantCode: 1, wantStderr: []string{"lacks kind provider version 0.13.0"},
		},
		{
			name: "every file wrong", goMod: "go 1.0.0\n", dockerfile: "FROM golang:1.0.0\n", tf: "",
			wantCode: 1, wantStderr: []string{"go.mod has go", "Dockerfile has no", "lacks '~> 1.17.3'", "lacks kind provider", "4 version mismatch"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", tc.goMod)
			f.write(t, "Dockerfile", tc.dockerfile)
			f.write(t, "terraform/kind/versions.tf", tc.tf)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

func TestCheckVersionsKagentConfig(t *testing.T) {
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	sub := pins["SUBSTRATE_VERSION"]
	cfg := func(substrate string) string {
		return "install:\n  defaultModelProvider: Ollama\n  kagent:\n    version: \"" + sub + "x\"\n" + substrate
	}
	tests := []struct {
		name       string
		config     string
		wantCode   int
		wantStderr string
	}{
		{name: "match, quoted", config: cfg("  substrate:\n    version: \"" + sub + "\"\n    valuesFiles: [v.yaml]\n"), wantStderr: "versions consistent"},
		{name: "match, unquoted", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n    version: " + sub + "\n"), wantStderr: "versions consistent"},
		{
			name: "mismatch", config: cfg("  substrate:\n    version: \"0.9.9\"\n"),
			wantCode: 1, wantStderr: "install.substrate.version '0.9.9', versions.env SUBSTRATE_VERSION is '" + sub + "'",
		},
		{
			name: "version only under kagent", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n"),
			wantCode: 1, wantStderr: "install.substrate.version '<none>'",
		},
		{
			name: "version under the next key, not substrate", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n  atelet:\n    version: \"" + sub + "\"\n"),
			wantCode: 1, wantStderr: "install.substrate.version '<none>'",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "terraform/kind/versions.tf", versionsTFOK)
			f.write(t, "install/kagent-config.yaml", tc.config)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

func TestCheckVersionsHostTools(t *testing.T) {
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	tfPin, lintPin := pins["TERRAFORM_VERSION"], pins["TFLINT_VERSION"]
	minor := tfPin[:strings.LastIndex(tfPin, ".")]
	patch, err := strconv.Atoi(tfPin[strings.LastIndex(tfPin, ".")+1:])
	require.NoError(t, err)
	older := minor + "." + strconv.Itoa(patch-1)
	newer := minor + "." + strconv.Itoa(patch+1)
	fix := "brew upgrade hashicorp/tap/terraform tflint"

	tests := []struct {
		name       string
		terraform  string // version the stub prints; "" means no stub (tool absent)
		tflint     string
		wantCode   int
		wantStderr []string
	}{
		{name: "both at the pins", terraform: tfPin, tflint: lintPin, wantStderr: []string{"versions consistent"}},
		{name: "terraform newer patch satisfies ~>", terraform: newer, tflint: lintPin, wantStderr: []string{"versions consistent"}},
		{name: "both absent are left to lint-prereqs", wantStderr: []string{"versions consistent"}},
		{
			name: "terraform older patch", terraform: older, tflint: lintPin,
			wantCode: 1, wantStderr: []string{"host terraform is '" + older + "', need ~> " + tfPin, fix, "1 version mismatch"},
		},
		{
			name: "terraform older minor", terraform: "1.14.7", tflint: lintPin,
			wantCode: 1, wantStderr: []string{"host terraform is '1.14.7'", fix},
		},
		{
			name: "terraform next minor", terraform: "1.99.0", tflint: lintPin,
			wantCode: 1, wantStderr: []string{"host terraform is '1.99.0'"},
		},
		{
			name: "tflint differs", terraform: tfPin, tflint: "0.61.0",
			wantCode: 1, wantStderr: []string{"host tflint is '0.61.0', need " + lintPin, fix, "1 version mismatch"},
		},
		{
			name: "both stale", terraform: "1.14.7", tflint: "0.61.0",
			wantCode: 1, wantStderr: []string{"host terraform is", "host tflint is", "2 version mismatch"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "terraform/kind/versions.tf", versionsTFOK)
			if tc.terraform != "" {
				f.stub(t, "terraform", "echo 'Terraform v"+tc.terraform+"'; echo 'on test_arch'")
			}
			if tc.tflint != "" {
				f.stub(t, "tflint", "echo 'TFLint version "+tc.tflint+"'; echo '+ ruleset.terraform (0.1.0-bundled)'")
			}
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

func TestCheckVersionsMissingFiles(t *testing.T) {
	f := newFixture(t, "check-versions.sh")
	res := f.run(t, "check-versions.sh", nil)
	assert.Equal(t, 1, res.code)
	for _, s := range []string{"go.mod is missing", "Dockerfile is missing", "versions.tf is missing", "3 version mismatch"} {
		assert.Contains(t, res.stderr, s)
	}
}

// --- hack/drift.sh ----------------------------------------------------------------------------

const exportStub = `
out=""
while [ "$#" -gt 0 ]; do
  [ "$1" = "--output-dir" ] && out="$2"
  shift
done
echo "KEY=$OLLAMA_API_KEY" >> "$REC/env.log"
[ ! -e "$out" ] || { echo "output dir exists" >&2; exit 3; }
mkdir -p "$out/values"
cp "$REC/fake/install.sh" "$out/install.sh"
cp "$REC/fake/kagent.yaml" "$out/values/kagent.yaml"
`

func driftFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "drift.sh")
	f.stub(t, "kagent", exportStub)
	for _, dir := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export", "values")} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	for _, base := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export")} {
		writeFile(t, filepath.Join(base, "install.sh"), "helm upgrade kagent --version 1.0.1\n", 0o600)
	}
	for _, base := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export", "values")} {
		writeFile(t, filepath.Join(base, "kagent.yaml"), "apiKey: ${OLLAMA_API_KEY}\n", 0o600)
	}
	return f
}

func TestDriftCheck(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		args       []string
		wantCode   int
		wantStdout []string
		wantStderr string
	}{
		{name: "in sync", wantStderr: "no drift"},
		{
			name: "chart version drift",
			mutate: func(t *testing.T, f *fixture) {
				writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
			},
			wantCode:   1,
			wantStdout: []string{"-helm upgrade kagent --version 1.0.1", "+helm upgrade kagent --version 1.0.2"},
			wantStderr: "drifted",
		},
		{
			name: "new file in export",
			mutate: func(t *testing.T, f *fixture) {
				require.NoError(t, os.Remove(filepath.Join(f.root, "install", "kagent-export", "values", "kagent.yaml")))
			},
			wantCode:   1,
			wantStderr: "drifted",
		},
		{
			name: "no committed export",
			mutate: func(t *testing.T, f *fixture) {
				require.NoError(t, os.RemoveAll(filepath.Join(f.root, "install", "kagent-export")))
			},
			wantCode:   1,
			wantStderr: "drift.sh --update",
		},
		{name: "unknown argument", args: []string{"--bogus"}, wantCode: 2, wantStderr: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := driftFixture(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "drift.sh", tc.args, "OLLAMA_API_KEY=caller-value")
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			for _, s := range tc.wantStdout {
				assert.Contains(t, res.stdout, s)
			}
			if tc.wantCode == 2 {
				return
			}
			env, err := os.ReadFile(filepath.Join(f.rec, "env.log")) //nolint:gosec // temp dir
			require.NoError(t, err)
			assert.Equal(t, "KEY=not-a-secret\n", string(env), "the caller's key never reaches the CLI")
		})
	}
}

func TestDriftUpdate(t *testing.T) {
	f := driftFixture(t)
	writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
	stale := filepath.Join(f.root, "install", "kagent-export", "values", "stale.yaml")
	writeFile(t, stale, "x: 1\n", 0o600)

	res := f.run(t, "drift.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)

	got, err := os.ReadFile(filepath.Join(f.root, "install", "kagent-export", "install.sh")) //nolint:gosec // temp dir
	require.NoError(t, err)
	assert.Equal(t, "helm upgrade kagent --version 1.0.2\n", string(got))
	assert.NoFileExists(t, stale, "files the CLI no longer writes are removed")

	info, err := os.Stat(filepath.Join(f.root, "install", "kagent-export", "values", "kagent.yaml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "modes are normalised for git")

	again := f.run(t, "drift.sh", nil)
	assert.Equal(t, 0, again.code, again.stderr)
}

func TestDriftExportFailure(t *testing.T) {
	f := driftFixture(t)
	f.stub(t, "kagent", `exit 5`)
	res := f.run(t, "drift.sh", nil)
	assert.Equal(t, 1, res.code)
	assert.Contains(t, res.stderr, "dry-run failed")
}

// TestCommittedExport guards the real committed export (plan D5, F1, F4).
func TestCommittedExport(t *testing.T) {
	repo := repoRoot(t)
	pins := parseEnvFile(t, filepath.Join(repo, "install", "versions.env"))
	script, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "install.sh")) //nolint:gosec // repo file
	require.NoError(t, err)

	assert.Contains(t, string(script), "--version "+pins["KAGENT_VERSION"], "kagent chart version")
	for _, release := range []string{"substrate", "substrate-crds", "substrate-atelet", "substrate-podcert"} {
		assert.Regexp(t, "helm/"+release+" --version "+regexp.QuoteMeta(pins["SUBSTRATE_VERSION"])+" ", string(script), release+" chart version")
	}
	kagentValues, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "values", "kagent.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(kagentValues), "ateworker-gvisor:v"+pins["SUBSTRATE_VERSION"]+"\n", "worker image follows the Substrate version")
	config, err := os.ReadFile(filepath.Join(repo, "install", "kagent-config.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(config), "version: \""+pins["SUBSTRATE_VERSION"]+"\"", "kagent-config.yaml pins the Substrate version")

	err = filepath.Walk(filepath.Join(repo, "install", "kagent-export"), func(path string, info os.FileInfo, werr error) error {
		if werr != nil || info.IsDir() {
			return werr
		}
		data, rerr := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, rerr)
		assert.NotContains(t, string(data), "not-a-secret", path)
		return nil
	})
	require.NoError(t, err)

	values, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "values", "kagent.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(values), "apiKey: ${OLLAMA_API_KEY}", "the key is a placeholder")
}

// --- hack/diag.sh -----------------------------------------------------------------------------

func TestDiag(t *testing.T) {
	f := newFixture(t, "diag.sh")
	f.stub(t, "kubectl", `echo "error: stub failure" >&2; exit 1`)

	res := f.run(t, "diag.sh", nil)
	assert.Equal(t, 0, res.code, "diag never fails the job")
	assert.Contains(t, res.stdout, "error: stub failure", "command errors are folded into the report")

	calls := f.callsTo(t, "kubectl")
	for _, want := range []string{
		"kubectl\tget\tpods\t-A\t-o\twide",
		"kubectl\tget\tevents\t-A\t--sort-by=.lastTimestamp",
		"kubectl\tdescribe\tnodes",
		"kubectl\tget\tgateways.gateway.networking.k8s.io\t-A\t-o\tyaml",
		"kubectl\tget\tagentgatewaymodels.agentgateway.dev\t-A\t-o\tyaml",
		"kubectl\tget\tagents.api.kagent.dev\t-A\t-o\tyaml",
		"kubectl\tget\tmodelconfigs.api.kagent.dev\t-A\t-o\tyaml",
		"kubectl\tlogs\t-n\tdrydock-inference\tdeploy/inference-gateway\t--tail=200",
		"kubectl\tlogs\t-n\tdrydock-inference\tdeploy/mock-llm\t--tail=200",
		"kubectl\tlogs\t-n\tkagent\tdeploy/kagent-controller\t--tail=200",
		"kubectl\tlogs\t-n\tate-system\tdeploy/atenet-egress\t--tail=200",
	} {
		assert.Contains(t, calls, want)
	}
	for _, c := range calls {
		assert.NotContains(t, strings.ToLower(c), "secret", "diag must never read Secrets")
	}
}

// --- hack/tools.sh and install/checksums.txt --------------------------------------------------

func expectedAsset(v map[string]string, tool, plat string) string {
	_, arch, _ := strings.Cut(plat, "-")
	os, _, _ := strings.Cut(plat, "-")
	switch tool {
	case "kubectl":
		return "kubectl-" + plat
	case "helm":
		return "helm-v" + v["HELM_VERSION"] + "-" + plat + ".tar.gz"
	case "kind":
		return "kind-" + plat
	case "kagent":
		return "kagent-" + plat
	case "jq":
		if os == "darwin" {
			os = "macos"
		}
		return "jq-" + os + "-" + arch
	default: // gitleaks
		if arch == "amd64" {
			arch = "x64"
		}
		return "gitleaks_" + v["GITLEAKS_VERSION"] + "_" + os + "_" + arch + ".tar.gz"
	}
}

func expectedURL(v map[string]string, tool, plat string) string {
	os, arch, _ := strings.Cut(plat, "-")
	asset := expectedAsset(v, tool, plat)
	switch tool {
	case "kubectl":
		return "https://dl.k8s.io/release/v" + v["KUBECTL_VERSION"] + "/bin/" + os + "/" + arch + "/kubectl"
	case "helm":
		return "https://get.helm.sh/" + asset
	case "kind":
		return "https://github.com/kubernetes-sigs/kind/releases/download/v" + v["KIND_VERSION"] + "/" + asset
	case "kagent":
		return "https://github.com/kagent-dev/kagent/releases/download/v" + v["KAGENT_VERSION"] + "/" + asset
	case "jq":
		return "https://github.com/jqlang/jq/releases/download/jq-" + v["JQ_VERSION"] + "/" + asset
	default:
		return "https://github.com/gitleaks/gitleaks/releases/download/v" + v["GITLEAKS_VERSION"] + "/" + asset
	}
}

func TestChecksumsFile(t *testing.T) {
	repo := repoRoot(t)
	pins := parseEnvFile(t, filepath.Join(repo, "install", "versions.env"))
	data, err := os.ReadFile(filepath.Join(repo, "install", "checksums.txt")) //nolint:gosec // repo file
	require.NoError(t, err)

	digests := map[string]string{}
	hexRe := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "  ")
		require.Len(t, fields, 2, "line %q must be '<sha256>  <asset>'", line)
		assert.Regexp(t, hexRe, fields[0], line)
		_, dup := digests[fields[1]]
		assert.False(t, dup, "duplicate asset %s", fields[1])
		digests[fields[1]] = fields[0]
	}

	var want []string
	for _, plat := range allPlatforms {
		for _, tool := range allTools {
			want = append(want, expectedAsset(pins, tool, plat))
		}
	}
	got := make([]string, 0, len(digests))
	for asset := range digests {
		got = append(got, asset)
	}
	sort.Strings(want)
	sort.Strings(got)
	assert.Equal(t, want, got, "exactly the 18 assets for six tools on three platforms")
	assert.Equal(t, m0KagentDarwinArm64, digests["kagent-darwin-arm64"], "matches the M0 value")
}

func hostPlatform(t *testing.T) string {
	t.Helper()
	p := runtime.GOOS + "-" + runtime.GOARCH
	if p != "darwin-arm64" && p != "linux-amd64" && p != "linux-arm64" {
		t.Skipf("unsupported platform %s", p)
	}
	return p
}

func versionStub(out string) string {
	return "#!/bin/sh\necho '" + out + "'\n"
}

func tarGz(t *testing.T, member, content string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: member, Mode: 0o755, Size: int64(len(content))}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.String()
}

// toolsFixture serves a fake release for every tool and platform: a curl stub copies the file keyed
// by URL out of a serve directory, and checksums.txt is rewritten to the digests of those files.
type toolsFixture struct {
	*fixture
	pins   map[string]string
	plat   string
	serve  string
	served map[string]string // asset -> content
}

func urlKey(url string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(url)
}

func newToolsFixture(t *testing.T) *toolsFixture {
	t.Helper()
	plat := hostPlatform(t)
	f := newFixture(t, "tools.sh")
	tf := &toolsFixture{
		fixture: f,
		pins:    parseEnvFile(t, filepath.Join(f.root, "install", "versions.env")),
		plat:    plat,
		serve:   filepath.Join(f.rec, "serve"),
		served:  map[string]string{},
	}
	hostOut := map[string]string{
		"kubectl":  "Client Version: v" + tf.pins["KUBECTL_VERSION"],
		"helm":     "v" + tf.pins["HELM_VERSION"] + "+gdeadbee",
		"kind":     "kind v" + tf.pins["KIND_VERSION"] + " go1 " + plat,
		"kagent":   `{"kagent_version":"` + tf.pins["KAGENT_VERSION"] + `"}`,
		"jq":       "jq-" + tf.pins["JQ_VERSION"],
		"gitleaks": tf.pins["GITLEAKS_VERSION"],
	}
	var lines []string
	for _, p := range allPlatforms {
		for _, tool := range allTools {
			asset := expectedAsset(tf.pins, tool, p)
			content := "dummy " + asset
			if p == plat {
				content = versionStub(hostOut[tool])
				switch tool {
				case "helm":
					content = tarGz(t, plat+"/helm", content)
				case "gitleaks":
					content = tarGz(t, "gitleaks", content)
				}
			}
			tf.served[asset] = content
			writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, tool, p))), content, 0o600)
			lines = append(lines, sha(content)+"  "+asset)
		}
	}
	f.write(t, "install/checksums.txt", "# fixture\n"+strings.Join(lines, "\n")+"\n")
	f.stub(t, "curl", `out=""; url=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; -*) ;; *) url="$1" ;; esac
  shift
done
key=$(printf '%s' "$url" | tr '/:' '__')
[ -f "$REC/serve/$key" ] || { echo "curl: not served: $url" >&2; exit 22; }
cp "$REC/serve/$key" "$out"`)
	for _, prereq := range []string{"docker", "go", "terraform"} {
		f.stub(t, prereq, "exit 0")
	}
	return tf
}

func (tf *toolsFixture) urls(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, c := range tf.callsTo(t, "curl") {
		fields := strings.Split(c, "\t")
		out = append(out, fields[len(fields)-1])
	}
	return out
}

func TestToolsInstall(t *testing.T) {
	tf := newToolsFixture(t)

	res := tf.run(t, "tools.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)

	var wantURLs []string
	for _, tool := range allTools {
		wantURLs = append(wantURLs, expectedURL(tf.pins, tool, tf.plat))
		info, err := os.Stat(filepath.Join(tf.root, ".bin", tool))
		require.NoError(t, err, tool)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), tool)
		out, err := exec.Command(filepath.Join(tf.root, ".bin", tool), "--version").CombinedOutput() //nolint:gosec // fixture binary
		require.NoError(t, err, tool)
		assert.NotEmpty(t, string(out), tool)
	}
	assert.Equal(t, wantURLs, tf.urls(t), "downloads exactly the six pinned URLs for this platform")

	t.Run("second run skips tools at the pinned version", func(t *testing.T) {
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Equal(t, before, len(tf.urls(t)), "no download")
		assert.Equal(t, len(allTools), strings.Count(again.stderr, "already at the pinned version"))
	})

	t.Run("a tool at another version is replaced", func(t *testing.T) {
		writeFile(t, filepath.Join(tf.root, ".bin", "kind"), versionStub("kind v0.1.0"), 0o700)
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Equal(t, before, len(tf.urls(t)), "the cached, verified download is reused")
		out, err := exec.Command(filepath.Join(tf.root, ".bin", "kind"), "version").CombinedOutput() //nolint:gosec // fixture binary
		require.NoError(t, err)
		assert.Contains(t, string(out), "v"+tf.pins["KIND_VERSION"])
	})
}

func TestToolsVerifyAll(t *testing.T) {
	tf := newToolsFixture(t)
	res := tf.run(t, "tools.sh", []string{"--verify-all"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "verified 18 assets")
	assert.NoDirExists(t, filepath.Join(tf.root, ".bin"), "verify-all installs nothing")

	var want []string
	for _, plat := range allPlatforms {
		for _, tool := range allTools {
			want = append(want, expectedURL(tf.pins, tool, plat))
		}
	}
	assert.Equal(t, want, tf.urls(t))
	assert.Empty(t, tf.callsTo(t, "docker"), "prerequisites are not needed to verify checksums")
}

func TestToolsRejectsTamperedDownload(t *testing.T) {
	tf := newToolsFixture(t)
	// kind is the third tool: kubectl and helm install, kind fails verification.
	kindURL := expectedURL(tf.pins, "kind", tf.plat)
	writeFile(t, filepath.Join(tf.serve, urlKey(kindURL)), "tampered", 0o600)

	res := tf.run(t, "tools.sh", nil)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "sha256 mismatch")
	assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "kind"))
	assert.NoFileExists(t, filepath.Join(tf.root, ".cache", "kind-"+tf.plat), "a failed verify leaves no cached file")
	assert.Empty(t, tf.callsTo(t, "kagent"))
}

func TestToolsErrors(t *testing.T) {
	t.Run("missing checksum line", func(t *testing.T) {
		tf := newToolsFixture(t)
		tf.write(t, "install/checksums.txt", "# nothing\n")
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "no checksum for kubectl-"+tf.plat)
		assert.Empty(t, tf.urls(t))
	})
	t.Run("missing prerequisite names the install command", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.stubs, "terraform")))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "terraform not found")
		assert.Contains(t, res.stderr, "brew install")
		assert.Empty(t, tf.urls(t), "nothing is downloaded")
	})
	t.Run("download failure", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.RemoveAll(tf.serve))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "download failed")
	})
	t.Run("unknown argument", func(t *testing.T) {
		tf := newToolsFixture(t)
		res := tf.run(t, "tools.sh", []string{"--nope"})
		assert.Equal(t, 2, res.code)
		assert.Contains(t, res.stderr, "usage")
	})
}

// --- hack/security.sh and the controller-auth manifests ---------------------------------------

func securityFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "security.sh")
	repo := repoRoot(t)
	copyFile(t, filepath.Join(repo, "profiles", "inference", "base", "namespace.yaml"),
		filepath.Join(f.root, "profiles", "inference", "base", "namespace.yaml"), 0o600)
	f.write(t, ".kube/config", "apiVersion: v1\n")
	f.stub(t, "kubectl", `[ -z "$KUBECTL_FAIL" ] || exit 1`)
	return f
}

func TestSecuritySh(t *testing.T) {
	f := securityFixture(t)
	res := f.run(t, "security.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, []string{
		"kubectl\tapply\t--server-side\t-f\t" + filepath.Join(f.root, "profiles", "inference", "base", "namespace.yaml"),
		"kubectl\tapply\t--server-side\t-f\t" + filepath.Join(f.root, "install", "security"),
	}, f.callsTo(t, "kubectl"), "the namespace is applied before the policies that live in it")
}

func TestSecurityShFailures(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, f *fixture)
		env        []string
		wantStderr string
		wantCalls  int
	}{
		{
			name: "no kubeconfig",
			setup: func(t *testing.T, f *fixture) {
				require.NoError(t, os.Remove(filepath.Join(f.root, ".kube", "config")))
			},
			wantStderr: "not found",
		},
		{
			name:       "no kubectl",
			setup:      func(t *testing.T, f *fixture) { require.NoError(t, os.Remove(filepath.Join(f.stubs, "kubectl"))) },
			wantStderr: "kubectl not found",
		},
		{name: "apply fails", env: []string{"KUBECTL_FAIL=1"}, wantCalls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := securityFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			res := f.run(t, "security.sh", nil, tc.env...)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Len(t, f.callsTo(t, "kubectl"), tc.wantCalls, "a failed apply stops the script")
			assert.NotContains(t, res.stderr, "applied")
		})
	}
}

func readRepoFile(t *testing.T, rel ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{repoRoot(t)}, rel...)...)) //nolint:gosec // repo file
	require.NoError(t, err)
	return string(data)
}

// TestControllerAuthIsConfigured guards the values and the committed export: the M1 hole was the
// chart default (`mode: insecure`), so both must name trusted-proxy and the TokenReview authority.
func TestControllerAuthIsConfigured(t *testing.T) {
	for _, rel := range [][]string{
		{"install", "values", "kagent.yaml"},
		{"install", "kagent-export", "values", "kagent.yaml"},
	} {
		t.Run(filepath.Join(rel...), func(t *testing.T) {
			data := readRepoFile(t, rel...)
			assert.Contains(t, data, "mode: trusted-proxy")
			assert.Contains(t, data, "authority: drydock")
			assert.NotContains(t, data, "mode: insecure")
		})
	}
}

// TestSecurityManifests checks the parts of the NetworkPolicies and the Role that carry the
// security claim, without a YAML parser: a policy that quietly widened would fail here first.
func TestSecurityManifests(t *testing.T) {
	policies := readRepoFile(t, "install", "security", "networkpolicy-kagent.yaml") +
		readRepoFile(t, "install", "security", "networkpolicy-inference.yaml")
	rbac := readRepoFile(t, "install", "security", "rbac.yaml")

	assert.Equal(t, 4, strings.Count(policies, "kind: NetworkPolicy"), "controller, ui, gateway, mock")
	for _, want := range []string{
		"name: kagent-controller", "name: kagent-ui", "name: inference-gateway", "name: mock-llm",
		"app: atenet-egress", "kubernetes.io/metadata.name: ate-system",
		"port: 8083", "port: 8080", "gateway.networking.k8s.io/gateway-name: inference-gateway",
	} {
		assert.Contains(t, policies, want)
	}
	for _, forbidden := range []string{"ipBlock", "namespaceSelector: {}", "podSelector: {}", "0.0.0.0/0"} {
		assert.NotContains(t, policies, forbidden, "a rule that admits more than the named pods")
	}
	assert.Contains(t, policies, "ingress: []", "the UI takes no in-cluster ingress")

	assert.Contains(t, rbac, "pods/portforward")
	assert.Contains(t, rbac, "serviceaccounts/token")
	assert.Contains(t, rbac, "resourceNames: [drydock-orchestrator]")
	assert.NotContains(t, rbac, `"*"`)
	assert.NotContains(t, rbac, "'*'")
	assert.NotContains(t, rbac, "kind: RoleBinding", "the Role is bound by the administrator, not to the token's own identity")
}

package hack_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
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

var allTools = []string{"kubectl", "helm", "kind", "kagent", "jq", "gitleaks", "terraform", "tflint", "golangci-lint", "shellcheck", "tofu", "tflint-ruleset-aws"}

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
	"kubeconform": true, "tofu": true, "tflint-ruleset-aws": true,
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
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", script), args...) //nolint:gosec // fixture script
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
	cmd := exec.CommandContext(t.Context(), "bash", argv...) //nolint:gosec // fixed shell wrapper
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
	data, err := os.ReadFile(filepath.Join(f.rec, "calls.log"))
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

	log, err := os.ReadFile(filepath.Join(f.rec, "calls.log"))
	require.NoError(t, err)
	assert.NotContains(t, string(log), taskToken, "no command line carries the token")

	cfg, err := os.ReadFile(filepath.Join(f.rec, "curl.stdin"))
	require.NoError(t, err)
	assert.Equal(t, `header = "Authorization: Bearer `+taskToken+`"`+"\n", string(cfg), "the token reaches curl on stdin only")

	entries, err := os.ReadDir(f.root)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(f.root, e.Name()))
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

			pidData, err := os.ReadFile(filepath.Join(f.rec, "pf.pid"))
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
			env, err := os.ReadFile(filepath.Join(f.rec, "env.log"))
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
	awsVersionsTFOK = "terraform {\n  required_version = \"~> 1.13.11\"\n  required_providers {\n" +
		"    aws = {\n      source  = \"hashicorp/aws\"\n      version = \"6.75.0\"\n    }\n  }\n}\n"
)

func TestCheckVersions(t *testing.T) {
	tests := []struct {
		name       string
		goMod      string
		dockerfile string
		tf         string
		aws        string // infra/aws/bedrock/versions.tf; empty means a consistent one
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
			name: "opentofu constraint differs", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK,
			aws:      strings.Replace(awsVersionsTFOK, "~> 1.13.11", "~> 1.12.0", 1),
			wantCode: 1, wantStderr: []string{"infra/aws/bedrock/versions.tf lacks '~> 1.13.11' (OPENTOFU_VERSION in versions.env)", "1 version mismatch"},
		},
		{
			name: "aws provider differs", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK,
			aws:      strings.Replace(awsVersionsTFOK, "6.75.0", "6.74.0", 1),
			wantCode: 1, wantStderr: []string{"infra/aws/bedrock/versions.tf lacks AWS provider version 6.75.0"},
		},
		{
			name: "every file wrong", goMod: "go 1.0.0\n", dockerfile: "FROM golang:1.0.0\n", tf: "", aws: "# nothing\n",
			wantCode: 1, wantStderr: []string{"go.mod has go", "Dockerfile has no", "lacks '~> 1.17.3'", "lacks kind provider", "lacks '~> 1.13.11'", "lacks AWS provider", "6 version mismatch"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", tc.goMod)
			f.write(t, "Dockerfile", tc.dockerfile)
			f.write(t, "terraform/kind/versions.tf", tc.tf)
			f.write(t, "infra/aws/bedrock/versions.tf", cmp.Or(tc.aws, awsVersionsTFOK))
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
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.write(t, "install/kagent-config.yaml", tc.config)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

func TestCheckVersionsKubernetes(t *testing.T) {
	// Each case appends to the fixture's copy of versions.env, so the later assignment wins.
	tests := []struct {
		name       string
		override   string
		wantCode   int
		wantStderr string
	}{
		{name: "match", wantStderr: "versions consistent"},
		{
			name:     "match with a digest-free tag",
			override: "KIND_NODE_IMAGE=kindest/node:v1.40.2\nKUBERNETES_VERSION=1.40.2\n", wantStderr: "versions consistent",
		},
		{
			name:     "mismatch",
			override: "KIND_NODE_IMAGE=kindest/node:v1.40.2@sha256:abc\nKUBERNETES_VERSION=1.40.1\n",
			wantCode: 1, wantStderr: "KUBERNETES_VERSION '1.40.1' differs from the version '1.40.2' in KIND_NODE_IMAGE",
		},
		{
			name:     "a longer patch number is not a match",
			override: "KIND_NODE_IMAGE=kindest/node:v1.40.20@sha256:abc\nKUBERNETES_VERSION=1.40.2\n",
			wantCode: 1, wantStderr: "differs from the version '1.40.20'",
		},
		{
			name: "KUBERNETES_VERSION is unset", override: "unset KUBERNETES_VERSION\n",
			wantCode: 1, wantStderr: "KUBERNETES_VERSION '<unset>' differs",
		},
		{
			name: "KIND_NODE_IMAGE has no version tag", override: "KIND_NODE_IMAGE=kindest/node@sha256:abc\n",
			wantCode: 1, wantStderr: "KIND_NODE_IMAGE 'kindest/node@sha256:abc' has no tag vX.Y.Z",
		},
		{
			name: "KIND_NODE_IMAGE is unset", override: "unset KIND_NODE_IMAGE\n",
			wantCode: 1, wantStderr: "KIND_NODE_IMAGE '<unset>' has no tag vX.Y.Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "terraform/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			path := filepath.Join(f.root, "install", "versions.env")
			base, err := os.ReadFile(path) //nolint:gosec // temp dir
			require.NoError(t, err)
			f.write(t, "install/versions.env", string(base)+tc.override)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

// binStub writes an executable .bin/NAME that prints out, as the real tool's version command does.
func (f *fixture) binStub(t *testing.T, name, out string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, ".bin", name), "#!/bin/sh\ncat <<'EOF'\n"+out+"\nEOF\n", 0o700)
}

func TestCheckVersionsBinTools(t *testing.T) {
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	version := map[string]string{
		"terraform": pins["TERRAFORM_VERSION"], "tflint": pins["TFLINT_VERSION"],
		"golangci-lint": pins["GOLANGCI_LINT_VERSION"], "shellcheck": pins["SHELLCHECK_VERSION"],
		"tofu": pins["OPENTOFU_VERSION"],
	}
	// Each tool's real version output, with the version substituted.
	output := map[string]string{
		"terraform":     "Terraform v%s\non test_arch",
		"tflint":        "TFLint version %s\n+ ruleset.terraform (0.1.0-bundled)",
		"golangci-lint": "golangci-lint has version %s built with go1 from abc on 2026-01-01",
		"shellcheck":    "ShellCheck - shell script analysis tool\nversion: %s\nlicense: GNU GPL, version 3",
		"tofu":          "OpenTofu v%s\non test_arch",
	}
	tools := []string{"terraform", "tflint", "golangci-lint", "shellcheck", "tofu"}
	envVar := map[string]string{
		"terraform": "TERRAFORM_VERSION", "tflint": "TFLINT_VERSION",
		"golangci-lint": "GOLANGCI_LINT_VERSION", "shellcheck": "SHELLCHECK_VERSION", "tofu": "OPENTOFU_VERSION",
	}
	setup := func(t *testing.T, versions map[string]string) *fixture {
		t.Helper()
		f := newFixture(t, "check-versions.sh")
		f.write(t, "go.mod", goModOK)
		f.write(t, "Dockerfile", dockerfileOK)
		f.write(t, "terraform/kind/versions.tf", versionsTFOK)
		f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
		for tool, v := range versions {
			f.binStub(t, tool, strings.Replace(output[tool], "%s", v, 1))
		}
		return f
	}

	t.Run("all at the pins", func(t *testing.T) {
		res := setup(t, version).run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "versions consistent")
	})
	t.Run("absent tools are left to lint-prereqs", func(t *testing.T) {
		res := setup(t, nil).run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
	})
	t.Run("host tools are not consulted", func(t *testing.T) {
		f := setup(t, nil)
		f.stub(t, "terraform", "echo 'Terraform v1.0.0'")
		f.stub(t, "tflint", "echo 'TFLint version 0.1.0'")
		f.stub(t, "tofu", "echo 'OpenTofu v1.0.0'")
		res := f.run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.callsTo(t, "terraform"))
		assert.Empty(t, f.callsTo(t, "tflint"))
		assert.Empty(t, f.callsTo(t, "tofu"))
	})
	for _, tool := range tools {
		t.Run(tool+" at another version", func(t *testing.T) {
			stale := map[string]string{}
			for k, v := range version {
				stale[k] = v
			}
			stale[tool] = "0.0.1"
			res := setup(t, stale).run(t, "check-versions.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, ".bin/"+tool+" is '0.0.1', need "+version[tool]+" ("+envVar[tool]+" in versions.env); run: make tools")
			assert.Contains(t, res.stderr, "1 version mismatch")
		})
		t.Run(tool+" prints nothing readable", func(t *testing.T) {
			f := setup(t, nil)
			writeFile(t, filepath.Join(f.root, ".bin", tool), "#!/bin/sh\nexit 1\n", 0o700)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, ".bin/"+tool+" is '<unreadable>'")
		})
	}
	t.Run("terraform newer than the pin is also stale", func(t *testing.T) {
		newer := map[string]string{"terraform": "99.0.0"}
		res := setup(t, newer).run(t, "check-versions.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, ".bin/terraform is '99.0.0'")
	})
	t.Run("every tool stale", func(t *testing.T) {
		all := map[string]string{}
		for _, tool := range tools {
			all[tool] = "0.0.1"
		}
		res := setup(t, all).run(t, "check-versions.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "5 version mismatch")
	})
}

func TestCheckVersionsMissingFiles(t *testing.T) {
	f := newFixture(t, "check-versions.sh")
	res := f.run(t, "check-versions.sh", nil)
	assert.Equal(t, 1, res.code)
	for _, s := range []string{"go.mod is missing", "Dockerfile is missing", "terraform/kind/versions.tf is missing", "infra/aws/bedrock/versions.tf is missing", "4 version mismatch"} {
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
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
			},
			wantCode:   1,
			wantStdout: []string{"-helm upgrade kagent --version 1.0.1", "+helm upgrade kagent --version 1.0.2"},
			wantStderr: "drifted",
		},
		{
			name: "new file in export",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, "install", "kagent-export", "values", "kagent.yaml")))
			},
			wantCode:   1,
			wantStderr: "drifted",
		},
		{
			name: "no committed export",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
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
			env, err := os.ReadFile(filepath.Join(f.rec, "env.log"))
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

	got, err := os.ReadFile(filepath.Join(f.root, "install", "kagent-export", "install.sh"))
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
	case "terraform":
		return "terraform_" + v["TERRAFORM_VERSION"] + "_" + os + "_" + arch + ".zip"
	case "tflint":
		return "tflint_" + os + "_" + arch + ".zip"
	case "tofu":
		return "tofu_" + v["OPENTOFU_VERSION"] + "_" + os + "_" + arch + ".zip"
	case "tflint-ruleset-aws":
		return "tflint-ruleset-aws_" + os + "_" + arch + ".zip"
	case "golangci-lint":
		return "golangci-lint-" + v["GOLANGCI_LINT_VERSION"] + "-" + plat + ".tar.gz"
	case "shellcheck":
		arch = map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[arch]
		return "shellcheck-v" + v["SHELLCHECK_VERSION"] + "." + os + "." + arch + ".tar.gz"
	default: // gitleaks
		if arch == "amd64" {
			arch = "x64"
		}
		return "gitleaks_" + v["GITLEAKS_VERSION"] + "_" + os + "_" + arch + ".tar.gz"
	}
}

// expectedMember is the archive member tools.sh installs, empty for a bare binary.
func expectedMember(v map[string]string, tool, plat string) string {
	switch tool {
	case "helm":
		return plat + "/helm"
	case "gitleaks":
		return "gitleaks"
	case "terraform", "tflint", "tofu", "tflint-ruleset-aws":
		return tool
	case "golangci-lint":
		return "golangci-lint-" + v["GOLANGCI_LINT_VERSION"] + "-" + plat + "/golangci-lint"
	case "shellcheck":
		return "shellcheck-v" + v["SHELLCHECK_VERSION"] + "/shellcheck"
	}
	return ""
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
	case "terraform":
		return "https://releases.hashicorp.com/terraform/" + v["TERRAFORM_VERSION"] + "/" + asset
	case "tflint":
		return "https://github.com/terraform-linters/tflint/releases/download/v" + v["TFLINT_VERSION"] + "/" + asset
	case "tofu":
		return "https://github.com/opentofu/opentofu/releases/download/v" + v["OPENTOFU_VERSION"] + "/" + asset
	case "tflint-ruleset-aws":
		return "https://github.com/terraform-linters/tflint-ruleset-aws/releases/download/v" + v["TFLINT_AWS_RULESET_VERSION"] + "/" + asset
	case "golangci-lint":
		return "https://github.com/golangci/golangci-lint/releases/download/v" + v["GOLANGCI_LINT_VERSION"] + "/" + asset
	case "shellcheck":
		return "https://github.com/koalaman/shellcheck/releases/download/v" + v["SHELLCHECK_VERSION"] + "/" + asset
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
	assert.Equal(t, want, got, "exactly the 36 assets for twelve tools on three platforms")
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

func zipFile(t *testing.T, member, content string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: member, Method: zip.Deflate})
	require.NoError(t, err)
	_, err = w.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.String()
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

		"terraform":     "Terraform v" + tf.pins["TERRAFORM_VERSION"],
		"tflint":        "TFLint version " + tf.pins["TFLINT_VERSION"],
		"golangci-lint": "golangci-lint has version " + tf.pins["GOLANGCI_LINT_VERSION"] + " built with go1 from abc on today",
		"shellcheck":    "version: " + tf.pins["SHELLCHECK_VERSION"],
		"tofu":          "OpenTofu v" + tf.pins["OPENTOFU_VERSION"],
		// A tflint plugin cannot report a version; tools.sh records one beside it.
		"tflint-ruleset-aws": "This binary is a plugin",
	}
	var lines []string
	for _, p := range allPlatforms {
		for _, tool := range allTools {
			asset := expectedAsset(tf.pins, tool, p)
			content := "dummy " + asset
			if p == plat {
				content = versionStub(hostOut[tool])
				switch member := expectedMember(tf.pins, tool, plat); {
				case strings.HasSuffix(asset, ".zip"):
					content = zipFile(t, member, content)
				case member != "":
					content = tarGz(t, member, content)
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
	for _, prereq := range []string{"docker", "go"} {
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
		out, err := exec.CommandContext(t.Context(), filepath.Join(tf.root, ".bin", tool), "--version").CombinedOutput() //nolint:gosec // fixture binary
		require.NoError(t, err, tool)
		assert.NotEmpty(t, string(out), tool)
	}
	assert.Equal(t, wantURLs, tf.urls(t), "downloads exactly the twelve pinned URLs for this platform")

	t.Run("second run skips tools at the pinned version", func(t *testing.T) {
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Len(t, tf.urls(t), before, "no download")
		assert.Equal(t, len(allTools), strings.Count(again.stderr, "already at the pinned version"))
	})

	t.Run("a tool at another version is replaced", func(t *testing.T) {
		writeFile(t, filepath.Join(tf.root, ".bin", "kind"), versionStub("kind v0.1.0"), 0o700)
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Len(t, tf.urls(t), before, "the cached, verified download is reused")
		out, err := exec.CommandContext(t.Context(), filepath.Join(tf.root, ".bin", "kind"), "version").CombinedOutput() //nolint:gosec // fixture binary
		require.NoError(t, err)
		assert.Contains(t, string(out), "v"+tf.pins["KIND_VERSION"])
	})
}

// newLintTools are the tools added to tools.sh for CI parity: two zip archives, two tarballs.
var newLintTools = []string{"terraform", "tflint", "golangci-lint", "shellcheck"}

// awsTools are the two tools that BR6 added for the AWS module, both zip archives.
var awsTools = []string{"tofu", "tflint-ruleset-aws"}

// pinVar names the versions.env key that pins tool when it is not the upper-cased tool name.
func pinVar(tool string) string {
	switch tool {
	case "tofu":
		return "OPENTOFU_VERSION"
	case "tflint-ruleset-aws":
		return "TFLINT_AWS_RULESET_VERSION"
	}
	return strings.ToUpper(strings.ReplaceAll(tool, "-", "_")) + "_VERSION"
}

func TestToolsInstallsLintTools(t *testing.T) {
	tf := newToolsFixture(t)
	res := tf.run(t, "tools.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	require.NoFileExists(t, filepath.Join(tf.stubs, "terraform"), "no host terraform is provided")

	for _, tool := range append(slices.Clone(newLintTools), awsTools...) {
		t.Run(tool+" is installed and verified", func(t *testing.T) {
			info, err := os.Stat(filepath.Join(tf.root, ".bin", tool))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
			assert.Contains(t, tf.urls(t), expectedURL(tf.pins, tool, tf.plat))
		})
		if tool == "tflint-ruleset-aws" {
			continue // reports no version; TestToolsRulesetStamp covers it
		}
		t.Run(tool+" at another version is replaced", func(t *testing.T) {
			writeFile(t, filepath.Join(tf.root, ".bin", tool), versionStub("0.0.1"), 0o700)
			again := tf.run(t, "tools.sh", nil)
			require.Equal(t, 0, again.code, again.stderr)
			out, err := exec.CommandContext(t.Context(), filepath.Join(tf.root, ".bin", tool), "--version").CombinedOutput() //nolint:gosec // fixture binary
			require.NoError(t, err)
			assert.Contains(t, string(out), tf.pins[pinVar(tool)])
		})
	}
}

// TestToolsRulesetStamp covers the ruleset, which is a tflint plugin and cannot print its version:
// tools.sh leaves a stamp, and a missing or different stamp means a reinstall.
func TestToolsRulesetStamp(t *testing.T) {
	stamp := func(tf *toolsFixture) string { return filepath.Join(tf.root, ".bin", ".tflint-ruleset-aws.version") }
	rulesetURL := func(tf *toolsFixture) string { return expectedURL(tf.pins, "tflint-ruleset-aws", tf.plat) }
	count := func(tf *toolsFixture) int {
		n := 0
		for _, u := range tf.urls(t) {
			if u == rulesetURL(tf) {
				n++
			}
		}
		return n
	}

	tf := newToolsFixture(t)
	require.Equal(t, 0, tf.run(t, "tools.sh", nil).code)
	data, err := os.ReadFile(stamp(tf))
	require.NoError(t, err)
	assert.Equal(t, "tflint-ruleset-aws "+tf.pins["TFLINT_AWS_RULESET_VERSION"]+"\n", string(data))
	require.Equal(t, 1, count(tf))

	t.Run("an unchanged stamp skips the tool", func(t *testing.T) {
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "tflint-ruleset-aws already at the pinned version")
		assert.Equal(t, 1, count(tf), "no second download")
	})
	t.Run("a stamp for another version reinstalls", func(t *testing.T) {
		writeFile(t, stamp(tf), "tflint-ruleset-aws 0.0.1\n", 0o600)
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "installed tflint-ruleset-aws")
		data, err := os.ReadFile(stamp(tf))
		require.NoError(t, err)
		assert.Contains(t, string(data), tf.pins["TFLINT_AWS_RULESET_VERSION"])
	})
	t.Run("no stamp reinstalls", func(t *testing.T) {
		require.NoError(t, os.Remove(stamp(tf)))
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "installed tflint-ruleset-aws")
		assert.FileExists(t, stamp(tf))
	})
}

func TestToolsRejectsTamperedLintTool(t *testing.T) {
	for _, tool := range append(slices.Clone(newLintTools), awsTools...) {
		t.Run(tool, func(t *testing.T) {
			tf := newToolsFixture(t)
			writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, tool, tf.plat))), "tampered", 0o600)
			res := tf.run(t, "tools.sh", nil)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "sha256 mismatch")
			assert.NoFileExists(t, filepath.Join(tf.root, ".bin", tool))
		})
	}
}

func TestToolsArchiveErrors(t *testing.T) {
	t.Run("zip without the expected member", func(t *testing.T) {
		tf := newToolsFixture(t)
		content := zipFile(t, "LICENSE.txt", "no binary here")
		asset := expectedAsset(tf.pins, "terraform", tf.plat)
		writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, "terraform", tf.plat))), content, 0o600)
		tf.write(t, "install/checksums.txt", replaceDigest(t, tf, asset, sha(content)))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "could not extract terraform from")
		assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "terraform"))
	})
	t.Run("unzip missing names the install command", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.sys, "unzip")))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "unzip not found")
		assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "terraform"))
	})
}

// replaceDigest returns the fixture's checksums.txt with the digest of asset replaced.
func replaceDigest(t *testing.T, tf *toolsFixture, asset, digest string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tf.root, "install", "checksums.txt"))
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.HasSuffix(line, "  "+asset) {
			line = digest + "  " + asset
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestToolsVerifyAll(t *testing.T) {
	tf := newToolsFixture(t)
	res := tf.run(t, "tools.sh", []string{"--verify-all"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "verified 36 assets")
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
		require.NoError(t, os.Remove(filepath.Join(tf.stubs, "docker")))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "docker not found")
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

// --- the controller-auth configuration ---------------------------------------------------------

func readRepoFile(t *testing.T, rel ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{repoRoot(t)}, rel...)...))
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

// --- Makefile targets and hack/ci-prep.sh ------------------------------------------------------

// makeFixture is a fixture whose root holds a copy of the Makefile, so make runs there with .bin,
// the stubs and the fixture's own CURDIR.
func makeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "ci-prep.sh", "diag.sh", "aws.sh")
	copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
	return f
}

func (f *fixture) make(t *testing.T, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "make", args...) //nolint:gosec // fixed tool, test arguments
	cmd.Dir = f.root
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
		t.Fatalf("make %v: %v", args, err)
	}
	return res
}

// binRecorder writes an executable .bin/NAME that records its argv, like fixture.stub does for PATH.
func (f *fixture) binRecorder(t *testing.T, name string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, ".bin", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
}

var lintPrereqTools = []string{"golangci-lint", "shellcheck", "tflint", "terraform", "tofu", "helm", "gitleaks"}

func TestMakeLintPrereqs(t *testing.T) {
	t.Run("all pinned tools present", func(t *testing.T) {
		f := makeFixture(t)
		for _, tool := range lintPrereqTools {
			f.binRecorder(t, tool)
		}
		res := f.make(t, "lint-prereqs")
		assert.Equal(t, 0, res.code, res.stderr)
	})
	for _, missing := range lintPrereqTools {
		t.Run(missing+" missing", func(t *testing.T) {
			f := makeFixture(t)
			for _, tool := range lintPrereqTools {
				if tool != missing {
					f.binRecorder(t, tool)
				}
			}
			res := f.make(t, "lint-prereqs")
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "missing tool: "+missing+"; install: run make tools")
		})
	}
	t.Run("a host tool does not stand in for .bin", func(t *testing.T) {
		f := makeFixture(t)
		for _, tool := range lintPrereqTools {
			if tool != "shellcheck" {
				f.binRecorder(t, tool)
			}
		}
		f.stub(t, "shellcheck", "exit 0")
		res := f.make(t, "lint-prereqs")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "missing tool: shellcheck")
	})
}

func TestMakeDryRunTargets(t *testing.T) {
	tests := []struct {
		target string
		want   []string
	}{
		{"fmt", []string{"golangci-lint fmt"}},
		{"diag", []string{"hack/diag.sh"}},
		{"ci-prep", []string{"hack/ci-prep.sh"}},
		{"lint", []string{"golangci-lint run", "hack/aws.sh lint", "hack/lint-chart.sh"}},
		{"test", []string{"hack/aws.sh test", "go test -race"}},
		{"aws-plan", []string{"hack/aws.sh plan"}},
		{"aws-up", []string{"hack/aws.sh up"}},
		{"aws-down", []string{"hack/aws.sh down"}},
		{"drift", []string{"hack/drift.sh", "hack/crd-schemas.sh", "hack/check-images.sh"}},
	}
	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			res := makeFixture(t).make(t, "-n", tc.target)
			require.Equal(t, 0, res.code, res.stderr)
			last := -1
			for _, w := range tc.want {
				idx := strings.Index(res.stdout, w)
				if assert.GreaterOrEqual(t, idx, 0, "%q is missing from the recipe", w) {
					assert.Greater(t, idx, last, "%q runs out of order", w)
					last = idx
				}
			}
			assert.NotContains(t, res.stdout, "helm lint", "chart linting lives in hack/lint-chart.sh")
		})
	}
}

func TestMakeDown(t *testing.T) {
	t.Run("without .bin/terraform no cluster exists: skip destroy, still remove the registry", func(t *testing.T) {
		f := makeFixture(t)
		f.stub(t, "terraform", "exit 1")
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, ".bin/terraform is absent")
		assert.Empty(t, f.callsTo(t, "terraform"), "neither host nor .bin terraform runs")
		assert.Contains(t, f.callsTo(t, "docker"), "docker\trm\t-f\tdrydock-registry")
	})
	t.Run("with .bin/terraform it initialises, destroys and removes the registry", func(t *testing.T) {
		f := makeFixture(t)
		f.binRecorder(t, "terraform")
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.Equal(t, 0, res.code, res.stderr)
		calls := f.callsTo(t, "terraform")
		require.Len(t, calls, 2)
		assert.Contains(t, calls[0], "init")
		assert.Contains(t, calls[1], "destroy\t-input=false\t-auto-approve")
		assert.Contains(t, f.callsTo(t, "docker"), "docker\trm\t-f\tdrydock-registry")
	})
	t.Run("a failing destroy fails make down", func(t *testing.T) {
		f := makeFixture(t)
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"), "#!/bin/sh\n[ \"$2\" = destroy ] && exit 1\nexit 0\n", 0o700)
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.NotEqual(t, 0, res.code)
	})
}

func TestCIPrep(t *testing.T) {
	stubs := func(t *testing.T, uname string) *fixture {
		t.Helper()
		f := makeFixture(t)
		f.stub(t, "uname", "echo "+uname)
		for _, name := range []string{"df", "nproc", "free"} {
			f.stub(t, name, "exit 0")
		}
		f.stub(t, "sudo", "exit 0")
		return f
	}

	t.Run("refuses without CI=true", func(t *testing.T) {
		for _, extra := range [][]string{nil, {"CI=false"}, {"CI=1"}} {
			f := stubs(t, "Linux")
			res := f.run(t, "ci-prep.sh", nil, extra...)
			assert.NotEqual(t, 0, res.code, extra)
			assert.Contains(t, res.stderr, "refusing to run outside CI")
			assert.Empty(t, f.callsTo(t, "sudo"), "nothing is touched")
		}
	})
	t.Run("refuses on a platform other than Linux", func(t *testing.T) {
		f := stubs(t, "Darwin")
		res := f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "Linux runners only")
		assert.Empty(t, f.callsTo(t, "sudo"))
	})
	t.Run("on a CI Linux runner it prepares the disk and the sysctl", func(t *testing.T) {
		f := stubs(t, "Linux")
		res := f.run(t, "ci-prep.sh", nil, "CI=true")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{
			"sudo\trm\t-rf\t/usr/share/dotnet\t/opt/ghc\t/usr/local/lib/android\t/opt/hostedtoolcache/CodeQL",
			"sudo\tsysctl\t-w\tkernel.apparmor_restrict_unprivileged_userns=0",
		}, f.callsTo(t, "sudo"))
		assert.Len(t, f.callsTo(t, "df"), 2, "disk is reported before and after")
		assert.Len(t, f.callsTo(t, "nproc"), 1)
		assert.Len(t, f.callsTo(t, "free"), 1)
	})
	t.Run("an unsupported sysctl is tolerated, a failed cleanup is not", func(t *testing.T) {
		f := stubs(t, "Linux")
		f.stub(t, "sudo", `[ "$1" = sysctl ] && exit 1; exit 0`)
		res := f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.Equal(t, 0, res.code, res.stderr)

		f = stubs(t, "Linux")
		f.stub(t, "sudo", `[ "$1" = rm ] && exit 1; exit 0`)
		res = f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.NotEqual(t, 0, res.code)
	})
}

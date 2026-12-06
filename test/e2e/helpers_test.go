//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

const (
	nsInference = "drydock-inference"
	nsKagent    = "kagent"
	markerFmt   = "DRYDOCK-MOCK-OK model=%s"
)

// models is the allow-list: the three IDs every profile serves, exactly as written.
var models = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}

// cmdResult is the outcome of a finished command; code is -1 when it never started or timed out.
type cmdResult struct {
	stdout string
	stderr string
	code   int
}

func (r cmdResult) combined() string { return r.stdout + r.stderr }

var diagOnce sync.Once

// repoRoot returns the directory holding go.mod, so the tests run from any working directory.
func repoRoot(t testing.TB) string {
	t.Helper()
	root, err := findRoot()
	require.NoError(t, err)
	return root
}

// cmdEnv returns the environment every command runs in: the repo's .bin first on PATH and the
// repo-local kubeconfig, never the host's. Names in drop are removed from the inherited env.
func cmdEnv(t testing.TB, drop ...string) []string {
	t.Helper()
	env := baseEnv(repoRoot(t))
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(drop, name) {
			out = append(out, kv)
		}
	}
	return out
}

// runIn runs a command from the repo root with a timeout and returns its outcome. A non-zero exit
// is reported in the result, not as a test failure.
func runIn(t testing.TB, timeout time.Duration, env []string, stdin string, name string, args ...string) cmdResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed tool names from the test code
	cmd.Dir = repoRoot(t)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err := cmd.Run()
	res := cmdResult{stdout: stdout.String(), stderr: stderr.String()}
	switch {
	case err == nil:
	case ctx.Err() != nil:
		res.code = -1
		res.stderr += fmt.Sprintf("\ntimed out after %s: %s %s", timeout, name, strings.Join(args, " "))
	default:
		res.code = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.code = exitErr.ExitCode()
		} else {
			res.stderr += "\n" + err.Error()
		}
	}
	return res
}

// run runs a command with the standard environment.
func run(t testing.TB, timeout time.Duration, name string, args ...string) cmdResult {
	t.Helper()
	return runIn(t, timeout, cmdEnv(t), "", name, args...)
}

// kubectl runs kubectl and requires success.
func kubectl(t testing.TB, args ...string) string {
	t.Helper()
	res := run(t, 2*time.Minute, "kubectl", args...)
	require.Equal(t, 0, res.code, "kubectl %s\nstdout: %s\nstderr: %s", strings.Join(args, " "), res.stdout, res.stderr)
	return res.stdout
}

// helm runs helm and requires success.
func helm(t testing.TB, args ...string) string {
	t.Helper()
	res := run(t, 5*time.Minute, "helm", args...)
	require.Equal(t, 0, res.code, "helm %s\nstdout: %s\nstderr: %s", strings.Join(args, " "), res.stdout, res.stderr)
	return res.stdout
}

// logDiagOnce prints hack/diag.sh output the first time a test fails, so the log is not repeated.
func logDiagOnce(t *testing.T) {
	t.Helper()
	if !t.Failed() {
		return
	}
	diagOnce.Do(func() {
		res := run(t, 3*time.Minute, filepath.Join(repoRoot(t), "hack", "diag.sh"))
		t.Logf("hack/diag.sh output:\n%s", res.combined())
	})
}

// failDiag registers a cleanup that dumps diagnostics when the test fails.
func failDiag(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { logDiagOnce(t) })
}

// restoreMockProfile registers a cleanup that puts the mock profile back whatever the test did.
func restoreMockProfile(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		res := run(t, 6*time.Minute, filepath.Join(repoRoot(t), "hack", "profile.sh"), "mock")
		if res.code != 0 {
			t.Errorf("restoring the mock profile failed (exit %d):\n%s", res.code, res.combined())
		}
	})
}

// generation returns metadata.generation of a resource, for the "agents never change" checks.
func generation(t testing.TB, namespace, resource string) string {
	t.Helper()
	return strings.TrimSpace(kubectl(t, "-n", namespace, "get", resource, "-o", "jsonpath={.metadata.generation}"))
}

// generations maps "kind/name" to its generation for every named resource.
func generations(t testing.TB, namespace string, resources []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(resources))
	for _, r := range resources {
		out[r] = generation(t, namespace, r)
	}
	return out
}

func modelResources(kind string) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, kind+"/"+m)
	}
	return out
}

// kagentResources are the resources whose generation must never change during the suite.
func kagentResources() []string {
	return append(modelResources("modelconfig.api.kagent.dev"), "agent.api.kagent.dev/sample")
}

// eventually polls fn until it returns true or the timeout passes.
func eventually(t testing.TB, timeout, every time.Duration, what string, fn func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for {
		ok, detail := fn()
		if ok {
			return
		}
		last = detail
		if time.Now().After(deadline) {
			require.Failf(t, "timed out", "%s after %s; last: %s", what, timeout, last)
		}
		time.Sleep(every)
	}
}

// jsonPath runs kubectl get with a jsonpath and returns the trimmed output, empty on error.
func jsonPath(t testing.TB, namespace, resource, path string) string {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", namespace, "get", resource, "-o", "jsonpath="+path)
	if res.code != 0 {
		return ""
	}
	return strings.TrimSpace(res.stdout)
}

// mockBaseURL is where every model points under the mock profile.
const mockBaseURL = "http://mock-llm.drydock-inference.svc.cluster.local:8080/v1"

// assertModelsPointAtMock requires spec.baseURL of every AgentgatewayModel to be the mock's.
func assertModelsPointAtMock(t testing.TB) {
	t.Helper()
	for _, m := range models {
		assert.Equal(t, mockBaseURL, jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.baseURL}"), "model %s", m)
	}
}

// waitModelsAccepted waits until every AgentgatewayModel reports Accepted and ResolvedRefs.
func waitModelsAccepted(t testing.TB) {
	t.Helper()
	eventually(t, 2*time.Minute, 2*time.Second, "AgentgatewayModels accepted", func() (bool, string) {
		for _, m := range models {
			for _, cond := range []string{"Accepted", "ResolvedRefs"} {
				path := fmt.Sprintf("{.status.parents[*].conditions[?(@.type=='%s')].status}", cond)
				if got := jsonPath(t, nsInference, "agentgatewaymodel/"+m, path); got != "True" {
					return false, fmt.Sprintf("%s %s=%q", m, cond, got)
				}
			}
		}
		return true, ""
	})
}

// mustJSON marshals v or fails the test.
func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// mockRoot is the in-cluster mock without a path: where a Bedrock model points under the fixture.
const mockRoot = e2eguard.MockRoot

// awsCreds is a generated, synthetic AWS session credential. It is random per run, never a real
// value, and exists only in this process and the cluster Secret the scripts write.
type awsCreds struct {
	accessKeyID, secretKey, sessionToken string
}

func randHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func newAWSCreds(t testing.TB) awsCreds {
	t.Helper()
	return awsCreds{
		accessKeyID:  "E2E" + strings.ToUpper(randHex(t, 8)),
		secretKey:    randHex(t, 20),
		sessionToken: randHex(t, 32),
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// awsEnv is the environment for the profile and credential scripts. The host's own AWS variables
// are dropped, so a developer's real credential can never reach the cluster from this suite. A nil
// c leaves the three credential variables unset.
func awsEnv(t testing.TB, valuesPath string, c *awsCreds) []string {
	t.Helper()
	env := cmdEnv(t, "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_CREDENTIAL_EXPIRATION", "AWS_PROFILE", "DRYDOCK_VALUES", "DRYDOCK_LIVE")
	env = append(env, "DRYDOCK_VALUES="+valuesPath)
	if c != nil {
		env = append(env, "AWS_ACCESS_KEY_ID="+c.accessKeyID, "AWS_SECRET_ACCESS_KEY="+c.secretKey,
			"AWS_SESSION_TOKEN="+c.sessionToken)
	}
	return env
}

// bedrockLast is the mock's record of the most recent accepted Bedrock request: the credential
// scope and sha256 hashes, never a credential.
type bedrockLast struct {
	Region             string `json:"region"`
	Service            string `json:"service"`
	AccessKeySHA256    string `json:"access_key_sha256"`
	SessionTokenSHA256 string `json:"session_token_sha256"`
}

// bedrockStats is the "bedrock" object of GET /stats. The mock leaves it out until the route is
// used, which readBedrock reads as zero.
type bedrockStats struct {
	Messages int            `json:"messages"`
	Streamed int            `json:"streamed"`
	Rejected int            `json:"rejected"`
	Models   map[string]int `json:"models"`
	Last     *bedrockLast   `json:"last"`
}

// readBedrock returns the chat completions counters and the Bedrock counters from one /stats read.
func readBedrock(t testing.TB) (mockStats, bedrockStats) {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		mockStats
		Bedrock *bedrockStats `json:"bedrock"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	if doc.Models == nil {
		doc.Models = map[string]int{}
	}
	b := bedrockStats{}
	if doc.Bedrock != nil {
		b = *doc.Bedrock
	}
	if b.Models == nil {
		b.Models = map[string]int{}
	}
	return doc.mockStats, b
}

// messages posts one Anthropic Messages request to the gateway.
func messages(t testing.TB, model string, stream bool) (int, string) {
	t.Helper()
	req := map[string]any{
		"model":      model,
		"max_tokens": 16,
		"messages":   []map[string]string{{"role": "user", "content": "say hello"}},
	}
	if stream {
		req["stream"] = true
	}
	res := send(t, http.MethodPost, serviceURL("inference-gateway", "/v1/messages"), "",
		map[string]string{"Content-Type": "application/json", "Anthropic-Version": "2023-06-01"}, string(mustJSON(t, req)))
	return res.status, res.body
}

// messagesContent extracts the assistant text from a Messages reply or its SSE stream.
func messagesContent(t testing.TB, body string, stream bool) string {
	t.Helper()
	if !stream {
		var r struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &r), body)
		require.NotEmpty(t, r.Content, body)
		var sb strings.Builder
		for _, c := range r.Content {
			sb.WriteString(c.Text)
		}
		return sb.String()
	}
	var sb strings.Builder
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var ev struct {
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &ev), data)
		sb.WriteString(ev.Delta.Text)
	}
	return sb.String()
}

// gatewayPods describes the gateway's data-plane pods by UID and container restart counts, so two
// reads are equal only if no pod was replaced or restarted between them.
func gatewayPods(t testing.TB) string {
	t.Helper()
	return kubectl(t, "-n", nsInference, "get", "pods", "-l", "gateway.networking.k8s.io/gateway-name=inference-gateway",
		"-o", `jsonpath={range .items[*]}{.metadata.uid}{"/"}{range .status.containerStatuses[*]}{.restartCount}{","}{end}{"\n"}{end}`)
}

// restoreAfterBedrock registers a cleanup that returns the cluster to the mock profile after a test
// that installed the bedrock one: the profile script, then one reset so the fixture's values leave
// the release (profile.sh keeps values it does not own), then the Secret goes.
func restoreAfterBedrock(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		root := repoRoot(t)
		if res := run(t, 6*time.Minute, filepath.Join(root, "hack", "profile.sh"), "mock"); res.code != 0 {
			t.Errorf("restoring the mock profile failed (exit %d):\n%s", res.code, res.combined())
		}
		args := append([]string{"upgrade", release, chartPath(t), "--reset-values", "-f", overlayPath(t, "mock")}, installFlags()...)
		if res := run(t, 5*time.Minute, "helm", args...); res.code != 0 {
			t.Errorf("resetting the release values failed (exit %d):\n%s", res.code, res.combined())
		}
		if res := run(t, 2*time.Minute, "kubectl", "-n", nsInference, "delete", "--ignore-not-found",
			"secret/bedrock-credentials"); res.code != 0 {
			t.Errorf("deleting the Secret failed (exit %d):\n%s", res.code, res.combined())
		}
		waitGatewayMock(t)
		assertModelsPointAtMock(t)
		assertKagentUnchanged(t)
	})
}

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
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
	"github.com/HMetcalfeW/drydock/internal/mockllm"
)

const (
	nsInference = "drydock-inference"
	nsKagent    = "kagent"
	markerFmt   = "DRYDOCK-MOCK-OK model=%s"
)

// models is the allow-list: the three IDs every profile serves, exactly as written.
var models = []string{"claude-opus-5-6", "claude-sonnet-5-5", "claude-haiku-5-5"}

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

func run(t testing.TB, timeout time.Duration, name string, args ...string) cmdResult {
	t.Helper()
	return runIn(t, timeout, cmdEnv(t), "", name, args...)
}

func kubectl(t testing.TB, args ...string) string {
	t.Helper()
	res := run(t, 2*time.Minute, "kubectl", args...)
	require.Equal(t, 0, res.code, "kubectl %s\nstdout: %s\nstderr: %s", strings.Join(args, " "), res.stdout, res.stderr)
	return res.stdout
}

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

func failDiag(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { logDiagOnce(t) })
}

func restoreMockProfile(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		res := runProfile(t, 6*time.Minute, mockEnv(t), "mock")
		if res.code != 0 {
			t.Errorf("restoring the mock profile failed (exit %d):\n%s", res.code, res.combined())
		}
	})
}

const (
	// ciFixtureEnv names the values file of the private orchestration gateway that hack/orchestration-kind.sh
	// installs in CI. While it is set, the CI fixture is active: its personas are part of the release.
	ciFixtureEnv = "DRYDOCK_E2E_ORCHESTRATION_VALUES"
	// valuesEnv is the variable that hands hack/profile.sh its deployment files.
	valuesEnv = "DRYDOCK_VALUES"
)

// ciPersonas are the personas hack/orchestration-kind.sh installs: charts/drydock/personas/<name>.yaml for each.
// security-review is not among them: that script does not install it, though its own binding is now a Claude name
// that the mock serves. The OpenRouter run installs it by hand, rebound to an OpenRouter model, and installs
// security-audit-max, which needs one.
var ciPersonas = []string{"review", "triage", "security-verify"}

func ciFixtureActive() bool { return os.Getenv(ciFixtureEnv) != "" }

// runProfile is the one way the suite runs hack/profile.sh. A profile run applies only what its files
// declare, so a run that passed no persona file would drop the CI fixture's personas. This helper adds them
// to DRYDOCK_VALUES (see profileEnv). Every call site must use it; never run profile.sh by another route.
// A run that succeeds returns once sample is Ready on what the run installed: the script waits with kubectl
// wait, which a Ready from before the upgrade satisfies. A wait that fails marks the test and goes on, so that
// a cleanup runs to its end.
func runProfile(t testing.TB, timeout time.Duration, env []string, selection string) cmdResult {
	t.Helper()
	before, readErr := agentState(t, "sample")
	res := runIn(t, timeout, profileEnv(t, env), "", profileScript(t), selection)
	assert.NoError(t, e2eguard.AfterRun(res.code, readErr, func() error { return awaitAgentReady(t, "sample", before) }))
	return res
}

// removedLogPrefix starts the line hack/profile.sh logs, after a successful upgrade, for each kind of name that
// the release's values declared before and this run's do not ("models: a b", "agents: x"). Nothing is logged
// when nothing left, and nothing on a first install.
const removedLogPrefix = "removed since the last apply, which the values of this run no longer declare, "

// removedLine is that line for a kind ("models" or "agents") and the names that left, in the script's order:
// the release's values list names sorted, and so does the result here.
func removedLine(kind string, names ...string) string {
	return removedLogPrefix + kind + ": " + strings.Join(slices.Sorted(slices.Values(names)), " ")
}

// removedLines returns, for each line of out that holds the removed-since line of a kind, that line from its
// prefix to its end: the script's logger puts its own name before it, which is not part of the contract.
func removedLines(out, kind string) []string {
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if _, rest, ok := strings.Cut(line, removedLogPrefix+kind+":"); ok {
			found = append(found, removedLogPrefix+kind+":"+strings.TrimRight(rest, " \r"))
		}
	}
	return found
}

// assertRemoved requires exactly one removed-since line of the kind in out and that it names exactly names:
// a line that names an extra name fails. Other lines of the output (the carry's, for one) are not looked at.
func assertRemoved(t testing.TB, out, kind string, names ...string) {
	t.Helper()
	assert.Equal(t, []string{removedLine(kind, names...)}, removedLines(out, kind),
		"exactly one removed-since line for %s, naming exactly what left", kind)
}

// assertNoneRemoved requires that out holds no removed-since line of the kind.
func assertNoneRemoved(t testing.TB, out, kind string) {
	t.Helper()
	assert.Empty(t, removedLines(out, kind), "no %s left, so no removed-since line for them", kind)
}

// mockEnv is the environment for a profile run that needs no credential and no file of its own: the host's
// own values list and live switch are dropped, so nothing outside the suite steers the run.
func mockEnv(t testing.TB) []string {
	t.Helper()
	return cmdEnv(t, valuesEnv, "DRYDOCK_LIVE")
}

// profileEnv returns env with DRYDOCK_VALUES set to the files of the run: while the CI fixture is active the
// fixture's personas first, in one merged copy outside every work tree, then the run's own list (whatever
// env already held for DRYDOCK_VALUES), so the run's own file wins a conflict. With the fixture inactive and no
// own file the variable stays unset.
func profileEnv(t testing.TB, env []string) []string {
	t.Helper()
	var own string
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		v, ok := strings.CutPrefix(kv, valuesEnv+"=")
		if ok {
			own = v
		}
		return ok
	})
	var files []string
	if ciFixtureActive() {
		files = append(files, ciPersonaFile(t))
	}
	if own != "" {
		files = append(files, own)
	}
	if len(files) == 0 {
		return out
	}
	return append(out, valuesEnv+"="+strings.Join(files, ":"))
}

// ciPersonaFile merges the CI fixture's persona files into one 0600 file in a temp directory. The script
// refuses a path with a comma (Helm's list separator) or a "." or ".." component, and DRYDOCK_VALUES splits
// on a colon, so the path is checked for all of them here instead of failing in the run.
func ciPersonaFile(t testing.TB) string {
	t.Helper()
	paths := make([]string, 0, len(ciPersonas))
	for _, name := range ciPersonas {
		paths = append(paths, personaPath(t, name))
	}
	file := mergeOverlays(t, paths...)
	require.True(t, filepath.IsAbs(file), "the persona file path must be absolute: %s", file)
	assert.NotContains(t, file, ",", "the script refuses a comma in a values path")
	assert.NotContains(t, file, ":", "DRYDOCK_VALUES splits on a colon")
	for _, part := range strings.Split(file, "/") {
		require.NotContains(t, []string{".", ".."}, part, "the script refuses a . or .. component: %s", file)
	}
	return file
}

// generation returns metadata.generation of a resource, for the "agents never change" checks.
func generation(t testing.TB, namespace, resource string) string {
	t.Helper()
	return strings.TrimSpace(kubectl(t, "-n", namespace, "get", resource, "-o", "jsonpath={.metadata.generation}"))
}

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
	return append(modelResources("modelconfig.api.kagent.dev"), "agent.api.kagent.dev/sample", "agenttemplate.api.kagent.dev/sample")
}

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

func assertModelsPointAtMock(t testing.TB) {
	t.Helper()
	for _, m := range models {
		assert.Equal(t, mockBaseURL, jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.baseURL}"), "model %s", m)
	}
}

// waitModelsAccepted waits until the three allow-listed AgentgatewayModels and every name in extra
// (the models a profile adds) report Accepted and ResolvedRefs.
func waitModelsAccepted(t testing.TB, extra ...string) {
	t.Helper()
	names := append(slices.Clone(models), extra...)
	eventually(t, 2*time.Minute, 2*time.Second, "AgentgatewayModels accepted", func() (bool, string) {
		for _, m := range names {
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

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

const mockRoot = e2eguard.MockRoot

// awsCreds is a generated, synthetic AWS session credential that only the mock accepts. It is random per
// run, never a real value, and exists only in this process and the cluster Secret the scripts write.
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

// newAWSCreds returns a credential that may invoke every model for longer than a run takes.
func newAWSCreds(t testing.TB) awsCreds {
	t.Helper()
	return awsCredsFor(t, mockllm.BedrockSession{Expires: time.Now().Add(2 * time.Hour)})
}

func awsCredsFor(t testing.TB, session mockllm.BedrockSession) awsCreds {
	t.Helper()
	c, err := mockllm.IssueBedrockCredentials(session)
	require.NoError(t, err)
	return awsCreds{accessKeyID: c.AccessKeyID, secretKey: c.SecretKey, sessionToken: c.SessionToken}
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
// scope and sha256 hashes, never a credential, and how the request asked the model to think.
type bedrockLast struct {
	Region             string `json:"region"`
	Service            string `json:"service"`
	AccessKeySHA256    string `json:"access_key_sha256"`
	SessionTokenSHA256 string `json:"session_token_sha256"`
	Thinking           string `json:"thinking"`
	Effort             string `json:"effort"`
	BudgetTokens       bool   `json:"budget_tokens"`
}

// bedrockStats is the "bedrock" object of GET /stats. The mock leaves it out until a route is
// used, which readBedrock reads as zero.
type bedrockStats struct {
	Messages int `json:"messages"`
	// Converse counts Converse and ConverseStream; Streamed, Models and Last cover both routes.
	Converse int `json:"converse"`
	Streamed int `json:"streamed"`
	Rejected int `json:"rejected"`
	// Rejections counts the rejected requests by AWS error type.
	Rejections map[string]int `json:"rejections"`
	Models     map[string]int `json:"models"`
	Last       *bedrockLast   `json:"last"`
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

// openrouterLast is the mock's record of the most recent accepted OpenRouter request: what arrived,
// never a header value or message content. Provider is the received provider value re-marshalled with
// sorted keys; Forbidden and ForbiddenNeutral name the models, plugins, preset and route keys that
// arrived with a value and as JSON null or an empty array.
type openrouterLast struct {
	Model            string   `json:"model"`
	Provider         string   `json:"provider"`
	Forbidden        []string `json:"forbidden"`
	ForbiddenNeutral []string `json:"forbidden_neutral"`
	Tools            bool     `json:"tools"`
	Streamed         bool     `json:"streamed"`
	ReasoningEffort  string   `json:"reasoning_effort"`
	// Reasoning is the effort of the request's reasoning object, which the gateway sets for level max.
	Reasoning string `json:"reasoning"`
}

// openrouterStats is the "openrouter" object of GET /stats. The mock leaves it out until the route is
// used, which readOpenRouter reads as zero. Decisions counts the accepted decisions requests, which the
// mock also counts in Arrivals and records in Last. Raw is the object as the mock sent it, for the log.
type openrouterStats struct {
	Arrivals    int             `json:"arrivals"`
	Rejected    int             `json:"rejected"`
	JSON        int             `json:"json"`
	Streamed    int             `json:"streamed"`
	Decisions   int             `json:"decisions"`
	OtherPaths  int             `json:"other_paths"`
	Models      map[string]int  `json:"models"`
	AuthMatched bool            `json:"auth_matched"`
	Last        *openrouterLast `json:"last"`
	Raw         string          `json:"-"`
}

// readOpenRouter returns the chat completions counters and the OpenRouter counters from one /stats read.
func readOpenRouter(t testing.TB) (mockStats, openrouterStats) {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		mockStats
		OpenRouter json.RawMessage `json:"openrouter"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	if doc.Models == nil {
		doc.Models = map[string]int{}
	}
	var o openrouterStats
	if len(doc.OpenRouter) > 0 {
		require.NoError(t, json.Unmarshal(doc.OpenRouter, &o), body)
		o.Raw = string(doc.OpenRouter)
	}
	if o.Models == nil {
		o.Models = map[string]int{}
	}
	return doc.mockStats, o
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
// reads are equal only if no pod was replaced or restarted between them. A pod that is being deleted is left
// out: a profile run can roll the gateway, and the old pod drains for a while after the new one serves.
func gatewayPods(t testing.TB) string {
	t.Helper()
	var list struct {
		Items []struct {
			Metadata struct {
				UID               string  `json:"uid"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				ContainerStatuses []struct {
					RestartCount int `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	out := kubectl(t, "-n", nsInference, "get", "pods", "-l", "gateway.networking.k8s.io/gateway-name=inference-gateway", "-o", "json")
	require.NoError(t, json.Unmarshal([]byte(out), &list))
	var lines []string
	for _, pod := range list.Items {
		if pod.Metadata.DeletionTimestamp != nil {
			continue
		}
		fields := []string{pod.Metadata.UID}
		for _, c := range pod.Status.ContainerStatuses {
			fields = append(fields, strconv.Itoa(c.RestartCount))
		}
		lines = append(lines, strings.Join(fields, "/"))
	}
	require.NotEmpty(t, lines, "the inference gateway has a pod")
	return strings.Join(lines, "\n")
}

// restoreAfterBedrock is restoreAfterProfile for the bedrock profile, which leaves sample alone.
func restoreAfterBedrock(t *testing.T) {
	t.Helper()
	restoreAfterProfile(t, bedrockSecret, false)
}

// restoreAfterProfile registers a cleanup that returns the cluster to the mock profile after a test
// that installed a profile with a credential: the profile script, which applies only the mock profile (and
// the CI fixture's personas), so the profile's values leave the release with no reset of ours, then the
// Secret named secret goes. A run with the OpenRouter example (exampleRun) moves the sample agent and puts a
// level on the Claude names the example gives one: it must have put both back as every other profile has them
// (sample on its own model, no level); their generations then rose twice, so only those baseline entries are
// re-recorded before the check that nothing else changed. Register it before the test's first change.
func restoreAfterProfile(t *testing.T, secret string, exampleRun bool) {
	t.Helper()
	specs := sampleSpecs(t)
	t.Cleanup(func() {
		if res := runProfile(t, 6*time.Minute, mockEnv(t), "mock"); res.code != 0 {
			t.Errorf("restoring the mock profile failed (exit %d):\n%s", res.code, res.combined())
		}
		assertNoCredentialedProviders(t)
		if res := run(t, 2*time.Minute, "kubectl", "-n", nsInference, "delete", "--ignore-not-found",
			"secret/"+secret); res.code != 0 {
			t.Errorf("deleting the Secret failed (exit %d):\n%s", res.code, res.combined())
		}
		waitGatewayMock(t)
		assertModelsPointAtMock(t)
		if exampleRun {
			assert.Equal(t, opusModel, sampleModelConfig(t), "sample must be back on its own model")
			for _, m := range models {
				assertInstalledEffort(t, m, "") // the plain mock run holds no level
			}
			assertSampleSpecs(t, specs)
			rebaselineSample(t)
			rebaselineExampleLevels(t)
		}
		assertKagentUnchanged(t)
	})
}

func sampleModelConfig(t testing.TB) string {
	t.Helper()
	return jsonPath(t, nsKagent, "agenttemplate.api.kagent.dev/sample", "{.spec.modelConfig.name}")
}

// agentHarnessAndModel returns "<harness> <model>" for a chart agent: the harness comes from the Agent, the model
// from the AgentTemplate of the same name that the Agent must reference. An Agent that references another template
// returns a string no caller expects.
func agentHarnessAndModel(t testing.TB, agent string) string {
	t.Helper()
	got := jsonPath(t, nsKagent, "agent.api.kagent.dev/"+agent, `{.spec.harnessRef.name}{" "}{.spec.template.ref.name}`)
	harness, ref, _ := strings.Cut(got, " ")
	if ref != agent {
		return fmt.Sprintf("%s (references template %q, want %q)", harness, ref, agent)
	}
	return harness + " " + jsonPath(t, nsKagent, "agenttemplate.api.kagent.dev/"+agent, "{.spec.modelConfig.name}")
}

// decisionStats is the top-level "decisions" object of GET /stats: the mock's count of POST /v1/decisions.
// The mock leaves it out until the first hit, which readDecisionStats reads as zero.
type decisionStats struct {
	Requests   int            `json:"requests"`
	ViaGateway int            `json:"via_gateway"`
	Rejected   int            `json:"rejected"`
	Models     map[string]int `json:"models"`
}

// readDecisionStats returns the chat completions counters and the decisions counters from one /stats read.
func readDecisionStats(t testing.TB) (mockStats, decisionStats) {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		mockStats
		Decisions *decisionStats `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	if doc.Models == nil {
		doc.Models = map[string]int{}
	}
	d := decisionStats{}
	if doc.Decisions != nil {
		d = *doc.Decisions
	}
	if d.Models == nil {
		d.Models = map[string]int{}
	}
	return doc.mockStats, d
}

// effortLast is the "last" object of the mock's top-level "reasoning_effort" section: the model and the
// value of the most recent chat completion that carried a string reasoning_effort.
type effortLast struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// effortStats is the top-level "reasoning_effort" object of GET /stats. The mock leaves it out until a
// chat completion carries a string reasoning_effort, which readEffort reads as zero (no requests, an
// empty Last).
type effortStats struct {
	Requests int        `json:"requests"`
	Last     effortLast `json:"last"`
}

// readEffort returns the chat completions counters and the reasoning_effort counters from one /stats read.
func readEffort(t testing.TB) (mockStats, effortStats) {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		mockStats
		ReasoningEffort *effortStats `json:"reasoning_effort"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	if doc.Models == nil {
		doc.Models = map[string]int{}
	}
	e := effortStats{}
	if doc.ReasoningEffort != nil {
		e = *doc.ReasoningEffort
	}
	return doc.mockStats, e
}

// claudeMaxTokens is the output limit the chart sets by default on the three Claude names. The gateway gives a
// client that states none 4096 on the Anthropic and Bedrock routes, so the two cannot be confused.
const claudeMaxTokens = 32000

// readLimits returns the max_tokens section of the mock's stats: per model, the limit of the most recent
// accepted request for it. A model whose last request carried none has no entry, so a caller that has just seen
// requests for a model arrive reads what the last of them carried.
func readLimits(t testing.TB) map[string]int {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var doc struct {
		MaxTokens map[string]int `json:"max_tokens"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	return doc.MaxTokens
}

// assertInstalledEffort asserts that the installed ModelConfig of model reads back the level want, none when want
// is empty. A caller takes want from the example deployment, which is the only place a level is set (the chart's
// defaults hold none), and passes "" for a model that no file of the run gives one. The spec's model name is read
// in the same query: jsonPath reads a failed kubectl as empty, which must not pass for "no level". It reports
// whether the level matched, and records a failure (without stopping the caller) when it did not, so a loop over
// several models shows every bad object; requireInstalledEffort stops the caller instead.
func assertInstalledEffort(t testing.TB, model, want string) bool {
	t.Helper()
	got := jsonPath(t, nsKagent, "modelconfig.api.kagent.dev/"+model, `{.spec.model}{"|"}{.spec.openAI.reasoningEffort}`)
	name, effort, found := strings.Cut(got, "|")
	if !found || name == "" {
		t.Errorf("ModelConfig %s must be readable, got %q", model, got)
		return false
	}
	return assert.Equal(t, want, effort,
		"ModelConfig %s: the installed reasoningEffort must be the level the files of the run set for it (empty when none), whatever a request later carries: the chart values or the profile apply lost or added it", model)
}

// requireInstalledEffort is assertInstalledEffort as a precondition: a test that goes on to prove a request
// carries the level stops here when the level was never installed, so no later message blames a hop.
func requireInstalledEffort(t testing.TB, model, want string) {
	t.Helper()
	if !assertInstalledEffort(t, model, want) {
		t.FailNow()
	}
}

// personaModelConfig is what a shipped persona runs on: the drydock model, the reasoning-effort level its
// file states (empty: none) and the name of the ModelConfig its AgentTemplate references, "<model>.<level>"
// or the model's own.
func personaModelConfig(t testing.TB, name string) (model, level, config string) {
	t.Helper()
	v, _ := readProfileValues(t, personaPath(t, name))
	require.Len(t, v.Agents[name].Models, 1, "persona %s names one model", name)
	model, level = v.Agents[name].Models[0].Use, v.Agents[name].Models[0].ReasoningEffort
	if level == "" {
		return model, level, model
	}
	return model, level, model + "." + level
}

// releaseModelConfigs are the ModelConfigs a release of these models holds: one per model, and, while the CI
// fixture is active, one more for each model and level its personas state.
func releaseModelConfigs(t testing.TB, names []string) []string {
	t.Helper()
	out := slices.Clone(names)
	if ciFixtureActive() {
		for _, persona := range ciPersonas {
			if _, _, config := personaModelConfig(t, persona); !slices.Contains(out, config) {
				out = append(out, config)
			}
		}
	}
	return out
}

// orchestrationRelease is the part of the release's computed values the gateway tests need: whether the
// private orchestration gateway is installed, which decision model the filter is given, the names listed in
// allowedAgents (only some of the agents it admits: see callableAgents), the snapshot store's image, empty
// where the release has no store, and the declared agents.
type orchestrationRelease struct {
	Enabled       bool     `json:"enabled"`
	DecisionModel string   `json:"decisionModel"`
	AllowedAgents []string `json:"allowedAgents"`
	SnapshotImage string   `json:"snapshotImage"`
	// declared holds the keys of the release's agents that are not null, in name order.
	declared []string
	// builds holds those of the declared agents that are build agents.
	builds []string
}

// callableAgents is the agents the gateway serves, as the chart's drydock.callableAgents computes them:
// allowedAgents, then every declared agent that the list does not name.
func (o orchestrationRelease) callableAgents() []string {
	names := slices.Clone(o.AllowedAgents)
	for _, name := range o.declared {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// readOrchestrationRelease reads `helm get values --all`, so the chart's defaults count and a null
// decisionModel reads as empty. It states what the release is configured to render, not what the cluster
// holds, which is what a test of a rendered object must compare the cluster with.
func readOrchestrationRelease(t testing.TB) orchestrationRelease {
	t.Helper()
	var vals struct {
		Orchestration orchestrationRelease `json:"orchestration"`
		Agents        map[string]any       `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "--all", "-o", "json")), &vals))
	for _, name := range slices.Sorted(maps.Keys(vals.Agents)) {
		if vals.Agents[name] == nil {
			continue
		}
		vals.Orchestration.declared = append(vals.Orchestration.declared, name)
		if agent, ok := vals.Agents[name].(map[string]any); ok && agent["harness"] == "build" {
			vals.Orchestration.builds = append(vals.Orchestration.builds, name)
		}
	}
	return vals.Orchestration
}

// assertNoCredentialedProviders requires that the release's own values declare no provider that holds a
// credential. The profile run that follows a live-shaped profile must leave none, because it applies only the
// values of its own files.
func assertNoCredentialedProviders(t testing.TB) {
	t.Helper()
	vals := userValues(t)
	for _, name := range []string{"anthropic", "bedrock", "openrouter"} {
		assert.NotContains(t, vals, name, "the mock profile run must leave no %s provider in the release values", name)
	}
}

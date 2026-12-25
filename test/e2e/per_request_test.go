//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The per-request workspace run through the gateway's MCP tools, on the mock profile in the CI orchestration
// fixture: prepare_invoke with a workspace, a person's invoke_agent, a per-request Agent that the filter
// creates and the sandbox clones into, and a task that completes on the mock model. The repository is GitHub's
// own public sample repository at a pinned commit, so the golden build is as small as it gets and the test
// pins nothing of this project's history. This test reads no file, so the checkout is proven by the Agent
// becoming Ready: a commit that GitHub does not serve never does. TestHostileRepository reads one.
const (
	workspaceRepo   = "https://github.com/octocat/Hello-World"
	workspaceCommit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	workspaceAgent  = "sample"
	workspaceModel  = "claude-opus-5-6"
	// undeclaredAgent is in the fixture's allowedAgents and is not a key of the release's agents, so it has
	// no AgentTemplate to reference and takes no workspace.
	undeclaredAgent = "e2e-claude-sonnet-5-5"
	// messageOnlyAgent is a persona the fixture installs and admits, which does not set the workspace key.
	messageOnlyAgent = "review"
	// hugeRepo at its v6.6 release is far over the size limit: its tree list is one GitHub cuts short. It is
	// only ever prepared: a run of it would fill the node's disk.
	hugeRepo   = "https://github.com/torvalds/linux"
	hugeCommit = "ffc253263a1375a65fa6c9f62a893e9767fbebfa"
	// workspaceBudget bounds how long a test repeats an invoke_agent that answers workspace_preparing (the
	// filter removes an Agent that is not Ready orchestration.runStartMinutes after it was created: five by
	// default), and workspaceRetry is the wait between repeats that the filter's own answer asks for.
	workspaceBudget = 6 * time.Minute
	workspaceRetry  = 15 * time.Second
	// callBudget bounds one tool call; the filter bounds a whole request at 90 seconds.
	callBudget = 2 * time.Minute
	// effortDefault is the level allowSampleEffort gives workspaceAgent and effortChosen the one it allows
	// beside it, so that a test can tell the two apart at the mock.
	effortDefault = "high"
	effortChosen  = "low"
	// tokenRefresh is how old a minted token may be before the next call mints another (a token lives 10 minutes).
	tokenRefresh = 5 * time.Minute
)

var runAgentName = regexp.MustCompile(`^dd-run-[0-9a-f]{20}$`)

type workspaceArg struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

// workspaceReceipt is prepare_invoke's receipt, with the fields a workspace request adds.
type workspaceReceipt struct {
	MessageID            string `json:"message_id"`
	Origin               string `json:"origin"`
	PrincipalFingerprint string `json:"principal_fingerprint"`
	Agent                struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"agent"`
	SessionMode   string        `json:"session_mode"`
	SessionID     string        `json:"session_id"`
	ContentSHA256 string        `json:"content_sha256"`
	ExpiresAt     string        `json:"expires_at"`
	Workspace     *workspaceArg `json:"workspace"`
	RunAgent      string        `json:"run_agent"`
	Private       bool          `json:"private"`
	CommitCheck   string        `json:"commit_check"`
	SizeCheck     string        `json:"size_check"`
	ResolvedRef   *resolvedRef  `json:"resolved_ref"`
	Model         string        `json:"model"`
	Provider      string        `json:"provider"`
	Effort        string        `json:"effort"`
	// Set on a folder snapshot's receipt alone.
	Local bool   `json:"local"`
	Files *int64 `json:"files"`
	Bytes *int64 `json:"bytes"`
}

// resolvedRef is the branch or tag that a receipt's commit was resolved from.
type resolvedRef struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// taskHandle is what an accepted async invoke_agent and find_invocation return.
type taskHandle struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	ContextID string `json:"context_id"`
	TaskID    string `json:"task_id"`
	MessageID string `json:"message_id"`
	State     string `json:"state"`
}

func agentArgOf(name string) map[string]any {
	return map[string]any{"namespace": nsKagent, "name": name}
}

func workspaceOf(url, commit string) *workspaceArg { return &workspaceArg{URL: url, Commit: commit} }

func pinnedWorkspace() *workspaceArg { return workspaceOf(workspaceRepo, workspaceCommit) }

// requireWorkspaceFixture skips a test away from the CI orchestration fixture, as TestPersonasThroughGateway does:
// a run creates Agents, clones from github.com and needs the mock profile. In the fixture it also requires that
// the release gave the filter its definitions and workspace agents (the chart's DRYDOCK_AGENT_DEFINITIONS and
// DRYDOCK_WORKSPACE_AGENTS), so a missing wire-up is one clear failure and not a refusal in every test.
func requireWorkspaceFixture(t *testing.T) {
	t.Helper()
	fixture := os.Getenv("DRYDOCK_E2E_ORCHESTRATION_VALUES")
	if fixture == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("set DRYDOCK_E2E_ORCHESTRATION_VALUES for an isolated mock kind fixture: a workspace run creates Agents and clones from github.com")
	}
	require.NotEmpty(t, fixture, "the CI orchestration fixture is required")
	failDiag(t)
	raw := jsonPath(t, nsKagent, "deployment/orchestration-filter",
		`{.spec.template.spec.containers[0].env[?(@.name=='DRYDOCK_AGENT_DEFINITIONS')].value}`)
	require.NotEmpty(t, raw, "the filter has no DRYDOCK_AGENT_DEFINITIONS: the release did not give it the definitions of its agents")
	var defs map[string]struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &defs))
	require.Contains(t, defs, workspaceAgent)
	assert.Equal(t, workspaceModel, defs[workspaceAgent].Model)
	assert.Equal(t, "mock", defs[workspaceAgent].Provider)
	assert.NotContains(t, defs, undeclaredAgent, "an allowed agent the release does not declare has no definition")
	assert.Contains(t, defs, messageOnlyAgent, "the fixture installs and admits %s", messageOnlyAgent)
	raw = jsonPath(t, nsKagent, "deployment/orchestration-filter",
		`{.spec.template.spec.containers[0].env[?(@.name=='DRYDOCK_WORKSPACE_AGENTS')].value}`)
	require.NotEmpty(t, raw, "the filter has no DRYDOCK_WORKSPACE_AGENTS: no agent takes a workspace")
	var takers []string
	require.NoError(t, json.Unmarshal([]byte(raw), &takers))
	require.Contains(t, takers, workspaceAgent)
	assert.NotContains(t, takers, messageOnlyAgent, "%s reads only its message", messageOnlyAgent)
	assert.Contains(t, readOrchestrationRelease(t).AllowedAgents, undeclaredAgent, "the fixture admits %s", undeclaredAgent)
}

// gatewayCaller is one caller of the gateway's MCP endpoint as kagent/drydock-orchestrator. Every call opens
// its own MCP session (the endpoint is stateless) and a new token is minted once the last is older than
// tokenRefresh, so a test that waits minutes for an Agent keeps a valid one.
type gatewayCaller struct {
	t      *testing.T
	url    string
	client *http.Client
	minted time.Time
}

func newGatewayCaller(t *testing.T) *gatewayCaller {
	t.Helper()
	return &gatewayCaller{t: t, url: orchestrationOrigin(t) + "/mcp"}
}

// as points the caller's failures at subtest t until the returned function is called, so a helper never
// fails a test that has already ended or from another goroutine.
func (c *gatewayCaller) as(t *testing.T) func() {
	t.Helper()
	prev := c.t
	c.t = t
	return func() { c.t = prev }
}

func (c *gatewayCaller) httpClient() *http.Client {
	c.t.Helper()
	if c.client == nil || time.Since(c.minted) > tokenRefresh {
		c.client = gatewayMCPClient(c.t, orchestratorHeaders(c.t))
		c.minted = time.Now()
	}
	return c.client
}

func (c *gatewayCaller) session(ctx context.Context) *mcp.ClientSession {
	c.t.Helper()
	s, err := connectGatewayMCP(ctx, c.url, c.httpClient())
	if err != nil {
		c.t.Fatal("MCP initialization through the orchestration gateway failed")
	}
	return s
}

// try makes one tool call. The error is a protocol failure (the request itself was refused or never answered);
// a tool's own refusal is a result with IsError.
func (c *gatewayCaller) try(ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	s := c.session(ctx)
	defer func() { _ = s.Close() }()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, errors.New(tool + " request failed")
	}
	return res, nil
}

// call is try for a call that must reach the tool.
func (c *gatewayCaller) call(ctx context.Context, tool string, args map[string]any) *mcp.CallToolResult {
	c.t.Helper()
	res, err := c.try(ctx, tool, args)
	require.NoError(c.t, err)
	return res
}

func errorCode(res *mcp.CallToolResult) string {
	code, _ := res.Meta["kagent.dev/error-code"].(string)
	return code
}

func decodeAs[T any](t testing.TB, res *mcp.CallToolResult) T {
	t.Helper()
	require.NotNil(t, res)
	require.NotNil(t, res.StructuredContent, "the result has no structured content: %q", toolText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func decodeSuccess[T any](t testing.TB, res *mcp.CallToolResult) T {
	t.Helper()
	require.NotNil(t, res)
	require.False(t, res.IsError, "tool error %q: %s", errorCode(res), toolText(res))
	return decodeAs[T](t, res)
}

// requireRefused requires a tool error with this code.
func requireRefused(t testing.TB, res *mcp.CallToolResult, code string) {
	t.Helper()
	require.NotNil(t, res)
	require.True(t, res.IsError, "expected %s, got a success: %q", code, toolText(res))
	assert.Equal(t, code, errorCode(res), toolText(res))
}

// prepare prepares a request for the workspaceAgent definition, with a workspace when ws is set.
func (c *gatewayCaller) prepare(ctx context.Context, message string, ws *workspaceArg) workspaceReceipt {
	c.t.Helper()
	args := map[string]any{"agent": agentArgOf(workspaceAgent), "message": message}
	if ws != nil {
		args["workspace"] = ws
	}
	return c.prepareCall(ctx, args)
}

// prepareRef prepares a request on the pinned repository named by a branch, a tag or HEAD instead of a commit.
func (c *gatewayCaller) prepareRef(ctx context.Context, message, ref string) workspaceReceipt {
	c.t.Helper()
	args := map[string]any{"agent": agentArgOf(workspaceAgent), "message": message, "workspace": refWorkspace(ref)}
	return c.prepareCall(ctx, args)
}

// GitHub now and then gives the gateway no usable answer, so a prepare that must end in a receipt is asked
// again. A prepare creates and sends nothing, so nothing is resubmitted. invoke_agent is never repeated.
const (
	prepareTries     = 3
	prepareRetryWait = 5 * time.Second
)

// prepareCall is prepare_invoke for a call that must end in a receipt.
func (c *gatewayCaller) prepareCall(ctx context.Context, args map[string]any) workspaceReceipt {
	c.t.Helper()
	res := askPrepare(ctx, prepareRetryWait, c.t.Logf, func() *mcp.CallToolResult { return c.call(ctx, "prepare_invoke", args) })
	return decodeSuccess[workspaceReceipt](c.t, res)
}

// retriedPrepareCode is the code of a prepare_invoke answer that is worth asking again, or "".
func retriedPrepareCode(res *mcp.CallToolResult) string {
	if res.IsError {
		switch code := errorCode(res); code {
		case "workspace_size_unknown", "workspace_unresolved":
			return code
		}
	}
	return ""
}

// askPrepare is ask, again while its answer is worth it, prepareTries times in all and wait apart.
func askPrepare(ctx context.Context, wait time.Duration, logf func(string, ...any), ask func() *mcp.CallToolResult) *mcp.CallToolResult {
	res := ask()
	for try := 2; try <= prepareTries && retriedPrepareCode(res) != ""; try++ {
		logf("prepare_invoke answered %s: try %d of %d in %s", retriedPrepareCode(res), try, prepareTries, wait)
		select {
		case <-ctx.Done():
			return res
		case <-time.After(wait):
		}
		res = ask()
	}
	return res
}

// TestPrepareRetryHelpers needs no cluster of its own: it checks which answers a prepare is asked again for.
func TestPrepareRetryHelpers(t *testing.T) {
	t.Parallel()
	const size, ref = "workspace_size_unknown", "workspace_unresolved"
	for _, tc := range []struct {
		name string
		// codes are the answers in turn, "" a receipt.
		codes []string
		asks  int
	}{
		{"a receipt", []string{""}, 1},
		{"an unknown size, then a receipt", []string{size, ""}, 2},
		{"an unresolved ref twice, then a receipt", []string{ref, ref, ""}, 3},
		{"no more than two more tries", []string{size, ref, size, ""}, 3},
		{"too large stands", []string{"workspace_too_large", ""}, 1},
		{"not found stands", []string{"workspace_not_found", ""}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			asks := 0
			var logged []string
			res := askPrepare(t.Context(), time.Millisecond,
				func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) },
				func() *mcp.CallToolResult {
					code := tc.codes[asks]
					asks++
					if code == "" {
						return &mcp.CallToolResult{}
					}
					return &mcp.CallToolResult{IsError: true, Meta: mcp.Meta{"kagent.dev/error-code": code}}
				})
			require.Equal(t, tc.asks, asks)
			assert.Equal(t, tc.codes[asks-1], errorCode(res))
			require.Len(t, logged, asks-1)
			for i, line := range logged {
				assert.Contains(t, line, tc.codes[i])
			}
		})
	}
}

func refWorkspace(ref string) map[string]any {
	return map[string]any{"url": workspaceRepo, "ref": ref}
}

func invokeArgs(r workspaceReceipt, message string, ws *workspaceArg) map[string]any {
	args := map[string]any{
		"agent": agentArgOf(r.Agent.Name), "message": message, "message_id": r.MessageID, "return_immediately": true,
	}
	if ws != nil {
		args["workspace"] = ws
	}
	if r.Effort != "" {
		args["effort"] = r.Effort
	}
	return args
}

func findArgs(r workspaceReceipt, ws *workspaceArg) map[string]any {
	args := map[string]any{
		"message_id": r.MessageID, "agent": agentArgOf(r.Agent.Name),
		"expected_principal_fingerprint": r.PrincipalFingerprint, "expected_content_sha256": r.ContentSHA256,
	}
	if ws != nil {
		args["workspace"] = ws
	}
	if r.Effort != "" {
		args["effort"] = r.Effort
	}
	return args
}

// invokeResult makes the invoke_agent call and, while it answers workspace_preparing, repeats the identical
// call (same message ID and bytes: the filter reached no send in a call that answered so), for at most
// workspaceBudget. It returns the first other result and the number of repeats.
func (c *gatewayCaller) invokeResult(ctx context.Context, args map[string]any) (*mcp.CallToolResult, int) {
	c.t.Helper()
	deadline := time.Now().Add(workspaceBudget)
	for repeats := 0; ; repeats++ {
		res := c.call(ctx, "invoke_agent", args)
		if !res.IsError || errorCode(res) != "workspace_preparing" {
			return res, repeats
		}
		preparing := decodeAs[struct {
			Kind              string `json:"kind"`
			RunAgent          string `json:"run_agent"`
			MessageID         string `json:"message_id"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
		}](c.t, res)
		assert.Equal(c.t, "preparing", preparing.Kind)
		assert.Regexp(c.t, runAgentName, preparing.RunAgent)
		assert.Equal(c.t, args["message_id"], preparing.MessageID)
		assert.Equal(c.t, 15, preparing.RetryAfterSeconds)
		require.True(c.t, time.Now().Before(deadline), "the per-request Agent was not ready within %s", workspaceBudget)
		select {
		case <-ctx.Done():
			c.t.Fatal("the test ended while the per-request Agent was still preparing")
		case <-time.After(workspaceRetry):
		}
	}
}

// invoke is invokeResult for a call that must be accepted: it returns the task and the number of repeats.
func (c *gatewayCaller) invoke(ctx context.Context, args map[string]any) (taskHandle, int) {
	c.t.Helper()
	res, repeats := c.invokeResult(ctx, args)
	task := decodeSuccess[taskHandle](c.t, res)
	require.Equal(c.t, "task", task.Kind)
	require.NotEmpty(c.t, task.SessionID)
	require.NotEmpty(c.t, task.TaskID)
	assert.Equal(c.t, task.SessionID, task.ContextID)
	assert.Equal(c.t, args["message_id"], task.MessageID)
	return task, repeats
}

// awaitCompleted reads the task until it completes and returns the get_task result, which holds the mock's answer.
func (c *gatewayCaller) awaitCompleted(ctx context.Context, task taskHandle) string {
	c.t.Helper()
	s := c.session(ctx)
	defer func() { _ = s.Close() }()
	return pollTaskCompleted(ctx, c.t, s, task.SessionID, task.TaskID)
}

// runAgentNames lists the per-request Agents that exist, by name.
func runAgentNames(t testing.TB) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Fields(kubectl(t, "-n", nsKagent, "get", "agent.api.kagent.dev", "-o", "name")) {
		if name, ok := strings.CutPrefix(line, "agent.api.kagent.dev/"); ok && strings.HasPrefix(name, "dd-run-") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// runAgentNamesIn is the per-request Agents that exist among names.
func runAgentNamesIn(t testing.TB, names ...string) []string {
	t.Helper()
	var out []string
	for _, name := range runAgentNames(t) {
		if slices.Contains(names, name) {
			out = append(out, name)
		}
	}
	return out
}

// withRun is the Agents that existed plus one, sorted.
func withRun(names []string, run string) []string {
	out := append(slices.Clone(names), run)
	slices.Sort(out)
	return out
}

// deleteRunAgent removes a per-request Agent as the administrator and waits until it is gone.
func deleteRunAgent(t testing.TB, name string) {
	t.Helper()
	res := run(t, 6*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=true", "--timeout=5m", "agent.api.kagent.dev/"+name)
	require.Equal(t, 0, res.code, "deleting %s: %s", name, res.combined())
	eventually(t, 3*time.Minute, 3*time.Second, name+" is gone", func() (bool, string) { return agentGone(t, name) })
}

// takeRunAgent registers the deletion of a per-request Agent when the test ends (every Agent a test makes goes)
// and removes one that already exists, so that the test sees the filter create it. It reports whether it existed.
func takeRunAgent(t *testing.T, name string) bool {
	t.Helper()
	require.Regexp(t, runAgentName, name)
	t.Cleanup(func() { deleteRunAgent(t, name) })
	if gone, _ := agentGone(t, name); gone {
		return false
	}
	deleteRunAgent(t, name)
	return true
}

// thinWorkspaceSpec is exactly the Agent spec the filter creates: a template ref, the kagent-default Harness
// and one repository at a full commit.
func thinWorkspaceSpec(definition string, ws *workspaceArg) map[string]any {
	return map[string]any{
		"template":   map[string]any{"ref": map[string]any{"name": definition}},
		"harnessRef": map[string]any{"name": "kagent-default"},
		"workspace":  map[string]any{"repositories": []any{map[string]any{"url": ws.URL, "ref": ws.Commit}}},
	}
}

// readRunAgent returns the spec of a per-request Agent and whether it is Ready.
func readRunAgent(t testing.TB, name string) (spec map[string]any, ready bool) {
	t.Helper()
	var obj struct {
		Spec   map[string]any `json:"spec"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", "agent.api.kagent.dev/"+name, "-o", "json")), &obj))
	for _, c := range obj.Status.Conditions {
		ready = ready || c.Type == "Ready" && c.Status == "True"
	}
	return obj.Spec, ready
}

// workspaceRun is one request that ran to completion on a per-request Agent.
type workspaceRun struct {
	receipt workspaceReceipt
	task    taskHandle
	message string
	// before is the mock's settled counters before the request was prepared.
	before mockStats
}

// startWorkspaceRun prepares and dispatches one request on the pinned repository and waits for the mock's
// answer. The Agent is removed when the test ends. It is the positive control of every test that needs a live
// per-request Agent, and it fails on a release whose gateway takes no workspace.
func startWorkspaceRun(ctx context.Context, t *testing.T, c *gatewayCaller, message string) workspaceRun {
	t.Helper()
	before := settledStats(t)
	receipt := c.prepare(ctx, message, pinnedWorkspace())
	takeRunAgent(t, receipt.RunAgent)
	task, repeats := c.invoke(ctx, invokeArgs(receipt, message, pinnedWorkspace()))
	t.Logf("the per-request Agent %s was ready after %d repeats of invoke_agent", receipt.RunAgent, repeats)
	assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, workspaceModel))
	return workspaceRun{receipt: receipt, task: task, message: message, before: before}
}

// modelCalls is the number of chat completions the mock served between two reads.
func modelCalls(before, after mockStats) int { return after.ChatCompletions - before.ChatCompletions }

func TestPerRequestRunThroughGateway(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	const first, second = "list the files of this repository", "name the one file of this repository"
	ws := pinnedWorkspace()
	before := settledStats(t)

	receipt := c.prepare(ctx, first, ws)
	assert.True(t, strings.HasPrefix(receipt.MessageID, "ddm-"))
	assert.Equal(t, "fresh", receipt.SessionMode)
	assert.Equal(t, workspaceAgent, receipt.Agent.Name)
	assert.Equal(t, ws, receipt.Workspace)
	assert.Regexp(t, runAgentName, receipt.RunAgent)
	assert.Equal(t, workspaceModel, receipt.Model)
	assert.Equal(t, "mock", receipt.Provider)
	assert.Equal(t, "verified", receipt.CommitCheck, "the filter's own request to github.com must be answered: the commit is served")
	existed := takeRunAgent(t, receipt.RunAgent)
	assert.False(t, existed, "prepare_invoke is read-only: it created no Agent")
	assertNoModelCall(t, before)
	agentsBefore := runAgentNames(t)

	task, repeats := c.invoke(ctx, invokeArgs(receipt, first, ws))
	t.Logf("the per-request Agent %s was ready after %d repeats of invoke_agent", receipt.RunAgent, repeats)
	assert.Equal(t, withRun(agentsBefore, receipt.RunAgent), runAgentNames(t), "invoke_agent created exactly the one Agent the receipt names")
	spec, ready := readRunAgent(t, receipt.RunAgent)
	assert.Equal(t, thinWorkspaceSpec(workspaceAgent, ws), spec, "the Agent is exactly the thin shape")
	assert.True(t, ready, "the Agent is Ready, which a commit GitHub does not serve never is: the checkout happened")
	assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, workspaceModel))
	afterFirst := settledStats(t)
	assert.Equal(t, 1, modelCalls(before, afterFirst), "one message, one model call")
	assert.Equal(t, before.Models[workspaceModel]+1, afterFirst.Models[workspaceModel])

	// A retried invoke_agent is the same message ID: kagent returns the task it accepted, and the filter
	// neither creates a second Agent nor sends a second message.
	again, repeats := c.invoke(ctx, invokeArgs(receipt, first, ws))
	assert.Zero(t, repeats, "the Agent is Ready")
	assert.Equal(t, task.TaskID, again.TaskID)
	assert.Equal(t, task.SessionID, again.SessionID)
	assert.Equal(t, withRun(agentsBefore, receipt.RunAgent), runAgentNames(t))
	assertNoModelCall(t, afterFirst)

	// A second request on the same caller, definition, repository and commit reuses the Agent and is a second session.
	receipt2 := c.prepare(ctx, second, ws)
	assert.Equal(t, receipt.RunAgent, receipt2.RunAgent, "the name derives from the caller and the inputs, so a client can recompute it")
	assert.NotEqual(t, receipt.MessageID, receipt2.MessageID)
	task2, repeats := c.invoke(ctx, invokeArgs(receipt2, second, ws))
	assert.Zero(t, repeats, "the Agent is reused, not rebuilt")
	assert.NotEqual(t, task.SessionID, task2.SessionID)
	assert.NotEqual(t, task.TaskID, task2.TaskID)
	assert.Equal(t, withRun(agentsBefore, receipt.RunAgent), runAgentNames(t), "no second Agent")
	assert.Contains(t, c.awaitCompleted(ctx, task2), fmt.Sprintf(markerFmt, workspaceModel))
	afterSecond := settledStats(t)
	assert.Equal(t, 1, modelCalls(afterFirst, afterSecond), "the second message is one more model call")

	t.Run("find_invocation with the receipt returns the task", func(t *testing.T) {
		defer c.as(t)()
		found := decodeSuccess[taskHandle](t, c.call(ctx, "find_invocation", findArgs(receipt, ws)))
		assert.Equal(t, task.TaskID, found.TaskID)
		assert.Equal(t, task.SessionID, found.SessionID)
		assert.Equal(t, "TASK_STATE_COMPLETED", found.State)
		foundSecond := decodeSuccess[taskHandle](t, c.call(ctx, "find_invocation", findArgs(receipt2, ws)))
		assert.Equal(t, task2.TaskID, foundSecond.TaskID, "each receipt reconciles to its own task")
		requireRefused(t, c.call(ctx, "find_invocation", findArgs(receipt, nil)), "outcome_unknown")
		requireRefused(t, c.call(ctx, "find_invocation", findArgs(receipt, workspaceOf(workspaceRepo, strings.Repeat("a", 40)))), "outcome_unknown")
		assertNoModelCall(t, afterSecond)
	})
}

// waitFilterRollout waits until the orchestration filter that runs is the one the release now describes.
func waitFilterRollout(t testing.TB) {
	t.Helper()
	res := run(t, 6*time.Minute, "kubectl", "-n", nsKagent, "rollout", "status", "deployment/orchestration-filter", "--timeout=5m")
	require.Equal(t, 0, res.code, "the orchestration filter did not roll out: %s", res.combined())
}

// waitListedEfforts waits until list_agents offers exactly these levels of agent.
func waitListedEfforts(ctx context.Context, t *testing.T, c *gatewayCaller, agent string, want ...string) {
	t.Helper()
	eventually(t, 2*time.Minute, 2*time.Second, "the gateway lists the levels of "+agent, func() (bool, string) {
		res, err := c.try(ctx, "list_agents", map[string]any{})
		if err != nil || res.IsError {
			return false, "list_agents failed"
		}
		listed := decodeAs[struct {
			Agents []struct {
				Name           string   `json:"name"`
				AllowedEfforts []string `json:"allowed_efforts"`
			} `json:"agents"`
		}](t, res)
		for _, a := range listed.Agents {
			if a.Name == agent {
				return slices.Equal(a.AllowedEfforts, want), fmt.Sprintf("allowed_efforts %v", a.AllowedEfforts)
			}
		}
		return false, agent + " is not listed"
	})
}

// releaseAgentModels is agents.<name>.models of the release's computed values.
func releaseAgentModels(t testing.TB, name string) json.RawMessage {
	t.Helper()
	var vals struct {
		Agents map[string]struct {
			Models json.RawMessage `json:"models"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(helm(t, "get", "values", release, "-n", nsInference, "--all", "-o", "json")), &vals))
	require.NotEmpty(t, vals.Agents[name].Models, "the release declares no models for %s", name)
	return vals.Agents[name].Models
}

// allowSampleEffort upgrades the release so that workspaceAgent, on model, the one it already has, also allows the
// allowed levels and, unless reasoningEffort is empty, states that level. When t ends it puts the release's own
// models list back, requires the Agent and the AgentTemplate to be as they were and records their generations
// again, which the two changes may have raised.
func allowSampleEffort(t *testing.T, model, reasoningEffort string, allowed ...string) {
	t.Helper()
	baseline(t)
	own := releaseAgentModels(t, workspaceAgent)
	var entries []struct {
		Use string `json:"use"`
	}
	require.NoError(t, json.Unmarshal(own, &entries))
	require.Len(t, entries, 1)
	require.Equal(t, model, entries[0].Use, "the model of %s", workspaceAgent)
	// Helm replaces a list, so writing the release's own list again drops the added keys.
	upgrade := func(models any) []string {
		values, err := json.Marshal(map[string]any{"agents": map[string]any{workspaceAgent: map[string]any{"models": models}}})
		require.NoError(t, err)
		file := filepath.Join(t.TempDir(), "agent-models.json")
		require.NoError(t, os.WriteFile(file, values, 0o600))
		return append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values", "-f", file}, installFlags()...)
	}
	entry := map[string]any{"use": model, "allowedEfforts": allowed}
	if reasoningEffort != "" {
		entry["reasoningEffort"] = reasoningEffort
	}
	allow, restore := upgrade([]any{entry}), upgrade(own)
	specs := sampleSpecs(t)
	t.Cleanup(func() {
		// A failed read must not stop the restore: the zero state then asks for no new revision.
		was, err := agentState(t, workspaceAgent)
		assert.NoError(t, err)
		if res := run(t, 5*time.Minute, "helm", restore...); res.code != 0 {
			t.Errorf("putting the models of %s back failed (exit %d):\n%s", workspaceAgent, res.code, res.combined())
			return
		}
		assert.JSONEq(t, string(own), string(releaseAgentModels(t, workspaceAgent)), "the release's own entry is back")
		waitFilterRollout(t)
		waitAgentReady(t, workspaceAgent, was)
		assertSampleSpecs(t, specs)
		rebaselineSample(t)
	})
	helm(t, allow...)
	waitFilterRollout(t)
}

// TestPerRequestEffortThroughGateway runs one repository request of an agent at its own level and one at a
// level its values allow: each reaches the mock with that level, on a per-request Agent of the level's own
// AgentTemplate.
func TestPerRequestEffortThroughGateway(t *testing.T) {
	requireWorkspaceFixture(t)
	allowSampleEffort(t, workspaceModel, effortDefault, effortChosen)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	waitListedEfforts(ctx, t, c, workspaceAgent, effortChosen)
	ws := pinnedWorkspace()

	var runs []string
	for _, tc := range []struct{ name, effort, level, template string }{
		{"without effort the model gets the agent's own level", "", effortDefault, workspaceAgent},
		{"a chosen level reaches the model", effortChosen, effortChosen, workspaceAgent + "." + effortChosen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer c.as(t)()
			const message = "name the one file of this repository"
			args := map[string]any{"agent": agentArgOf(workspaceAgent), "message": message, "workspace": ws}
			if tc.effort != "" {
				args["effort"] = tc.effort
			}
			receipt := c.prepareCall(ctx, args)
			assert.Equal(t, tc.effort, receipt.Effort)
			takeRunAgent(t, receipt.RunAgent)
			runs = append(runs, receipt.RunAgent)

			beforeStats, beforeEffort := readEffort(t)
			task, _ := c.invoke(ctx, invokeArgs(receipt, message, ws))
			spec, _ := readRunAgent(t, receipt.RunAgent)
			assert.Equal(t, thinWorkspaceSpec(tc.template, ws), spec, "the Agent references the level's template")
			assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, workspaceModel))
			afterStats, afterEffort := readEffort(t)

			calls := afterStats.Models[workspaceModel] - beforeStats.Models[workspaceModel]
			require.GreaterOrEqual(t, calls, 1, "the turn must reach the mock")
			assert.Equal(t, calls, afterEffort.Requests-beforeEffort.Requests, "every request of the turn carries a level")
			assert.Equal(t, effortLast{Model: workspaceModel, Effort: tc.level}, afterEffort.Last)
			assert.Equal(t, claudeMaxTokens, readLimits(t)[workspaceModel],
				"max_tokens of the last request: the ModelConfig of level %s must hold the model's limit", tc.level)

			found := decodeSuccess[taskHandle](t, c.call(ctx, "find_invocation", findArgs(receipt, ws)))
			assert.Equal(t, task.TaskID, found.TaskID)

			listed := decodeSuccess[struct {
				Runs []struct {
					ID     string `json:"id"`
					Effort string `json:"effort"`
				} `json:"runs"`
			}](t, c.call(ctx, "list_sessions", map[string]any{"agent": agentArgOf(workspaceAgent), "all_states": true}))
			levels := map[string]string{}
			for _, r := range listed.Runs {
				levels[r.ID] = r.Effort
			}
			require.Contains(t, levels, task.SessionID, "list_sessions finds the run at every level")
			assert.Equal(t, tc.effort, levels[task.SessionID])
		})
	}
	require.Len(t, runs, 2)
	assert.NotEqual(t, runs[0], runs[1], "each level has a per-request Agent of its own")
}

// TestPerRequestBranchRefThroughGateway resolves a branch once, at prepare_invoke, to the full commit that the
// receipt pins, and runs on that receipt. invoke_agent and find_invocation take the receipt's workspace (the
// commit) and never the ref.
func TestPerRequestBranchRefThroughGateway(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	const text = "list the files of this repository"
	before := settledStats(t)
	agentsBefore := runAgentNames(t)

	receipt := c.prepareRef(ctx, text, "master")
	require.NotNil(t, receipt.Workspace)
	assert.Equal(t, workspaceRepo, receipt.Workspace.URL)
	assert.Regexp(t, `^[0-9a-f]{40}$`, receipt.Workspace.Commit, "the receipt pins a full commit, not the name")
	assert.Equal(t, &resolvedRef{Name: "master", Type: "branch"}, receipt.ResolvedRef)
	assert.Equal(t, "verified", receipt.CommitCheck)
	assert.Regexp(t, runAgentName, receipt.RunAgent)
	assert.False(t, takeRunAgent(t, receipt.RunAgent), "prepare_invoke is read-only: it created no Agent")
	assertNoModelCall(t, before)
	assert.Equal(t, agentsBefore, runAgentNames(t))

	head := c.prepareRef(ctx, text, "HEAD")
	require.NotNil(t, head.Workspace)
	assert.Regexp(t, `^[0-9a-f]{40}$`, head.Workspace.Commit)
	require.NotNil(t, head.ResolvedRef)
	assert.Equal(t, "branch", head.ResolvedRef.Type)
	assert.NotEmpty(t, head.ResolvedRef.Name, "HEAD is shown as the default branch it names")

	task, repeats := c.invoke(ctx, invokeArgs(receipt, text, receipt.Workspace))
	t.Logf("the per-request Agent %s was ready after %d repeats of invoke_agent", receipt.RunAgent, repeats)
	spec, ready := readRunAgent(t, receipt.RunAgent)
	assert.Equal(t, thinWorkspaceSpec(workspaceAgent, receipt.Workspace), spec, "the Agent is pinned to the resolved commit, with no ref in it")
	assert.True(t, ready)
	assert.Contains(t, c.awaitCompleted(ctx, task), fmt.Sprintf(markerFmt, workspaceModel))
	assert.Equal(t, 1, modelCalls(before, settledStats(t)), "one message, one model call")
	found := decodeSuccess[taskHandle](t, c.call(ctx, "find_invocation", findArgs(receipt, receipt.Workspace)))
	assert.Equal(t, task.TaskID, found.TaskID)
}

// refusal is one call that must be refused before any Agent is created and any message is sent.
type refusal struct {
	name string
	tool string
	args map[string]any
	// code is the tool error's code; empty accepts a protocol-level refusal of the arguments as well (the
	// workspace shape is closed, so an extra or a missing key never reaches a handler).
	code string
}

// withWorkspace sets the workspace of a call's arguments to one that may carry keys workspaceArg cannot.
func withWorkspace(args map[string]any, ws map[string]any) map[string]any {
	args["workspace"] = ws
	return args
}

func TestPerRequestRefusals(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	const text = "list the files of this repository"
	before := settledStats(t)
	agentsBefore := runAgentNames(t)

	prepared := c.prepare(ctx, text, pinnedWorkspace())
	plain := c.prepare(ctx, text, nil)
	assert.Nil(t, plain.Workspace)
	assert.Empty(t, plain.RunAgent)
	assert.Equal(t, workspaceModel, plain.Model, "a plain receipt for a declared agent shows where the request goes")

	const (
		gone    = "0123456789abcdef0123456789abcdef01234567"
		upper   = "7FD1A60B01F91B314F59955A4E4D4E80D8EDF11D"
		sha256h = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d7fd1a60b01f91b314f59955a"
	)
	prepare := func(name, agent string, ws any, code string) refusal {
		args := map[string]any{"agent": agentArgOf(agent), "message": text}
		if ws != nil {
			args["workspace"] = ws
		}
		return refusal{name: name, tool: "prepare_invoke", args: args, code: code}
	}
	ws := workspaceOf
	invoke := func(name string, args map[string]any, code string) refusal {
		return refusal{name: name, tool: "invoke_agent", args: args, code: code}
	}
	other := ws("https://github.com/octocat/Spoon-Knife", workspaceCommit)
	syncArgs := invokeArgs(prepared, text, pinnedWorkspace())
	delete(syncArgs, "return_immediately")
	changedMessage := invokeArgs(prepared, text+" ", pinnedWorkspace())
	continuation := prepare("a workspace on a continuation", workspaceAgent, pinnedWorkspace(), "invalid_argument")
	delete(continuation.args, "agent")
	continuation.args["session_id"] = "00000000-0000-4000-8000-000000000000"

	for _, tc := range []refusal{
		prepare("a host other than github.com", workspaceAgent, ws("https://gitlab.com/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("a host that only begins with github.com", workspaceAgent, ws("https://github.com.example.invalid/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("a plain http URL", workspaceAgent, ws("http://github.com/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("an upper-case host", workspaceAgent, ws("https://GitHub.com/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("a port", workspaceAgent, ws("https://github.com:8443/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("a user in the URL", workspaceAgent, ws("https://user@github.com/octocat/Hello-World", workspaceCommit), "invalid_argument"),
		prepare("a .git suffix", workspaceAgent, ws(workspaceRepo+".git", workspaceCommit), "invalid_argument"),
		prepare("a trailing slash", workspaceAgent, ws(workspaceRepo+"/", workspaceCommit), "invalid_argument"),
		prepare("a third path segment", workspaceAgent, ws(workspaceRepo+"/tree/master", workspaceCommit), "invalid_argument"),
		prepare("a query", workspaceAgent, ws(workspaceRepo+"?ref=master", workspaceCommit), "invalid_argument"),
		prepare("a branch name", workspaceAgent, ws(workspaceRepo, "master"), "invalid_argument"),
		prepare("a ref path", workspaceAgent, ws(workspaceRepo, "refs/heads/master"), "invalid_argument"),
		prepare("a short commit", workspaceAgent, ws(workspaceRepo, workspaceCommit[:7]), "invalid_argument"),
		prepare("an upper-case commit", workspaceAgent, ws(workspaceRepo, upper), "invalid_argument"),
		prepare("a commit of 64 hex characters", workspaceAgent, ws(workspaceRepo, sha256h), "invalid_argument"),
		prepare("an empty commit", workspaceAgent, ws(workspaceRepo, ""), "invalid_argument"),
		prepare("a credential key beside url and commit", workspaceAgent,
			map[string]any{"url": workspaceRepo, "commit": workspaceCommit, "credentialRef": map[string]any{"name": "x", "key": "token"}}, ""),
		prepare("a secretName beside url and commit", workspaceAgent,
			map[string]any{"url": workspaceRepo, "commit": workspaceCommit, "secretName": "x"}, ""),
		prepare("a token beside url and commit", workspaceAgent,
			map[string]any{"url": workspaceRepo, "commit": workspaceCommit, "token": "synthetic"}, ""),
		prepare("neither a commit nor a ref", workspaceAgent, map[string]any{"url": workspaceRepo}, "invalid_argument"),
		prepare("both a commit and a ref", workspaceAgent,
			map[string]any{"url": workspaceRepo, "commit": workspaceCommit, "ref": "master"}, "invalid_argument"),
		prepare("a commit given as the ref", workspaceAgent, refWorkspace(workspaceCommit), "invalid_argument"),
		prepare("a 64-hex commit given as the ref", workspaceAgent, refWorkspace(sha256h), "invalid_argument"),
		prepare("a full ref path as the ref", workspaceAgent, refWorkspace("refs/heads/master"), "invalid_argument"),
		prepare("a ref with two dots", workspaceAgent, refWorkspace("a..b"), "invalid_argument"),
		prepare("a ref with a space", workspaceAgent, refWorkspace("a b"), "invalid_argument"),
		prepare("a ref that is not a branch or tag of the repository", workspaceAgent, refWorkspace("drydock-e2e-no-such-branch"), "workspace_not_found"),
		prepare("a ref of a repository GitHub does not serve", workspaceAgent,
			map[string]any{"url": "https://github.com/octocat/this-repository-does-not-exist-drydock-e2e", "ref": "master"}, "workspace_not_found"),
		prepare("an allowed agent the release does not declare", undeclaredAgent, pinnedWorkspace(), "permission_denied"),
		prepare("an installed persona without the workspace key", messageOnlyAgent, pinnedWorkspace(), "permission_denied"),
		continuation,
		prepare("a commit GitHub does not serve", workspaceAgent, ws(workspaceRepo, gone), "workspace_not_found"),
		prepare("a repository GitHub does not serve", workspaceAgent,
			ws("https://github.com/octocat/this-repository-does-not-exist-drydock-e2e", workspaceCommit), "workspace_not_found"),
		invoke("a synchronous call with a workspace", syncArgs, "invalid_argument"),
		invoke("a ref instead of the receipt's commit", withWorkspace(invokeArgs(prepared, text, nil), refWorkspace("master")), ""),
		invoke("the receipt's commit and a ref", withWorkspace(invokeArgs(prepared, text, nil),
			map[string]any{"url": workspaceRepo, "commit": workspaceCommit, "ref": "master"}), ""),
		{name: "find_invocation with a ref", tool: "find_invocation", args: withWorkspace(findArgs(prepared, nil), refWorkspace("master"))},
		invoke("another repository than the receipt", invokeArgs(prepared, text, other), "invalid_argument"),
		invoke("another commit than the receipt", invokeArgs(prepared, text, ws(workspaceRepo, strings.Repeat("a", 40))), "invalid_argument"),
		invoke("no workspace for a receipt that had one", invokeArgs(prepared, text, nil), "invalid_argument"),
		invoke("a workspace for a receipt that had none", invokeArgs(plain, text, pinnedWorkspace()), "invalid_argument"),
		invoke("other message bytes than the receipt", changedMessage, "invalid_argument"),
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer c.as(t)()
			res, err := c.try(ctx, tc.tool, tc.args)
			if tc.code == "" {
				assert.True(t, err != nil || res.IsError, "the call must be refused")
				return
			}
			require.NoError(t, err)
			requireRefused(t, res, tc.code)
		})
	}
	// Never invoked, whatever it answers: prepare_invoke creates and sends nothing.
	t.Run("a repository over the size limit", func(t *testing.T) {
		defer c.as(t)()
		res, err := c.try(ctx, "prepare_invoke", map[string]any{"agent": agentArgOf(workspaceAgent), "message": text, "workspace": ws(hugeRepo, hugeCommit)})
		require.NoError(t, err)
		require.NotNil(t, res)
		if !res.IsError {
			check := decodeSuccess[workspaceReceipt](t, res).SizeCheck
			require.Equal(t, "not_checked", check, "a receipt for a repository this large")
			t.Skip("api.github.com's request limit is used up for this address: the size was not checked")
		}
		assert.Contains(t, []string{"workspace_too_large", "workspace_size_unknown"}, errorCode(res), toolText(res))
	})
	assert.Equal(t, agentsBefore, runAgentNames(t), "no refusal created an Agent")
	assertNoModelCall(t, before)
}

func TestPerRequestSessionAfterAgentDeleted(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	run := startWorkspaceRun(ctx, t, c, "list the files of this repository")
	session := run.task.SessionID

	// A receipt for a continuation, prepared while the Agent exists: the refusals below must come from the
	// missing Agent and not from a receipt that cannot be made.
	const followUp = "name the one file of this repository"
	cont := decodeSuccess[workspaceReceipt](t, c.call(ctx, "prepare_invoke", map[string]any{"session_id": session, "message": followUp}))
	assert.Equal(t, "continue", cont.SessionMode)
	assert.Equal(t, run.receipt.RunAgent, cont.Agent.Name, "the continuation's agent is the per-request Agent its session ran on")

	deleteRunAgent(t, run.receipt.RunAgent)
	settled := settledStats(t)

	t.Run("the results stay readable", func(t *testing.T) {
		defer c.as(t)()
		assert.Contains(t, c.awaitCompleted(ctx, run.task), fmt.Sprintf(markerFmt, workspaceModel))
		tasks := decodeSuccess[struct {
			SessionID string `json:"session_id"`
			Tasks     []struct {
				TaskID string `json:"task_id"`
			} `json:"tasks"`
		}](t, c.call(ctx, "list_tasks", map[string]any{"session_id": session}))
		assert.Equal(t, session, tasks.SessionID)
		require.Len(t, tasks.Tasks, 1)
		assert.Equal(t, run.task.TaskID, tasks.Tasks[0].TaskID)
	})
	t.Run("a continuation is workspace_gone in every mode", func(t *testing.T) {
		defer c.as(t)()
		for name, call := range map[string]struct {
			tool string
			args map[string]any
		}{
			"prepare_invoke":            {"prepare_invoke", map[string]any{"session_id": session, "message": followUp}},
			"asynchronous invoke_agent": {"invoke_agent", map[string]any{"session_id": session, "message": followUp, "message_id": cont.MessageID, "return_immediately": true}},
			"synchronous invoke_agent":  {"invoke_agent", map[string]any{"session_id": session, "message": followUp}},
		} {
			requireRefused(t, c.call(ctx, call.tool, call.args), "workspace_gone")
			t.Log(name + " answered workspace_gone")
		}
	})
	assert.NotContains(t, runAgentNames(t), run.receipt.RunAgent, "a refused continuation does not recreate the Agent")
	assertNoModelCall(t, settled)
}

// TestPerRequestResendAfterRecreate pins what docs/resilience.md records: after an accepted send, the
// per-request Agent is deleted (the sweep makes that an everyday event) and the client sends the same message
// ID again without reconciling. The filter recreates the Agent and sends; kagent keys the first send on the
// caller and the message ID, not on the Agent's UID, so it returns the task and session it accepted and the
// model is not called again. A kagent change that stops deduplicating fails here. The log line keeps the
// numbers in the CI log.
func TestPerRequestResendAfterRecreate(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	run := startWorkspaceRun(ctx, t, c, "list the files of this repository")
	afterFirst := settledStats(t)
	require.Equal(t, 1, modelCalls(run.before, afterFirst), "the first send is one model call")
	firstUID := jsonPath(t, nsKagent, "agent.api.kagent.dev/"+run.receipt.RunAgent, "{.metadata.uid}")
	require.NotEmpty(t, firstUID)

	deleteRunAgent(t, run.receipt.RunAgent)
	res, repeats := c.invokeResult(ctx, invokeArgs(run.receipt, run.message, pinnedWorkspace()))
	afterResend := settledStats(t)
	recreated := jsonPath(t, nsKagent, "agent.api.kagent.dev/"+run.receipt.RunAgent, "{.metadata.uid}")
	var again taskHandle
	if !res.IsError {
		again = decodeAs[taskHandle](t, res)
	}
	t.Logf("RESEND-AFTER-RECREATE: agent_recreated=%t new_uid=%t repeats=%d accepted=%t error_code=%q "+
		"same_task=%t same_session=%t model_calls_after_the_resend=%d",
		recreated != "", recreated != firstUID, repeats, !res.IsError, errorCode(res),
		again.TaskID == run.task.TaskID, again.SessionID == run.task.SessionID, modelCalls(afterFirst, afterResend))
	assert.NotEmpty(t, recreated, "the filter recreated the Agent")
	assert.NotEqual(t, firstUID, recreated, "the recreated Agent is another object")
	require.False(t, res.IsError, "the resend must be accepted, got %q", errorCode(res))
	assert.Equal(t, run.task.TaskID, again.TaskID, "kagent returns the task it already accepted")
	assert.Equal(t, run.task.SessionID, again.SessionID, "and the session it ran in")
	assert.Equal(t, 0, modelCalls(afterFirst, afterResend), "a resend after the Agent was recreated runs the model no more")
	count := 0
	for _, name := range runAgentNames(t) {
		if name == run.receipt.RunAgent {
			count++
		}
	}
	assert.LessOrEqual(t, count, 1, "never two Agents of one name")
}

// gatewayReply is an HTTP answer from the orchestration gateway.
type gatewayReply struct {
	status int
	// edge holds the X-Drydock-Edge values: the route's response filter sets it, so a request that matched no
	// route never has it.
	edge []string
	body string
}

// gatewayRequest sends one HTTP request to the gateway through client (which adds the bearer). A success
// status without the edge marker is an error of the client's transport, and so a failure here.
func gatewayRequest(ctx context.Context, t *testing.T, client *http.Client, method, path string, headers map[string]string, body string) gatewayReply {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, orchestrationOrigin(t)+path, rdr)
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	require.NoError(t, err, "the gateway did not answer, or answered with a success status and no edge marker")
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	require.NoError(t, err)
	return gatewayReply{status: resp.StatusCode, edge: resp.Header.Values("X-Drydock-Edge"), body: string(data)}
}

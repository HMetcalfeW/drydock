package gatewayreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The per-request workspace run with two caller identities (the hosted CI fixture installs both). The owner
// runs one request on a per-request Agent; the other identity, asking for the same agent, repository and
// commit, must get an Agent of its own and must reach nothing of the owner's: not the session, not a
// continuation, not the receipt, and no row for it in list_runs.
const (
	// workspaceURL and workspaceCommit are GitHub's own public sample repository at a pinned commit.
	workspaceURL    = "https://github.com/octocat/Hello-World"
	workspaceCommit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	workspaceAgent  = "sample"
	workspaceText   = "list the files of this repository"
	// workspaceBudget bounds how long the owner repeats an invoke_agent that answers workspace_preparing, and
	// workspaceRetry is the wait between repeats (the filter asks for about 15 seconds).
	workspaceBudget = 6 * time.Minute
	workspaceRetry  = 15 * time.Second
	prepareRetry    = 5 * time.Second
	workspaceCall   = 100 * time.Second
)

var runAgentPattern = regexp.MustCompile(`^dd-run-[0-9a-f]{20}$`)

type workspaceRef struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

// workspaceReceipt is prepare_invoke's receipt for a request with a workspace.
type workspaceReceipt struct {
	prepareReceipt
	Workspace   *workspaceRef `json:"workspace"`
	RunAgent    string        `json:"run_agent"`
	CommitCheck string        `json:"commit_check"`
	Model       string        `json:"model"`
	Provider    string        `json:"provider"`
}

type workspaceAcceptance struct {
	owner, other gateway
	// budget, retry and poll are the wait for the owner's Agent, between its repeats and between task reads.
	budget, retry, poll time.Duration
	// prepareRetry is the wait before a prepare is asked again.
	prepareRetry time.Duration
	logf         func(string, ...any)
}

func agentArg(name string) map[string]string {
	return map[string]string{"namespace": "kagent", "name": name}
}

// prepare asks prepare_invoke with a workspace, at most twice more when GitHub gave the gateway no usable
// answer. A prepare creates and sends nothing, so nothing is resubmitted.
func (w workspaceAcceptance) prepare(ctx context.Context, g gateway, ws workspaceRef) (workspaceReceipt, error) {
	var receipt workspaceReceipt
	args := map[string]any{"agent": agentArg(workspaceAgent), "message": workspaceText, "workspace": ws}
	for try := 1; ; try++ {
		result, err := g.callMCPToolRaw(ctx, "prepare_invoke", args)
		if err != nil {
			return receipt, err
		}
		if !result.IsError {
			data, err := json.Marshal(result.StructuredContent)
			if err != nil || jsonv2.Unmarshal(data, &receipt) != nil {
				return receipt, errors.New("could not decode MCP prepare_invoke structured content")
			}
			return receipt, nil
		}
		code, _ := result.Meta["kagent.dev/error-code"].(string)
		if try == 3 || code != "workspace_size_unknown" && code != "workspace_unresolved" {
			return receipt, errors.New("unexpected MCP prepare_invoke tool error")
		}
		w.logf("prepare_invoke answered %s: asking again in %s", code, w.prepareRetry)
		select {
		case <-ctx.Done():
			return receipt, ctx.Err()
		case <-time.After(w.prepareRetry):
		}
	}
}

func (r workspaceReceipt) invokeArgs() map[string]any {
	return map[string]any{
		"agent": agentArg(workspaceAgent), "message": workspaceText, "message_id": r.MessageID,
		"return_immediately": true, "workspace": r.Workspace,
	}
}

func (r workspaceReceipt) findArgs() map[string]any {
	args := findInvocationArgs(r.prepareReceipt)
	args["workspace"] = r.Workspace
	return args
}

// checkReceipt requires what prepare_invoke promises for a workspace request.
func checkReceipt(r workspaceReceipt, ws workspaceRef, who string) error {
	switch {
	case r.Workspace == nil || *r.Workspace != ws:
		return errors.New(who + "'s receipt does not carry the workspace that was asked for")
	case !runAgentPattern.MatchString(r.RunAgent):
		return errors.New(who + "'s receipt does not name a per-request agent")
	case r.CommitCheck != "verified" && r.CommitCheck != "unverified":
		return errors.New(who + "'s receipt has no commit check")
	case r.Agent.Namespace != "kagent" || r.Agent.Name != workspaceAgent || r.SessionMode != "fresh":
		return errors.New(who + "'s receipt does not name the definition for a fresh request")
	case r.Model == "" || r.Provider != "mock":
		return errors.New(who + "'s receipt does not show the mock model it will run on")
	}
	return nil
}

// invoke dispatches the receipt, repeating the identical call while the per-request agent is preparing. A
// repeat is the same message ID and bytes: the filter reached no send in a call that answered preparing.
func (w workspaceAcceptance) invoke(ctx context.Context, g gateway, r workspaceReceipt) (asyncTaskReply, error) {
	deadline := time.Now().Add(w.budget)
	for {
		result, err := g.callMCPToolRaw(ctx, "invoke_agent", r.invokeArgs())
		if err != nil {
			return asyncTaskReply{}, err
		}
		if !result.IsError {
			var reply asyncTaskReply
			raw, err := json.Marshal(result.StructuredContent)
			if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Kind != "task" || reply.MessageID != r.MessageID {
				return asyncTaskReply{}, errors.New("the owner's invoke_agent did not return its task")
			}
			return reply, nil
		}
		code, _ := result.Meta["kagent.dev/error-code"].(string)
		if code != "workspace_preparing" {
			return asyncTaskReply{}, errors.New("the owner's invoke_agent was refused with " + allowlistedValue(code,
				"workspace_failed", "workspace_not_found", "invalid_argument", "permission_denied", "resource_exhausted",
				"failed_precondition", "internal", "outcome_unknown", "not_found"))
		}
		if time.Now().After(deadline) {
			return asyncTaskReply{}, errors.New("the owner's per-request agent did not become ready in time")
		}
		select {
		case <-ctx.Done():
			return asyncTaskReply{}, errors.New("the owner's per-request agent did not become ready before the deadline")
		case <-time.After(w.retry):
		}
	}
}

// awaitCompleted reads the owner's task until it completes with the mock's answer to the owner's message.
func (w workspaceAcceptance) awaitCompleted(ctx context.Context, ref taskRef, messageID string) error {
	for {
		task, err := w.owner.readMCP(ctx, ref)
		if err != nil {
			return errors.New("the owner could not read its task: " + err.Error())
		}
		switch task.Status.State {
		case completed:
			if text, err := reviewArtifactText(task); err != nil || text != mockReply {
				return errors.New("the owner's task did not return the mock model's answer")
			}
			for _, m := range task.History {
				if m.ID == messageID {
					return nil
				}
			}
			return errors.New("the owner's task does not hold the prepared message")
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return errors.New("the owner's task ended without completing")
		}
		select {
		case <-ctx.Done():
			return errors.New("the owner's task did not complete before the deadline")
		case <-time.After(w.poll):
		}
	}
}

func (w workspaceAcceptance) verify(ctx context.Context) error {
	ws := workspaceRef{URL: workspaceURL, Commit: workspaceCommit}
	own, err := w.prepare(ctx, w.owner, ws)
	if err != nil {
		return errors.New("the owner's prepare_invoke with a workspace failed: " + err.Error())
	}
	if err := checkReceipt(own, ws, "the owner"); err != nil {
		return err
	}
	other, err := w.prepare(ctx, w.other, ws)
	if err != nil {
		return errors.New("the other caller's prepare_invoke with a workspace failed: " + err.Error())
	}
	if err := checkReceipt(other, ws, "the other caller"); err != nil {
		return err
	}
	if other.RunAgent == own.RunAgent || other.PrincipalFingerprint == own.PrincipalFingerprint {
		return errors.New("the other caller's receipt names the owner's per-request agent")
	}

	reply, err := w.invoke(ctx, w.owner, own)
	if err != nil {
		return err
	}
	ref := taskRef{ID: reply.TaskID, ContextID: reply.SessionID}
	if !ref.valid() {
		return errors.New("the owner's invoke_agent returned an invalid task handle")
	}
	if err := w.awaitCompleted(ctx, ref, own.MessageID); err != nil {
		return err
	}
	var found asyncTaskReply
	if _, err := w.owner.callMCPTool(ctx, "find_invocation", own.findArgs(), &found); err != nil ||
		found.TaskID != ref.ID || found.SessionID != ref.ContextID {
		return errors.New("the owner could not reconcile its receipt to its task")
	}
	return w.verifyOtherCaller(ctx, own, ref)
}

// runList is what list_runs answers, as far as the isolation check reads it.
type runList struct {
	Runs []struct {
		SessionID string `json:"session_id"`
	} `json:"runs"`
	Preparing []struct {
		RunAgent string `json:"run_agent"`
	} `json:"preparing"`
}

// shows reports whether the list holds the session, or the per-request agent as still preparing.
func (l runList) shows(sessionID, runAgent string) bool {
	for _, run := range l.Runs {
		if run.SessionID == sessionID {
			return true
		}
	}
	for _, run := range l.Preparing {
		if run.RunAgent == runAgent {
			return true
		}
	}
	return false
}

// verifyRunList requires the owner's run in the owner's list_runs, so that its absence from the other
// caller's is not an empty answer.
func (w workspaceAcceptance) verifyRunList(ctx context.Context, own workspaceReceipt, ref taskRef) error {
	var mine, theirs runList
	if _, err := w.owner.callMCPTool(ctx, "list_runs", map[string]any{}, &mine); err != nil || !mine.shows(ref.ContextID, own.RunAgent) {
		return errors.New("the owner's list_runs did not show its own run")
	}
	if _, err := w.other.callMCPTool(ctx, "list_runs", map[string]any{}, &theirs); err != nil {
		return errors.New("the other caller could not call list_runs")
	}
	if theirs.shows(ref.ContextID, own.RunAgent) {
		return errors.New("the other caller's list_runs showed the owner's run")
	}
	return nil
}

// verifyOtherCaller is the isolation half: nothing the owner's run made is reachable by the other caller.
func (w workspaceAcceptance) verifyOtherCaller(ctx context.Context, own workspaceReceipt, ref taskRef) error {
	if _, err := w.other.readMCP(ctx, ref); !errors.Is(err, errTaskHidden) {
		return errors.New("the other caller could read the owner's per-request task")
	}
	if _, err := w.other.listMCPTasks(ctx, ref.ContextID, 10, "", mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return errors.New("the other caller could list the owner's per-request session")
	}
	_, err := w.other.callMCPTool(ctx, "prepare_invoke", map[string]any{"session_id": ref.ContextID, "message": workspaceText}, &prepareReceipt{})
	if !errors.Is(err, errTaskHidden) {
		return errors.New("the other caller could prepare a continuation of the owner's per-request session")
	}
	if err := requireMCPToolErrorCode(ctx, w.other, "invoke_agent", own.invokeArgs(), "invalid_argument"); err != nil {
		return errors.New("the other caller was not refused when it sent the owner's receipt")
	}
	if err := requireMCPToolErrorCode(ctx, w.other, "find_invocation", own.findArgs(), "outcome_unknown"); err != nil {
		return errors.New("the other caller was not told outcome_unknown for the owner's receipt")
	}
	return w.verifyRunList(ctx, own, ref)
}

// loadWorkspaceAcceptance builds the two callers from the process environment, as loadAcceptance does for the
// review run. Each client may wait for a per-request Agent, so its timeout is longer than the review run's.
func loadWorkspaceAcceptance(lookup func(string) string, rt http.RoundTripper, runID string) (workspaceAcceptance, error) {
	origin, err := gatewayOrigin(lookup("DRYDOCK_GATEWAY_URL"))
	if err != nil {
		return workspaceAcceptance{}, err
	}
	owner, other := lookup("DRYDOCK_GATEWAY_TOKEN"), lookup("DRYDOCK_GATEWAY_OTHER_TOKEN")
	if len(owner) > maxBearer || len(other) > maxBearer || !bearerValue.MatchString(owner) || !bearerValue.MatchString(other) || owner == other {
		return workspaceAcceptance{}, errors.New("DRYDOCK_GATEWAY_TOKEN and DRYDOCK_GATEWAY_OTHER_TOKEN must be distinct bearer values")
	}
	clients := [2]*http.Client{gatewayClient(rt, origin, owner, runID), gatewayClient(rt, origin, other, runID)}
	for _, c := range clients {
		c.Timeout = workspaceCall
	}
	return workspaceAcceptance{
		owner: gateway{origin: origin, http: clients[0]}, other: gateway{origin: origin, http: clients[1]},
		budget: workspaceBudget, retry: workspaceRetry, poll: 2 * time.Second,
		prepareRetry: prepareRetry, logf: func(string, ...any) {},
	}, nil
}

// TestGatewayWorkspaceTwoCallers runs only in the hosted CI mock fixture, which installs the orchestration
// gateway with two callers and gives the sandbox and the filter access to github.com.
func TestGatewayWorkspaceTwoCallers(t *testing.T) {
	if os.Getenv("DRYDOCK_GATEWAY_CI_WORKSPACE") != "true" {
		t.Skip("requires the hosted CI mock fixture (DRYDOCK_GATEWAY_CI_WORKSPACE=true)")
	}
	origin := os.Getenv("DRYDOCK_GATEWAY_URL")
	require.True(t, hostedFixture(origin) && os.Getenv("DRYDOCK_GATEWAY_REVIEW") == mockMode && os.Getenv("DRYDOCK_GATEWAY_CI_MOCK") == "true",
		"the workspace run is reserved for the hosted CI mock fixture")
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        gatewayTLSConfig(t),
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.Cleanup(transport.CloseIdleConnections)
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	runID := "drydock-acceptance-" + hex.EncodeToString(nonce[:])
	cfg, err := loadWorkspaceAcceptance(os.Getenv, transport, runID)
	require.NoError(t, err)
	cfg.logf = t.Logf
	t.Logf("Gateway access-log correlation ID %s", runID)
	ctx, cancel := context.WithTimeout(t.Context(), workspaceBudget+3*time.Minute)
	defer cancel()
	require.NoError(t, cfg.verify(ctx))
}

// workspaceFake is a gateway that answers the tools of a workspace run for two callers, each a way the
// isolation can fail or the owner can be kept waiting.
type workspaceFake struct {
	t       *testing.T
	variant string
	mu      sync.Mutex
	// preparing is how many invoke_agent calls of the owner still answer workspace_preparing.
	preparing int
	invokes   int
	// badPrepares is how many prepare_invoke calls still answer badCode.
	badPrepares int
	badCode     string
}

const (
	fakeOwnerFP  = "aaaaaaaaaaaaaaaa"
	fakeOtherFP  = "bbbbbbbbbbbbbbbb"
	fakeOwnerRun = "dd-run-aaaaaaaaaaaaaaaaaaaa"
	fakeOtherRun = "dd-run-bbbbbbbbbbbbbbbbbbbb"
	fakeOwnerMsg = "ddm-1700000000-00000000000000000000000000000001-aaaaaaaaaaaaaaaa"
	fakeOtherMsg = "ddm-1700000000-00000000000000000000000000000002-bbbbbbbbbbbbbbbb"
)

func (f *workspaceFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	owner := r.Header.Get("Authorization") == "Bearer "+fixtureOwner
	if !owner {
		assert.Equal(f.t, "Bearer "+fixtureOther, r.Header.Get("Authorization"))
	}
	defer func() { _ = r.Body.Close() }()
	var call fixtureRequest
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		return nil, err
	}
	if call.Method != "tools/call" {
		return (&fixture{t: f.t}).mcp(call, owner)
	}
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	switch params.Name {
	case "prepare_invoke":
		if f.badPrepares > 0 {
			f.badPrepares--
			return f.failure(call.ID, f.badCode, nil)
		}
		return f.prepare(call.ID, owner, params.Arguments)
	case "invoke_agent":
		return f.invoke(call.ID, owner, params.Arguments)
	case "find_invocation":
		if owner || f.variant == "the other finds the owner's invocation" {
			return f.task(call.ID)
		}
		return f.failure(call.ID, "outcome_unknown", nil)
	case "get_task":
		return f.read(call.ID, owner)
	case "list_tasks":
		if owner || f.variant == "the other lists the owner's session" {
			return wireResponse(call.ID, "result", map[string]any{"structuredContent": map[string]any{
				"session_id": firstTask.ContextID, "total_size": 1, "next_page_token": "",
				"tasks": []map[string]any{{"task_id": firstTask.ID, "state": completed}},
			}}, true)
		}
		return mcpDenial(call.ID, "not_found", "session or task not found")
	case "list_runs":
		return f.list(call.ID, owner)
	}
	return nil, errors.New("unexpected workspace fixture tool")
}

// list answers list_runs, in which the owner's run is the owner's alone unless the variant says otherwise.
func (f *workspaceFake) list(id json.RawMessage, owner bool) (*http.Response, error) {
	if !owner && f.variant == "the other cannot list its runs" {
		return f.failure(id, "internal", nil)
	}
	runs, preparing := []map[string]any{}, []map[string]any{}
	if owner && f.variant != "the owner's list omits its run" || !owner && f.variant == "the other lists the owner's run" {
		runs = append(runs, map[string]any{"session_id": firstTask.ContextID, "task_id": firstTask.ID, "state": completed})
	}
	if !owner && f.variant == "the other sees the owner's run preparing" {
		preparing = append(preparing, map[string]any{"run_agent": fakeOwnerRun})
	}
	return wireResponse(id, "result", map[string]any{"structuredContent": map[string]any{
		"runs": runs, "preparing": preparing, "truncated": false,
	}}, true)
}

func (f *workspaceFake) failure(id json.RawMessage, code string, structured any) (*http.Response, error) {
	result := map[string]any{
		"isError": true, "_meta": map[string]string{"kagent.dev/error-code": code},
		"content": []any{map[string]string{"type": "text", "text": "refused"}},
	}
	if structured != nil {
		result["structuredContent"] = structured
	}
	return wireResponse(id, "result", result, true)
}

func (f *workspaceFake) prepare(id json.RawMessage, owner bool, args map[string]any) (*http.Response, error) {
	if _, continuing := args["session_id"]; continuing {
		if f.variant != "the other continues the owner's session" {
			return mcpDenial(id, "not_found", "session or task not found")
		}
		return wireResponse(id, "result", map[string]any{"structuredContent": map[string]any{"message_id": fakeOtherMsg}}, true)
	}
	receipt := map[string]any{
		"message_id": fakeOwnerMsg, "origin": fixtureURL, "principal_fingerprint": fakeOwnerFP,
		"agent": agentArg(workspaceAgent), "session_mode": "fresh", "content_sha256": strings.Repeat("c", 64),
		"expires_at": "2026-12-21T00:00:00Z", "workspace": args["workspace"], "run_agent": fakeOwnerRun,
		"commit_check": "verified", "model": "claude-opus-5-6", "provider": "mock",
	}
	if !owner {
		receipt["message_id"], receipt["principal_fingerprint"], receipt["run_agent"] = fakeOtherMsg, fakeOtherFP, fakeOtherRun
		if f.variant == "the other gets the owner's per-request agent" {
			receipt["run_agent"] = fakeOwnerRun
		}
	}
	if f.variant == "the receipt drops the workspace" {
		delete(receipt, "workspace")
	}
	return wireResponse(id, "result", map[string]any{"structuredContent": receipt}, true)
}

func (f *workspaceFake) invoke(id json.RawMessage, owner bool, args map[string]any) (*http.Response, error) {
	if !owner {
		if args["message_id"] == fakeOwnerMsg && f.variant != "the other sends with the owner's receipt" {
			return f.failure(id, "invalid_argument", nil)
		}
		return f.task(id)
	}
	f.invokes++
	if f.preparing > 0 {
		f.preparing--
		return f.failure(id, "workspace_preparing", map[string]any{
			"kind": "preparing", "run_agent": fakeOwnerRun, "message_id": fakeOwnerMsg, "retry_after_seconds": 15,
		})
	}
	return f.task(id)
}

func (f *workspaceFake) task(id json.RawMessage) (*http.Response, error) {
	return wireResponse(id, "result", map[string]any{"structuredContent": map[string]any{
		"kind": "task", "session_id": firstTask.ContextID, "context_id": firstTask.ContextID,
		"task_id": firstTask.ID, "message_id": fakeOwnerMsg, "state": "TASK_STATE_SUBMITTED",
	}}, true)
}

func (f *workspaceFake) read(id json.RawMessage, owner bool) (*http.Response, error) {
	if !owner && f.variant != "the other reads the owner's task" {
		return mcpDenial(id, "not_found", "session or task not found")
	}
	text, input := mockReply, workspaceText
	return wireResponse(id, "result", map[string]any{"structuredContent": map[string]any{
		"session_id": firstTask.ContextID, "task_id": firstTask.ID, "state": completed,
		"total_items": 2, "from_item": 0, "next_item": 0, "truncated": false,
		"items": []any{
			map[string]any{"index": 0, "message": message{ID: fakeOwnerMsg, Role: "ROLE_USER", Parts: []part{{Text: &input}}}},
			map[string]any{"index": 1, "artifact": artifact{Parts: []part{{Text: &text}}}},
		},
	}}, true)
}

func TestWorkspaceTwoCallersFixture(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preparing int
		budget    time.Duration
		want      string
		invokes   int
	}{
		{name: "the other caller is isolated", invokes: 1},
		{name: "the owner repeats while the agent prepares", preparing: 2, invokes: 3},
		{name: "the owner is kept waiting past the budget", preparing: 1 << 20, budget: 50 * time.Millisecond, want: "did not become ready in time"},
		{name: "the other gets the owner's per-request agent", want: "names the owner's per-request agent", invokes: 0},
		{name: "the receipt drops the workspace", want: "does not carry the workspace"},
		{name: "the other reads the owner's task", want: "could read the owner's per-request task", invokes: 1},
		{name: "the other lists the owner's session", want: "could list the owner's per-request session", invokes: 1},
		{name: "the other continues the owner's session", want: "could prepare a continuation", invokes: 1},
		{name: "the other sends with the owner's receipt", want: "was not refused when it sent the owner's receipt", invokes: 1},
		{name: "the other finds the owner's invocation", want: "was not told outcome_unknown", invokes: 1},
		{name: "the owner's list omits its run", want: "did not show its own run", invokes: 1},
		{name: "the other lists the owner's run", want: "showed the owner's run", invokes: 1},
		{name: "the other sees the owner's run preparing", want: "showed the owner's run", invokes: 1},
		{name: "the other cannot list its runs", want: "could not call list_runs", invokes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &workspaceFake{t: t, variant: tc.name, preparing: tc.preparing}
			cfg, err := loadWorkspaceAcceptance(fixtureEnv, f, fixtureRun)
			require.NoError(t, err)
			cfg.budget, cfg.retry, cfg.poll = time.Minute, time.Millisecond, time.Millisecond
			if tc.budget > 0 {
				cfg.budget = tc.budget
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err = cfg.verify(ctx)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
				f.mu.Lock()
				assert.Equal(t, tc.invokes, f.invokes, "the owner repeats the identical invoke_agent until the agent is ready")
				f.mu.Unlock()
			}
		})
	}
}

func TestWorkspacePrepareRetryFixture(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  string
		bad   int
		want  string
		asked int
	}{
		{name: "an unknown size twice", code: "workspace_size_unknown", bad: 2, asked: 2},
		{name: "an unresolved ref once", code: "workspace_unresolved", bad: 1, asked: 1},
		{name: "a third bad answer", code: "workspace_size_unknown", bad: 3, asked: 2, want: "the owner's prepare_invoke"},
		{name: "another refusal", code: "workspace_too_large", bad: 1, want: "the owner's prepare_invoke"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &workspaceFake{t: t, variant: tc.name, badPrepares: tc.bad, badCode: tc.code}
			cfg, err := loadWorkspaceAcceptance(fixtureEnv, f, fixtureRun)
			require.NoError(t, err)
			asked := 0
			cfg.retry, cfg.poll, cfg.prepareRetry = time.Millisecond, time.Millisecond, time.Millisecond
			cfg.logf = func(string, ...any) { asked++ }
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err = cfg.verify(ctx)
			assert.Equal(t, tc.asked, asked)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckReceipt(t *testing.T) {
	ws := workspaceRef{URL: workspaceURL, Commit: workspaceCommit}
	good := func() workspaceReceipt {
		r := workspaceReceipt{Workspace: &ws, RunAgent: fakeOwnerRun, CommitCheck: "verified", Model: "claude-opus-5-6", Provider: "mock"}
		r.Agent.Namespace, r.Agent.Name, r.SessionMode = "kagent", workspaceAgent, "fresh"
		return r
	}
	for _, tc := range []struct {
		name   string
		mutate func(*workspaceReceipt)
		want   string
	}{
		{"a complete receipt", func(*workspaceReceipt) {}, ""},
		{"an unverified commit is allowed", func(r *workspaceReceipt) { r.CommitCheck = "unverified" }, ""},
		{"no workspace", func(r *workspaceReceipt) { r.Workspace = nil }, "workspace"},
		{"another commit", func(r *workspaceReceipt) {
			r.Workspace = &workspaceRef{URL: workspaceURL, Commit: strings.Repeat("a", 40)}
		}, "workspace"},
		{"a definition's name as the run agent", func(r *workspaceReceipt) { r.RunAgent = workspaceAgent }, "per-request agent"},
		{"a run agent with a short suffix", func(r *workspaceReceipt) { r.RunAgent = "dd-run-abc" }, "per-request agent"},
		{"no commit check", func(r *workspaceReceipt) { r.CommitCheck = "" }, "commit check"},
		{"another agent", func(r *workspaceReceipt) { r.Agent.Name = "review" }, "definition"},
		{"a continuation", func(r *workspaceReceipt) { r.SessionMode = "continue" }, "definition"},
		{"no model", func(r *workspaceReceipt) { r.Model = "" }, "mock model"},
		{"a live provider", func(r *workspaceReceipt) { r.Provider = "anthropic" }, "mock model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := good()
			tc.mutate(&r)
			err := checkReceipt(r, ws, "the owner")
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLoadWorkspaceAcceptance(t *testing.T) {
	env := func(overrides map[string]string) func(string) string {
		return func(key string) string {
			if v, ok := overrides[key]; ok {
				return v
			}
			return fixtureEnv(key)
		}
	}
	for _, tc := range []struct {
		name      string
		overrides map[string]string
		want      string
	}{
		{"two distinct callers", nil, ""},
		{"one token for both callers", map[string]string{"DRYDOCK_GATEWAY_OTHER_TOKEN": fixtureOwner}, "distinct bearer values"},
		{"an unsafe token", map[string]string{"DRYDOCK_GATEWAY_TOKEN": "bad token"}, "distinct bearer values"},
		{"a gateway that is not a bare origin", map[string]string{"DRYDOCK_GATEWAY_URL": "http://localhost:18443"}, "bare HTTPS origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadWorkspaceAcceptance(env(tc.overrides), nil, fixtureRun)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, workspaceCall, cfg.owner.http.Timeout, "a call may wait for a per-request agent")
			assert.Equal(t, workspaceCall, cfg.other.http.Timeout)
		})
	}
}

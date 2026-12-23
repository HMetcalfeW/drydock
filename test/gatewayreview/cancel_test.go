package gatewayreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stopping a run with two caller identities. The owner's run is held working by the mock while the other
// identity, and the owner with the ID of another of its sessions, try to stop it. Both are told not_found,
// and the run goes on to complete.
const (
	cancelTool = "cancel_task"
	// cancelHeldText holds the mock's model call for the longest delay it takes, so the run is still working
	// while the refused stops are sent.
	cancelHeldText  = "DRYDOCK-MOCK-FAULT delay=9s — stop isolation"
	cancelEndedText = "stop isolation: a run that completes"
	canceled        = "TASK_STATE_CANCELED"
	notFoundCode    = "not_found"
	// cancelAwait bounds the wait for one task to complete, and cancelBudget the whole check.
	cancelAwait  = 2 * time.Minute
	cancelBudget = 5 * time.Minute
)

type cancelAcceptance struct {
	owner, other gateway
	// await bounds the reads of one task until it completes, and poll is the wait between them.
	await, poll time.Duration
}

// taskStatus is what get_task's summary and cancel_task answer, as far as this check reads them.
type taskStatus struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
	Reply     string `json:"reply"`
}

func taskArgs(ref taskRef) map[string]any {
	return map[string]any{"session_id": ref.ContextID, "task_id": ref.ID}
}

// start sends one new run of the owner's and returns its task without waiting for it.
func (c cancelAcceptance) start(ctx context.Context, text string) (taskRef, error) {
	agent := map[string]string{"namespace": "kagent", "name": workspaceAgent}
	var receipt prepareReceipt
	if _, err := c.owner.callMCPTool(ctx, "prepare_invoke", map[string]any{"agent": agent, "message": text}, &receipt); err != nil {
		return taskRef{}, errors.New("the owner's prepare_invoke failed: " + err.Error())
	}
	var reply asyncTaskReply
	if _, err := c.owner.callMCPTool(ctx, "invoke_agent", map[string]any{
		"agent": agent, "message": text, "message_id": receipt.MessageID, "return_immediately": true,
	}, &reply); err != nil {
		return taskRef{}, errors.New("the owner's invoke_agent failed: " + err.Error())
	}
	ref := taskRef{ID: reply.TaskID, ContextID: reply.SessionID}
	if reply.Kind != "task" || !ref.valid() {
		return taskRef{}, errors.New("the owner's invoke_agent returned no task handle")
	}
	return ref, nil
}

func (c cancelAcceptance) read(ctx context.Context, ref taskRef) (taskStatus, error) {
	args := taskArgs(ref)
	args["summary"] = true
	var status taskStatus
	if _, err := c.owner.callMCPTool(ctx, "get_task", args, &status); err != nil {
		return status, errors.New("the owner could not read its task: " + err.Error())
	}
	return status, nil
}

// requireWorking requires that the owner's task has not ended.
func (c cancelAcceptance) requireWorking(ctx context.Context, ref taskRef) error {
	status, err := c.read(ctx, ref)
	switch {
	case err != nil:
		return err
	case status.State == canceled:
		return errors.New("a refused cancel_task stopped the owner's task")
	case status.State != "TASK_STATE_SUBMITTED" && status.State != "TASK_STATE_WORKING":
		return errors.New("the owner's task had already ended when the cancels were refused: " + stateName(status.State))
	}
	return nil
}

// awaitAnswer reads the owner's task until it completes with the mock's answer.
func (c cancelAcceptance) awaitAnswer(ctx context.Context, ref taskRef) error {
	last := "none"
	deadline := time.Now().Add(c.await)
	for {
		status, err := c.read(ctx, ref)
		if err != nil {
			return errors.New(err.Error() + " (last state " + last + ")")
		}
		last = stateName(status.State)
		switch status.State {
		case completed:
			if status.Reply != mockReply {
				return errors.New("the owner's task did not return the mock model's answer")
			}
			return nil
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return errors.New("the owner's task ended without completing: " + last)
		}
		if time.Now().After(deadline) {
			return errors.New("the owner's task did not complete in time, last state " + last)
		}
		select {
		case <-ctx.Done():
			return errors.New("the owner's task did not complete before the deadline, last state " + last)
		case <-time.After(c.poll):
		}
	}
}

// stateName keeps a failure message to the states of the protocol.
func stateName(state string) string {
	return allowlistedValue(state, "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING", completed, canceled,
		"TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED")
}

func (c cancelAcceptance) verify(ctx context.Context) error {
	ended, err := c.start(ctx, cancelEndedText)
	if err != nil {
		return err
	}
	if err := c.awaitAnswer(ctx, ended); err != nil {
		return err
	}
	held, err := c.start(ctx, cancelHeldText)
	if err != nil {
		return err
	}
	if err := requireMCPToolErrorCode(ctx, c.other, cancelTool, taskArgs(held), notFoundCode); err != nil {
		return errors.New("the other caller was not refused when it cancelled the owner's task: " + err.Error())
	}
	wrong := taskRef{ID: held.ID, ContextID: ended.ContextID}
	if err := requireMCPToolErrorCode(ctx, c.owner, cancelTool, taskArgs(wrong), notFoundCode); err != nil {
		return errors.New("a cancel with another session of the owner was not refused: " + err.Error())
	}
	if err := c.requireWorking(ctx, held); err != nil {
		return err
	}
	if err := c.awaitAnswer(ctx, held); err != nil {
		return err
	}
	// The owner's own cancel of an ended task answers with the state it ended in, so the refusals above were
	// not from a tool that refuses everyone.
	var status taskStatus
	if _, err := c.owner.callMCPTool(ctx, cancelTool, taskArgs(held), &status); err != nil {
		return errors.New("the owner could not cancel its own completed task: " + err.Error())
	}
	if status.State != completed || status.TaskID != held.ID || status.SessionID != held.ContextID {
		return errors.New("cancel_task of a completed task did not answer with that task as completed: " + stateName(status.State))
	}
	return nil
}

// TestGatewayCancelTwoCallers runs only in the hosted CI mock fixture, which installs the orchestration
// gateway with two callers.
func TestGatewayCancelTwoCallers(t *testing.T) {
	if os.Getenv("DRYDOCK_GATEWAY_CI_WORKSPACE") != "true" {
		t.Skip("requires the hosted CI mock fixture (DRYDOCK_GATEWAY_CI_WORKSPACE=true)")
	}
	origin := os.Getenv("DRYDOCK_GATEWAY_URL")
	require.True(t, hostedFixture(origin) && os.Getenv("DRYDOCK_GATEWAY_REVIEW") == mockMode && os.Getenv("DRYDOCK_GATEWAY_CI_MOCK") == "true",
		"the stop check is reserved for the hosted CI mock fixture")
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        gatewayTLSConfig(t),
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.Cleanup(transport.CloseIdleConnections)
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	runID := "drydock-acceptance-" + hex.EncodeToString(nonce[:])
	callers, err := loadWorkspaceAcceptance(os.Getenv, transport, runID)
	require.NoError(t, err)
	t.Logf("Gateway access-log correlation ID %s", runID)
	ctx, cancel := context.WithTimeout(t.Context(), cancelBudget)
	defer cancel()
	require.NoError(t, cancelAcceptance{owner: callers.owner, other: callers.other, await: cancelAwait, poll: time.Second}.verify(ctx))
}

// cancelFake is a gateway that answers the tools of the stop check for two callers, each variant a way the
// isolation or the check's premise can fail.
type cancelFake struct {
	t       *testing.T
	variant string
	mu      sync.Mutex
	// reads counts the owner's reads of the held task, and refused the cancels of it that were refused.
	reads, refused int
}

var (
	fakeEnded = taskRef{ID: "task-ended", ContextID: "session-ended"}
	fakeHeld  = taskRef{ID: "task-held", ContextID: "session-held"}
)

func (f *cancelFake) RoundTrip(r *http.Request) (*http.Response, error) {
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
	answer := func(structured map[string]any) (*http.Response, error) {
		return wireResponse(call.ID, "result", map[string]any{"structuredContent": structured}, true)
	}
	session, _ := params.Arguments["session_id"].(string)
	task, _ := params.Arguments["task_id"].(string)
	switch params.Name {
	case "prepare_invoke":
		return answer(map[string]any{"message_id": fakeOwnerMsg})
	case "invoke_agent":
		ref := fakeEnded
		if params.Arguments["message"] == cancelHeldText {
			ref = fakeHeld
		}
		return answer(map[string]any{"kind": "task", "session_id": ref.ContextID, "task_id": ref.ID, "state": "TASK_STATE_SUBMITTED"})
	case "get_task":
		assert.Equal(f.t, true, params.Arguments["summary"])
		state := f.state(task)
		reply := mockReply
		if task == fakeHeld.ID && f.variant == "the task completes with another answer" {
			reply = "another answer"
		}
		return answer(map[string]any{"session_id": session, "task_id": task, "state": state, "reply": reply})
	case cancelTool:
		ref := taskRef{ID: task, ContextID: session}
		switch {
		case !owner && f.variant != "the other caller cancels the owner's task":
			f.refused++
			code := notFoundCode
			if f.variant == "the other caller gets another refusal" {
				code = "permission_denied"
			}
			return mcpDenial(call.ID, code, "session or task not found")
		case owner && ref.ID == fakeHeld.ID && ref.ContextID != fakeHeld.ContextID &&
			f.variant != "another session of the owner cancels the task":
			f.refused++
			return mcpDenial(call.ID, notFoundCode, "session or task not found")
		case owner && ref == fakeHeld && f.variant == "the owner cannot cancel its completed task":
			return mcpDenial(call.ID, notFoundCode, "session or task not found")
		}
		state := completed
		if ref == fakeHeld && f.variant == "a completed task is answered as canceled" {
			state = canceled
		}
		if ref == fakeHeld && f.variant == "a completed task is answered for another task" {
			task = fakeEnded.ID
		}
		if ref == fakeHeld && f.variant == "a completed task is answered for another session" {
			session = fakeEnded.ContextID
		}
		return answer(map[string]any{"session_id": session, "task_id": task, "state": state})
	}
	return nil, errors.New("unexpected stop fixture tool")
}

// state is what get_task says: the held task works for the first read after the refusals, then completes.
func (f *cancelFake) state(task string) string {
	if task != fakeHeld.ID {
		return completed
	}
	assert.Equal(f.t, 2, f.refused, "the held task is read only after both refused cancels")
	f.reads++
	switch {
	case f.variant == "the task ended before the cancels":
		return completed
	case f.variant == "a refused cancel stopped the task":
		return canceled
	case f.variant == "the task never completes" || f.reads < 3:
		return "TASK_STATE_WORKING"
	case f.variant == "the task fails":
		return "TASK_STATE_FAILED"
	}
	return completed
}

func TestCancelTwoCallersFixture(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "both cancels are refused and the task completes"},
		{name: "the other caller cancels the owner's task", want: "the other caller was not refused"},
		{name: "the other caller gets another refusal", want: "the other caller was not refused"},
		{name: "another session of the owner cancels the task", want: "another session of the owner was not refused"},
		{name: "the task ended before the cancels", want: "had already ended when the cancels were refused"},
		{name: "a refused cancel stopped the task", want: "a refused cancel_task stopped"},
		{name: "the task fails", want: "ended without completing: TASK_STATE_FAILED"},
		{name: "the task never completes", want: "last state TASK_STATE_WORKING"},
		{name: "the owner cannot cancel its completed task", want: "could not cancel its own completed task"},
		{name: "a completed task is answered as canceled", want: "did not answer with that task as completed"},
		{name: "a completed task is answered for another task", want: "did not answer with that task as completed"},
		{name: "a completed task is answered for another session", want: "did not answer with that task as completed"},
		{name: "the task completes with another answer", want: "did not return the mock model's answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &cancelFake{t: t, variant: tc.name}
			callers, err := loadWorkspaceAcceptance(fixtureEnv, f, fixtureRun)
			require.NoError(t, err)
			check := cancelAcceptance{owner: callers.owner, other: callers.other, await: time.Minute, poll: time.Millisecond}
			if tc.name == "the task never completes" {
				check.await = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			err = check.verify(ctx)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

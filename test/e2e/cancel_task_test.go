//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// cancelHoldSeconds is the longest the mock holds a delayed model call, and the longest Retry-After it asks
	// for.
	cancelHoldSeconds = 9
	// waitPastDelay is longer than the mock holds a delayed call, so a stop that did not hold shows by then.
	waitPastDelay = (cancelHoldSeconds + 3) * time.Second
	// waitPastRetries is longer than both waits of a harness that is refused three times in all, so a run that
	// was not stopped has made its other two tries by then.
	waitPastRetries = (2*cancelHoldSeconds + 6) * time.Second
)

// TestCancelTaskThroughGateway stops runs with cancel_task. A mock fault holds each run, so it is still working
// when the stop is sent, and the mock's counters show what the run asked of the model. A stopped run stays
// stopped, and neither a second stop nor the same invoke_agent again starts anything.
func TestCancelTaskThroughGateway(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()

	// ended is a completed task, whose session is also another session of the same caller.
	var ended taskHandle

	t.Run("a task that has completed keeps its state", func(t *testing.T) {
		defer c.as(t)()
		const message = "cancel-task: a run that ends before the stop"
		receipt := c.prepare(ctx, message, nil)
		task, _ := c.invoke(ctx, invokeArgs(receipt, message, nil))
		c.awaitCompleted(ctx, task)
		before := settledStats(t)
		assert.Equal(t, cancelAnswer(task, "TASK_STATE_COMPLETED"), c.cancelTask(ctx, task), "an ended task is not an error")
		assert.Equal(t, "TASK_STATE_COMPLETED", c.taskState(ctx, task))
		assertNoModelCall(t, before)
		ended = task
	})

	t.Run("a working run is stopped", func(t *testing.T) {
		defer c.as(t)()
		held := holdRun(ctx, t, c, delayFault(cancelHoldSeconds)+" — cancel-task: stop an ordinary run", nil)
		requireStopHolds(ctx, t, c, held, waitPastDelay)
	})

	t.Run("a working repository run is stopped", func(t *testing.T) {
		defer c.as(t)()
		held := holdRun(ctx, t, c, delayFault(cancelHoldSeconds)+" — cancel-task: stop a repository run", pinnedWorkspace())
		requireStopHolds(ctx, t, c, held, waitPastDelay)
	})

	// A run that waits for one delayed answer makes no further call whether or not it is stopped. A run whose
	// every try is refused does: the harness waits as long as Retry-After says and tries twice more. So here the
	// counters show that the stop reached the run.
	t.Run("a stopped run asks the model nothing more, and another session stops nothing", func(t *testing.T) {
		defer c.as(t)()
		require.NotEmpty(t, ended.SessionID, "needs the completed run above")
		held := holdRun(ctx, t, c, retryAfterFault(429, 1, cancelHoldSeconds)+" — cancel-task: stop between tries", nil)
		wrong := held.task
		wrong.SessionID = ended.SessionID
		requireRefused(t, c.call(ctx, "cancel_task", cancelArgs(wrong)), "not_found")
		assert.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, c.taskState(ctx, held.task),
			"a refused stop stops nothing")
		requireStopHolds(ctx, t, c, held, waitPastRetries)
	})
}

// heldRun is a run that was working, with one model call made, when holdRun returned.
type heldRun struct {
	task   taskHandle
	invoke map[string]any
	before mockStats
}

// holdRun sends message, whose mock fault holds the run, and returns once the mock has the run's model call
// and get_task still says that the task has not ended.
func holdRun(ctx context.Context, t *testing.T, c *gatewayCaller, message string, ws *workspaceArg) heldRun {
	t.Helper()
	receipt := c.prepare(ctx, message, ws)
	if ws != nil {
		takeRunAgent(t, receipt.RunAgent)
	}
	held := heldRun{invoke: invokeArgs(receipt, message, ws), before: settledStats(t)}
	held.task, _ = c.invoke(ctx, held.invoke)
	var calls int
	eventually(t, 2*time.Minute, 250*time.Millisecond, "the mock has the run's model call", func() (bool, string) {
		calls = modelCalls(held.before, readStats(t))
		return calls > 0, fmt.Sprintf("%d model calls since the send of task %s", calls, held.task.TaskID)
	})
	require.Equal(t, 1, calls, "one message, one model call so far")
	require.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, c.taskState(ctx, held.task),
		"the run must still be working when the stop is sent")
	return held
}

// requireStopHolds stops a held run, waits for longer than the run would have gone on and requires that it
// stayed stopped with the one model call it had made. Then it stops it again and sends its invoke_agent again,
// neither of which may start anything.
func requireStopHolds(ctx context.Context, t *testing.T, c *gatewayCaller, held heldRun, wait time.Duration) {
	t.Helper()
	// TASK_STATE_CANCELED, never TASK_STATE_COMPLETED: the task had not ended when the stop reached it.
	require.Equal(t, cancelAnswer(held.task, "TASK_STATE_CANCELED"), c.cancelTask(ctx, held.task))
	assert.Equal(t, "TASK_STATE_CANCELED", c.taskState(ctx, held.task))

	select {
	case <-time.After(wait):
	case <-ctx.Done():
		require.FailNow(t, "the test ran out of time while it watched the stopped run", "task %s", held.task.TaskID)
	}
	after := settledStats(t)
	assert.Equal(t, 1, modelCalls(held.before, after), "no model call after the stop")
	assert.Equal(t, "TASK_STATE_CANCELED", c.taskState(ctx, held.task), "the task stayed stopped")

	assert.Equal(t, cancelAnswer(held.task, "TASK_STATE_CANCELED"), c.cancelTask(ctx, held.task), "a second stop")
	again, _ := c.invoke(ctx, held.invoke)
	assert.Equal(t, held.task.TaskID, again.TaskID, "the same message is the same task")
	assert.Equal(t, held.task.SessionID, again.SessionID)
	assert.Equal(t, "TASK_STATE_CANCELED", again.State, "the same message does not start the stopped run again")
	assertNoModelCall(t, after)
}

func cancelArgs(task taskHandle) map[string]any {
	return map[string]any{"session_id": task.SessionID, "task_id": task.TaskID}
}

// cancelAnswer is the whole structured result of cancel_task: these three keys and no others.
func cancelAnswer(task taskHandle, state string) map[string]any {
	return map[string]any{"session_id": task.SessionID, "task_id": task.TaskID, "state": state}
}

// cancelTask calls cancel_task and requires a success.
func (c *gatewayCaller) cancelTask(ctx context.Context, task taskHandle) map[string]any {
	c.t.Helper()
	return decodeSuccess[map[string]any](c.t, c.call(ctx, "cancel_task", cancelArgs(task)))
}

// taskState is the state get_task's summary gives.
func (c *gatewayCaller) taskState(ctx context.Context, task taskHandle) string {
	c.t.Helper()
	args := cancelArgs(task)
	args["summary"] = true
	return decodeSuccess[taskHandle](c.t, c.call(ctx, "get_task", args)).State
}

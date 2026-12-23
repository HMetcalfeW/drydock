//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// crashedText is the start of what kagent writes on a turn whose runtime crashed.
const crashedText = "The runtime crashed before this turn completed"

// workerPod is a pod of the worker pool, which runs every sandbox.
type workerPod struct {
	name, uid string
	ready     bool
}

func workerPods(t testing.TB) []workerPod {
	t.Helper()
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				UID               string `json:"uid"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	raw := kubectl(t, "-n", nsKagent, "get", "pods", "-l", "ate.dev/worker-pool", "-o", "json")
	require.NoError(t, json.Unmarshal([]byte(raw), &list))
	pods := make([]workerPod, 0, len(list.Items))
	for _, item := range list.Items {
		pod := workerPod{name: item.Metadata.Name, uid: item.Metadata.UID}
		for _, c := range item.Status.Conditions {
			if c.Type == "Ready" {
				pod.ready = c.Status == "True" && item.Metadata.DeletionTimestamp == ""
			}
		}
		pods = append(pods, pod)
	}
	return pods
}

// awaitWorker waits until the pool is one Ready pod other than the one with uid not.
func awaitWorker(t testing.TB, what, not string) {
	t.Helper()
	eventually(t, 3*time.Minute, 3*time.Second, what, func() (bool, string) {
		pods := workerPods(t)
		return len(pods) == 1 && pods[0].ready && pods[0].uid != not, fmt.Sprintf("worker pods %+v", pods)
	})
}

// continueArgs is an invoke_agent call that continues a session.
func continueArgs(session, message, messageID string) map[string]any {
	return map[string]any{"session_id": session, "message": message, "message_id": messageID, "return_immediately": true}
}

// sendThroughRestore calls invoke_agent and, while it answers outcome_unknown, which is what a send gets
// while kagent restores a crashed session, repeats the identical call. The message ID stays the same, so a
// send that did get through is not run twice.
func sendThroughRestore(ctx context.Context, t *testing.T, c *gatewayCaller, step string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	var res *mcp.CallToolResult
	eventually(t, 2*time.Minute, 5*time.Second, step+": invoke_agent answers something other than outcome_unknown", func() (bool, string) {
		res = c.call(ctx, "invoke_agent", args)
		return errorCode(res) != "outcome_unknown", toolText(res)
	})
	return res
}

// TestCrashedRunEndsFailed kills the worker in the middle of a turn. kagent must fail that turn, must not
// send its input again, and must restore the session so that the next message works. It does not call
// t.Parallel: the worker it kills runs every sandbox.
func TestCrashedRunEndsFailed(t *testing.T) {
	requireCIKindCluster(t, "it kills the worker that runs every sandbox")
	failDiag(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	type taskState struct {
		State string `json:"state"`
	}

	// Step 1: a completed turn gives the session a snapshot to restore.
	first := startWorkspaceRun(ctx, t, c, "list the files of this repository")
	session := first.task.SessionID

	// Step 2.
	pods := workerPods(t)
	require.Len(t, pods, 1, "step 2: exactly one worker pod: %+v", pods)
	require.True(t, pods[0].ready, "step 2: the worker pod is Ready: %+v", pods)
	old := pods[0]

	// Step 3: the mock holds its answer for nine seconds, the window in which the worker dies.
	message := delayFault(9) + " - crash marker " + randHex(t, 8)
	receipt := decodeSuccess[workspaceReceipt](t, c.call(ctx, "prepare_invoke", map[string]any{"session_id": session, "message": message}))
	require.Equal(t, "continue", receipt.SessionMode, "step 3")
	require.Equal(t, first.receipt.RunAgent, receipt.Agent.Name, "step 3")
	send := continueArgs(session, message, receipt.MessageID)
	before := settledStats(t)
	crashed, _ := c.invoke(ctx, send)
	eventually(t, time.Minute, 200*time.Millisecond, "step 3: the turn's model call is in flight", func() (bool, string) {
		n := modelCalls(before, readStats(t))
		return n >= 1, fmt.Sprintf("%d model calls since the send", n)
	})
	inFlight := time.Now()

	// Step 4.
	get := map[string]any{"session_id": session, "task_id": crashed.TaskID}
	state := decodeSuccess[taskState](t, c.call(ctx, "get_task", get)).State
	require.Contains(t, []string{"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING"}, state, "step 4: the turn is still open")

	// The tests that run after this one need a worker, however this one ends.
	t.Cleanup(func() { awaitWorker(t, "cleanup: a worker pod is Ready again", "") })

	// Step 5.
	kubectl(t, "-n", nsKagent, "delete", "pod", old.name, "--grace-period=0", "--force")
	killed := time.Now()
	t.Logf("step 5: deleted worker %s (uid %s) %s after its model call was seen", old.name, old.uid, killed.Sub(inFlight).Round(time.Millisecond))

	// Step 6.
	var ended string
	eventually(t, 4*time.Minute, 3*time.Second, "step 6: the interrupted turn ends as failed", func() (bool, string) {
		res, err := c.try(ctx, "get_task", get)
		if err != nil {
			return false, err.Error()
		}
		if res.IsError {
			return false, fmt.Sprintf("get_task answered %q: %s", errorCode(res), toolText(res))
		}
		state := decodeAs[taskState](t, res).State
		require.NotEqual(t, "TASK_STATE_COMPLETED", state,
			"step 6: the turn completed, so the worker's death did not interrupt it: %s", toolText(res))
		ended = toolText(res)
		return state == "TASK_STATE_FAILED", "state " + state
	})
	t.Logf("step 6: the turn was failed %s after the worker was deleted", time.Since(killed).Round(time.Second))
	assert.Contains(t, ended, crashedText, "step 6: the failed turn says why")

	// Step 7: the input ran once, and the receipt still finds its turn.
	afterCrash := settledStats(t)
	assert.Equal(t, 1, modelCalls(before, afterCrash), "step 7: kagent did not send the interrupted input again")
	find := findArgs(receipt, nil)
	find["session_id"] = session
	found := decodeSuccess[taskHandle](t, c.call(ctx, "find_invocation", find))
	assert.Equal(t, crashed.TaskID, found.TaskID, "step 7: find_invocation names the interrupted turn")
	assert.Equal(t, "TASK_STATE_FAILED", found.State, "step 7")

	// Step 8.
	awaitWorker(t, "step 8: a new worker pod is Ready", old.uid)

	// Still step 7, now that a runtime could take the input again: the same message ID is the same turn.
	// A failed turn is answered as a tool error that still names it.
	res := sendThroughRestore(ctx, t, c, "step 7", send)
	require.NotNil(t, res.StructuredContent, "step 7: the repeated send answered %q: %s", errorCode(res), toolText(res))
	repeated := decodeAs[taskHandle](t, res)
	assert.Equal(t, crashed.TaskID, repeated.TaskID, "step 7: a repeated send names the interrupted turn")
	assert.Equal(t, "TASK_STATE_FAILED", repeated.State, "step 7")
	restored := settledStats(t)
	assert.Equal(t, 1, modelCalls(before, restored), "step 7: a repeated send does not run the input again")

	// Step 9: the session takes a new message.
	const followUp = "name the one file of this repository"
	next := decodeSuccess[workspaceReceipt](t, c.call(ctx, "prepare_invoke", map[string]any{"session_id": session, "message": followUp}))
	after := decodeSuccess[taskHandle](t, sendThroughRestore(ctx, t, c, "step 9", continueArgs(session, followUp, next.MessageID)))
	assert.Contains(t, c.awaitCompleted(ctx, after), fmt.Sprintf(markerFmt, workspaceModel), "step 9: the next turn answers")
	assert.Equal(t, 1, modelCalls(restored, settledStats(t)), "step 9: the new message is exactly one model call")

	// Step 10.
	listed := decodeSuccess[struct {
		Tasks []struct {
			TaskID string `json:"task_id"`
			State  string `json:"state"`
		} `json:"tasks"`
	}](t, c.call(ctx, "list_tasks", map[string]any{"session_id": session}))
	states := map[string]string{}
	for _, task := range listed.Tasks {
		states[task.TaskID] = task.State
	}
	assert.Len(t, listed.Tasks, 3, "step 10: the session holds three turns")
	assert.Equal(t, map[string]string{
		first.task.TaskID: "TASK_STATE_COMPLETED",
		crashed.TaskID:    "TASK_STATE_FAILED",
		after.TaskID:      "TASK_STATE_COMPLETED",
	}, states, "step 10")
}

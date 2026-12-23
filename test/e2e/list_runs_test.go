//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listedRunRow struct {
	Agent struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"agent"`
	SessionID string        `json:"session_id"`
	TaskID    string        `json:"task_id"`
	State     string        `json:"state"`
	CreatedAt string        `json:"created_at"`
	UpdatedAt string        `json:"updated_at"`
	Workspace *workspaceArg `json:"workspace"`
	Effort    string        `json:"effort"`
}

type listedRuns struct {
	Runs      []listedRunRow `json:"runs"`
	Preparing []struct {
		RunAgent string `json:"run_agent"`
	} `json:"preparing"`
}

// row is the listed run of a session. The suite's tests share one caller identity, so the list holds their
// runs too: a test finds its own by session and never counts the rows.
func (l listedRuns) row(t testing.TB, sessionID string) listedRunRow {
	t.Helper()
	i := slices.IndexFunc(l.Runs, func(r listedRunRow) bool { return r.SessionID == sessionID })
	require.GreaterOrEqual(t, i, 0, "list_runs does not list session %s among its %d rows", sessionID, len(l.Runs))
	return l.Runs[i]
}

// TestListRunsThroughGateway lists an ordinary run and a run on a repository, before and after the latter's
// per-request Agent is deleted. It does not call t.Parallel: go test then runs no other test of this package
// beside it, so its two runs stay among the most recently updated ones, which are all that list_runs shows.
func TestListRunsThroughGateway(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()

	const message = "say hello, then be found in the list of runs"
	receipt := c.prepare(ctx, message, nil)
	ordinary, _ := c.invoke(ctx, invokeArgs(receipt, message, nil))
	assert.Contains(t, c.awaitCompleted(ctx, ordinary), fmt.Sprintf(markerFmt, workspaceModel))
	run := startWorkspaceRun(ctx, t, c, "list the files of this repository, then be found in the list of runs")

	list := func(t *testing.T) listedRuns {
		t.Helper()
		defer c.as(t)()
		return decodeSuccess[listedRuns](t, c.call(ctx, "list_runs", map[string]any{}))
	}
	// assertRow checks what a row holds whether or not the run's Agent still exists, and that a run with a
	// session is not also listed as preparing.
	assertRow := func(t *testing.T, got listedRuns, task taskHandle, agent string) listedRunRow {
		t.Helper()
		row := got.row(t, task.SessionID)
		assert.Equal(t, task.TaskID, row.TaskID)
		assert.Equal(t, "TASK_STATE_COMPLETED", row.State)
		assert.Equal(t, nsKagent, row.Agent.Namespace)
		assert.Equal(t, agent, row.Agent.Name)
		assert.NotEmpty(t, row.CreatedAt)
		assert.NotEmpty(t, row.UpdatedAt)
		for _, preparing := range got.Preparing {
			assert.NotEqual(t, run.receipt.RunAgent, preparing.RunAgent, "a run with a session is not preparing")
		}
		return row
	}

	settled := settledStats(t)
	t.Run("both runs are listed", func(t *testing.T) {
		got := list(t)
		plain := assertRow(t, got, ordinary, workspaceAgent)
		assert.Nil(t, plain.Workspace, "an ordinary run has no workspace")
		onRepository := assertRow(t, got, run.task, workspaceAgent)
		assert.Equal(t, pinnedWorkspace(), onRepository.Workspace)
		assert.Equal(t, run.receipt.Effort, onRepository.Effort)
	})
	assertNoModelCall(t, settled)

	deleteRunAgent(t, run.receipt.RunAgent)
	settled = settledStats(t)
	t.Run("the run stays listed without its workspace once its Agent is deleted", func(t *testing.T) {
		got := list(t)
		row := assertRow(t, got, run.task, run.receipt.RunAgent)
		assert.Nil(t, row.Workspace)
		assert.Empty(t, row.Effort)
		assertRow(t, got, ordinary, workspaceAgent)
	})
	assert.NotContains(t, runAgentNames(t), run.receipt.RunAgent, "listing does not recreate the Agent")
	assertNoModelCall(t, settled)
}

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// parallelRuns is how many runs TestParallelRunsOverlap starts at once, well inside what one worker books
	// (about 10 agents, see workerResources).
	parallelRuns = 3
	// holdSeconds is how long the mock holds each of their model calls, the longest its delay marker takes.
	holdSeconds = 9
)

// parallelRun is one finished hack/task.sh run and how long after the common start it ended.
type parallelRun struct {
	number         int
	ended          time.Duration
	err            error
	stdout, stderr string
}

// TestParallelRunsOverlap proves that runs started together are in flight together, that each is answered and
// that each is submitted once. The mock counts a model call before it holds it, so three calls counted while the
// first is still held, with no run finished, means the three overlap. It does not call t.Parallel: the model
// call counts are exact.
func TestParallelRunsOverlap(t *testing.T) {
	failDiag(t)
	// Settled counts, so that a late call of an earlier test's run does not count as one of these.
	before := settledStats(t)

	// Everything that can fail the test is done here: a goroutine only runs its command and reports.
	root, env, prompt := repoRoot(t), cmdEnv(t), delayFault(holdSeconds)
	ctx, cancel := context.WithTimeout(context.Background(), taskTimeout)
	t.Cleanup(cancel)
	start := time.Now()
	results := make(chan parallelRun, parallelRuns)
	for i := range parallelRuns {
		go func() {
			var stdout, stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, filepath.Join(root, "hack", "task.sh"), "--agent", "sample", prompt) //nolint:gosec // the repository's script, fixed arguments
			cmd.Dir, cmd.Env = root, env
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			// A child of a killed script may still hold its output; do not wait for it.
			cmd.WaitDelay = 10 * time.Second
			err := cmd.Run()
			results <- parallelRun{i + 1, time.Since(start), err, stdout.String(), stderr.String()}
		}()
	}

	var runs []parallelRun
	// collect waits for the runs that have not reported yet. The context and WaitDelay above bound the wait.
	collect := func() {
		for len(runs) < parallelRuns {
			runs = append(runs, <-results)
		}
	}
	// A cleanup too, so that no failure leaves a run going into the next test.
	t.Cleanup(func() {
		collect()
		if !t.Failed() {
			return
		}
		for _, r := range runs {
			t.Logf("run %d ended after %s: %v\nstdout: %s\nstderr: %s", r.number, r.ended, r.err, r.stdout, r.stderr)
		}
	})

	// idle is when the last read that found no call was asked for, so every hold began after it.
	idle := start
	for {
		asked := time.Now()
		calls := modelCalls(before, readStats(t))
		sinceIdle := time.Since(idle)
		select {
		case r := <-results:
			runs = append(runs, r)
			require.Failf(t, "a run ended before all the model calls were held",
				"run %d ended after %s with error %v, when the mock had counted %d of %d model calls",
				r.number, r.ended, r.err, calls, parallelRuns)
		default:
		}
		if calls >= parallelRuns {
			// A run can end a while after its model call was answered, so no finished run is not enough on its own.
			require.Less(t, sinceIdle, holdSeconds*time.Second,
				"the runs did not overlap: the first model call may have been answered before the last one arrived")
			t.Logf("the mock held %d model calls at once, %s after the start", calls, time.Since(start))
			break
		}
		if calls == 0 {
			idle = asked
		}
		require.Less(t, time.Since(start), taskTimeout, "the mock counted %d of %d model calls", calls, parallelRuns)
		time.Sleep(200 * time.Millisecond)
	}

	collect()
	for _, r := range runs {
		require.NoError(t, r.err, "run %d failed", r.number)
		assert.Contains(t, r.stdout, fmt.Sprintf(markerFmt, "claude-opus-5-6"), "run %d", r.number)
		// A message sent again under its ID calls no model, so the counts below cannot show it.
		assert.Len(t, sentLine.FindAllString(r.stderr, -1), 1, "run %d sends one task", r.number)
		assert.NotContains(t, r.stderr, "sending the same message again", "run %d is submitted once", r.number)
	}
	assert.Equal(t, parallelRuns, modelCalls(before, settledStats(t)), "one model call for each run: none ran twice")
}

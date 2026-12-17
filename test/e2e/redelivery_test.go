//go:build e2e

package e2e

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sentLine is the log line hack/task.sh writes before it sends a task. The ID is task-<epoch>-<nonce>-<bind>.
var sentLine = regexp.MustCompile(`sending the task to agent (\S+) as message (task-[0-9]{10}-[0-9a-f]{32}-[0-9a-f]{16})`)

// runTaskArgs runs hack/task.sh with exactly these arguments (runTask cannot pass --message-id).
func runTaskArgs(t testing.TB, args ...string) cmdResult {
	t.Helper()
	return run(t, taskTimeout, filepath.Join(repoRoot(t), "hack", "task.sh"), args...)
}

// messageID reads the ID the runner logged for the agent, failing the test if there is not exactly one.
func messageID(t testing.TB, agent, stderr string) string {
	t.Helper()
	found := sentLine.FindAllStringSubmatch(stderr, -1)
	require.Len(t, found, 1, "the runner must log one sending line\nstderr: %s", stderr)
	require.Equal(t, agent, found[0][1])
	return found[0][2]
}

// settledStats returns the mock's counters once two reads three seconds apart agree. The agent harness
// may call the model shortly after a task ends (a title or a summary), so a baseline taken at once could
// be overtaken by a call that belongs to the run before it, and the "nothing ran twice" comparison
// would blame the wrong step.
func settledStats(t testing.TB) mockStats {
	t.Helper()
	var prev *mockStats
	var cur mockStats
	eventually(t, time.Minute, 3*time.Second, "the mock's counters settle", func() (bool, string) {
		cur = readStats(t)
		if prev != nil && sameCounts(*prev, cur) {
			return true, ""
		}
		p := cur
		prev = &p
		return false, fmt.Sprintf("%d chat completions, %v", cur.ChatCompletions, cur.Models)
	})
	return cur
}

// sameCounts compares the counters that show a model call: the total and the per-model counts.
func sameCounts(a, b mockStats) bool {
	return a.ChatCompletions == b.ChatCompletions && maps.Equal(a.Models, b.Models)
}

// assertNoModelCall requires the mock to have counted nothing since want.
func assertNoModelCall(t testing.TB, want mockStats) {
	t.Helper()
	got := readStats(t)
	assert.Equal(t, want.ChatCompletions, got.ChatCompletions, "chat completions")
	assert.Equal(t, want.Models, got.Models, "per-model counts")
}

// TestTaskRedeliveryRunsTheModelOnce proves that sending a task again under the same message ID never
// runs the model a second time: kagent returns the task it already accepted. A new ID is a new run.
// The subtests are ordered; each uses what the one before recorded.
func TestTaskRedeliveryRunsTheModelOnce(t *testing.T) {
	failDiag(t)
	baseline(t)

	const (
		agent = "sample"
		text  = "say hello"
	)
	var (
		id     string
		first  cmdResult
		before mockStats
		after  mockStats
	)

	require.True(t, t.Run("the first run logs its message ID", func(t *testing.T) {
		before = settledStats(t)
		first = runTaskArgs(t, "--agent", agent, text)
		require.Equal(t, 0, first.code, "task failed\nstdout: %s\nstderr: %s", first.stdout, first.stderr)
		id = messageID(t, agent, first.stderr)
		assert.Contains(t, first.stdout, "DRYDOCK-MOCK-OK")
		after = settledStats(t)
		require.Greater(t, after.ChatCompletions, before.ChatCompletions, "the first run must reach the mock")
	}), "the later steps need the first run's ID and count")

	t.Run("the same ID again returns the same answer and calls no model", func(t *testing.T) {
		again := runTaskArgs(t, "--agent", agent, "--message-id", id, text)
		assert.Equal(t, 0, again.code, "stdout: %s\nstderr: %s", again.stdout, again.stderr)
		assert.Equal(t, first.stdout, again.stdout, "kagent returns the task it already accepted")
		assert.Contains(t, again.stderr, id, "the run names the ID it resumed")
		assertNoModelCall(t, after)
	})

	t.Run("the same ID with a different task is refused before anything is sent", func(t *testing.T) {
		res := runTaskArgs(t, "--agent", agent, "--message-id", id, "say goodbye")
		assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
		assert.Contains(t, res.combined(), "nothing was sent")
		assert.NotRegexp(t, sentLine, res.combined(), "no send may be logged")
		assertNoModelCall(t, after)
	})

	t.Run("the same task without an ID is a new run", func(t *testing.T) {
		res := runTaskArgs(t, "--agent", agent, text)
		require.Equal(t, 0, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
		assert.NotEqual(t, id, messageID(t, agent, res.stderr), "every run gets a fresh ID")
		assert.Greater(t, readStats(t).ChatCompletions, after.ChatCompletions, "a new ID runs the model again")
	})

	assertKagentUnchanged(t)
}

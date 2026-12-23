//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockScriptStep is one tool call the mock model makes when a task is a script.
type mockScriptStep struct {
	Call string         `json:"call"`
	Args map[string]any `json:"args"`
}

// mockScript builds the task text that makes the mock model run steps, one per turn, and report where each
// probe's literal occurred in what it was sent (see internal/mockllm/script.go for the form and its bounds).
func mockScript(t testing.TB, steps []mockScriptStep, probes map[string]string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"steps": steps, "probes": probes})
	require.NoError(t, err)
	return "DRYDOCK-MOCK-SCRIPT " + string(body)
}

// mockScriptResult is the mock's final reply to a script. seen holds each probe's regions (s, d, u, a, t<N>).
type mockScriptResult struct {
	line   string
	fields map[string]string
	seen   map[string][]string
}

func parseMockScriptResult(t testing.TB, out string) mockScriptResult {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "DRYDOCK-MOCK-OK ") || !strings.Contains(line, " script=done ") {
			continue
		}
		res := mockScriptResult{line: line, fields: map[string]string{}, seen: map[string][]string{}}
		for _, field := range strings.Fields(line)[1:] {
			key, value, ok := strings.Cut(field, "=")
			require.True(t, ok, "a field with no value in %q", line)
			id, isProbe := strings.CutPrefix(key, "seen.")
			switch {
			case !isProbe:
				res.fields[key] = value
			case value == "-":
				res.seen[id] = []string{}
			default:
				res.seen[id] = strings.Split(value, ",")
			}
		}
		return res
	}
	require.Fail(t, "no script reply", "output: %s", out)
	return mockScriptResult{}
}

// TestMockScriptDrivesFileTools has the sample agent write, read, list and search a file of this run's, and
// reads from the reply that each result came back to the model.
func TestMockScriptDrivesFileTools(t *testing.T) {
	failDiag(t)
	nonce := "drydock-nonce-" + randHex(t, 8)
	file := "mock-script-" + randHex(t, 8) + ".txt"
	prompt := mockScript(t, []mockScriptStep{
		{Call: "write_file", Args: map[string]any{"file_path": file, "content": nonce}},
		{Call: "read_file", Args: map[string]any{"file_path": file}},
		{Call: "list_files", Args: map[string]any{"path": "."}},
		{Call: "grep_file", Args: map[string]any{"pattern": nonce, "path": ".", "recursive": true}},
	}, map[string]string{"nonce": nonce, "file": file})

	res := runTask(t, "sample", prompt)
	require.Zero(t, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	got := parseMockScriptResult(t, res.stdout)
	t.Log(got.line)
	assert.Equal(t, "4", got.fields["calls"])
	assert.Contains(t, got.seen["nonce"], "t2", "the read returns what was written")
	assert.Contains(t, got.seen["file"], "t3", "the listing names the file")
	assert.Contains(t, got.seen["nonce"], "t4", "the search finds what was written")
}

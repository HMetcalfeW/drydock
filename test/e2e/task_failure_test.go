//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const taskFailureMeta = "drydock.dev/task-failure"

// TestOrchestratorLabelsRefusedModelCall pins, on the live path, the failure text the filter's label reads: a
// kagent, ADK or openai-go bump that changes the wording fails here. No inference policy is installed, so the
// harness's own three tries are all the model calls a refused task makes. The 500 is a failure the filter does
// not label.
func TestOrchestratorLabelsRefusedModelCall(t *testing.T) {
	failDiag(t)
	baseline(t)
	caller := newGatewayCaller(t)

	for _, tc := range []struct {
		name   string
		status int
		label  string
	}{
		{"429", http.StatusTooManyRequests, "rate_limited"},
		{"503", http.StatusServiceUnavailable, "provider_unavailable"},
		{"500 has no label", http.StatusInternalServerError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer caller.as(t)()
			ctx, cancel := context.WithTimeout(t.Context(), failTimeout)
			defer cancel()

			message := statusFault(tc.status, 1)
			before := settledStats(t)
			failed := caller.call(ctx, "invoke_agent", map[string]any{"agent": agentArgOf("sample"), "message": message})
			require.True(t, failed.IsError, "a refused model call fails the task: %q", toolText(failed))
			reference := decodeAs[map[string]string](t, failed)
			for key := range reference {
				assert.Contains(t, []string{"session_id", "context_id", "task_id", "state"}, key, "unexpected reference field")
			}
			assert.Equal(t, "TASK_STATE_FAILED", reference["state"])
			assert.NotContains(t, failed.Meta, taskFailureMeta, "only get_task labels")
			assert.Len(t, failed.Content, 1)
			assert.Equal(t, 3, modelCalls(before, settledStats(t)), "the harness tries three times and nothing is resent")

			read := map[string]any{"session_id": reference["session_id"], "task_id": reference["task_id"]}
			whole := caller.call(ctx, "get_task", read)
			require.False(t, whole.IsError, "%q", toolText(whole))
			total := decodeSuccess[struct {
				TotalItems int `json:"total_items"`
			}](t, whole).TotalItems
			require.Positive(t, total)
			from := func(item int) *mcp.CallToolResult {
				return caller.call(ctx, "get_task", map[string]any{
					"session_id": reference["session_id"], "task_id": reference["task_id"], "from_item": item,
				})
			}
			// from_item = total_items is a successful empty page, so it cannot hold the last item.
			end := from(total)
			assert.Empty(t, decodeSuccess[struct {
				Items []json.RawMessage `json:"items"`
			}](t, end).Items)
			assert.NotContains(t, end.Meta, taskFailureMeta)
			assert.Len(t, end.Content, 1)
			// One further is kagent's refusal, whose wording the filter also reads.
			past := from(total + 1)
			requireRefused(t, past, "invalid_argument")
			assert.Contains(t, toolText(past), fmt.Sprintf("the task has %d items", total))

			// The summary reads kagent's newest turn and, for the label, its last item: the two must line up.
			summary := caller.call(ctx, "get_task", map[string]any{
				"session_id": reference["session_id"], "task_id": reference["task_id"], "summary": true,
			})
			brief := decodeSuccess[map[string]any](t, summary)
			assert.Equal(t, "TASK_STATE_FAILED", brief["state"])
			assert.NotEmpty(t, brief["reply"])
			assert.NotContains(t, brief, "items")
			if tc.label == "" {
				assert.NotContains(t, summary.Meta, taskFailureMeta)
				assert.Len(t, summary.Content, 1)
			} else {
				assert.Equal(t, tc.label, summary.Meta[taskFailureMeta])
				require.Len(t, summary.Content, 2)
				sentence, ok := summary.Content[1].(*mcp.TextContent)
				require.True(t, ok)
				assert.True(t, strings.HasPrefix(sentence.Text, tc.label+": "), sentence.Text)
			}

			if tc.label == "" {
				assert.NotContains(t, whole.Meta, taskFailureMeta)
				assert.Len(t, whole.Content, 1)
				return
			}
			assert.Equal(t, tc.label, whole.Meta[taskFailureMeta])
			require.Len(t, whole.Content, 2)
			sentence, ok := whole.Content[1].(*mcp.TextContent)
			require.True(t, ok)
			assert.True(t, strings.HasPrefix(sentence.Text, tc.label+": "), sentence.Text)
			assert.Contains(t, sentence.Text, "nothing was sent again")

			// A person decides to continue: the same session takes a message with no fault and completes.
			before = settledStats(t)
			next := decodeSuccess[taskHandle](t, caller.call(ctx, "invoke_agent", map[string]any{
				"session_id": reference["session_id"], "message": "say hello",
			}))
			assert.Equal(t, reference["session_id"], next.SessionID)
			assert.Equal(t, 1, modelCalls(before, settledStats(t)))

			type turn struct {
				State string `json:"state"`
			}
			list := decodeSuccess[struct {
				Tasks []turn `json:"tasks"`
			}](t, caller.call(ctx, "list_tasks", map[string]any{"session_id": reference["session_id"]}))
			assert.Equal(t, []turn{{"TASK_STATE_FAILED"}, {"TASK_STATE_COMPLETED"}}, list.Tasks, "oldest first")
		})
	}
}

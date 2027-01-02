//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bedrockAgents has an agent on each of Bedrock's routes. The second is the one applyConverseAgent makes. The mock
// counts calls by model, so tasks on the two may run at once.
var bedrockAgents = []struct{ route, agent, model string }{
	{"Messages", "sample", opusModel},
	{"Converse", undeclaredAgent, converseModel},
}

// bedrockTask is how a task ended: calls is the number of model calls the mock received for it, and failure is
// the label get_task gave it.
type bedrockTask struct {
	state, reply string
	failure      any
	calls        int
}

func sendBedrockTask(t *testing.T, agent, upstream, message string) bedrockTask {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), failTimeout)
	defer cancel()
	caller := newGatewayCaller(t)
	_, before := readBedrock(t)
	sent := caller.call(ctx, "invoke_agent", map[string]any{"agent": agentArgOf(agent), "message": message})
	task := decodeAs[taskHandle](t, sent)
	require.NotEmpty(t, task.TaskID, "%q", toolText(sent))
	read := caller.call(ctx, "get_task", map[string]any{
		"session_id": task.SessionID, "task_id": task.TaskID, "summary": true,
	})
	summary := decodeSuccess[struct {
		State string `json:"state"`
		Reply string `json:"reply"`
	}](t, read)
	_, after := readBedrock(t)
	assert.Equal(t, before.Rejected, after.Rejected, "bedrock.rejected")
	return bedrockTask{
		state: summary.State, reply: summary.Reply, failure: read.Meta[taskFailureMeta],
		calls: after.Models[upstream] - before.Models[upstream],
	}
}

// askBedrock sends text to a model as the client and returns the answer and how many calls the mock received.
func askBedrock(t testing.TB, fx bedrockFixture, c callCase, text string) (httpResult, int) {
	t.Helper()
	path, headers := "/v1/chat/completions", map[string]string{"Content-Type": "application/json"}
	req := map[string]any{"model": c.model, "stream": c.stream, "messages": []map[string]string{{"role": "user", "content": text}}}
	if c.client == "messages" {
		path, headers["Anthropic-Version"], req["max_tokens"] = "/v1/messages", "2023-06-01", 16
	}
	upstream := fx.ids[c.model]
	_, before := readBedrock(t)
	res := send(t, http.MethodPost, serviceURL("inference-gateway", path), "", headers, string(mustJSON(t, req)))
	_, after := readBedrock(t)
	assert.Equal(t, before.Rejected, after.Rejected, "%+v: bedrock.rejected", c)
	return res, after.Models[upstream] - before.Models[upstream]
}

// bedrockCalls are both client formats on both routes, streaming and not.
func bedrockCalls() []callCase {
	var cases []callCase
	for _, model := range []string{opusModel, converseModel} {
		for _, client := range []string{"chat", "messages"} {
			cases = append(cases, callCase{client, model, false}, callCase{client, model, true})
		}
	}
	return cases
}

// testBedrockTools has an agent on each route write a file and read it back. The model's calls and their results
// cross the gateway in that route's own form.
func testBedrockTools(t *testing.T, fx bedrockFixture) {
	t.Helper()
	for _, a := range bedrockAgents {
		t.Run(a.route, func(t *testing.T) {
			t.Parallel()
			nonce, file := "drydock-nonce-"+randHex(t, 8), "bedrock-tools-"+randHex(t, 8)+".txt"
			got := sendBedrockTask(t, a.agent, fx.ids[a.model], mockScript(t, []mockScriptStep{
				{Call: "write_file", Args: map[string]any{"file_path": file, "content": nonce}},
				{Call: "read_file", Args: map[string]any{"file_path": file}},
			}, map[string]string{"nonce": nonce}))
			require.Equal(t, "TASK_STATE_COMPLETED", got.state, got.reply)
			script := parseMockScriptResult(t, got.reply)
			t.Log(script.line)
			assert.Equal(t, fx.ids[a.model], script.fields["model"])
			assert.Equal(t, "2", script.fields["calls"])
			assert.Contains(t, script.seen["nonce"], "t2", "the read returns what was written")
			assert.Equal(t, 3, got.calls, "a model call for each tool call and one for the reply")
		})
	}
}

// testBedrockRefusals checks what a client and an agent task get when AWS throttles or has no capacity, with no
// inference policy: the gateway sends a call once, and the harness tries three times.
func testBedrockRefusals(t *testing.T, fx bedrockFixture) {
	t.Helper()
	require.Empty(t, policyNames(t))
	for _, c := range bedrockCalls() {
		t.Run(fmt.Sprintf("%s/%s/stream=%t", c.client, c.model, c.stream), func(t *testing.T) {
			for status, errType := range map[int]string{
				http.StatusTooManyRequests:    "rate_limit_error",
				http.StatusServiceUnavailable: "api_error",
			} {
				res, calls := askBedrock(t, fx, c, retryAfterFault(status, 1, 7))
				assert.Equal(t, status, res.status, res.body)
				assert.Equal(t, "7", res.header.Get("Retry-After"))
				assert.Contains(t, res.body, "injected fault")
				if c.client == "chat" || usesConverse(fx.ids[c.model]) {
					errType = "invalid_request_error"
				}
				assert.Equal(t, errType, clientErrorType(t, res.body), "the type docs/bedrock.md names")
				assert.Equal(t, 1, calls)
			}
		})
	}
	for _, a := range bedrockAgents {
		t.Run("a task on "+a.route, func(t *testing.T) {
			t.Parallel()
			for status, label := range map[int]string{
				http.StatusTooManyRequests:    "rate_limited",
				http.StatusServiceUnavailable: "provider_unavailable",
			} {
				got := sendBedrockTask(t, a.agent, fx.ids[a.model], statusFault(status, 1))
				assert.Equal(t, "TASK_STATE_FAILED", got.state, status)
				assert.Equal(t, label, got.failure, status)
				assert.Equal(t, 3, got.calls, "%d: the harness tries three times", status)
			}
		})
	}
}

// testBedrockBrokenStreams sends an error after half of an answer. On Converse the pinned gateway drops the
// exception for a chat client and ends the stream as if it were whole, so a task completes with half a reply. On
// the Messages route the chat client gets the error and no [DONE]. When a gateway bump changes that, change
// docs/bedrock.md with this test.
func testBedrockBrokenStreams(t *testing.T, fx bedrockFixture) {
	t.Helper()
	fault := fmt.Sprintf("%s status=%d", midstreamFault, http.StatusTooManyRequests)
	for _, c := range bedrockCalls() {
		if !c.stream {
			continue
		}
		t.Run(c.client+"/"+c.model, func(t *testing.T) {
			res, calls := askBedrock(t, fx, c, fault)
			require.Equal(t, http.StatusOK, res.status, res.body)
			assert.Equal(t, 1, calls)
			assert.Contains(t, res.body, "DRYDOCK-MOCK-OK", "the half that was sent")
			if c.client == "messages" {
				assert.Contains(t, res.body, "event: error")
				return
			}
			hidden := usesConverse(fx.ids[c.model])
			assert.NotContains(t, res.body, `"finish_reason":"`)
			assert.Equal(t, !hidden, strings.Contains(res.body, `data: {"error":`),
				"the gateway hides the exception on Converse only: %s", res.body)
			assert.Equal(t, hidden, strings.Contains(res.body, "data: [DONE]"),
				"a stream that carries the error must not look complete: %s", res.body)
		})
	}
	for _, a := range bedrockAgents {
		t.Run(a.route, func(t *testing.T) {
			t.Parallel()
			upstream := fx.ids[a.model]
			got := sendBedrockTask(t, a.agent, upstream, fault)
			assert.Equal(t, 1, got.calls, "an answer that has begun is not retried")
			if !usesConverse(upstream) {
				assert.Equal(t, "TASK_STATE_FAILED", got.state)
				return
			}
			assert.Equal(t, "TASK_STATE_COMPLETED", got.state, "the gateway hides the exception; see docs/bedrock.md")
			whole := fmt.Sprintf(markerFmt, upstream)
			assert.NotEmpty(t, got.reply)
			assert.NotEqual(t, whole, got.reply)
			assert.True(t, strings.HasPrefix(whole, got.reply), got.reply)
		})
	}
}

// testBedrockRetry turns the opt-in inference policy on: a refused call is sent once more, with a signature the
// mock accepts, and a task goes on as if nothing had happened.
func testBedrockRetry(t *testing.T, fx bedrockFixture) {
	t.Helper()
	t.Cleanup(func() {
		helm(t, append([]string{"upgrade", release, chartPath(t), "--reset-then-reuse-values",
			"--set", "inference=null"}, installFlags()...)...)
		assert.Empty(t, policyNames(t))
	})
	installPolicy(t, "-f", resilienceFixture(t))
	eventually(t, 2*time.Minute, 2*time.Second, "the gateway picks the policy up", func() (bool, string) {
		res, calls := askBedrock(t, fx, callCase{"chat", opusModel, false}, statusFault(http.StatusTooManyRequests, 1))
		return res.status == http.StatusOK && calls == 2, fmt.Sprintf("status %d, %d calls", res.status, calls)
	})

	for _, c := range bedrockCalls() {
		t.Run(fmt.Sprintf("%s/%s/stream=%t", c.client, c.model, c.stream), func(t *testing.T) {
			for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
				res, calls := askBedrock(t, fx, c, statusFault(status, 1))
				require.Equal(t, http.StatusOK, res.status, res.body)
				assert.Equal(t, fmt.Sprintf(markerFmt, fx.ids[c.model]), c.text(t, res.body))
				assert.Equal(t, 2, calls, "%d: one first call and one retry", status)
			}
			res, calls := askBedrock(t, fx, c, statusFault(http.StatusTooManyRequests, 3))
			assert.Equal(t, http.StatusTooManyRequests, res.status, res.body)
			assert.Equal(t, 2, calls, "attempts is 1, so a third call must not happen")
		})
	}
	for _, a := range bedrockAgents {
		t.Run("a task on "+a.route, func(t *testing.T) {
			t.Parallel()
			got := sendBedrockTask(t, a.agent, fx.ids[a.model], statusFault(http.StatusTooManyRequests, 1))
			assert.Equal(t, "TASK_STATE_COMPLETED", got.state)
			assert.Equal(t, fmt.Sprintf(markerFmt, fx.ids[a.model]), got.reply)
			assert.Nil(t, got.failure)
			assert.Equal(t, 2, got.calls, "the gateway retried and the harness did not")
		})
	}
}

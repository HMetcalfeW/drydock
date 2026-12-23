package hack_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	messageIDPattern = regexp.MustCompile(`^task-[0-9]{10}-[0-9a-f]{32}-[0-9a-f]{16}$`)
	sendingPattern   = regexp.MustCompile(`sending the task to agent (\S+) as message (\S+)`)
)

const (
	redeliveryTask  = "summarise the quarterly numbers"
	redeliveryNonce = "00112233445566778899aabbccddeeff"
	otherNonce      = "ffeeddccbbaa99887766554433221100"
	// failedSendBody is what a failed send's response carries in these tests: it must never be echoed. It holds
	// no token, because the fixture hands the stub's variables to every child through its environment file.
	failedSendBody = "BODY-MUST-NOT-BE-ECHOED"
)

// messageBind is the <bind> of docs/resilience.md's message ID, computed independently of task.sh.
func messageBind(nonce, label, agent, text string) string {
	sum := sha256.Sum256([]byte(nonce + "\n" + label + "\n" + agent + "\n" + text))
	return hex.EncodeToString(sum[:])[:16]
}

// makeMessageID builds an ID the way the script does, for a given epoch.
func makeMessageID(epoch int64, nonce, label, agent, text string) string {
	return fmt.Sprintf("task-%010d-%s-%s", epoch, nonce, messageBind(nonce, label, agent, text))
}

// idAt builds a valid ID for the fixture gateway and the default agent and task, dated offset from now.
func idAt(offset time.Duration) string {
	return makeMessageID(time.Now().Add(offset).Unix(), redeliveryNonce, fixtureGatewayOrigin, "sample", redeliveryTask)
}

// sleepFixture is the task fixture with a sleep stub that returns at once, so a redelivery does not wait.
// The stub records its argument like every stub; the poll loop's `sleep 1` is recorded too.
func sleepFixture(t *testing.T) *fixture {
	t.Helper()
	f := taskFixture(t)
	f.stub(t, "sleep", "exit 0")
	return f
}

// realSleepFixture keeps the clock moving, for the tests about KAGENT_TASK_TIMEOUT.
func realSleepFixture(t *testing.T) *fixture {
	t.Helper()
	f := taskFixture(t)
	f.stub(t, "sleep", `exec /bin/sleep "$@"`)
	return f
}

func sendRequests(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "curl") {
		if !strings.Contains(call, `"method":"SendMessage"`) {
			continue
		}
		fields := strings.Split(call, "\t")
		i := slices.Index(fields, "--data-binary")
		require.GreaterOrEqual(t, i, 0, call)
		require.Less(t, i+1, len(fields), call)
		out = append(out, fields[i+1])
	}
	return out
}

func requestMessageID(t *testing.T, request string) string {
	t.Helper()
	var req struct {
		Params struct {
			Message struct {
				MessageID string `json:"messageId"`
			} `json:"message"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(request), &req), request)
	return req.Params.Message.MessageID
}

// loggedMessageID is the ID of the "sending the task" line.
func loggedMessageID(t *testing.T, stderr string) string {
	t.Helper()
	m := sendingPattern.FindStringSubmatch(stderr)
	require.NotNil(t, m, stderr)
	return m[2]
}

// sleepDelays lists the redelivery waits the script asked for (the poll loop's one second is left out).
func sleepDelays(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "sleep") {
		if _, arg, _ := strings.Cut(call, "\t"); arg != "1" {
			out = append(out, arg)
		}
	}
	return out
}

func lastStderrLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

func resumeHint(agent, id string) string {
	return "to pick this run up (reusing --message-id may start and bill a second run if the earlier send stalled past kagent's 2-minute setup window): hack/task.sh --agent " + agent + " --message-id " + id + ` "<the same task text>"`
}

func TestTaskShMessageID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      []string
		env       []string
		agent     string
		text      string
		label     string
		localTmp  bool
		wantAgent string
	}{
		{name: "the gateway origin is the label", args: []string{redeliveryTask}, agent: "sample", text: redeliveryTask, label: fixtureGatewayOrigin},
		{name: "another agent", args: []string{"--agent", "reviewer", redeliveryTask}, agent: "reviewer", text: redeliveryTask, label: fixtureGatewayOrigin},
		{name: "another task text", args: []string{"do something else"}, agent: "sample", text: "do something else", label: fixtureGatewayOrigin},
		{name: "another origin", args: []string{redeliveryTask}, env: []string{"DRYDOCK_GATEWAY_URL=https://other.example.test"},
			agent: "sample", text: redeliveryTask, label: "https://other.example.test"},
		{name: "the origin is normalized", args: []string{redeliveryTask}, env: []string{"DRYDOCK_GATEWAY_URL=HTTPS://Gateway.Example.TEST:8443/"},
			agent: "sample", text: redeliveryTask, label: fixtureGatewayOrigin},
		{name: "local-kind without an origin", args: []string{redeliveryTask}, env: []string{"DRYDOCK_GATEWAY_URL="},
			agent: "sample", text: redeliveryTask, label: "local-kind", localTmp: true},
	}
	seen := map[string]bool{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			env := tc.env
			if tc.localTmp {
				tmp := shortTmp(t)
				require.NoError(t, os.MkdirAll(tmp, 0o700))
				env = append(env, "TMPDIR="+tmp)
			}
			res := f.run(t, "task.sh", tc.args, taskEnv(env...)...)
			require.Equal(t, 0, res.code, res.stderr)
			requests := sendRequests(t, f)
			require.Len(t, requests, 1)
			id := requestMessageID(t, requests[0])
			assert.Regexp(t, messageIDPattern, id)
			assert.Equal(t, id, loggedMessageID(t, res.stderr), "the log line carries the ID that was sent")
			assert.Contains(t, res.stderr, "sending the task to agent "+tc.agent+" as message "+id)
			assert.NotContains(t, res.stderr, tc.text, "the task text is not logged")

			parts := strings.Split(id, "-")
			require.Len(t, parts, 4)
			assert.Equal(t, messageBind(parts[2], tc.label, tc.agent, tc.text), parts[3], "bind of nonce, label, agent and text")
			var secs int64
			_, err := fmt.Sscanf(parts[1], "%d", &secs)
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now(), time.Unix(secs, 0), time.Minute)
			assert.False(t, seen[parts[2]], "a nonce is never reused")
			seen[parts[2]] = true
			for _, other := range []string{
				messageBind(parts[2], tc.label+"x", tc.agent, tc.text),
				messageBind(parts[2], tc.label, tc.agent+"x", tc.text),
				messageBind(parts[2], tc.label, tc.agent, tc.text+"x"),
			} {
				assert.NotEqual(t, parts[3], other)
			}
		})
	}
}

func TestTaskShMessageIDDiffersBetweenRuns(t *testing.T) {
	t.Parallel()
	ids := map[string]bool{}
	for range 3 {
		f := sleepFixture(t)
		res := f.run(t, "task.sh", []string{redeliveryTask}, taskEnv()...)
		require.Equal(t, 0, res.code, res.stderr)
		ids[loggedMessageID(t, res.stderr)] = true
	}
	assert.Len(t, ids, 3)
}

// Serial on purpose: two cases count whole seconds of the real clock against KAGENT_TASK_TIMEOUT and miss their
// window when other tests keep the machine busy. A serial test runs before the parallel ones start, and its
// other cases run in parallel with each other once those two are done.
func TestTaskShRedelivery(t *testing.T) {
	const leaked = "CURL_ERR=" + fixtureGatewayToken // what curl writes to stderr; never shown
	tests := []struct {
		name       string
		env        []string
		realSleep  bool
		wantCode   int
		wantSends  int
		wantCurls  int // all curl calls; 0 means wantSends, -1 not checked (the clock counts whole seconds)
		wantDelays []string
		wantLost   []string // the reason in each redelivery line
		wantStderr []string
		wantStdout string
		wantHint   bool
	}{
		{name: "curl exit 28 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=28"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 28 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "HTTP 502 twice", env: []string{"CURL_SEND_FAILS=2", "CURL_SEND_CODE=502"},
			wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"HTTP 502", "HTTP 502"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "HTTP 503 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=503"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 503"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "HTTP 504 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=504"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 504"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 7 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=7"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 7 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 16 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=16"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 16 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 18 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=18"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 18 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 52 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=52"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 52 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 55 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=55"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 55 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 56 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=56"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 56 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 92 once", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=92"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 92 from curl"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "curl exit 28 once then JSON-RPC errors", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=28", "CURL_SEND_ERROR_FROM=2"},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"exit 28 from curl", "JSON-RPC error"}, wantHint: true,
			wantStderr: []string{"JSON-RPC error: task not found", "no answer to message"}},
		{name: "HTTP 504 three times exhausts the sends", env: []string{"CURL_SEND_FAILS=3", "CURL_SEND_CODE=504", "CURL_SEND_BODY=" + failedSendBody},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"HTTP 504", "HTTP 504"}, wantHint: true,
			wantStderr: []string{"after 3 sends"}},
		{name: "curl exit 28 three times exhausts the sends", env: []string{"CURL_SEND_FAILS=3", "CURL_SEND_RC=28", leaked},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"exit 28 from curl", "exit 28 from curl"}, wantHint: true},
		{name: "HTTP 502 once then JSON-RPC errors", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=502", "CURL_SEND_ERROR_FROM=2"},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"HTTP 502", "JSON-RPC error"}, wantHint: true,
			wantStderr: []string{"JSON-RPC error: task not found"}},
		{name: "HTTP 502 once then 403 ends the run with the hint", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=502", "CURL_CODE=403"},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 502"}, wantHint: true,
			wantStderr: []string{"rejected this caller (HTTP 403)"}},
		{name: "a lost answer then 429 on the repeated send ends the run with the hint", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=502", "CURL_CODE=429"},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 502"}, wantHint: true,
			wantStderr: []string{"at its limit of calls at once (HTTP 429)"}},
		{name: "task accepted then GetTask answers HTTP 429", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=200", "CURL_SEND_BODY=" + pendingBody, "CURL_CODE=429"},
			wantCode: 1, wantSends: 1, wantCurls: 2, wantHint: true,
			wantStderr: []string{"at its limit of calls at once (HTTP 429)", "GetTask did not confirm the outcome of task t1 in context c1"}},
		{name: "HTTP 504 twice then a refusal ends the run", env: []string{"CURL_SEND_FAILS=2", "CURL_SEND_CODE=504", "CURL_CODE=401"},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"HTTP 504", "HTTP 504"}, wantHint: true,
			wantStderr: []string{"rejected this caller (HTTP 401)"}},
		{name: "curl exit 56 once then an invalid envelope ends the run", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=56", "CURL_BODY=<html>" + failedSendBody + "</html>"},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 56 from curl"}, wantHint: true,
			wantStderr: []string{"without a valid JSON-RPC response"}},
		{name: "HTTP 502 once then a missing edge marker ends the run", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=502", "CURL_HEADERS="},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 502"}, wantHint: true,
			wantStderr: []string{"missing X-Drydock-Edge"}},
		{name: "HTTP 409 on the first send is final with the hint", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=409", "CURL_SEND_BODY=" + failedSendBody, leaked},
			wantCode: 1, wantSends: 1, wantHint: true,
			wantStderr: []string{"the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known"}},
		{name: "truncated HTTP 409 transfer is final with the hint", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=18", "CURL_SEND_CODE=409", "CURL_SEND_BODY=" + failedSendBody, leaked},
			wantCode: 1, wantSends: 1, wantHint: true,
			wantStderr: []string{"the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known"}},
		{name: "HTTP 502 once then HTTP 409 ends the run with the hint", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=502", "CURL_SEND_BODY=" + failedSendBody, "CURL_CODE=409", "CURL_BODY=" + failedSendBody, leaked},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"HTTP 502"}, wantHint: true,
			wantStderr: []string{"the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known"}},
		{name: "task accepted then GetTask answers HTTP 409", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_CODE=200", "CURL_SEND_BODY=" + pendingBody, "CURL_CODE=409", "CURL_POLL_BODY=" + failedSendBody, leaked},
			wantCode: 1, wantSends: 1, wantCurls: 2, wantHint: true,
			wantStderr: []string{"the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known", "GetTask did not confirm the outcome of task t1 in context c1"}},
		{name: "a JSON-RPC error on the first send is final", env: []string{"CURL_SEND_ERROR_FROM=1"},
			wantCode: 1, wantSends: 1, wantStderr: []string{"JSON-RPC error: task not found"}},
		{name: "task accepted then GetTask fails", env: []string{"CURL_BODY=" + pendingBody, "CURL_POLL_RC=7"},
			wantCode: 1, wantSends: 1, wantCurls: 2, wantHint: true,
			wantStderr: []string{"GetTask did not confirm the outcome of task t1 in context c1"}},
		{name: "a 200 answer with no task state", env: []string{"CURL_BODY=" + strings.ReplaceAll(pendingBody, "TASK_STATE_SUBMITTED", "")},
			wantCode: 1, wantSends: 1, wantHint: true, wantStderr: []string{"did not confirm a task ID, context ID and state"}},
		{name: "a 200 answer that is neither a task nor an agent reply", env: []string{"CURL_BODY=" + strings.ReplaceAll(messageBody, "ROLE_AGENT", "ROLE_USER")},
			wantCode: 1, wantSends: 1, wantHint: true, wantStderr: []string{"did not return a task or an agent reply"}},
		{name: "task accepted then GetTask names another task", env: []string{"CURL_BODY=" + pendingBody, "CURL_POLL_BODY=" + strings.ReplaceAll(pollComplete, "t1", "other")},
			wantCode: 1, wantSends: 1, wantCurls: 2, wantHint: true,
			wantStderr: []string{"different task or context for task t1 in context c1"}},
		{name: "unknown outcome with no time for a redelivery", env: []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=28", "KAGENT_TASK_TIMEOUT=2"},
			wantCode: 1, wantSends: 1, wantHint: true, wantStderr: []string{"exceeded KAGENT_TASK_TIMEOUT before message"}},
		{name: "unknown outcome with no time for the second redelivery", realSleep: true,
			env:      []string{"CURL_SEND_FAILS=3", "CURL_SEND_RC=28", "KAGENT_TASK_TIMEOUT=7"},
			wantCode: 1, wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"exit 28 from curl"}, wantHint: true,
			wantStderr: []string{"exceeded KAGENT_TASK_TIMEOUT before message"}},
		{name: "task accepted and never finishes", realSleep: true,
			env:      []string{"CURL_BODY=" + pendingBody, "CURL_POLL_BODY=" + pollWorking, "KAGENT_TASK_TIMEOUT=2"},
			wantCode: 1, wantSends: 1, wantCurls: -1, wantHint: true,
			wantStderr: []string{"GetTask did not confirm the outcome of task t1 in context c1", "exceeded KAGENT_TASK_TIMEOUT"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.realSleep {
				t.Parallel()
			}
			f := sleepFixture(t)
			if tc.realSleep {
				f = realSleepFixture(t)
			}
			const task = redeliveryTask
			res := f.run(t, "task.sh", []string{task}, taskEnv(tc.env...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			for _, want := range tc.wantStderr {
				assert.Contains(t, res.stderr, want)
			}

			requests := sendRequests(t, f)
			require.Len(t, requests, tc.wantSends, "SendMessage calls")
			wantCurls := tc.wantCurls
			if wantCurls == 0 {
				wantCurls = tc.wantSends
			}
			if wantCurls > 0 {
				assert.Len(t, f.callsTo(t, "curl"), wantCurls, "all curl calls")
			}
			id := loggedMessageID(t, res.stderr)
			for _, request := range requests {
				assert.Equal(t, requests[0], request, "every send is the same bytes")
				assert.Equal(t, id, requestMessageID(t, request), "every send carries the logged ID")
			}
			assert.Equal(t, 1, strings.Count(res.stderr, "sending the task to agent"), "one ID is announced")

			assert.Equal(t, tc.wantDelays, sleepDelays(t, f), "waits between sends")
			assert.Equal(t, len(tc.wantLost), strings.Count(res.stderr, "sending the same message again under the same ID ("))
			for i, reason := range tc.wantLost {
				assert.Contains(t, res.stderr, fmt.Sprintf("the answer to message %s was lost (%s); sending the same message again under the same ID (%d of 2)",
					id, reason, i+1))
			}

			if tc.wantHint {
				assert.Equal(t, "task.sh: "+resumeHint("sample", id), lastStderrLine(res.stderr), "the resume hint is the last line")
			} else {
				assert.NotContains(t, res.stderr, "to pick this run up")
			}
			assert.NotContains(t, res.stderr, task, "the task text is not echoed")
			combined := res.stdout + res.stderr
			assert.NotContains(t, combined, fixtureGatewayToken)
			assert.NotContains(t, combined, "BODY-MUST-NOT-BE-ECHOED", "no body of a failed response is echoed")
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "port-forward")
			assert.Len(t, f.callsTo(t, "kubectl"), 1, "one token serves every send and poll")
		})
	}
}

// TestTaskShRefusalsAreFinal: a refused or invalid first send is never repeated, and nothing is running, so
// there is no resume hint.
func TestTaskShRefusalsAreFinal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"curl exit 60", []string{"CURL_RC=60"}, "check the URL and TLS trust"},
		{"curl exit 35", []string{"CURL_RC=35"}, "check the URL and TLS trust"},
		{"curl exit 6", []string{"CURL_RC=6"}, "check the URL and TLS trust"},
		{"curl exit 77", []string{"CURL_RC=77"}, "check the URL and TLS trust"},
		{"HTTP 500", []string{"CURL_CODE=500", "CURL_BODY=" + failedSendBody}, "the gateway answered HTTP 500"},
		{"HTTP 400", []string{"CURL_CODE=400", "CURL_BODY=" + failedSendBody}, "the gateway answered HTTP 400"},
		{"HTTP 401", []string{"CURL_CODE=401"}, "rejected this caller (HTTP 401)"},
		{"HTTP 403", []string{"CURL_CODE=403"}, "rejected this caller (HTTP 403)"},
		{"HTTP 429", []string{"CURL_CODE=429", "CURL_BODY=" + failedSendBody}, "the gateway refused this request at its limit of calls at once (HTTP 429); this request was not sent"},
		{"HTTP 302", []string{"CURL_CODE=302"}, "returned a redirect (HTTP 302)"},
		{"missing edge marker", []string{"CURL_HEADERS="}, "missing X-Drydock-Edge"},
		{"invalid envelope", []string{"CURL_BODY=<html>" + failedSendBody + "</html>"}, "without a valid JSON-RPC response"},
		{"JSON-RPC error", []string{"CURL_BODY=" + errorBody}, "JSON-RPC error: task not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			res := f.run(t, "task.sh", []string{redeliveryTask}, taskEnv(append(tc.env, "CURL_ERR="+fixtureGatewayToken)...)...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.Len(t, f.callsTo(t, "curl"), 1, "one send, no redelivery")
			assert.Empty(t, sleepDelays(t, f))
			assert.NotContains(t, res.stderr, "sending the same message again")
			assert.NotContains(t, res.stderr, "to pick this run up", "nothing is running, so no hint")
			assert.NotContains(t, res.stdout+res.stderr, "BODY-MUST-NOT-BE-ECHOED")
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
		})
	}
}

func TestTaskShResume(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		id         func() string
		env        []string
		wantSends  int
		wantCurls  int
		wantStdout string
		wantDelays []string
	}{
		{name: "the same agent, text and origin", id: func() string { return idAt(-time.Hour) },
			wantSends: 1, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "a task that is still working is polled to the end", id: func() string { return idAt(-time.Minute) },
			env:       []string{"CURL_BODY=" + pendingBody, "CURL_FIRST_POLL=" + pollWorking, "CURL_POLL_BODY=" + pollComplete},
			wantSends: 1, wantCurls: 3, wantStdout: "completed after polling\n"},
		{name: "an ID just under a day old", id: func() string { return idAt(-86000 * time.Second) },
			wantSends: 1, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "an ID a little in the future", id: func() string { return idAt(200 * time.Second) },
			wantSends: 1, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "a resume is redelivered like a first run", id: func() string { return idAt(-time.Minute) },
			env:       []string{"CURL_SEND_FAILS=1", "CURL_SEND_RC=28"},
			wantSends: 2, wantDelays: []string{"2"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			id := tc.id()
			res := f.run(t, "task.sh", []string{"--message-id", id, redeliveryTask}, taskEnv(tc.env...)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			requests := sendRequests(t, f)
			require.Len(t, requests, tc.wantSends)
			for _, request := range requests {
				assert.Equal(t, id, requestMessageID(t, request), "the exact ID is sent")
				assert.Equal(t, requests[0], request)
			}
			assert.Contains(t, res.stderr, "sending the task to agent sample as message "+id)
			wantCurls := tc.wantCurls
			if wantCurls == 0 {
				wantCurls = tc.wantSends
			}
			assert.Len(t, f.callsTo(t, "curl"), wantCurls)
			assert.Equal(t, tc.wantDelays, sleepDelays(t, f))
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
		})
	}

	t.Run("the local gateway", func(t *testing.T) {
		f := sleepFixture(t)
		tmp := shortTmp(t)
		require.NoError(t, os.MkdirAll(tmp, 0o700))
		id := makeMessageID(time.Now().Unix(), otherNonce, "local-kind", "sample", redeliveryTask)
		res := f.run(t, "task.sh", []string{"--message-id", id, redeliveryTask}, taskEnv("DRYDOCK_GATEWAY_URL=", "TMPDIR="+tmp)...)
		require.Equal(t, 0, res.code, res.stderr)
		requests := sendRequests(t, f)
		require.Len(t, requests, 1)
		assert.Equal(t, id, requestMessageID(t, requests[0]))
	})

	t.Run("another agent resumes its own run", func(t *testing.T) {
		f := sleepFixture(t)
		const text = "review the open changes"
		id := makeMessageID(time.Now().Unix(), otherNonce, fixtureGatewayOrigin, "reviewer", text)
		res := f.run(t, "task.sh", []string{"--agent", "reviewer", "--message-id", id, text}, taskEnv()...)
		require.Equal(t, 0, res.code, res.stderr)
		requests := sendRequests(t, f)
		require.Len(t, requests, 1)
		assert.Equal(t, id, requestMessageID(t, requests[0]))
	})
}

func TestTaskShResumeRefusals(t *testing.T) {
	t.Parallel()
	now := time.Now().Unix()
	tests := []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{name: "wrong format", args: []string{"--message-id", "not-an-id", redeliveryTask}, want: "not a message ID this script made"},
		{name: "empty ID", args: []string{"--message-id", "", redeliveryTask}, want: "not a message ID this script made"},
		{name: "the old pid shape", args: []string{"--message-id", fmt.Sprintf("task-%d-1234-5", now), redeliveryTask}, want: "not a message ID this script made"},
		{name: "uppercase nonce", args: []string{"--message-id", strings.ToUpper(strings.Replace(idAt(0), "task", "x", 1)), redeliveryTask},
			want: "not a message ID this script made"},
		{name: "a trailing character", args: []string{"--message-id", idAt(0) + "0", redeliveryTask}, want: "not a message ID this script made"},
		{name: "different task text", args: []string{"--message-id", idAt(0), "another task"}, want: "another agent, task text or gateway"},
		{name: "different agent", args: []string{"--agent", "reviewer", "--message-id", idAt(0), redeliveryTask}, want: "another agent, task text or gateway"},
		{name: "different origin", args: []string{"--message-id", idAt(0), redeliveryTask}, env: []string{"DRYDOCK_GATEWAY_URL=https://other.example.test"},
			want: "another agent, task text or gateway"},
		{name: "an ID from the local gateway used with an origin",
			args: []string{"--message-id", makeMessageID(now, redeliveryNonce, "local-kind", "sample", redeliveryTask), redeliveryTask},
			want: "another agent, task text or gateway"},
		{name: "25 hours old", args: []string{"--message-id", idAt(-25 * time.Hour), redeliveryTask}, want: "more than a day old"},
		{name: "10 minutes in the future", args: []string{"--message-id", idAt(10 * time.Minute), redeliveryTask}, want: "dated in the future"},
		{name: "given twice", args: []string{"--message-id", idAt(0), "--message-id", idAt(0), redeliveryTask}, want: "may be given once"},
		{name: "without a value", args: []string{redeliveryTask, "--message-id"}, want: "takes one ID"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			res := f.run(t, "task.sh", tc.args, taskEnv(tc.env...)...)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "nothing was sent")
			assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
			assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted")
			assert.Empty(t, f.calls(t), "refused before any tool runs")
			assert.NotContains(t, res.stderr, "to pick this run up")
		})
	}
}

// assertTokenOnlyOnCurlStdin is assertTokenOnlyInStdout for fixtureGatewayToken. That helper has three
// callers, all passing this token, and unparam reports its token parameter once a fourth does.
func assertTokenOnlyOnCurlStdin(t *testing.T, f *fixture) {
	t.Helper()
	assert.NotContains(t, strings.Join(f.calls(t), "\n"), fixtureGatewayToken, "no argument list carries the token")
	envs, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
	require.NoError(t, err)
	assert.NotEmpty(t, envs)
	for _, file := range envs {
		data, readErr := os.ReadFile(file) //nolint:gosec // the test's own recorder directory
		require.NoError(t, readErr)
		assert.NotContains(t, string(data), fixtureGatewayToken, "%s received the token in its environment", filepath.Base(file))
	}
	require.NoError(t, filepath.WalkDir(f.root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || path == filepath.Join(f.root, ".bin", "kubectl") || d.Name() == ".test-env" {
			return walkErr
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // fixture files
		if readErr != nil {
			return nil //nolint:nilerr // sockets and the like are not files the script wrote
		}
		assert.NotContains(t, string(data), fixtureGatewayToken, path)
		return nil
	}))
}

// TestTaskShRedeliveryKeepsTokenOnStdin: across a redelivery and a resume the token is in no argument
// list, no child's environment and no file; curl reads it from its config on stdin.
func TestTaskShRedeliveryKeepsTokenOnStdin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		args   []string
		wantOd bool // a new ID reads random bytes with od; a resume has its ID already
	}{
		{"redelivery", []string{redeliveryTask}, true},
		{"resume", []string{"--message-id", idAt(-time.Minute), redeliveryTask}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			f.spy(t, systemTools...)
			f.stub(t, "sleep", "exit 0")
			tmp := shortTmp(t)
			require.NoError(t, os.MkdirAll(tmp, 0o700))
			res := f.run(t, "task.sh", tc.args, taskEnv("TMPDIR="+tmp, "CURL_SEND_FAILS=2", "CURL_SEND_CODE=502",
				"CURL_SEND_BODY="+failedSendBody)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
			_, err := os.Stat(filepath.Join(f.rec, "curl.auth"))
			require.NoError(t, err, "curl received the bearer on stdin")
			assert.Len(t, f.callsTo(t, "curl"), 3)
			assert.Len(t, f.callsTo(t, "kubectl"), 1, "one token serves every send")
			assertTokenOnlyOnCurlStdin(t, f)
			assert.Equal(t, tc.wantOd, len(f.childEnvs(t, "od")) > 0, "od runs for a new ID only")
			assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
		})
	}
}

// TestTaskShRedeliveryIgnoresPlantedTools: the tools the redelivery and the resume check start come from
// the system directories; a planted .bin tool, CDPATH, BASH_ENV and ENV have no effect.
func TestTaskShRedeliveryIgnoresPlantedTools(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"redelivery": {redeliveryTask},
		"resume":     {"--message-id", idAt(-time.Minute), redeliveryTask},
	} {
		t.Run(name, func(t *testing.T) {
			f := taskFixture(t)
			f.stub(t, "sleep", "exit 0")
			marker := filepath.Join(f.root, "planted-marker")
			for _, tool := range []string{"od", "tr", "date", "sleep", "cut", "shasum", "sha256sum"} {
				writeFile(t, filepath.Join(f.root, ".bin", tool), "#!/bin/sh\n: >> '"+marker+"'\nexit 99\n", 0o700)
			}
			startup := filepath.Join(f.root, "startup.sh")
			writeFile(t, startup, ": >> '"+marker+"'\n", 0o600)
			cdpath := filepath.Join(f.root, "cdpath")
			require.NoError(t, os.MkdirAll(filepath.Join(cdpath, "hack"), 0o700))
			res := f.run(t, "task.sh", args, taskEnv("CDPATH="+cdpath, "BASH_ENV="+startup, "ENV="+startup,
				"CURL_SEND_FAILS=1", "CURL_SEND_RC=28")...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-opus-5-6\n", res.stdout)
			assert.Len(t, sendRequests(t, f), 2)
			_, err := os.Stat(marker)
			assert.True(t, os.IsNotExist(err), "no planted tool or startup file ran")
		})
	}
}

// TestTaskShMessageIDFailureIsFinal: a tool that fails, or answers nothing, while the ID is built stops the run
// before anything is sent, instead of sending an ID with an empty part.
func TestTaskShMessageIDFailureIsFinal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		tools  []string
		status string // the exit status of the tool: 1 fails, 0 answers with nothing
		want   string
	}{
		{name: "the hash tools fail", tools: []string{"sha256sum", "shasum"}, status: "1", want: "could not compute the message ID"},
		{name: "the hash tools print nothing", tools: []string{"sha256sum", "shasum"}, status: "0", want: "could not compute the message ID"},
		{name: "date fails", tools: []string{"date"}, status: "1", want: "could not read the time for the message ID"},
		{name: "od fails", tools: []string{"od"}, status: "1", want: "could not read random bytes for the message ID"},
		{name: "od prints nothing", tools: []string{"od"}, status: "0", want: "could not read random bytes for the message ID"},
	}
	// The verified-tool check hashes files before the ID is built, so a hash tool misbehaves only for the bind's
	// input, which arrives on stdin.
	failOnStdin := func(t *testing.T, f *fixture, tool, status string) {
		t.Helper()
		target, err := filepath.EvalSymlinks(filepath.Join(f.sys, tool))
		if err != nil {
			return // the host has no such tool
		}
		f.stub(t, tool, `case "$*" in *stdin*) exit `+status+` ;; esac
exec '`+target+`' "$@"`)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			for _, tool := range tc.tools {
				if strings.HasPrefix(tool, "sha") {
					failOnStdin(t, f, tool, tc.status)
					continue
				}
				f.stub(t, tool, "exit "+tc.status)
			}
			res := f.run(t, "task.sh", []string{redeliveryTask}, taskEnv()...)
			assert.NotEqual(t, 0, res.code, res.stderr)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.want)
			assert.NotContains(t, res.stderr, "sending the task")
			assert.NotContains(t, res.stderr, "to pick this run up")
			assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
			assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted")
		})
	}
}

// TestTaskShResumeRecovery: a resume may be picking up a live run by definition, so a JSON-RPC error or a refusal
// on its first send is not final, and every unsuccessful end prints the hint.
func TestTaskShResumeRecovery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		env        []string
		wantCode   int
		wantSends  int
		wantDelays []string
		wantLost   []string
		wantStdout string
		wantStderr []string
		wantHint   bool
	}{
		{name: "a JSON-RPC error on send 1 then the task", env: []string{"CURL_SEND_ERROR_FROM=1", "CURL_SEND_ERROR_TO=1"},
			wantSends: 2, wantDelays: []string{"2"}, wantLost: []string{"JSON-RPC error"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n"},
		{name: "a JSON-RPC error on all three sends", env: []string{"CURL_SEND_ERROR_FROM=1"},
			wantCode: 1, wantSends: 3, wantDelays: []string{"2", "5"}, wantLost: []string{"JSON-RPC error", "JSON-RPC error"}, wantHint: true,
			wantStderr: []string{"no answer to message", "after 3 sends", "JSON-RPC error: task not found"}},
		{name: "HTTP 403 on send 1", env: []string{"CURL_CODE=403"},
			wantCode: 1, wantSends: 1, wantHint: true, wantStderr: []string{"rejected this caller (HTTP 403)"}},
		{name: "HTTP 409 on send 1", env: []string{"CURL_CODE=409", "CURL_BODY=" + failedSendBody, "CURL_ERR=" + fixtureGatewayToken},
			wantCode: 1, wantSends: 1, wantHint: true,
			wantStderr: []string{"the gateway answered HTTP 409; the reply did not correlate with this request and the outcome is not known"}},
		{name: "a missing edge marker on send 1", env: []string{"CURL_HEADERS="},
			wantCode: 1, wantSends: 1, wantHint: true, wantStderr: []string{"missing X-Drydock-Edge"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := sleepFixture(t)
			id := idAt(-time.Minute)
			res := f.run(t, "task.sh", []string{"--message-id", id, redeliveryTask}, taskEnv(tc.env...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			for _, want := range tc.wantStderr {
				assert.Contains(t, res.stderr, want)
			}
			requests := sendRequests(t, f)
			require.Len(t, requests, tc.wantSends)
			for _, request := range requests {
				assert.Equal(t, requests[0], request, "every send is the same bytes")
				assert.Equal(t, id, requestMessageID(t, request), "every send carries the resumed ID")
			}
			assert.Equal(t, tc.wantDelays, sleepDelays(t, f))
			for i, reason := range tc.wantLost {
				assert.Contains(t, res.stderr, fmt.Sprintf("the answer to message %s was lost (%s); sending the same message again under the same ID (%d of 2)",
					id, reason, i+1))
			}
			if tc.wantHint {
				assert.Equal(t, "task.sh: "+resumeHint("sample", id), lastStderrLine(res.stderr), "the resume hint is the last line")
			} else {
				assert.NotContains(t, res.stderr, "to pick this run up")
			}
			assert.NotContains(t, res.stderr, redeliveryTask, "the task text is not echoed")
			assert.NotContains(t, res.stdout+res.stderr, failedSendBody, "no body of a failed response is echoed")
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
		})
	}
}

// TestTaskShLargeBody: an answer of about 100,000 bytes prints whole, and a large answer without exactly one
// valid edge marker is still refused; either way the message is sent once. The body stays under 128 KiB, the
// most Linux lets one environment variable hold, because the fixture passes it in one.
func TestTaskShLargeBody(t *testing.T) {
	t.Parallel()
	const marker = "DRYDOCK-MOCK-OK model=claude-opus-5-6"
	text := strings.Repeat("x", 100_000)
	body := strings.Replace(completedBody, marker, text, 1)
	require.Contains(t, body, text)
	tests := []struct {
		name       string
		env        []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "one marker", wantStdout: text + "\n"},
		{name: "missing marker", env: []string{"CURL_HEADERS="}, wantCode: 1, wantStderr: "missing X-Drydock-Edge"},
		{name: "invalid marker", env: []string{"CURL_HEADERS=X-Drydock-Edge: controller"},
			wantCode: 1, wantStderr: "invalid X-Drydock-Edge"},
		{name: "two markers", env: []string{"CURL_HEADERS=X-Drydock-Edge: agentgateway\r\nx-drydock-edge: agentgateway"},
			wantCode: 1, wantStderr: "multiple X-Drydock-Edge"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := sleepFixture(t)
			res := f.run(t, "task.sh", []string{redeliveryTask}, taskEnv(append([]string{"CURL_BODY=" + body}, tc.env...)...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Len(t, sendRequests(t, f), 1, "one SendMessage")
		})
	}
}

// gatewayBodyFunction is the text of gateway_body as hack/task.sh has it.
func gatewayBodyFunction(t *testing.T) string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join(repoRoot(t), "hack", "task.sh"))
	require.NoError(t, err)
	function := regexp.MustCompile(`(?ms)^gateway_body\(\) \(\n.*?^\)$`).FindString(string(script))
	require.Contains(t, function, "X-Drydock-Edge", "gateway_body was not found in hack/task.sh")
	return function
}

// gatewayBodyRace sets up the race around gateway_body. A process substitution that feeds its header loop with
// `printf '%s\n'` closes its stdout, so the loop ends, and stays alive until descriptor 3 is closed. The printf
// of the body leaves a marker first. $1 is a directory for the two files, $2 the file with the body.
const gatewayBodyRace = `
die() { echo "error: $*" >&2; exit 1; }
dir="$1"
printf() {
  case "$1" in
    '%s') : >"$dir/writing" ;;
    '%s\n')
      builtin printf "$@"
      exec /bin/sh -c 'echo "$PPID $$" >"$0"; exec >&-; read -r _ <&3' "$dir/child"
      ;;
  esac
  builtin printf "$@"
}
gateway_body $'HTTP/1.1 200 OK\r\nX-Drydock-Edge: agentgateway\r\n\r\n'"$(<"$2")"
`

// runGatewayBody runs function on an answer with this body under /bin/bash and returns what reached stdout.
// Nothing is read from the pipe until the printf of the body has started. If the function left a child behind,
// the child is released only once the writer sleeps on the full pipe, and reading starts only once the writer
// has reaped it, so its SIGCHLD has interrupted the write. Each step waits for the one before, not for a time.
func runGatewayBody(t *testing.T, function, body string) (stdout, stderr string, err error) {
	t.Helper()
	dir := t.TempDir()
	bodyFile := filepath.Join(dir, "body")
	writeFile(t, bodyFile, body, 0o600)

	out, outWriter, err := os.Pipe()
	require.NoError(t, err)
	released, release, err := os.Pipe()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-p", "-c", function+gatewayBodyRace, "bash", dir, bodyFile) //nolint:gosec // the script's own function, test arguments
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	var errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = outWriter, &errOut, []*os.File{released}
	cmd.WaitDelay = 5 * time.Second
	// Closing both pipes ends whatever a failed step leaves behind.
	defer func() { _, _ = release.Close(), out.Close() }()
	require.NoError(t, cmd.Start())
	require.NoError(t, outWriter.Close())
	require.NoError(t, released.Close())

	require.Eventually(t, func() bool {
		_, statErr := os.Stat(filepath.Join(dir, "writing"))
		return statErr == nil
	}, 30*time.Second, 5*time.Millisecond, "the body was never written")
	// The child, if any, wrote this file before the loop could end, so it is complete by now.
	if pids, readErr := os.ReadFile(filepath.Join(dir, "child")); readErr == nil { //nolint:gosec // the test's own directory
		var writer, child int
		_, scanErr := fmt.Sscan(string(pids), &writer, &child)
		require.NoError(t, scanErr)
		require.Eventually(t, func() bool {
			state, psErr := exec.CommandContext(ctx, "/bin/ps", "-o", "stat=", "-p", strconv.Itoa(writer)).Output() //nolint:gosec // a process ID
			return psErr == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "S")
		}, 30*time.Second, 5*time.Millisecond, "the writer never blocked on the full pipe")
		require.NoError(t, release.Close())
		require.Eventually(t, func() bool {
			return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
		}, 30*time.Second, 5*time.Millisecond, "the child was never reaped")
	}

	got, err := io.ReadAll(out)
	require.NoError(t, err)
	err = cmd.Wait()
	require.NoError(t, ctx.Err(), errOut.String())
	return string(got), errOut.String(), err
}

// TestTaskShGatewayBodyDeliversALargeBody: gateway_body delivers every byte of a body that is larger than a
// pipe holds. On macOS's bash 3.2 the test also proves that its set-up provokes the race: the same function fed
// by a process substitution, whose child exits while the body is being written, loses data. Other shells (bash 5 on Linux) do not have the race, so
// there the test only shows that the function delivers everything.
func TestTaskShGatewayBodyDeliversALargeBody(t *testing.T) {
	t.Parallel()
	const hereString = `done <<<"$headers"`
	function := gatewayBodyFunction(t)
	body := strings.Repeat("x", 300_000) // several times what a pipe holds

	t.Run("hack/task.sh", func(t *testing.T) {
		got, stderr, err := runGatewayBody(t, function, body)
		require.NoError(t, err, stderr)
		// Compared by size and hash, so that a failure does not print the whole body.
		summary := func(s string) string { return fmt.Sprintf("%d bytes, sha256 %x", len(s), sha256.Sum256([]byte(s))) }
		assert.Equal(t, summary(body), summary(got), stderr)
	})

	t.Run("a process substitution loses data", func(t *testing.T) {
		version, err := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", `echo "$BASH_VERSION"`).Output()
		require.NoError(t, err)
		if runtime.GOOS != "darwin" || !strings.HasPrefix(string(version), "3.2.") {
			t.Skip("only macOS's bash 3.2 has the race")
		}
		require.Contains(t, function, hereString)
		old := strings.Replace(function, hereString, `done < <(printf '%s\n' "$headers")`, 1)
		got, stderr, _ := runGatewayBody(t, old, body) // the function returns 0 even when its write failed
		assert.Less(t, len(got), len(body), "the set-up no longer provokes the race")
		assert.Contains(t, stderr, "Interrupted system call")
	})
}

// TestTaskShGatewayBodyHasNoProcessSubstitution guards the text of gateway_body. With a process substitution in
// it, bash 3.2 on macOS can lose a large answer to an interrupted write when many runs finish at once.
// TestTaskShGatewayBodyDeliversALargeBody reproduces that on macOS only, so on Linux CI this is what protects
// the fix.
func TestTaskShGatewayBodyHasNoProcessSubstitution(t *testing.T) {
	t.Parallel()
	assert.NotContains(t, gatewayBodyFunction(t), "< <(", "feed the loop with a here-string")
}

// TestTaskShResumeIsNotSetByTheEnvironment: only --message-id makes a run a resume. A RESUMED variable in the
// caller's environment is dropped with every other undocumented variable, so a JSON-RPC error on the first
// send is still final and prints no hint.
func TestTaskShResumeIsNotSetByTheEnvironment(t *testing.T) {
	t.Parallel()
	f := sleepFixture(t)
	res := f.run(t, "task.sh", []string{redeliveryTask}, taskEnv("RESUMED=1", "CURL_SEND_ERROR_FROM=1")...)
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Empty(t, res.stdout)
	assert.Contains(t, res.stderr, "JSON-RPC error: task not found")
	assert.Len(t, sendRequests(t, f), 1, "one send, no redelivery")
	assert.Empty(t, sleepDelays(t, f))
	assert.NotContains(t, res.stderr, "sending the same message again")
	assert.NotContains(t, res.stderr, "to pick this run up", "nothing is running, so no hint")
}

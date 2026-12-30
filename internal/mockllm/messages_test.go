package mockllm

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// messagesURL is Anthropic's own Messages route, which asks for no AWS credential.
const messagesURL = "/v1/messages"

// anthropic writes requests and reads answers in the Messages format, which the Bedrock Messages route shares.
var anthropic = bedrockAPIs[0]

// postMessages posts body to url. A connection that drops mid-answer leaves what had arrived, and an error.
func postMessages(t *testing.T, url, body string, headers map[string]string) (reply, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	return reply{StatusCode: resp.StatusCode, Header: resp.Header, body: string(got)}, err
}

func messagesRequest(t *testing.T, stream bool, system string, tools []string, messages ...any) string {
	t.Helper()
	return string(mustMarshal(t, anthropic.request(stream, system, tools, messages...)))
}

func asksFor(t *testing.T, stream bool, text string) string {
	t.Helper()
	return messagesRequest(t, stream, "", nil, contentOf("user", anthropic.text(text)))
}

func assertAnthropicError(t *testing.T, r reply, status int, errType, message string) {
	t.Helper()
	require.Equal(t, status, r.StatusCode, r.body)
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	assert.Empty(t, r.Header.Get("X-Amzn-ErrorType"), "nothing of AWS on Anthropic's own route")
	assert.JSONEq(t, string(mustMarshal(t, msg{"type": "error", "error": msg{"type": errType, "message": message}})), r.body)
}

func TestMessagesAnswersWithoutAWSCredential(t *testing.T) {
	t.Parallel()
	// What a harness sends and the mock has no use for: it must not refuse any of it.
	const harnessRequest = `{"model":"claude-sonnet-5-5-x","max_tokens":32000,"stream":%STREAM%,` +
		`"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],` +
		`"metadata":{"user_id":"u"},"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},` +
		`"context_management":{"edits":[{"type":"clear_thinking_20251015"}]},"temperature":1,"a_later_field":[1],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`
	for _, stream := range []bool{false, true} {
		name, flag := "answer", "false"
		if stream {
			name, flag = "stream", "true"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			r, err := postMessages(t, ts.URL+messagesURL+"?beta=true", strings.Replace(harnessRequest, "%STREAM%", flag, 1),
				map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "a-beta", viaHeader: viaValue, "X-Api-Key": canaryPlain})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, r.StatusCode, r.body)

			var block msg
			var stop string
			if stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Content-Type"))
				var events []string
				block, stop, _, events = anthropic.readStream(t, r.body)
				assert.Equal(t, []string{"message_start", "content_block_start", "ping", "content_block_delta", "content_block_delta",
					"content_block_stop", "message_delta", "message_stop"}, events)
			} else {
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				got := decodeObject(t, r.body)
				assert.Equal(t, "message", got["type"])
				assert.Equal(t, "assistant", got["role"])
				assert.Equal(t, "claude-sonnet-5-5-x", got["model"])
				assert.Equal(t, msg{"input_tokens": 10.0, "output_tokens": 8.0}, got["usage"])
				block, stop = anthropic.readAnswer(t, r.body)
			}
			assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-sonnet-5-5-x", block["text"])
			assert.Equal(t, "end_turn", stop)

			st := getStats(t, ts.URL)
			assert.Equal(t, 1, st.Messages)
			assert.Zero(t, st.ChatCompletions, "it is not a chat completion")
			assert.Equal(t, 1, st.ViaGateway)
			streamed := 0
			if stream {
				streamed = 1
			}
			assert.Equal(t, streamed, st.Streamed)
			assert.Equal(t, map[string]int{"claude-sonnet-5-5-x": 1}, st.Models)
			assert.Equal(t, map[string]int{"claude-sonnet-5-5-x": 32000}, st.MaxTokens)
			assert.Equal(t, map[string]APIKeyCounts{"claude-sonnet-5-5-x": {Other: 1}}, st.APIKeyHeaders)
			assert.Nil(t, st.Bedrock, "the Bedrock route's counters do not move")
			assert.Nil(t, st.ReasoningEffort)
		})
	}
}

// Claude Code joins assistant messages that share an id into one, so each reply has its own.
func TestMessagesEveryReplyHasItsOwnID(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	id := regexp.MustCompile(`"id":"(msg_drydock_mock_[0-9]+)"`)
	seen := map[string]bool{}
	for _, stream := range []bool{false, false, true, true} {
		r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, stream, "hello"), nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, r.StatusCode, r.body)
		found := id.FindAllStringSubmatch(r.body, -1)
		require.Len(t, found, 1, r.body)
		assert.NotContains(t, seen, found[0][1])
		seen[found[0][1]] = true
	}
}

func TestMessagesScriptSteps(t *testing.T) {
	t.Parallel()
	directive := scriptOf(`{"steps":[{"call":"write_file","args":{"file_path":"a","content":"é \"q\"\nl"}},{"call":"list_files","args":{}}],` +
		`"probes":{"never":"not there","own":"file_path"}}`)
	for _, stream := range []bool{false, true} {
		name := "answer"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			messages := []any{contentOf("user", anthropic.text("a reminder the harness adds"), anthropic.text(directive))}
			post := func() (msg, string) {
				r, err := postMessages(t, ts.URL+messagesURL,
					messagesRequest(t, stream, "system", []string{"write_file", "list_files"}, messages...), nil)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, r.StatusCode, r.body)
				if !stream {
					return anthropic.readAnswer(t, r.body)
				}
				block, stop, broken, _ := anthropic.readStream(t, r.body)
				assert.Empty(t, broken)
				return block, stop
			}
			for i, want := range []msg{
				{"type": "tool_use", "id": "drydock-mock-call-1", "name": "write_file", "input": msg{"file_path": "a", "content": "é \"q\"\nl"}},
				{"type": "tool_use", "id": "drydock-mock-call-2", "name": "list_files", "input": msg{}},
			} {
				block, stop := post()
				assert.Equal(t, want, block, "step %d", i)
				assert.Equal(t, "tool_use", stop)
				id := block["id"].(string)
				messages = append(messages, contentOf("assistant", anthropic.call(id, "{}")), contentOf("user", anthropic.result(id, "ok")))
			}
			block, stop := post()
			assert.Equal(t, "end_turn", stop)
			streamed := 0
			if stream {
				streamed = 1
			}
			assert.Contains(t, block["text"], "script=done calls=2")
			assert.Contains(t, block["text"], "tools=list_files,write_file tools_other=0")
			st := getStats(t, ts.URL)
			assert.Equal(t, 3, st.Messages)
			assert.Equal(t, 3*streamed, st.Streamed)
			assert.Equal(t, map[string]int{"write_file": 3, "list_files": 3}, st.Tools)
			assert.Equal(t, map[string]int{testModelID: 16}, st.MaxTokens)
		})
	}
}

func TestMessagesRefusals(t *testing.T) {
	t.Parallel()
	body := func(extra string) string {
		return `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]` + extra + `}`
	}
	unpaired := messagesRequest(t, false, "", nil, contentOf("assistant", anthropic.call("one", "{}")),
		contentOf("user", anthropic.text("no result")))
	cases := []struct {
		name, body string
		status     int
		message    string
	}{
		{"not JSON", "{", 400, "request body is not valid JSON for a messages request"},
		{"a stream flag that is not a flag", body(`,"stream":"yes"`), 400, "request body is not valid JSON for a messages request"},
		{"no messages", `{"model":"m","max_tokens":16}`, 400, "messages: at least one message is required"},
		{"no max_tokens", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, 400, "max_tokens: Field required"},
		{"max_tokens zero", `{"model":"m","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, 400,
			"max_tokens: Input should be greater than or equal to 1"},
		{"a call without a result", unpaired, 400, "messages.1: tool_use ids were found without tool_result blocks immediately after"},
		{"a script of a tool not offered", asksFor(t, false, scriptOf(`{"steps":[{"call":"Bash","args":{}}]}`)), 400,
			errScriptTool.Error()},
		{"a body over the limit", body(`,"metadata":"` + strings.Repeat("x", maxBodyBytes) + `"`), 413, "request body exceeds 1048576 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			r, err := postMessages(t, ts.URL+messagesURL, tc.body, nil)
			require.NoError(t, err)
			assertAnthropicError(t, r, tc.status, "invalid_request_error", tc.message)
			st := getStats(t, ts.URL)
			assert.Zero(t, st.Messages, "a refused request is not counted")
			assert.Empty(t, st.Models)
		})
	}

	t.Run("another method", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		r := do(t, http.MethodGet, ts.URL+messagesURL, "", nil)
		assert.Equal(t, http.StatusMethodNotAllowed, r.StatusCode)
		assert.Equal(t, http.MethodPost, r.Header.Get("Allow"))
	})

	t.Run("token counting is not served", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		r := do(t, http.MethodPost, ts.URL+messagesURL+"/count_tokens", body(""), nil)
		assert.Equal(t, http.StatusNotFound, r.StatusCode, r.body)
		assert.Zero(t, getStats(t, ts.URL).Messages)
	})
}

func TestMessagesFaultStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		marker, attempt, errType, retryAfter string
		status                               int
	}{
		{"status=429 until=1", "", "rate_limit_error", "", 429},
		{"status=429 until=2 retry-after=7", "1", "rate_limit_error", "7", 429},
		{"status=500 until=1", "", "api_error", "", 500},
		{"status=529 until=1", "", "overloaded_error", "", 529},
		{"status=429 until=1", "1", "", "", 200},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			name := tc.marker + " attempt " + tc.attempt
			if stream {
				name += " streamed"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ts, _ := newTestServer(t)
				r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, stream, "DRYDOCK-MOCK-FAULT "+tc.marker), attemptHeaders(tc.attempt))
				require.NoError(t, err)
				assert.Equal(t, tc.retryAfter, r.Header.Get("Retry-After"))
				assert.Equal(t, 1, getStats(t, ts.URL).Messages, "a fault is counted")
				if tc.status == http.StatusOK {
					assert.Equal(t, http.StatusOK, r.StatusCode, r.body)
					return
				}
				attempt := tc.attempt
				if attempt == "" {
					attempt = "0"
				}
				until := tc.marker[len("status=429 until=") : len("status=429 until=")+1]
				assertAnthropicError(t, r, tc.status, tc.errType, "injected fault: status "+tc.marker[len("status="):len("status=429")]+
					" until attempt "+until+" (this is attempt "+attempt+")")
			})
		}
	}

	// Anthropic documents no error for 503.
	t.Run("503 is refused", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, false, "DRYDOCK-MOCK-FAULT status=503 until=1"), nil)
		require.NoError(t, err)
		assertAnthropicError(t, r, http.StatusBadRequest, "invalid_request_error", errFaultStatus.Error())
	})

	t.Run("delay", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		start := time.Now()
		r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, false, "DRYDOCK-MOCK-FAULT delay=1s"), nil)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, r.StatusCode, r.body)
		assert.GreaterOrEqual(t, time.Since(start), time.Second)
	})
}

// Claude Code writes system messages after the user's, and a fault marker is still the user's.
func TestMessagesFaultMarkerBeforeSystemMessages(t *testing.T) {
	t.Parallel()
	const fault = "DRYDOCK-MOCK-FAULT status=500 until=1"
	asks := contentOf("user", anthropic.text("a reminder the harness adds"), anthropic.text(fault))
	environment := msg{"role": "system", "content": "# Environment"}
	tokens := contentOf("system", anthropic.text("tokens left"))
	said := contentOf("assistant", anthropic.text(fault))
	call := contentOf("assistant", msg{"type": "tool_use", "id": "a", "name": "Read", "input": msg{}})
	result := contentOf("user", msg{"type": "tool_result", "tool_use_id": "a", "content": fault})
	cases := []struct {
		name     string
		messages []any
		status   int
	}{
		{"one system message after it", []any{asks, environment}, 500},
		{"two system messages after it", []any{asks, environment, tokens}, 500},
		{"a later user message", []any{asks, environment, contentOf("user", anthropic.text("once more")), tokens}, 200},
		{"an assistant message after it", []any{asks, said, tokens}, 200},
		{"a tool result holds it", []any{contentOf("user", anthropic.text("read it")), call, result, tokens}, 200},
		{"a system message holds it", []any{contentOf("user", anthropic.text("hello")), msg{"role": "system", "content": fault}}, 200},
		{"system messages alone", []any{msg{"role": "system", "content": fault}}, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			r, err := postMessages(t, ts.URL+messagesURL, messagesRequest(t, false, "", nil, tc.messages...), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.status, r.StatusCode, r.body)
		})
	}
}

func TestMessagesFaultMidstream(t *testing.T) {
	t.Parallel()
	started := []string{"message_start", "content_block_start", "ping", "content_block_delta"}
	cases := []struct {
		marker, errType string
	}{
		{"midstream", ""},
		{"midstream status=429", "rate_limit_error"},
		{"midstream status=500", "api_error"},
		{"midstream status=529", "overloaded_error"},
	}
	for _, tc := range cases {
		t.Run(tc.marker, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, true, "DRYDOCK-MOCK-FAULT "+tc.marker), nil)
			require.Equal(t, http.StatusOK, r.StatusCode, "the answer had begun")
			block, stop, broken, events := anthropic.readStream(t, r.body)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=", block["text"], "the first half only")
			assert.Empty(t, stop)
			if tc.errType == "" {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the connection drops")
				assert.Equal(t, started, events)
				assert.Empty(t, broken)
				return
			}
			require.NoError(t, err, "an error in the stream ends it cleanly")
			assert.Equal(t, append(append([]string(nil), started...), "error"), events)
			assert.Equal(t, [2]string{tc.errType, "injected fault: status " + tc.marker[len("midstream status="):] + " in the stream"}, broken)
		})
		t.Run(tc.marker+" not streamed", func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, false, "DRYDOCK-MOCK-FAULT "+tc.marker), nil)
			require.NoError(t, err)
			assertAnthropicError(t, r, http.StatusBadRequest, "invalid_request_error", errFaultForm.Error())
		})
	}

	t.Run("503 is refused", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		r, err := postMessages(t, ts.URL+messagesURL, asksFor(t, true, "DRYDOCK-MOCK-FAULT midstream status=503"), nil)
		require.NoError(t, err)
		assertAnthropicError(t, r, http.StatusBadRequest, "invalid_request_error", errFaultStatus.Error())
	})
}

// The two Anthropic-shaped routes and chat completions each keep their own call counter. via_gateway, streamed,
// models and tools are one set for chat completions and Anthropic's route.
func TestMessagesStats(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	do(t, http.MethodPost, ts.URL+chatURL, chatBody("m", ""), nil)
	require.Equal(t, http.StatusOK, postBedrock(t, ts.URL, messagesBody(testModelID, "")).StatusCode)
	assert.NotContains(t, rawStats(t, ts.URL), "messages", "absent until the route's first call")

	r, err := postMessages(t, ts.URL+messagesURL, messagesBody("m", `,"stream":true`), map[string]string{viaHeader: viaValue})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r.StatusCode, r.body)

	raw := rawStats(t, ts.URL)
	for key, want := range map[string]string{
		"chat_completions": `1`, "messages": `1`, "via_gateway": `1`, "streamed": `1`, "models": `{"m":2}`,
	} {
		assert.JSONEq(t, want, string(raw[key]), key)
	}
	var bedrock BedrockStats
	require.NoError(t, json.Unmarshal(raw["bedrock"], &bedrock))
	assert.Equal(t, 1, bedrock.Messages)
	assert.Equal(t, map[string]int{testModelID: 1}, bedrock.Models)
}

func TestMessagesLeaveNoContentBehind(t *testing.T) {
	t.Parallel()
	ts, logs := newTestServer(t)
	r, err := postMessages(t, ts.URL+messagesURL+"?beta=true",
		messagesRequest(t, false, canaryPlain+"-system", nil, contentOf("user", anthropic.text(canaryPlain+"-text"))),
		map[string]string{"X-Api-Key": canaryToken})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r.StatusCode, r.body)
	stats := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
	for _, unwanted := range []string{canaryPlain, canaryToken} {
		assert.NotContains(t, logs.String(), unwanted)
		assert.NotContains(t, stats, unwanted)
		assert.NotContains(t, r.body, unwanted)
	}
}

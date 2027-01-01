package mockllm

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testConverseID = "amazon.nova-example-v1:0"

func converseURL(base, model, operation string) string {
	return base + "/model/" + url.PathEscape(model) + "/" + operation
}

func converseBody(extra string) string {
	return `{"messages":[{"role":"user","content":[{"text":"hi"}]}]` + extra + `}`
}

func postConverse(t *testing.T, base, model, operation, body string) reply {
	t.Helper()
	target := converseURL(base, model, operation)
	creds := issue(t, BedrockSession{Expires: time.Now().Add(time.Hour)})
	return do(t, http.MethodPost, target, body, signedFor(t, target, body, creds, signing{}))
}

type decodedFrame struct {
	headers map[string]string
	payload map[string]any
}

// decodeFrames reads an event stream as an AWS client does, checking both CRCs of every message.
func decodeFrames(t *testing.T, stream string) []decodedFrame {
	t.Helper()
	var frames []decodedFrame
	for b := []byte(stream); len(b) > 0; {
		require.GreaterOrEqual(t, len(b), 16, "a truncated message")
		total, headerLen := binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:])
		require.GreaterOrEqual(t, len(b), int(total), "a truncated message")
		require.GreaterOrEqual(t, total, 16+headerLen)
		msg := b[:total]
		require.Equal(t, crc32.ChecksumIEEE(msg[:8]), binary.BigEndian.Uint32(msg[8:]), "prelude CRC")
		require.Equal(t, crc32.ChecksumIEEE(msg[:total-4]), binary.BigEndian.Uint32(msg[total-4:]), "message CRC")

		f := decodedFrame{headers: map[string]string{}}
		for h := msg[12 : 12+headerLen]; len(h) > 0; {
			nameEnd := 1 + int(h[0])
			require.EqualValues(t, 7, h[nameEnd], "a string header")
			valueStart := nameEnd + 3
			valueEnd := valueStart + int(binary.BigEndian.Uint16(h[nameEnd+1:]))
			f.headers[string(h[1:nameEnd])] = string(h[valueStart:valueEnd])
			h = h[valueEnd:]
		}
		require.NoError(t, json.Unmarshal(msg[12+headerLen:total-4], &f.payload))
		frames = append(frames, f)
		b = b[total:]
	}
	return frames
}

func TestParseConversePath(t *testing.T) {
	tests := []struct {
		name, path, wantModel string
		wantStream, wantOK    bool
	}{
		{"a plain ID", "/model/amazon.nova-example-v1:0/converse", testConverseID, false, true},
		{"an escaped colon", "/model/amazon.nova-example-v1%3A0/converse", testConverseID, false, true},
		{"a stream", "/model/amazon.nova-example-v1:0/converse-stream", testConverseID, true, true},
		{"an escaped slash stays in the ID", "/model/profile%2Fabc/converse", "profile/abc", false, true},
		{"a bare slash splits the ID", "/model/profile/abc/converse", "", false, false},
		{"no ID", "/model//converse", "", false, false},
		{"no operation", "/model/m", "", false, false},
		{"another operation", "/model/m/invoke", "", false, false},
		{"a longer path", "/model/m/converse/x", "", false, false},
		{"a trailing slash", "/model/m/converse/", "", false, false},
		{"a bad escape", "/model/%zz/converse", "", false, false},
		{"another prefix", "/models/m/converse", "", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, stream, ok := parseConversePath(tc.path)
			assert.Equal(t, tc.wantModel, model)
			assert.Equal(t, tc.wantStream, stream)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}

func TestConverse(t *testing.T) {
	for _, model := range []string{testConverseID, "profile/abc", "us.anthropic.claude-example-opus-v1:0"} {
		t.Run(model, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := postConverse(t, ts.URL, model, "converse", converseBody(""))
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
			assert.JSONEq(t, fmt.Sprintf(`{
				"output": {"message": {"role": "assistant", "content": [{"text": %q}]}},
				"stopReason": "end_turn",
				"usage": {"inputTokens": 10, "outputTokens": 8, "totalTokens": 18},
				"metrics": {"latencyMs": 1}
			}`, "DRYDOCK-MOCK-OK model="+model), resp.body)

			st := getStats(t, ts.URL)
			assert.Zero(t, st.ChatCompletions)
			require.NotNil(t, st.Bedrock)
			assert.Equal(t, 1, st.Bedrock.Converse)
			assert.Zero(t, st.Bedrock.Messages, "Converse is counted apart from the Messages route")
			assert.Zero(t, st.Bedrock.Streamed)
			assert.Equal(t, map[string]int{model: 1}, st.Bedrock.Models)
			require.NotNil(t, st.Bedrock.Last)
			assert.Equal(t, testRegion, st.Bedrock.Last.Region)
			assert.Equal(t, "bedrock", st.Bedrock.Last.Service)
			assert.Len(t, st.Bedrock.Last.SessionTokenSHA256, 64)
		})
	}
}

func TestConverseStream(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := postConverse(t, ts.URL, testConverseID, "converse-stream", converseBody(""))
	require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
	assert.Equal(t, "application/vnd.amazon.eventstream", resp.Header.Get("Content-Type"))

	frames := decodeFrames(t, resp.body)
	var names []string
	var text strings.Builder
	for _, f := range frames {
		assert.Equal(t, "event", f.headers[":message-type"])
		assert.Equal(t, "application/json", f.headers[":content-type"])
		assert.NotEmpty(t, f.payload["p"], "Bedrock pads every event")
		names = append(names, f.headers[":event-type"])
		if f.headers[":event-type"] == "contentBlockDelta" {
			assert.EqualValues(t, 0, f.payload["contentBlockIndex"])
			text.WriteString(f.payload["delta"].(map[string]any)["text"].(string))
		}
	}
	assert.Equal(t, []string{
		"messageStart", "contentBlockDelta", "contentBlockDelta", "contentBlockStop", "messageStop", "metadata",
	}, names, "Bedrock sends no contentBlockStart for text")
	assert.Equal(t, "DRYDOCK-MOCK-OK model="+testConverseID, text.String())
	assert.Equal(t, "assistant", frames[0].payload["role"])
	assert.Equal(t, "end_turn", frames[4].payload["stopReason"])
	assert.Equal(t, map[string]any{
		"usage":   map[string]any{"inputTokens": 10.0, "outputTokens": 8.0, "totalTokens": 18.0},
		"metrics": map[string]any{"latencyMs": 1.0},
		"p":       conversePadding,
	}, frames[5].payload)

	st := getStats(t, ts.URL).Bedrock
	require.NotNil(t, st)
	assert.Equal(t, 1, st.Converse)
	assert.Equal(t, 1, st.Streamed)
}

// TestEventFrame pins the encoding to one message of a recorded ConverseStream answer, taken from the event stream
// in agentgateway's own tests.
func TestEventFrame(t *testing.T) {
	const want = "000000b60000005678add61c0b3a6576656e742d74797065070010636f6e74656e74426c6f636b53746f700d3a636f6e74656e742d747970650700106170706c69636174696f6e2f6a736f6e0d3a6d6573736167652d747970650700056576656e747b22636f6e74656e74426c6f636b496e646578223a302c2270223a226162636465666768696a6b6c6d6e6f707172737475767778797a4142434445464748494a4b4c4d4e4f505152535455565758227d14d690d3"
	got := eventFrame([][2]string{
		{":event-type", "contentBlockStop"}, {":content-type", "application/json"}, {":message-type", "event"},
	}, []byte(`{"contentBlockIndex":0,"p":"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX"}`))
	assert.Equal(t, want, hex.EncodeToString(got))
}

func TestConverseRefusals(t *testing.T) {
	const denied = "User is not authorized to perform: %[1]s on resource: " + testConverseID +
		" because no identity-based policy allows the %[1]s action"
	for operation, action := range map[string]string{
		"converse": "bedrock:InvokeModel", "converse-stream": "bedrock:InvokeModelWithResponseStream",
	} {
		t.Run(operation, func(t *testing.T) {
			ts, _ := newTestServer(t)
			target, body := converseURL(ts.URL, testConverseID, operation), converseBody("")
			hour := time.Now().Add(time.Hour)
			post := func(headers map[string]string) reply { return do(t, http.MethodPost, target, body, headers) }

			unsigned := post(nil)
			assert.Equal(t, http.StatusForbidden, unsigned.StatusCode)
			assert.Equal(t, "MissingAuthenticationToken", unsigned.Header.Get("X-Amzn-ErrorType"))

			other := post(signedFor(t, target, body, issue(t, BedrockSession{Expires: hour, Models: []string{"other"}}), signing{}))
			assert.Equal(t, http.StatusForbidden, other.StatusCode)
			assert.Equal(t, "AccessDeniedException", other.Header.Get("X-Amzn-ErrorType"))
			assert.JSONEq(t, fmt.Sprintf(`{"message":%q}`, fmt.Sprintf(denied, action)), other.body)

			// The model is in the signed path, so a signature for one model does not open another.
			moved := post(signedFor(t, converseURL(ts.URL, "other", operation), body, issue(t, BedrockSession{Expires: hour}), signing{}))
			assert.Equal(t, http.StatusForbidden, moved.StatusCode)
			assert.Equal(t, "InvalidSignatureException", moved.Header.Get("X-Amzn-ErrorType"))

			allowed := post(signedFor(t, target, body, issue(t, BedrockSession{Expires: hour, Models: []string{testConverseID}}), signing{}))
			assert.Equal(t, http.StatusOK, allowed.StatusCode, allowed.body)

			st := getStats(t, ts.URL).Bedrock
			require.NotNil(t, st)
			assert.Equal(t, 1, st.Converse)
			assert.Equal(t, map[string]int{
				"MissingAuthenticationToken": 1, "AccessDeniedException": 1, "InvalidSignatureException": 1,
			}, st.Rejections)
		})
	}
}

func TestConverseValidation(t *testing.T) {
	message := func(content string) string { return `{"messages":[{"role":"user","content":` + content + `}]}` }
	thinking := func(budget int) string {
		return fmt.Sprintf(`,"additionalModelRequestFields":{"thinking":{"type":"enabled","budget_tokens":%d}}`, budget)
	}
	tools := func(entries string) string { return `,"toolConfig":{"tools":[` + entries + `]}` }
	tests := []struct {
		name, body  string
		wantMessage string // empty when the request is good
	}{
		{"not JSON", "not json", "request body is not valid JSON for a Converse request"},
		{"a string for the content", message(`"hi"`), "request body is not valid JSON for a Converse request"},
		{"no messages", `{}`, "messages: at least one message is required"},
		{"empty messages", `{"messages":[]}`, "messages: at least one message is required"},
		{"an unknown role", `{"messages":[{"role":"tool","content":[{"text":"hi"}]}]}`, "messages.0.role: must be user, assistant or system"},
		{"no content", `{"messages":[{"role":"user"}]}`, "messages.0.content: required"},
		{"null content", message(`null`), "messages.0.content: required"},
		{"the second message is bad", `{"messages":[{"role":"user","content":[{"text":"hi"}]},{"role":"x"}]}`, "messages.1.role: must be user, assistant or system"},
		{"an empty block", message(`[{}]`), "messages.0.content.0: a content block must have exactly one member, not 0"},
		{"a block with two members", message(`[{"text":"a"},{"text":"a","toolUse":{}}]`), "messages.0.content.1: a content block must have exactly one member, not 2"},
		{"a null member is absent", message(`[{"text":"a","toolUse":null}]`), ""},
		{"an unknown member", message(`[{"bogus":1}]`), `messages.0.content.0: "bogus" is not a member of a content block`},
		{"an Anthropic block", message(`[{"type":"text"}]`), `messages.0.content.0: "type" is not a member of a content block`},
		{"text that is not a string", message(`[{"text":5}]`), "messages.0.content.0: text must be a string"},
		{"a tool result", message(`[{"toolResult":{"toolUseId":"t","content":[{"text":"a"}],"status":null}}]`), ""},
		{"a tool result with an ID of another form", message(`[{"toolResult":{"toolUseId":"a b","content":[]}}]`), "messages.0.content.0: toolResult.toolUseId: must match ^[a-zA-Z0-9_.:-]{1,64}$"},
		{"a tool result with no content", message(`[{"toolResult":{"toolUseId":"t"}}]`), "messages.0.content.0: toolResult.content: required"},
		{"a tool result with an unknown status", message(`[{"toolResult":{"toolUseId":"t","content":[],"status":"ok"}}]`), "messages.0.content.0: toolResult.status: must be success or error"},
		{"a failed tool result", message(`[{"toolResult":{"toolUseId":"t","content":[],"status":"error"}}]`), ""},
		{"a tool result that is a string", message(`[{"toolResult":"a"}]`), "messages.0.content.0: toolResult: a member has the wrong type"},
		{"a tool call", message(`[{"toolUse":{"toolUseId":"t","name":"read_file","input":{}}}]`), ""},
		{"a tool call with no ID", message(`[{"toolUse":{"name":"read_file","input":{}}}]`), "messages.0.content.0: toolUse.toolUseId: must match ^[a-zA-Z0-9_.:-]{1,64}$"},
		{"a tool call with a bad name", message(`[{"toolUse":{"toolUseId":"t","name":"read file","input":{}}}]`), "messages.0.content.0: toolUse.name: must match ^[a-zA-Z0-9_-]{1,64}$"},
		{"a tool call with no input", message(`[{"toolUse":{"toolUseId":"t","name":"read_file"}}]`), "messages.0.content.0: toolUse.input: required"},
		{"a tool", converseBody(tools(`{"toolSpec":{"name":"a","description":"d","inputSchema":{"json":{}}}}`)), ""},
		{"a tool with no description", converseBody(tools(`{"toolSpec":{"name":"a","inputSchema":{"json":{}}}}`)), ""},
		{"a cache point among the tools", converseBody(tools(`{"cachePoint":{"type":"default"}}`)), ""},
		{"no tool", converseBody(tools("")), "toolConfig.tools: at least one tool is required"},
		{"an empty tool", converseBody(tools(`{}`)), "toolConfig.tools.0: a tool must have exactly one member, not 0"},
		{"a tool with a long name", converseBody(tools(`{"toolSpec":{"name":"` + strings.Repeat("a", 65) + `","inputSchema":{}}}`)), "toolConfig.tools.0.toolSpec.name: must match ^[a-zA-Z0-9_-]{1,64}$"},
		{"a tool with an empty description", converseBody(tools(`{"toolSpec":{"name":"a","description":"","inputSchema":{}}}`)), "toolConfig.tools.0.toolSpec.description: must not be empty"},
		{"the second tool has no schema", converseBody(tools(`{"toolSpec":{"name":"a","inputSchema":{}}},{"toolSpec":{"name":"b"}}`)), "toolConfig.tools.1.toolSpec.inputSchema: required"},
		{"a tool that is a string", converseBody(tools(`{"toolSpec":"a"}`)), "toolConfig.tools.0.toolSpec: a member has the wrong type"},
		{"a system message", `{"messages":[{"role":"system","content":[{"text":"hi"}]}]}`, ""},
		{"maxTokens of zero", converseBody(`,"inferenceConfig":{"maxTokens":0}`), "inferenceConfig.maxTokens: must be at least 1"},
		{"maxTokens of one", converseBody(`,"inferenceConfig":{"maxTokens":1}`), ""},
		{"temperature above one", converseBody(`,"inferenceConfig":{"temperature":1.5}`), "inferenceConfig.temperature: must be between 0 and 1"},
		{"temperature below zero", converseBody(`,"inferenceConfig":{"temperature":-0.1}`), "inferenceConfig.temperature: must be between 0 and 1"},
		{"topP above one", converseBody(`,"inferenceConfig":{"topP":1.1}`), "inferenceConfig.topP: must be between 0 and 1"},
		{"topP below zero", converseBody(`,"inferenceConfig":{"topP":-0.1}`), "inferenceConfig.topP: must be between 0 and 1"},
		{"temperature and topP at the ends", converseBody(`,"inferenceConfig":{"temperature":0,"topP":1}`), ""},
		{"a budget equal to maxTokens", converseBody(`,"inferenceConfig":{"maxTokens":4096}` + thinking(4096)), "thinking.budget_tokens: 4096 must be less than maxTokens, 4096"},
		{"a budget below maxTokens", converseBody(`,"inferenceConfig":{"maxTokens":4096}` + thinking(4095)), ""},
		{"a budget and no maxTokens", converseBody(thinking(4096)), ""},
		{"additional fields of another shape", converseBody(`,"additionalModelRequestFields":["thinking"]`), ""},
	}
	for _, tc := range tests {
		// The body is checked before the operation matters, so one row covers converse-stream.
		operations := []string{"converse"}
		if tc.name == "no messages" {
			operations = append(operations, "converse-stream")
		}
		for _, operation := range operations {
			t.Run(tc.name+"/"+operation, func(t *testing.T) {
				ts, _ := newTestServer(t)
				resp := postConverse(t, ts.URL, testConverseID, operation, tc.body)
				if tc.wantMessage == "" {
					assert.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
					return
				}
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
				assert.Equal(t, "ValidationException", resp.Header.Get("X-Amzn-ErrorType"))
				assert.JSONEq(t, fmt.Sprintf(`{"message":%q}`, tc.wantMessage), resp.body)
				assert.Nil(t, getStats(t, ts.URL).Bedrock, "a request that failed validation is not counted")
			})
		}
	}

	t.Run("an oversized body", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := postConverse(t, ts.URL, testConverseID, "converse", strings.Repeat(" ", maxBodyBytes+1))
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		assert.Equal(t, "ValidationException", resp.Header.Get("X-Amzn-ErrorType"))
	})
}

func TestConverseRouting(t *testing.T) {
	ts, _ := newTestServer(t)
	get := do(t, http.MethodGet, converseURL(ts.URL, testConverseID, "converse"), "", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, get.StatusCode)
	assert.Equal(t, http.MethodPost, get.Header.Get("Allow"))
	for _, path := range []string{"/model/profile/abc/converse", "/model/m/invoke", "/model//converse"} {
		assert.Equal(t, http.StatusNotFound, do(t, http.MethodPost, ts.URL+path, converseBody(""), nil).StatusCode, path)
	}
}

func TestConverseRecordsThinking(t *testing.T) {
	ts, _ := newTestServer(t)
	postConverse(t, ts.URL, testConverseID, "converse", converseBody(
		`,"additionalModelRequestFields":{"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"effort":"high"}}`))
	last := getStats(t, ts.URL).Bedrock.Last
	require.NotNil(t, last)
	assert.Equal(t, "enabled", last.Thinking)
	assert.Equal(t, "high", last.Effort)
	assert.True(t, last.BudgetTokens)

	postConverse(t, ts.URL, testConverseID, "converse", converseBody(""))
	last = getStats(t, ts.URL).Bedrock.Last
	assert.Empty(t, last.Thinking, "an earlier request's thinking must not linger")
	assert.False(t, last.BudgetTokens)
}

// flushCounter counts the flushes of a stream.
type flushCounter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushCounter) Flush() { f.flushes++ }

func TestConverseStreamFlushes(t *testing.T) {
	stream := func(t *testing.T, w http.ResponseWriter) {
		t.Helper()
		s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
		body := converseBody("")
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, converseURL("", testConverseID, "converse-stream"), strings.NewReader(body))
		signWith(req, body, issue(t, BedrockSession{Expires: time.Now().Add(time.Hour)}), signing{})
		s.route(w, req)
	}
	t.Run("after every event", func(t *testing.T) {
		rec := &flushCounter{ResponseRecorder: httptest.NewRecorder()}
		stream(t, rec)
		assert.Len(t, decodeFrames(t, rec.Body.String()), 6)
		assert.Equal(t, 6, rec.flushes)
	})
	t.Run("a writer that cannot flush", func(t *testing.T) {
		rec := httptest.NewRecorder()
		stream(t, noFlushWriter{rec})
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Len(t, decodeFrames(t, rec.Body.String()), 6)
	})
}

package mockllm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bedrockAPI writes requests and reads answers in the format of one Bedrock route, so that one test covers both.
type bedrockAPI struct {
	name  string
	model string
	path  func(stream bool) string
	// request is a whole body. tools are names, each offered with the description "tool-text".
	request    func(stream bool, system string, tools []string, messages ...any) msg
	text       func(text string) msg
	call       func(id, args string) msg
	result     func(id, text string) msg
	image      msg
	readAnswer func(t *testing.T, body string) (block msg, stop string)
	// readStream joins a streamed answer into the same block. broken is the error that ended it, as type and
	// message, and events are the names of all that arrived.
	readStream func(t *testing.T, body string) (block msg, stop string, broken [2]string, events []string)
}

func (api bedrockAPI) post(t *testing.T, base string, stream bool, body any, headers map[string]string) (reply, error) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	target := base + api.path(stream)
	signed := signedFor(t, target, string(raw), issue(t, BedrockSession{Expires: time.Now().Add(time.Hour)}), signing{})
	for k, v := range headers {
		signed[k] = v
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(string(raw)))
	require.NoError(t, err)
	for k, v := range signed {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	return reply{StatusCode: resp.StatusCode, Header: resp.Header, body: string(got)}, err
}

// answer posts body and returns the answer's one content block, streamed or not.
func (api bedrockAPI) answer(t *testing.T, base string, stream bool, body msg) (block msg, stop string) {
	t.Helper()
	r, err := api.post(t, base, stream, body, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, r.StatusCode, r.body)
	if !stream {
		return api.readAnswer(t, r.body)
	}
	block, stop, broken, _ := api.readStream(t, r.body)
	assert.Empty(t, broken)
	return block, stop
}

// count is how many requests the route has counted.
func (api bedrockAPI) count(t *testing.T, base string) int {
	t.Helper()
	st := getStats(t, base).Bedrock
	if st == nil {
		return 0
	}
	return st.Messages + st.Converse
}

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

func decodeObject(t *testing.T, raw string) msg {
	t.Helper()
	var object msg
	require.NoError(t, json.Unmarshal([]byte(raw), &object), raw)
	return object
}

func contentOf(role string, blocks ...msg) msg { return msg{"role": role, "content": blocks} }

var bedrockAPIs = []bedrockAPI{
	{
		name:  "messages",
		model: testModelID,
		path:  func(bool) string { return bedrockURL },
		request: func(stream bool, system string, tools []string, messages ...any) msg {
			body := msg{"model": testModelID, "max_tokens": 16, "stream": stream, "messages": messages}
			if system != "" {
				body["system"] = system
			}
			offered := []msg{}
			for _, name := range tools {
				offered = append(offered, msg{"name": name, "description": "tool-text", "input_schema": msg{"type": "object"}})
			}
			if len(offered) > 0 {
				body["tools"] = offered
			}
			return body
		},
		text: textPart,
		call: func(id, args string) msg {
			return msg{"type": "tool_use", "id": id, "name": "read_file", "input": rawJSON(args)}
		},
		result: func(id, text string) msg { return msg{"type": "tool_result", "tool_use_id": id, "content": text} },
		image:  msg{"type": "image", "source": msg{"type": "base64", "media_type": "image/png", "data": "image-text"}},
		readAnswer: func(t *testing.T, body string) (msg, string) {
			t.Helper()
			got := decodeObject(t, body)
			require.Len(t, got["content"], 1)
			return got["content"].([]any)[0].(msg), got["stop_reason"].(string)
		},
		readStream: func(t *testing.T, body string) (block msg, stop string, broken [2]string, events []string) {
			t.Helper()
			events, datas := sseNamedEvents(t, body)
			joined := ""
			for i, name := range events {
				switch name {
				case "content_block_start":
					block = datas[i]["content_block"].(msg)
				case "content_block_delta":
					delta := datas[i]["delta"].(msg)
					member := map[any]string{"text_delta": "text", "input_json_delta": "partial_json"}[delta["type"]]
					joined += delta[member].(string)
				case "message_delta":
					stop = datas[i]["delta"].(msg)["stop_reason"].(string)
				case "error":
					e := datas[i]["error"].(msg)
					broken = [2]string{e["type"].(string), e["message"].(string)}
				}
			}
			if block["type"] == "tool_use" {
				assert.Equal(t, msg{}, block["input"], "the start holds no arguments")
				block["input"] = decodeObject(t, joined)
			} else {
				block["text"] = joined
			}
			return block, stop, broken, events
		},
	},
	{
		name:  "converse",
		model: testConverseID,
		path: func(stream bool) string {
			if stream {
				return converseURL("", testConverseID, "converse-stream")
			}
			return converseURL("", testConverseID, "converse")
		},
		request: func(_ bool, system string, tools []string, messages ...any) msg {
			body := msg{"messages": messages}
			if system != "" {
				body["system"] = []msg{{"text": system}}
			}
			offered := []msg{}
			for _, name := range tools {
				offered = append(offered, msg{"toolSpec": msg{"name": name, "description": "tool-text",
					"inputSchema": msg{"json": msg{"type": "object"}}}})
			}
			if len(offered) > 0 {
				body["toolConfig"] = msg{"tools": offered}
			}
			return body
		},
		text: func(text string) msg { return msg{"text": text} },
		call: func(id, args string) msg {
			return msg{"toolUse": msg{"toolUseId": id, "name": "read_file", "input": rawJSON(args)}}
		},
		result: func(id, text string) msg {
			return msg{"toolResult": msg{"toolUseId": id, "content": []msg{{"text": text}}}}
		},
		image: msg{"image": msg{"format": "png", "source": msg{"bytes": "image-text"}}},
		readAnswer: func(t *testing.T, body string) (msg, string) {
			t.Helper()
			got := decodeObject(t, body)
			content := got["output"].(msg)["message"].(msg)["content"]
			require.Len(t, content, 1)
			return plainBlock(content.([]any)[0].(msg)), got["stopReason"].(string)
		},
		readStream: func(t *testing.T, body string) (block msg, stop string, broken [2]string, events []string) {
			t.Helper()
			joined := ""
			block = msg{"type": "text"}
			for _, f := range decodeFrames(t, body) {
				if f.headers[":message-type"] == "exception" {
					broken = [2]string{f.headers[":exception-type"], f.payload["message"].(string)}
					assert.NotContains(t, f.headers, ":event-type")
					events = append(events, "exception")
					continue
				}
				name := f.headers[":event-type"]
				events = append(events, name)
				switch name {
				case "contentBlockStart":
					block = plainBlock(f.payload["start"].(msg))
				case "contentBlockDelta":
					delta := f.payload["delta"].(msg)
					if use, ok := delta["toolUse"].(msg); ok {
						joined += use["input"].(string)
					} else {
						joined += delta["text"].(string)
					}
				case "messageStop":
					stop = f.payload["stopReason"].(string)
				}
			}
			if block["type"] == "tool_use" {
				assert.Nil(t, block["input"], "the start holds no arguments")
				block["input"] = decodeObject(t, joined)
			} else {
				block["text"] = joined
			}
			return block, stop, broken, events
		},
	},
}

// plainBlock writes a Converse content block as a Messages one, so that one assertion covers both routes.
func plainBlock(block msg) msg {
	use, ok := block["toolUse"].(msg)
	if !ok {
		return msg{"type": "text", "text": block["text"]}
	}
	return msg{"type": "tool_use", "id": use["toolUseId"], "name": use["name"], "input": use["input"]}
}

type bedrockCase struct {
	name   string
	api    bedrockAPI
	stream bool
}

// bedrockCases are both routes, streaming and not.
func bedrockCases() []bedrockCase {
	var cases []bedrockCase
	for _, api := range bedrockAPIs {
		cases = append(cases, bedrockCase{api.name, api, false}, bedrockCase{api.name + "/stream", api, true})
	}
	return cases
}

func TestBedrockScriptSteps(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"write_file","args":{"file_path":"a","content":"é \"q\"\nl"}},{"call":"list_files","args":{}}],` +
		`"probes":{"never":"not there","own":"file_path"}}`)
	for _, on := range bedrockCases() {
		t.Run(on.name, func(t *testing.T) {
			api, stream := on.api, on.stream
			ts, _ := newTestServer(t)
			messages := []any{contentOf("user", api.text(directive))}
			post := func() (msg, string) {
				return api.answer(t, ts.URL, stream, api.request(stream, "", []string{"write_file", "list_files"}, messages...))
			}
			for i, want := range []msg{
				{"type": "tool_use", "id": "drydock-mock-call-1", "name": "write_file", "input": msg{"file_path": "a", "content": "é \"q\"\nl"}},
				{"type": "tool_use", "id": "drydock-mock-call-2", "name": "list_files", "input": msg{}},
			} {
				block, stop := post()
				assert.Equal(t, want, block, "step %d", i)
				assert.Equal(t, "tool_use", stop)
				id := block["id"].(string)
				messages = append(messages, contentOf("assistant", api.call(id, "{}")), contentOf("user", api.result(id, "ok")))
			}
			block, stop := post()
			assert.Equal(t, "end_turn", stop)
			streamed := 0
			if stream {
				streamed = 1
			}
			assert.Equal(t, fmt.Sprintf("DRYDOCK-MOCK-OK model=%s script=done calls=2 stream=%d tools=list_files,write_file tools_other=0"+
				" seen.never=- seen.own=-", api.model, streamed), block["text"])
			assert.Equal(t, 3, api.count(t, ts.URL))
		})
	}
}

func TestBedrockScriptReportsWhereAProbeWasSeen(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"read_file","args":{}}],"probes":{"sys":"system-text","def":"tool-text","usr":"user-text",` +
		`"ast":"assistant-text","old":"first-result","new":"second-result","img":"image-text","all":"everywhere"}}`)
	for _, on := range bedrockCases() {
		t.Run(on.name, func(t *testing.T) {
			api, stream := on.api, on.stream
			ts, _ := newTestServer(t)
			block, _ := api.answer(t, ts.URL, stream, api.request(stream, "system-text everywhere", []string{"read_file"},
				contentOf("user", api.text("user-text everywhere"), api.image),
				contentOf("assistant", api.text("assistant-text everywhere"), api.call("one", "{}")),
				// The gateway sends an answer and the next question to Converse as one message.
				contentOf("user", api.result("one", "first-result everywhere"), api.text(directive)),
				contentOf("assistant", api.call("two", "{}")),
				contentOf("user", api.result("two", "second-result everywhere")),
			))
			_, seen, ok := strings.Cut(block["text"].(string), "tools_other=0 ")
			require.True(t, ok, block["text"])
			assert.Equal(t, "seen.all=s,u,a,t1,t2 seen.ast=a seen.def=d seen.img=o seen.new=t2 seen.old=t1 seen.sys=s seen.usr=u", seen)
		})
	}
}

func TestBedrockScriptRefusals(t *testing.T) {
	step := scriptOf(stepsOf(1))
	tests := []struct {
		name  string
		tools []string
		text  string
		want  error
	}{
		{"a typo", []string{"read_file"}, scriptOf("planted-canary"), errScriptForm},
		{"a tool not offered", []string{"write_file"}, step, errScriptTool},
		{"no tools", nil, step, errScriptTool},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, on := range bedrockCases() {
				t.Run(on.name, func(t *testing.T) {
					api, stream := on.api, on.stream
					ts, logs := newTestServer(t)
					r, err := api.post(t, ts.URL, stream, api.request(stream, "", tc.tools, contentOf("user", api.text(tc.text))), nil)
					require.NoError(t, err)
					assertBedrockError(t, api, r, http.StatusBadRequest, "invalid_request_error", "ValidationException", tc.want.Error())
					assert.Zero(t, api.count(t, ts.URL), "a refused script is not counted")
					ts.Close() // waits for the handlers, so the log is complete
					assert.NotContains(t, logs.String(), "planted-canary")
				})
			}
		})
	}
}

// assertBedrockError wants Anthropic's error shape when messagesType is an Anthropic type and the route is
// Messages, and AWS's otherwise.
func assertBedrockError(t *testing.T, api bedrockAPI, r reply, status int, messagesType, converseType, message string) {
	t.Helper()
	require.Equal(t, status, r.StatusCode, r.body)
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	want := messagesType
	if api.name == "converse" {
		want = converseType
	}
	if strings.HasSuffix(want, "_error") {
		assert.Empty(t, r.Header.Get("X-Amzn-ErrorType"))
		assert.JSONEq(t, string(mustMarshal(t, msg{"type": "error", "error": msg{"type": want, "message": message}})), r.body)
		return
	}
	assert.Equal(t, want, r.Header.Get("X-Amzn-ErrorType"))
	assert.JSONEq(t, string(mustMarshal(t, msg{"message": message})), r.body)
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// Both formats send a tool result as user content, but it holds what an agent's tools read, a repository's files
// included. So nothing in one may act, wherever it sits in the message, and neither may an earlier message.
func TestBedrockMarkersActFromTheLastUserTextOnly(t *testing.T) {
	markers := []string{scriptOf("typo"), "DRYDOCK-MOCK-FAULT status=500 until=3", "DRYDOCK-MOCK-FAULT typo"}
	for _, on := range bedrockCases() {
		t.Run(on.name, func(t *testing.T) {
			api, stream := on.api, on.stream
			question, call := contentOf("user", api.text("hi")), contentOf("assistant", api.call("one", "{}"))
			for _, marker := range markers {
				for name, messages := range map[string][]any{
					"a tool result":             {question, call, contentOf("user", api.result("one", marker))},
					"a tool result before text": {question, call, contentOf("user", api.result("one", marker), api.text("go on"))},
					"an assistant message":      {question, contentOf("assistant", api.text(marker)), question},
					"the last message":          {question, contentOf("assistant", api.text(marker))},
					"an earlier user message":   {contentOf("user", api.text(marker)), contentOf("assistant", api.text("a")), question},
					"an earlier text":           {contentOf("user", api.text(marker), api.text("hi"))},
					"an image":                  {contentOf("user", api.image)},
					"a text before an image":    {contentOf("user", api.text(marker)), contentOf("user", api.image)},
					"a text before no content":  {contentOf("user", api.text(marker)), contentOf("user", []msg{}...)},
				} {
					t.Run(name+"/"+marker, func(t *testing.T) {
						ts, _ := newTestServer(t)
						block, _ := api.answer(t, ts.URL, stream, api.request(stream, marker, nil, messages...))
						assert.Equal(t, "DRYDOCK-MOCK-OK model="+api.model, block["text"])
					})
				}
				t.Run("the control, the last text/"+marker, func(t *testing.T) {
					ts, _ := newTestServer(t)
					r, err := api.post(t, ts.URL, stream, api.request(stream, "", nil, question, call,
						contentOf("user", api.result("one", "ok"), api.text(marker))), nil)
					require.NoError(t, err)
					assert.GreaterOrEqual(t, r.StatusCode, http.StatusBadRequest, r.body)
				})
			}
		})
	}
}

func TestBedrockFaultStatus(t *testing.T) {
	tests := []struct {
		marker, attempt string
		status          int
		messagesType    string
		converseType    string
		message         string
		retryAfter      string
	}{
		{"status=429 until=1", "", 429, "ThrottlingException", "ThrottlingException", "injected fault: status 429 until attempt 1 (this is attempt 0)", ""},
		{"status=429 until=2 retry-after=7", "1", 429, "ThrottlingException", "ThrottlingException", "injected fault: status 429 until attempt 2 (this is attempt 1)", "7"},
		{"status=429 until=1 retry-after=7", "1", 200, "", "", "", ""},
		{"status=503 until=1", "", 503, "ServiceUnavailableException", "ServiceUnavailableException", "injected fault: status 503 until attempt 1 (this is attempt 0)", ""},
		{"status=500 until=1", "", 500, "InternalServerException", "InternalServerException", "injected fault: status 500 until attempt 1 (this is attempt 0)", ""},
	}
	for _, tc := range tests {
		t.Run(tc.marker+" attempt "+tc.attempt, func(t *testing.T) {
			for _, on := range bedrockCases() {
				t.Run(on.name, func(t *testing.T) {
					api, stream := on.api, on.stream
					ts, _ := newTestServer(t)
					r, err := api.post(t, ts.URL, stream,
						api.request(stream, "", nil, contentOf("user", api.text("DRYDOCK-MOCK-FAULT "+tc.marker))), attemptHeaders(tc.attempt))
					require.NoError(t, err)
					assert.Equal(t, tc.retryAfter, r.Header.Get("Retry-After"))
					assert.Equal(t, 1, api.count(t, ts.URL), "a fault is counted")
					if tc.status == http.StatusOK {
						assert.Equal(t, tc.status, r.StatusCode, r.body)
						return
					}
					assertBedrockError(t, api, r, tc.status, tc.messagesType, tc.converseType, tc.message)
					assert.Zero(t, getStats(t, ts.URL).Bedrock.Rejected, "a fault is not a refused credential")
				})
			}
		})
	}

	// AWS documents 529 for the Messages API only.
	t.Run("529", func(t *testing.T) {
		for _, on := range bedrockCases() {
			t.Run(on.name, func(t *testing.T) {
				api, stream := on.api, on.stream
				ts, _ := newTestServer(t)
				r, err := api.post(t, ts.URL, stream,
					api.request(stream, "", nil, contentOf("user", api.text("DRYDOCK-MOCK-FAULT status=529 until=1"))), nil)
				require.NoError(t, err)
				if api.name == "converse" {
					assertBedrockError(t, api, r, http.StatusBadRequest, "", "ValidationException", errFaultStatus.Error())
					return
				}
				assertBedrockError(t, api, r, statusOverloaded, "overloaded_error", "", "injected fault: status 529 until attempt 1 (this is attempt 0)")
			})
		}
	})
}

func TestBedrockFaultMidstream(t *testing.T) {
	started := map[string][]string{
		"messages": {"message_start", "content_block_start", "ping", "content_block_delta"},
		"converse": {"messageStart", "contentBlockDelta"},
	}
	tests := []struct {
		marker string
		want   map[string]string // the error type per route; a route left out refuses the marker
	}{
		{"midstream", map[string]string{"messages": "", "converse": ""}},
		{"midstream status=429", map[string]string{"messages": "rate_limit_error", "converse": "throttlingException"}},
		{"midstream status=500", map[string]string{"messages": "api_error", "converse": "internalServerException"}},
		{"midstream status=503", map[string]string{"converse": "serviceUnavailableException"}},
		{"midstream status=529", map[string]string{"messages": "overloaded_error"}},
	}
	for _, tc := range tests {
		for _, api := range bedrockAPIs {
			request := func(stream bool) msg {
				return api.request(stream, "", nil, contentOf("user", api.text("DRYDOCK-MOCK-FAULT "+tc.marker)))
			}
			t.Run(tc.marker+"/"+api.name, func(t *testing.T) {
				ts, _ := newTestServer(t)
				r, err := api.post(t, ts.URL, true, request(true), nil)
				errType, supported := tc.want[api.name]
				if !supported {
					require.NoError(t, err)
					assertBedrockError(t, api, r, http.StatusBadRequest, "invalid_request_error", "ValidationException", errFaultStatus.Error())
					return
				}
				require.Equal(t, http.StatusOK, r.StatusCode, "the answer had begun")
				block, stop, broken, events := api.readStream(t, r.body)
				assert.Equal(t, "DRYDOCK-MOCK-OK model=", block["text"], "the first half only")
				assert.Empty(t, stop)
				if errType == "" {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the connection drops")
					assert.Equal(t, started[api.name], events)
					assert.Empty(t, broken)
				} else {
					require.NoError(t, err, "an error in the stream ends it cleanly")
					require.Len(t, events, len(started[api.name])+1)
					assert.Equal(t, started[api.name], events[:len(events)-1])
					assert.Equal(t, [2]string{errType, "injected fault: status " + tc.marker[len("midstream status="):] + " in the stream"}, broken)
				}
				assert.Equal(t, 1, api.count(t, ts.URL))
			})
			t.Run(tc.marker+"/"+api.name+"/not streamed", func(t *testing.T) {
				ts, _ := newTestServer(t)
				r, err := api.post(t, ts.URL, false, request(false), nil)
				require.NoError(t, err)
				assertBedrockError(t, api, r, http.StatusBadRequest, "invalid_request_error", "ValidationException", errFaultForm.Error())
			})
		}
	}

	t.Run("the chat completions route has no error of its own in a stream", func(t *testing.T) {
		ts, _ := newTestServer(t)
		r := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT midstream status=429"), `,"stream":true`), nil)
		require.Equal(t, http.StatusBadRequest, r.StatusCode)
		assert.JSONEq(t, errorBody(t, errFaultForm), r.body)
	})
}

func TestBedrockFaultDelay(t *testing.T) {
	for _, api := range bedrockAPIs {
		t.Run(api.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			start := time.Now()
			block, _ := api.answer(t, ts.URL, false, api.request(false, "", nil, contentOf("user", api.text("DRYDOCK-MOCK-FAULT delay=1s"))))
			assert.GreaterOrEqual(t, time.Since(start), time.Second)
			assert.Equal(t, "DRYDOCK-MOCK-OK model="+api.model, block["text"])
		})
	}
}

// Inside a script a fault marker is data.
func TestBedrockScriptDataIsNotAMarker(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"read_file","args":{"a":"DRYDOCK-MOCK-FAULT status=500 until=3"}}]}`)
	for _, on := range bedrockCases() {
		t.Run(on.name, func(t *testing.T) {
			api, stream := on.api, on.stream
			ts, _ := newTestServer(t)
			block, _ := api.answer(t, ts.URL, stream, api.request(stream, "", []string{"read_file"}, contentOf("user", api.text(directive))))
			assert.Equal(t, msg{"a": "DRYDOCK-MOCK-FAULT status=500 until=3"}, block["input"])
		})
	}
}

// Anthropic documents that a turn's tool calls are answered at the start of the next one.
func TestMessagesToolPairs(t *testing.T) {
	api := bedrockAPIs[0]
	question := contentOf("user", api.text("hi"))
	calls := contentOf("assistant", api.text("both"), api.call("one", "{}"), api.call("two", "{}"))
	one, two := api.result("one", "a"), api.result("two", "b")
	const unanswered = ": tool_use ids were found without tool_result blocks immediately after"
	const unasked = ": a tool_result answers no tool_use of the turn before it"
	tests := []struct {
		name     string
		messages []any
		want     string // empty when the request is good
	}{
		{"no tools", []any{question}, ""},
		{"string content", []any{userMsg("hi"), roleMsg("assistant", "a"), userMsg("b")}, ""},
		{"both results in one message", []any{question, calls, contentOf("user", two, one)}, ""},
		{"text after the results", []any{question, calls, contentOf("user", one, two, api.text("go on"))}, ""},
		{"a result per message, as the gateway sends them", []any{question, calls, contentOf("user", one), contentOf("user", two)}, ""},
		{"the calls in two messages", []any{question, contentOf("assistant", api.call("one", "{}")), contentOf("assistant", api.call("two", "{}")), contentOf("user", one, two)}, ""},
		{"a string from the assistant after a call", []any{question, contentOf("assistant", api.call("one", "{}")), roleMsg("assistant", "a"), contentOf("user", one)}, ""},
		{"a text from the assistant after a call", []any{question, contentOf("assistant", api.call("one", "{}")), contentOf("assistant", api.text("a")), contentOf("user", one)}, ""},
		{"a string from the assistant after a result", []any{question, calls, contentOf("user", one), roleMsg("assistant", "a")}, "messages.3" + unanswered},
		{"the same ID in a later turn", []any{question, contentOf("assistant", api.call("one", "{}")), contentOf("user", one), contentOf("assistant", api.call("one", "{}")), contentOf("user", one)}, ""},
		{"no result", []any{question, calls}, "messages.1" + unanswered},
		{"one result of two", []any{question, calls, contentOf("user", one)}, "messages.2" + unanswered},
		{"one result of two, then the assistant", []any{question, calls, contentOf("user", one), contentOf("assistant", api.text("a"))}, "messages.3" + unanswered},
		{"text before a result", []any{question, calls, contentOf("user", one, api.text("x"), two)}, "messages.2" + unanswered},
		{"a result after the assistant went on", []any{question, calls, contentOf("user", one), contentOf("assistant", api.text("a")), contentOf("user", two)}, "messages.3" + unanswered},
		{"a string before the results", []any{question, calls, userMsg("a"), contentOf("user", one, two)}, "messages.2" + unanswered},
		{"a string for an answer", []any{question, calls, userMsg("a")}, "messages.2" + unanswered},
		{"a result with no call", []any{contentOf("user", one)}, "messages.0" + unasked},
		{"a result twice", []any{question, contentOf("assistant", api.call("one", "{}")), contentOf("user", one), contentOf("user", one)}, "messages.3" + unasked},
		{"a result of an earlier turn", []any{question, contentOf("assistant", api.call("one", "{}")), contentOf("user", one), contentOf("assistant", api.text("a")), contentOf("user", one)}, "messages.4" + unasked},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			r, err := api.post(t, ts.URL, false, api.request(false, "", []string{"read_file"}, tc.messages...), nil)
			require.NoError(t, err)
			if tc.want == "" {
				assert.Equal(t, http.StatusOK, r.StatusCode, r.body)
				return
			}
			assertBedrockError(t, api, r, http.StatusBadRequest, "invalid_request_error", "", tc.want)
			assert.Zero(t, api.count(t, ts.URL))
		})
	}
}

func TestMessagesToolsMustBeAList(t *testing.T) {
	ts, _ := newTestServer(t)
	r := postBedrock(t, ts.URL, messagesBody(testModelID, `,"tools":{"name":"a"}`))
	assertBedrockError(t, bedrockAPIs[0], r, http.StatusBadRequest, "invalid_request_error", "", "request body is not valid JSON for a messages request")
}

// The report counts a tool it cannot name on these routes too, so nothing offered to a model goes unseen.
func TestBedrockScriptCountsToolsItCannotName(t *testing.T) {
	for _, tc := range []struct {
		api   bedrockAPI
		tools msg
	}{
		{bedrockAPIs[0], msg{"tools": []any{msg{"name": "read_file"}, msg{"type": "web_search_20250305"}, nil}}},
		{bedrockAPIs[1], msg{"toolConfig": msg{"tools": []any{
			msg{"toolSpec": msg{"name": "read_file", "inputSchema": msg{}}}, msg{"systemTool": msg{"name": "a"}}, msg{"cachePoint": msg{}},
		}}}},
	} {
		t.Run(tc.api.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			body := tc.api.request(false, "", nil, contentOf("user", tc.api.text(scriptOf("{}"))))
			for k, v := range tc.tools {
				body[k] = v
			}
			block, _ := tc.api.answer(t, ts.URL, false, body)
			assert.Contains(t, block["text"], " tools=read_file tools_other=2")
		})
	}
}

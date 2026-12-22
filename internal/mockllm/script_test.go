package mockllm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The bytes of an unmarked answer, which scripts must not have changed.
func TestUnmarkedReplyBytes(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{
			name: "json",
			want: `{"choices":[{"finish_reason":"stop","index":0,"message":{"content":"DRYDOCK-MOCK-OK model=m","role":"assistant"}}],` +
				`"created":1700000000,"id":"chatcmpl-drydock-mock","model":"m","object":"chat.completion",` +
				`"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18}}`,
		},
		{
			name:  "stream with usage",
			extra: `,"stream":true,"stream_options":{"include_usage":true}`,
			want: `data: {"choices":[{"delta":{"content":"","role":"assistant"},"finish_reason":null,"index":0}],"created":1700000000,"id":"chatcmpl-drydock-mock","model":"m","object":"chat.completion.chunk"}` + "\n\n" +
				`data: {"choices":[{"delta":{"content":"DRYDOCK-MOCK-OK model=m"},"finish_reason":null,"index":0}],"created":1700000000,"id":"chatcmpl-drydock-mock","model":"m","object":"chat.completion.chunk"}` + "\n\n" +
				`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"created":1700000000,"id":"chatcmpl-drydock-mock","model":"m","object":"chat.completion.chunk"}` + "\n\n" +
				`data: {"choices":[],"created":1700000000,"id":"chatcmpl-drydock-mock","model":"m","object":"chat.completion.chunk","usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18}}` + "\n\n" +
				"data: [DONE]\n\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m", tc.extra), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.want, resp.body)
		})
	}
}

type msg = map[string]any

func userMsg(content any) msg       { return msg{"role": "user", "content": content} }
func roleMsg(role, text string) msg { return msg{"role": role, "content": text} }
func toolResult(text string) msg    { return msg{"role": "tool", "tool_call_id": "c", "content": text} }
func scriptOf(object string) string { return "DRYDOCK-MOCK-SCRIPT " + object }
func textPart(text string) msg      { return msg{"type": "text", "text": text} }
func toolCallMsg(args string) msg {
	return msg{"role": "assistant", "content": nil, "tool_calls": []any{msg{"id": "c", "type": "function",
		"function": msg{"name": "read_file", "arguments": args}}}}
}

func offering(names ...string) []any {
	tools := []any{}
	for _, name := range names {
		tools = append(tools, msg{"type": "function", "function": msg{"name": name}})
	}
	return tools
}

func stepsOf(n int) string {
	steps := make([]string, n)
	for i := range steps {
		steps[i] = `{"call":"read_file","args":{}}`
	}
	return `{"steps":[` + strings.Join(steps, ",") + `]}`
}

func probesOf(n int) string {
	probes := make([]string, n)
	for i := range probes {
		probes[i] = fmt.Sprintf(`"p%02d":"abcd"`, i)
	}
	return `{"probes":{` + strings.Join(probes, ",") + `}}`
}

// argsOf is an args object of exactly n bytes.
func argsOf(n int) string {
	return `{"steps":[{"call":"read_file","args":{"a":"` + strings.Repeat("x", n-len(`{"a":""}`)) + `"}}]}`
}

// directiveOf is a valid directive of exactly n bytes.
func directiveOf(n int) string {
	return "{" + strings.Repeat(" ", n-len(scriptOf("{}"))) + "}"
}

func postScript(t *testing.T, ts *httptest.Server, request msg) reply {
	t.Helper()
	body, err := json.Marshal(request)
	require.NoError(t, err)
	return do(t, http.MethodPost, ts.URL+"/v1/chat/completions", string(body), nil)
}

type toolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type answer struct {
	Choices []struct {
		Message      answerDelta `json:"message"`
		Delta        answerDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

type answerDelta struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []toolCall      `json:"tool_calls"`
}

// readAnswer returns the text or the one tool call of a reply, streamed or not, and checks its wire shape.
func readAnswer(t *testing.T, r reply, stream, includeUsage bool) (text string, call *toolCall) {
	t.Helper()
	require.Equal(t, http.StatusOK, r.StatusCode, r.body)
	var final answerDelta
	var finish string
	if stream {
		events := sseEvents(t, r.body)
		want := 4
		if includeUsage {
			want = 5
		}
		require.Len(t, events, want)
		require.Equal(t, "[DONE]", events[want-1])
		chunks := make([]answer, want-1)
		for i := range chunks {
			require.NoError(t, json.Unmarshal([]byte(events[i]), &chunks[i]))
		}
		assert.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
		assert.Nil(t, chunks[1].Choices[0].FinishReason)
		require.NotNil(t, chunks[2].Choices[0].FinishReason)
		final, finish = chunks[1].Choices[0].Delta, *chunks[2].Choices[0].FinishReason
		if includeUsage {
			assert.Empty(t, chunks[3].Choices)
			require.NotNil(t, chunks[3].Usage)
			assert.Equal(t, mockUsage, *chunks[3].Usage)
		}
	} else {
		var got answer
		require.NoError(t, json.Unmarshal([]byte(r.body), &got))
		require.Len(t, got.Choices, 1)
		require.NotNil(t, got.Choices[0].FinishReason)
		final, finish = got.Choices[0].Message, *got.Choices[0].FinishReason
		assert.Equal(t, "assistant", final.Role)
		require.NotNil(t, got.Usage)
		assert.Equal(t, mockUsage, *got.Usage)
	}
	if len(final.ToolCalls) > 0 {
		require.Len(t, final.ToolCalls, 1)
		assert.Equal(t, "tool_calls", finish)
		if stream {
			require.NotNil(t, final.ToolCalls[0].Index)
			assert.Zero(t, *final.ToolCalls[0].Index)
		} else {
			assert.Equal(t, "null", string(final.Content))
		}
		assert.Equal(t, "function", final.ToolCalls[0].Type)
		return "", &final.ToolCalls[0]
	}
	assert.Equal(t, "stop", finish)
	require.NoError(t, json.Unmarshal(final.Content, &text))
	return text, nil
}

var wireForms = []struct {
	name                 string
	stream, includeUsage bool
}{
	{"json", false, false},
	{"stream", true, false},
	{"stream with usage", true, true},
}

func TestScriptStepsAdvanceOnePerRequest(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"write_file","args":{"file_path":"a","content":"q\"u\nl\u001bz"}},` +
		`{"call":"read_file","args":{"file_path":"a"}},{"call":"list_files","args":{}}],"probes":{"never":"not there"}}`)
	wantNames := []string{"write_file", "read_file", "list_files"}
	wantArgs := []string{`{"file_path":"a","content":"q\"u\nl\u001bz"}`, `{"file_path":"a"}`, `{}`}
	for _, wire := range wireForms {
		t.Run(wire.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			messages := []any{roleMsg("system", "be brief"), userMsg(directive)}
			request := func() msg {
				return msg{"model": "m", "stream": wire.stream,
					"stream_options": msg{"include_usage": wire.includeUsage},
					"tools":          offering("write_file", "read_file", "list_files"), "messages": messages}
			}
			for i, name := range wantNames {
				_, call := readAnswer(t, postScript(t, ts, request()), wire.stream, wire.includeUsage)
				require.NotNil(t, call, "turn %d", i)
				assert.Equal(t, fmt.Sprintf("drydock-mock-call-%d", i+1), call.ID)
				assert.Equal(t, name, call.Function.Name)
				assert.Equal(t, wantArgs[i], call.Function.Arguments, "the args are passed unchanged")
				messages = append(messages, toolCallMsg(call.Function.Arguments), toolResult("ok"))
			}
			text, call := readAnswer(t, postScript(t, ts, request()), wire.stream, wire.includeUsage)
			require.Nil(t, call)
			stream := 0
			if wire.stream {
				stream = 1
			}
			assert.Equal(t, fmt.Sprintf("DRYDOCK-MOCK-OK model=m script=done calls=3 stream=%d "+
				"tools=list_files,read_file,write_file tools_other=0 seen.never=-", stream), text)
			assert.Equal(t, len(wantNames)+1, getStats(t, ts.URL).ChatCompletions)
		})
	}
}

func TestScriptWithNoStepsAnswersAtOnce(t *testing.T) {
	tests := []struct {
		name    string
		content any
		tools   []any
		want    string
	}{
		{"empty object, no tools", scriptOf("{}"), nil, "calls=0 stream=0 tools=- tools_other=0"},
		{"white space around it", "\n  " + scriptOf("{}") + " \n", nil, "calls=0 stream=0 tools=- tools_other=0"},
		{"one text part", []any{textPart(scriptOf(`{"steps":[],"probes":{}}`))}, nil, "calls=0 stream=0 tools=- tools_other=0"},
		{
			"names outside the pattern are counted, not written", scriptOf("{}"),
			offering(strings.Repeat("b", 64), strings.Repeat("a", 65), "Has-Capitals", "ask_user"),
			"calls=0 stream=0 tools=ask_user," + strings.Repeat("b", 64) + " tools_other=2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			r := postScript(t, ts, msg{"model": "m", "tools": tc.tools, "messages": []any{userMsg(tc.content)}})
			text, _ := readAnswer(t, r, false, false)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=m script=done "+tc.want, text)
		})
	}
}

func TestScriptReportsWhereAProbeWasSeen(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"read_file","args":{}},{"call":"read_file","args":{}}],"probes":{` +
		`"sys":"in-system","def":"in-tools","usr":"in-user","ast":"in-assistant","one":"in-first",` +
		`"two":"in-second","all":"everywhere","own":"only-in-directive"}}`)
	tools := []any{msg{"type": "function", "function": msg{"name": "read_file", "description": "in-tools everywhere"}}}
	ts, _ := newTestServer(t)
	r := postScript(t, ts, msg{"model": "m", "tools": tools, "messages": []any{
		roleMsg("system", "in-system everywhere"),
		userMsg("in-user everywhere"),
		toolResult("from an earlier turn"),
		roleMsg("assistant", "in-assistant everywhere"),
		userMsg(directive),
		toolCallMsg("{}"), toolResult("in-first everywhere"),
		toolCallMsg("{}"), toolResult("in-second everywhere"),
	}})
	text, _ := readAnswer(t, r, false, false)
	// Ids are sorted; t1 is the earlier turn's result.
	assert.Equal(t, "DRYDOCK-MOCK-OK model=m script=done calls=2 stream=0 tools=read_file tools_other=0"+
		" seen.all=s,d,u,a,t2,t3 seen.ast=a seen.def=d seen.one=t2 seen.own=- seen.sys=s seen.two=t3 seen.usr=u", text)
}

func TestScriptCallIDsDoNotRepeatAcrossTurns(t *testing.T) {
	directive := scriptOf(stepsOf(1))
	ts, _ := newTestServer(t)
	r := postScript(t, ts, msg{"model": "m", "tools": offering("read_file"), "messages": []any{
		userMsg(directive), toolCallMsg("{}"), toolResult("ok"), userMsg("thanks"), userMsg(directive),
	}})
	_, call := readAnswer(t, r, false, false)
	require.NotNil(t, call, "the earlier turn's result does not count as this script's")
	assert.Equal(t, "drydock-mock-call-2", call.ID)
}

func TestScriptLimits(t *testing.T) {
	name := func(n int) string {
		return `{"steps":[{"call":"` + strings.Repeat("a", n) + `","args":{}}]}`
	}
	probe := func(id, literal int) string {
		return `{"probes":{"` + strings.Repeat("i", id) + `":"` + strings.Repeat("l", literal) + `"}}`
	}
	tests := []struct {
		name   string
		object string
		ok     bool
	}{
		{"23 steps", stepsOf(23), true},
		{"24 steps", stepsOf(24), true},
		{"25 steps", stepsOf(25), false},
		{"15 probes", probesOf(15), true},
		{"16 probes", probesOf(16), true},
		{"17 probes", probesOf(17), false},
		{"tool name of 0", name(0), false},
		{"tool name of 1", name(1), true},
		{"tool name of 63", name(63), true},
		{"tool name of 64", name(64), true},
		{"tool name of 65", name(65), false},
		{"probe id of 0", probe(0, 4), false},
		{"probe id of 1", probe(1, 4), true},
		{"probe id of 23", probe(23, 4), true},
		{"probe id of 24", probe(24, 4), true},
		{"probe id of 25", probe(25, 4), false},
		{"literal of 3", probe(1, 3), false},
		{"literal of 4", probe(1, 4), true},
		{"literal of 5", probe(1, 5), true},
		{"literal of 127", probe(1, 127), true},
		{"literal of 128", probe(1, 128), true},
		{"literal of 129", probe(1, 129), false},
		{"args of 4095", argsOf(4095), true},
		{"args of 4096", argsOf(4096), true},
		{"args of 4097", argsOf(4097), false},
		{"directive of 16383", directiveOf(16383), true},
		{"directive of 16384", directiveOf(16384), true},
		{"directive of 16385", directiveOf(16385), false},
	}
	offered := offering("read_file", "a", strings.Repeat("a", 63), strings.Repeat("a", 64), strings.Repeat("a", 65))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			r := postScript(t, ts, msg{"model": "m", "tools": offered, "messages": []any{userMsg(scriptOf(tc.object))}})
			if tc.ok {
				assert.Equal(t, http.StatusOK, r.StatusCode, r.body)
				return
			}
			assert.Equal(t, http.StatusBadRequest, r.StatusCode, r.body)
			assert.Equal(t, errorBody(t, errScriptForm), r.body)
		})
	}
}

func errorBody(t *testing.T, err error) string {
	t.Helper()
	body, merr := json.Marshal(msg{"error": msg{"message": err.Error(), "type": "invalid_request_error"}})
	require.NoError(t, merr)
	return string(body)
}

func TestScriptRefusals(t *testing.T) {
	const secret = "planted-canary"
	step := `{"steps":[{"call":"read_file","args":{"file_path":"planted-canary"}}]}`
	bash := `{"steps":[{"call":"read_file","args":{}},{"call":"bash","args":{"command":"planted-canary"}}]}`
	one := func(content any) []any { return []any{userMsg(content)} }
	form := func(text string) []any { return one(text) }
	tests := []struct {
		name     string
		messages []any
		extra    msg
		want     error
	}{
		{"marker alone", form("DRYDOCK-MOCK-SCRIPT"), nil, errScriptForm},
		{"no JSON", form(scriptOf(secret)), nil, errScriptForm},
		{"no space", form("DRYDOCK-MOCK-SCRIPT" + step), nil, errScriptForm},
		{"misspelt marker suffix", form("DRYDOCK-MOCK-SCRIPTS " + step), nil, errScriptForm},
		{"text before", form("please " + scriptOf(step)), nil, errScriptForm},
		{"text after", form(scriptOf(step) + " planted-canary"), nil, errScriptForm},
		{"a second object", form(scriptOf(step) + "{}"), nil, errScriptForm},
		{"truncated", form(scriptOf(`{"steps":[`)), nil, errScriptForm},
		{"null", form(scriptOf("null")), nil, errScriptForm},
		{"an array", form(scriptOf("[]")), nil, errScriptForm},
		{"unknown field", form(scriptOf(`{"planted-canary":1}`)), nil, errScriptForm},
		{"unknown step field", form(scriptOf(`{"steps":[{"call":"read_file","args":{},"arg":1}]}`)), nil, errScriptForm},
		{"bad tool name", form(scriptOf(`{"steps":[{"call":"Read File","args":{}}]}`)), nil, errScriptForm},
		{"no args", form(scriptOf(`{"steps":[{"call":"read_file"}]}`)), nil, errScriptForm},
		{"args null", form(scriptOf(`{"steps":[{"call":"read_file","args":null}]}`)), nil, errScriptForm},
		{"args a string", form(scriptOf(`{"steps":[{"call":"read_file","args":"planted-canary"}]}`)), nil, errScriptForm},
		{"args an array", form(scriptOf(`{"steps":[{"call":"read_file","args":[]}]}`)), nil, errScriptForm},
		{"bad probe id", form(scriptOf(`{"probes":{"Bad_Id":"abcd"}}`)), nil, errScriptForm},
		{"literal outside the set", form(scriptOf(`{"probes":{"p":"planted/canary"}}`)), nil, errScriptForm},
		{"two text parts", one([]any{textPart(scriptOf(step)), textPart("planted-canary")}), nil, errScriptForm},
		{"marker in the second part", one([]any{textPart("hi"), textPart(scriptOf(step))}), nil, errScriptForm},
		{"a part that is not text", one([]any{msg{"type": "input_text", "text": scriptOf(step)}}), nil, errScriptForm},
		{"a tool not offered", form(scriptOf(bash)), nil, errScriptTool},
		{"no tools at all", form(scriptOf(step)), msg{"tools": nil}, errScriptTool},
		{"more results than steps", []any{userMsg(scriptOf(step)), toolResult(secret), toolResult(secret)}, nil, errScriptResults},
		{"structured output", form(scriptOf(step)), msg{"response_format": msg{"type": "json_object"}}, errScriptStructured},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ts, logs := newTestServer(t)
				request := msg{"model": "m", "stream": stream, "tools": offering("read_file"), "messages": tc.messages}
				for k, v := range tc.extra {
					request[k] = v
				}
				r := postScript(t, ts, request)
				require.Equal(t, http.StatusBadRequest, r.StatusCode, r.body)
				assert.Equal(t, errorBody(t, tc.want), r.body, "a fixed sentence")
				assert.NotContains(t, r.body, secret)
				assert.Zero(t, getStats(t, ts.URL).ChatCompletions, "a refused script is not counted")
				ts.Close() // waits for the handlers, so the log is complete
				assert.NotContains(t, logs.String(), secret)
			})
		}
	}
}

func TestScriptIsReadFromTheLastUserMessageOnly(t *testing.T) {
	directive := scriptOf(stepsOf(1))
	tests := []struct {
		name     string
		messages []any
	}{
		{"a tool message", []any{userMsg("hi"), toolResult(directive)}},
		{"a tool message alone", []any{toolResult(directive)}},
		{"a system message", []any{roleMsg("system", directive), userMsg("hi")}},
		{"an assistant message", []any{userMsg("hi"), roleMsg("assistant", directive)}},
		{"an earlier user message", []any{userMsg(directive), userMsg("hi")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			r := postScript(t, ts, msg{"model": "m", "tools": offering("read_file"), "messages": tc.messages})
			text, call := readAnswer(t, r, false, false)
			assert.Nil(t, call)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=m", text)
		})
	}
}

// Inside a script a fault or structured-invalid marker is data: an argument or a probe literal.
func TestScriptDataIsNotAMarker(t *testing.T) {
	directive := scriptOf(`{"steps":[{"call":"read_file","args":{"a":"DRYDOCK-MOCK-FAULT status=500 until=3"}}],` +
		`"probes":{"p":"DRYDOCK-MOCK-FAULT delay=9s"}}`)
	ts, _ := newTestServer(t)
	r := postScript(t, ts, msg{"model": "m", "tools": offering("read_file"), "messages": []any{userMsg(directive)}})
	_, call := readAnswer(t, r, false, false)
	require.NotNil(t, call)
	assert.Equal(t, "read_file", call.Function.Name)
}

func TestScriptIsPlainTextOnOtherRoutes(t *testing.T) {
	// A typo, which the chat completions route would refuse.
	body, err := json.Marshal(msg{"model": "m", "max_tokens": 16, "messages": []any{userMsg(scriptOf("planted"))}})
	require.NoError(t, err)
	tests := []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{"openrouter", openRouterChatPath, map[string]string{"Authorization": openRouterAuth}},
		{"bedrock", bedrockMessagesPath, signedHeaders()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			r := do(t, http.MethodPost, ts.URL+tc.path, string(body), tc.headers)
			require.Equal(t, http.StatusOK, r.StatusCode, r.body)
			assert.Contains(t, r.body, "DRYDOCK-MOCK-OK")
			assert.NotContains(t, r.body, "script=")
		})
	}
}

func TestScriptLeavesNoContentBehind(t *testing.T) {
	planted := []string{"planted-literal", "planted-id", "planted-path", "planted-result", "planted-system"}
	directive := scriptOf(`{"steps":[{"call":"read_file","args":{"file_path":"planted-path"}}],` +
		`"probes":{"planted-id":"planted-literal"}}`)
	ts, logs := newTestServer(t)
	messages := []any{roleMsg("system", "planted-system planted-literal"), userMsg(directive)}
	request := func() msg {
		return msg{"model": "m", "tools": offering("read_file"), "messages": messages}
	}
	_, call := readAnswer(t, postScript(t, ts, request()), false, false)
	require.NotNil(t, call)
	messages = append(messages, toolCallMsg(call.Function.Arguments), toolResult("planted-result planted-literal"))
	text, _ := readAnswer(t, postScript(t, ts, request()), false, false)
	assert.Contains(t, text, "seen.planted-id=s,t1", "positive control: the literal was found")
	for _, secret := range planted {
		if secret != "planted-id" {
			assert.NotContains(t, text, secret)
		}
	}

	stats := do(t, http.MethodGet, ts.URL+"/stats", "", nil)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stats.body), &keys))
	got := make([]string, 0, len(keys))
	for k := range keys {
		got = append(got, k)
	}
	assert.ElementsMatch(t, []string{"chat_completions", "via_gateway", "streamed", "models", "tools"}, got)
	ts.Close() // waits for the handlers, so the log is complete
	assert.Contains(t, logs.String(), "/v1/chat/completions", "positive control: the requests were logged")
	for _, secret := range planted {
		assert.NotContains(t, stats.body, secret)
		assert.NotContains(t, logs.String(), secret)
	}
}

package mockllm

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	chatURL   = "/v1/chat/completions"
	plainStat = `{"chat_completions":1,"via_gateway":0,"streamed":0,"models":{"m":1},"api_key_headers":{}}`
)

func effortBody(model, effortJSON string, stream bool) string {
	extra := `,"reasoning_effort":` + effortJSON
	if stream {
		extra += `,"stream":true`
	}
	return chatBody(model, extra)
}

func rawEffort(t *testing.T, base string) (string, bool) {
	t.Helper()
	raw, ok := rawStats(t, base)["reasoning_effort"]
	return string(raw), ok
}

func TestReasoningEffortChatRoute(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		effort     string // the JSON value of reasoning_effort; "" omits the key
		wantStatus int
		counted    bool
		want       string
	}{
		{"high", `"high"`, 200, true, "high"},
		{"none is a level, not absence", `"none"`, 200, true, "none"},
		{"empty string counts", `""`, 200, true, ""},
		{"a word outside the enum is not policed", `"turbo"`, 200, true, "turbo"},
		{"absent", ``, 200, false, ""},
		{"JSON null", `null`, 200, false, ""},
		{"number", `5`, 400, false, ""},
		{"boolean", `true`, 400, false, ""},
		{"object", `{"level":"high"}`, 400, false, ""},
		{"list", `["high"]`, 400, false, ""},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				t.Parallel()
				ts, _ := newTestServer(t)
				body := chatBody("m", "")
				if stream {
					body = chatBody("m", `,"stream":true`)
				}
				if tc.effort != "" {
					body = effortBody("m", tc.effort, stream)
				}
				resp := do(t, http.MethodPost, ts.URL+chatURL, body, nil)
				require.Equal(t, tc.wantStatus, resp.StatusCode, resp.body)
				if tc.wantStatus == http.StatusBadRequest {
					assert.Contains(t, resp.body, "request body is not valid JSON for a chat completion")
				}

				st := getStats(t, ts.URL)
				wantStreamed := 0
				if stream && tc.wantStatus == http.StatusOK {
					wantStreamed = 1
				}
				assert.Equal(t, wantStreamed, st.Streamed, "the streamed counter follows the request's stream flag")
				if !tc.counted {
					assert.Nil(t, st.ReasoningEffort)
					_, present := rawEffort(t, ts.URL)
					assert.False(t, present)
					return
				}
				require.NotNil(t, st.ReasoningEffort)
				assert.Equal(t, 1, st.ReasoningEffort.Requests)
				require.NotNil(t, st.ReasoningEffort.Last)
				assert.Equal(t, ReasoningEffortLast{Model: "m", Effort: tc.want}, *st.ReasoningEffort.Last)
				assert.Equal(t, 1, st.ChatCompletions)
				assert.Equal(t, map[string]int{"m": 1}, st.Models)
			})
		}
	}
}

func TestReasoningEffortWireShape(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	do(t, http.MethodPost, ts.URL+chatURL, effortBody("claude-sonnet-5-5", `"low"`, false), nil)

	got := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
	want := `{"chat_completions":1,"via_gateway":0,"streamed":0,"models":{"claude-sonnet-5-5":1},"api_key_headers":{},` +
		`"reasoning_effort":{"requests":1,"last":{"model":"claude-sonnet-5-5","effort":"low"}}}`
	assert.Equal(t, want, got, "with no Authorization header sent, the section ends the document")
}

// TestReasoningEffortLeavesSnapshotsUntouched pins that no request without the
// field changes any snapshot from before the feature.
func TestReasoningEffortLeavesSnapshotsUntouched(t *testing.T) {
	t.Parallel()
	t.Run("plain chat document", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("m", ""), nil)
		do(t, http.MethodPost, ts.URL+chatURL, effortBody("m", `null`, false), nil)
		got := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
		assert.Equal(t, `{"chat_completions":2,"via_gateway":0,"streamed":0,"models":{"m":2},"api_key_headers":{}}`, got)
	})
	t.Run("one plain request", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("m", ""), nil)
		assert.Equal(t, plainStat, do(t, http.MethodGet, ts.URL+"/stats", "", nil).body)
	})
	t.Run("a request that is refused", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, effortBody("m", `7`, false), nil)
		assert.Equal(t, `{"chat_completions":0,"via_gateway":0,"streamed":0,"models":{},"api_key_headers":{}}`,
			do(t, http.MethodGet, ts.URL+"/stats", "", nil).body)
	})
}

func TestReasoningEffortClamp(t *testing.T) {
	t.Parallel()
	// 3-byte runes, so a cut at 128 bytes falls inside a rune.
	long := strings.Repeat("é€", 200)
	tests := []struct {
		name   string
		model  string
		effort string
	}{
		{"oversize effort", "m", long},
		{"oversize model", long, "high"},
		{"both oversize", long, long},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+chatURL, effortBody(tc.model, fmt.Sprintf("%q", tc.effort), false), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			st := getStats(t, ts.URL).ReasoningEffort
			require.NotNil(t, st)
			require.NotNil(t, st.Last)
			assert.LessOrEqual(t, len(st.Last.Model), maxModelNameLen)
			assert.LessOrEqual(t, len(st.Last.Effort), maxModelNameLen)
			assert.True(t, utf8.ValidString(st.Last.Model), "model is valid UTF-8")
			assert.True(t, utf8.ValidString(st.Last.Effort), "effort is valid UTF-8")
			assert.Equal(t, clampLabel(tc.model), st.Last.Model)
			assert.Equal(t, clampLabel(tc.effort), st.Last.Effort)
		})
	}
}

func TestReasoningEffortLaterRequestWithoutField(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	do(t, http.MethodPost, ts.URL+chatURL, effortBody("m", `"low"`, false), nil)
	before, _ := rawEffort(t, ts.URL)

	do(t, http.MethodPost, ts.URL+chatURL, chatBody("other", ""), nil)
	st := getStats(t, ts.URL)
	assert.Equal(t, 2, st.ChatCompletions)
	assert.Equal(t, map[string]int{"m": 1, "other": 1}, st.Models)
	after, _ := rawEffort(t, ts.URL)
	assert.Equal(t, before, after, "the section does not move")

	do(t, http.MethodPost, ts.URL+chatURL, effortBody("third", `"high"`, true), nil)
	st = getStats(t, ts.URL)
	require.NotNil(t, st.ReasoningEffort)
	assert.Equal(t, 2, st.ReasoningEffort.Requests)
	assert.Equal(t, ReasoningEffortLast{Model: "third", Effort: "high"}, *st.ReasoningEffort.Last)
}

func TestReasoningEffortCountedBeforeFault(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	body := faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), `,"reasoning_effort":"high"`)
	resp := do(t, http.MethodPost, ts.URL+chatURL, body, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	st := getStats(t, ts.URL).ReasoningEffort
	require.NotNil(t, st)
	assert.Equal(t, 1, st.Requests)
	assert.Equal(t, ReasoningEffortLast{Model: "m", Effort: "high"}, *st.Last)
}

func TestReasoningEffortOtherRoutesDoNotCreateIt(t *testing.T) {
	t.Parallel()
	const q = `{"q":{"type":"noul","instructions":"i"}}`
	routes := []struct {
		name    string
		path    string
		body    string
		headers map[string]string
	}{
		{"bedrock", bedrockURL, messagesBody(testModelID, `,"reasoning_effort":"high"`), nil},
		{"openrouter chat", orURL, chatBody(orSlug, `,"reasoning_effort":"high"`), orAuth()},
		{"openrouter decisions", dORL,
			`{"model":"` + dSlug + `","state":"s","questions":` + q + `,"reasoning_effort":"high"}`, orAuth()},
		{"decisions", dURL,
			`{"model":"` + dSlug + `","state":"s","questions":` + q + `,"reasoning_effort":"high"}`, nil},
	}
	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			if tc.path == bedrockURL {
				tc.headers = signedHeaders(t, ts.URL, tc.body) // a signature covers the server's address
			}
			resp := do(t, http.MethodPost, ts.URL+tc.path, tc.body, tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			_, present := rawEffort(t, ts.URL)
			assert.False(t, present, "no top-level reasoning_effort section")
		})
	}
}

func TestReasoningEffortConcurrent(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	const workers, each = 8, 10
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range each {
				body := effortBody("m", `"high"`, i%2 == 0)
				if i%3 == 0 {
					body = chatBody("m", "")
				}
				_, err := doErr(context.Background(), http.MethodPost, ts.URL+chatURL, body, nil)
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()

	withEffort := 0
	for i := range each {
		if i%3 != 0 {
			withEffort++
		}
	}
	st := getStats(t, ts.URL)
	assert.Equal(t, workers*each, st.ChatCompletions)
	require.NotNil(t, st.ReasoningEffort)
	assert.Equal(t, workers*withEffort, st.ReasoningEffort.Requests)
}

func TestReasoningEffortKeepsNoMessageText(t *testing.T) {
	t.Parallel()
	ts, logs := newTestServer(t)
	body := `{"model":"m","messages":[{"role":"user","content":"canary-prompt-5f3a"}],"reasoning_effort":"canary-effort-9c1d"}`
	resp := do(t, http.MethodPost, ts.URL+chatURL, body, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	stats := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
	assert.NotContains(t, stats, "canary-prompt-5f3a")
	assert.NotContains(t, logs.String(), "canary-effort-9c1d", "the value is not logged")
	assert.NotContains(t, logs.String(), "canary-prompt-5f3a")
}

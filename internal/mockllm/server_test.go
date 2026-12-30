package mockllm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestServer(t *testing.T) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{w: logs}, nil))
	ts := httptest.NewServer(New(logger).Handler())
	t.Cleanup(ts.Close)
	return ts, logs
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// reply is a fully read response; do closes the body so callers cannot leak it.
type reply struct {
	StatusCode int
	Header     http.Header
	body       string
}

// doErr is do without testify, so goroutines can call it and report with assert.
func doErr(ctx context.Context, method, url, body string, headers map[string]string) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	return reply{StatusCode: resp.StatusCode, Header: resp.Header, body: string(b)}, nil
}

func do(t *testing.T, method, url, body string, headers map[string]string) reply {
	t.Helper()
	r, err := doErr(t.Context(), method, url, body, headers)
	require.NoError(t, err)
	return r
}

func getStats(t *testing.T, base string) Stats {
	t.Helper()
	resp := do(t, http.MethodGet, base+"/stats", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var st Stats
	require.NoError(t, json.Unmarshal([]byte(resp.body), &st))
	return st
}

func chatBody(model string, extra string) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]%s}`, model, extra)
}

func TestChatNonStream(t *testing.T) {
	models := []string{"claude-opus-5-6", "claude-sonnet-5-5", "claude-haiku-5-5", "some-arbitrary-model"}
	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(model, `,"tools":[{"type":"function"}],"x":1`), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

			var got struct {
				ID      string `json:"id"`
				Object  string `json:"object"`
				Created int    `json:"created"`
				Model   string `json:"model"`
				Choices []struct {
					Message struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					} `json:"message"`
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
				Usage usage `json:"usage"`
			}
			require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
			assert.Equal(t, "chat.completion", got.Object)
			assert.NotEmpty(t, got.ID)
			assert.NotZero(t, got.Created)
			assert.Equal(t, model, got.Model)
			require.Len(t, got.Choices, 1)
			assert.Equal(t, "assistant", got.Choices[0].Message.Role)
			assert.Equal(t, "DRYDOCK-MOCK-OK model="+model, got.Choices[0].Message.Content)
			assert.True(t, strings.HasSuffix(got.Choices[0].Message.Content, "model="+model))
			assert.Equal(t, "stop", got.Choices[0].FinishReason)
			assert.NotZero(t, got.Usage.TotalTokens)

			st := getStats(t, ts.URL)
			assert.Equal(t, 1, st.ChatCompletions)
			assert.Equal(t, 1, st.Models[model])
			assert.Zero(t, st.Streamed)
		})
	}
}

// sseEvents returns the data payload of each SSE event in order.
func sseEvents(t *testing.T, body string) []string {
	t.Helper()
	var events []string
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		require.True(t, strings.HasPrefix(line, "data: "), "unexpected SSE line %q", line)
		events = append(events, strings.TrimPrefix(line, "data: "))
	}
	require.NoError(t, sc.Err())
	return events
}

func TestChatStream(t *testing.T) {
	tests := []struct {
		name         string
		extra        string
		includeUsage bool
	}{
		{"without stream_options", `,"stream":true`, false},
		{"include_usage false", `,"stream":true,"stream_options":{"include_usage":false}`, false},
		{"include_usage true", `,"stream":true,"stream_options":{"include_usage":true}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-haiku-5-5", tc.extra), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

			events := sseEvents(t, resp.body)
			wantCount := 4
			if tc.includeUsage {
				wantCount = 5
			}
			require.Len(t, events, wantCount)
			assert.Equal(t, "[DONE]", events[len(events)-1])

			type chunk struct {
				Object  string `json:"object"`
				Model   string `json:"model"`
				Choices []struct {
					Delta        map[string]any `json:"delta"`
					FinishReason *string        `json:"finish_reason"`
				} `json:"choices"`
				Usage *usage `json:"usage"`
			}
			chunks := make([]chunk, wantCount-1)
			for i := range chunks {
				require.NoError(t, json.Unmarshal([]byte(events[i]), &chunks[i]))
				assert.Equal(t, "chat.completion.chunk", chunks[i].Object)
				assert.Equal(t, "claude-haiku-5-5", chunks[i].Model)
			}
			require.Len(t, chunks[0].Choices, 1)
			assert.Equal(t, "assistant", chunks[0].Choices[0].Delta["role"])
			require.Len(t, chunks[1].Choices, 1)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-haiku-5-5", chunks[1].Choices[0].Delta["content"])
			require.Len(t, chunks[2].Choices, 1)
			assert.Empty(t, chunks[2].Choices[0].Delta)
			require.NotNil(t, chunks[2].Choices[0].FinishReason)
			assert.Equal(t, "stop", *chunks[2].Choices[0].FinishReason)
			for _, c := range chunks[:3] {
				assert.Nil(t, c.Usage)
			}
			if tc.includeUsage {
				assert.Empty(t, chunks[3].Choices)
				require.NotNil(t, chunks[3].Usage)
				assert.NotZero(t, chunks[3].Usage.TotalTokens)
			}

			st := getStats(t, ts.URL)
			assert.Equal(t, 1, st.Streamed)
			assert.Equal(t, 1, st.ChatCompletions)
		})
	}
}

func TestChatErrors(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		wantAllow  string
	}{
		{"unknown path", http.MethodGet, "/nope", "", http.StatusNotFound, ""},
		{"unknown path post", http.MethodPost, "/v1/other", "{}", http.StatusNotFound, ""},
		{"wrong method on chat", http.MethodGet, "/v1/chat/completions", "", http.StatusMethodNotAllowed, "POST"},
		{"wrong method on models", http.MethodPost, "/v1/models", "{}", http.StatusMethodNotAllowed, "GET"},
		{"wrong method on healthz", http.MethodDelete, "/healthz", "", http.StatusMethodNotAllowed, "GET"},
		{"wrong method on stats", http.MethodPut, "/stats", "{}", http.StatusMethodNotAllowed, "GET"},
		{"malformed json", http.MethodPost, "/v1/chat/completions", "{not json", http.StatusBadRequest, ""},
		{"empty body", http.MethodPost, "/v1/chat/completions", "", http.StatusBadRequest, ""},
		{"messages missing", http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, http.StatusBadRequest, ""},
		{"messages empty", http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":[]}`, http.StatusBadRequest, ""},
		{"messages wrong type", http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":"hi"}`, http.StatusBadRequest, ""},
		{"body too large", http.MethodPost, "/v1/chat/completions", chatBody("m", `,"pad":"`+strings.Repeat("a", maxBodyBytes)+`"`), http.StatusRequestEntityTooLarge, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, tc.method, ts.URL+tc.path, tc.body, nil)
			require.Equal(t, tc.wantStatus, resp.StatusCode)
			assert.Equal(t, tc.wantAllow, resp.Header.Get("Allow"))

			var env struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(resp.body), &env))
			assert.NotEmpty(t, env.Error.Message)
			assert.Equal(t, "invalid_request_error", env.Error.Type)

			assert.Zero(t, getStats(t, ts.URL).ChatCompletions, "rejected requests are not counted")
		})
	}
}

// TestChatRoutesShareTheReply holds the two chat routes to one reply: the same
// request gets the same bytes back from /v1/chat/completions and from the
// OpenRouter path.
func TestChatRoutesShareTheReply(t *testing.T) {
	tests := []struct {
		name  string
		extra string
	}{
		{"json", ``},
		{"sse", `,"stream":true`},
		{"sse with usage", `,"stream":true,"stream_options":{"include_usage":true}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			body := chatBody("claude-sonnet-5-5", tc.extra)
			chat := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, nil)
			viaOpenRouter := do(t, http.MethodPost, ts.URL+"/api/v1/chat/completions", body, map[string]string{"Authorization": "Bearer drydock-mock-only"})
			require.Equal(t, http.StatusOK, chat.StatusCode)
			assert.Equal(t, chat.StatusCode, viaOpenRouter.StatusCode)
			assert.Equal(t, chat.Header.Get("Content-Type"), viaOpenRouter.Header.Get("Content-Type"))
			assert.Equal(t, chat.body, viaOpenRouter.body)
		})
	}
}

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestChatBodyCannotBeRead(t *testing.T) {
	s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", brokenBody{})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Zero(t, s.stats.snapshot().ChatCompletions)
}

func TestModelsAndHealth(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := do(t, http.MethodGet, ts.URL+"/v1/models", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &list))
	assert.Equal(t, "list", list.Object)
	require.Len(t, list.Data, 1)
	assert.Equal(t, "mock", list.Data[0].ID)

	resp = do(t, http.MethodGet, ts.URL+"/healthz", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "ok", resp.body)
}

func TestStatsViaHeader(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		wantVia int
	}{
		{"no header", nil, 0},
		{"correct header", map[string]string{"X-Drydock-Via": "agentgateway"}, 1},
		{"wrong value", map[string]string{"X-Drydock-Via": "something-else"}, 0},
		{"empty value", map[string]string{"X-Drydock-Via": ""}, 0},
		{"different case value", map[string]string{"X-Drydock-Via": "AgentGateway"}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			st := getStats(t, ts.URL)
			assert.Equal(t, 1, st.ChatCompletions)
			assert.Equal(t, tc.wantVia, st.ViaGateway)
		})
	}

	t.Run("mixed traffic", func(t *testing.T) {
		ts, _ := newTestServer(t)
		via := map[string]string{"X-Drydock-Via": "agentgateway"}
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), via)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", `,"stream":true`), via)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-haiku-5-5", ""), nil)
		st := getStats(t, ts.URL)
		assert.Equal(t, Stats{
			ChatCompletions: 3,
			ViaGateway:      2,
			Streamed:        1,
			Models:          map[string]int{"claude-opus-5-6": 2, "claude-haiku-5-5": 1},
			APIKeyHeaders:   map[string]APIKeyCounts{},
		}, st)
	})
}

func TestStatsModelCap(t *testing.T) {
	longName := strings.Repeat("x", maxModelNameLen+1)
	exactName := strings.Repeat("y", maxModelNameLen)

	t.Run("over-long name goes to other", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(longName, ""), nil)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(exactName, ""), nil)
		st := getStats(t, ts.URL)
		assert.Equal(t, 1, st.Models["other"])
		assert.Equal(t, 1, st.Models[exactName])
		assert.NotContains(t, st.Models, longName)
	})

	t.Run("empty model goes to other", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("", ""), nil)
		assert.Equal(t, 1, getStats(t, ts.URL).Models["other"])
	})

	t.Run("65th distinct name goes to other", func(t *testing.T) {
		ts, _ := newTestServer(t)
		for i := 0; i < maxTrackedModels; i++ {
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(fmt.Sprintf("m-%d", i), ""), nil)
			require.Equal(t, http.StatusOK, resp.StatusCode)
		}
		st := getStats(t, ts.URL)
		require.Len(t, st.Models, maxTrackedModels)
		assert.NotContains(t, st.Models, "other")

		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m-new", ""), nil)
		// A name already tracked keeps counting under its own key after the cap.
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m-0", ""), nil)

		st = getStats(t, ts.URL)
		assert.Len(t, st.Models, maxTrackedModels+1)
		assert.Equal(t, 1, st.Models["other"])
		assert.NotContains(t, st.Models, "m-new")
		assert.Equal(t, 2, st.Models["m-0"])
		assert.Equal(t, maxTrackedModels+2, st.ChatCompletions)
	})
}

func TestStatsConcurrent(t *testing.T) {
	ts, _ := newTestServer(t)
	const workers, perWorker = 8, 10
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				resp, err := doErr(t.Context(), http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), map[string]string{"X-Drydock-Via": "agentgateway"})
				if assert.NoError(t, err) {
					assert.Equal(t, http.StatusOK, resp.StatusCode)
				}
			}
		}()
	}
	wg.Wait()
	st := getStats(t, ts.URL)
	assert.Equal(t, workers*perWorker, st.ChatCompletions)
	assert.Equal(t, workers*perWorker, st.ViaGateway)
	assert.Equal(t, workers*perWorker, st.Models["claude-opus-5-6"])
}

func TestRequestLogging(t *testing.T) {
	ts, logs := newTestServer(t)
	const secret = "super-secret-prompt"
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, secret)
	do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, map[string]string{"X-Drydock-Via": "agentgateway"})
	do(t, http.MethodGet, ts.URL+"/missing", "", nil)

	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var e map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &e))
		entries = append(entries, e)
	}
	require.Len(t, entries, 2)
	assert.Equal(t, "logRequests", entries[0]["func"])
	assert.Equal(t, "POST", entries[0]["method"])
	assert.Equal(t, "/v1/chat/completions", entries[0]["path"])
	assert.EqualValues(t, 200, entries[0]["status"])
	assert.Equal(t, true, entries[0]["via_header"])
	assert.EqualValues(t, 404, entries[1]["status"])
	assert.Equal(t, false, entries[1]["via_header"])
	assert.NotContains(t, logs.String(), secret)
}

func TestWriteJSONMarshalFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, map[string]any{"bad": make(chan int)})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

// noFlushWriter hides the Flusher interface of the recorder.
type noFlushWriter struct{ http.ResponseWriter }

func TestStreamWithoutFlusher(t *testing.T) {
	s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody("m", `,"stream":true`)))
	rec := httptest.NewRecorder()
	s.handleChat(noFlushWriter{rec}, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "data: [DONE]")

	// The status recorder tolerates a writer that cannot flush.
	(&statusRecorder{ResponseWriter: noFlushWriter{rec}}).Flush()
}

func TestStatsAuthorization(t *testing.T) {
	t.Parallel()
	const marker = "Bearer drydock-mock-only"
	cases := []struct {
		name  string
		value string
		want  AuthorizationCounts
	}{
		{"the marker", marker, AuthorizationCounts{Marker: 1}},
		{"another key", "Bearer canary-key-7d2e", AuthorizationCounts{Other: 1}},
		{"the marker with no scheme", "drydock-mock-only", AuthorizationCounts{Other: 1}},
		{"the marker in another case", "bearer drydock-mock-only", AuthorizationCounts{Other: 1}},
		{"the marker and more", marker + " canary-key-7d2e", AuthorizationCounts{Other: 1}},
		{"an empty value", "", AuthorizationCounts{Other: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, logs := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("local-coder", ""),
				map[string]string{"Authorization": tc.value})
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.Equal(t, map[string]AuthorizationCounts{"local-coder": tc.want}, getStats(t, ts.URL).Authorization)

			raw := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
			for _, secret := range []string{"canary-key-7d2e", "drydock-mock-only"} {
				assert.NotContains(t, raw, secret, "no header value in the stats")
				assert.NotContains(t, logs.String(), secret, "no header value in the log")
			}
		})
	}

	t.Run("counts add up for each model, streamed too", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		send := func(model, extra, value string) {
			do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(model, extra), map[string]string{"Authorization": value})
		}
		send("a", "", marker)
		send("a", `,"stream":true`, marker)
		send("a", "", "Bearer x")
		send("b", "", marker)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("c", ""), nil)
		st := getStats(t, ts.URL)
		assert.Equal(t, map[string]AuthorizationCounts{"a": {Marker: 2, Other: 1}, "b": {Marker: 1}}, st.Authorization)
		assert.Equal(t, 1, st.Models["c"], "a request with no header is still a chat completion")
	})

	t.Run("two headers are not the marker", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(chatBody("m", "")))
		require.NoError(t, err)
		req.Header.Add("Authorization", marker)
		req.Header.Add("Authorization", marker)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, map[string]AuthorizationCounts{"m": {Other: 1}}, getStats(t, ts.URL).Authorization)
	})

	t.Run("absent without the header, on another route and for a refused body", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m", ""), nil)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", `{`, map[string]string{"Authorization": marker})
		do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, ""), orAuth())
		do(t, http.MethodGet, ts.URL+"/v1/models", "", map[string]string{"Authorization": marker})
		assert.NotContains(t, rawStats(t, ts.URL), "authorization")
	})

	t.Run("names are bounded as the models are", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		send := func(model, value string) {
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(model, ""), map[string]string{"Authorization": value})
			require.Equal(t, http.StatusOK, resp.StatusCode)
		}
		longName := strings.Repeat("x", maxModelNameLen+1)
		send(longName, marker)
		send("", "Bearer x")
		for i := range maxTrackedModels {
			send(fmt.Sprintf("m-%d", i), marker)
		}
		send("m-new", marker)
		send("m-0", "Bearer x")
		got := getStats(t, ts.URL).Authorization
		assert.Len(t, got, maxTrackedModels+1)
		assert.Equal(t, AuthorizationCounts{Marker: 2, Other: 1}, got[otherModelBucket])
		assert.Equal(t, AuthorizationCounts{Marker: 1, Other: 1}, got["m-0"])
		assert.NotContains(t, got, longName)
		assert.NotContains(t, got, "m-new")
	})
}

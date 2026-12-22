package mockllm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	orURL      = "/api/v1/chat/completions"
	orMarker   = "Bearer drydock-mock-only"
	orSlug     = "deepseek/deepseek-v4.1-flash"
	orProvider = `{"only":["deepinfra"],"allow_fallbacks":true,"data_collection":"deny","zdr":true}`
	// orProviderCanonical is orProvider as encoding/json re-marshals it.
	orProviderCanonical = `{"allow_fallbacks":true,"data_collection":"deny","only":["deepinfra"],"zdr":true}`
)

func orAuth() map[string]string { return map[string]string{"Authorization": orMarker} }

func orPost(t *testing.T, base, body string) reply {
	t.Helper()
	return do(t, http.MethodPost, base+orURL, body, orAuth())
}

func orStats(t *testing.T, base string) *OpenRouterStats {
	t.Helper()
	st := getStats(t, base).Openrouter
	require.NotNil(t, st, "no openrouter section in /stats")
	return st
}

func orLast(t *testing.T, base string) openRouterLast {
	t.Helper()
	st := orStats(t, base)
	require.NotNil(t, st.Last, "no accepted request recorded")
	return *st.Last
}

func rawStats(t *testing.T, base string) map[string]json.RawMessage {
	t.Helper()
	resp := do(t, http.MethodGet, base+"/stats", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(resp.body), &doc))
	return doc
}

func assertIdentity(t *testing.T, st *OpenRouterStats) {
	t.Helper()
	assert.Equal(t, st.Rejected+st.JSON+st.Streamed+st.Decisions, st.Arrivals, "arrivals == rejected + json + streamed + decisions")
}

func TestOpenRouterJSONReply(t *testing.T) {
	for _, model := range []string{orSlug, "z-ai/glm-5.3-flash", "some-arbitrary-model"} {
		t.Run(model, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, chatBody(model, `,"provider":`+orProvider+`,"max_tokens":16,"temperature":0.2`))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

			var got struct {
				ID      string `json:"id"`
				Object  string `json:"object"`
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
			assert.Equal(t, model, got.Model)
			require.Len(t, got.Choices, 1)
			assert.Equal(t, "assistant", got.Choices[0].Message.Role)
			assert.Equal(t, "DRYDOCK-MOCK-OK model="+model, got.Choices[0].Message.Content)
			assert.Equal(t, "stop", got.Choices[0].FinishReason)
			assert.NotZero(t, got.Usage.TotalTokens)

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Arrivals)
			assert.Equal(t, 1, st.JSON)
			assert.Zero(t, st.Streamed)
			assert.Zero(t, st.Rejected)
			assert.Equal(t, map[string]int{model: 1}, st.Models)
			assert.True(t, st.AuthMatched)
			assertIdentity(t, st)
		})
	}
}

func TestOpenRouterStreamReply(t *testing.T) {
	tests := []struct {
		name         string
		extra        string
		includeUsage bool
	}{
		{"without stream_options", `,"stream":true`, false},
		{"include_usage false", `,"stream":true,"stream_options":{"include_usage":false}`, false},
		{"include_usage true", `,"stream":true,"stream_options":{"include_usage":true}`, true},
		{"stream_options of the wrong type", `,"stream":true,"stream_options":"yes"`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, chatBody(orSlug, tc.extra))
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
					Delta map[string]any `json:"delta"`
				} `json:"choices"`
				Usage *usage `json:"usage"`
			}
			chunks := make([]chunk, wantCount-1)
			for i := range chunks {
				require.NoError(t, json.Unmarshal([]byte(events[i]), &chunks[i]))
				assert.Equal(t, "chat.completion.chunk", chunks[i].Object)
				assert.Equal(t, orSlug, chunks[i].Model)
			}
			require.Len(t, chunks[1].Choices, 1)
			assert.Equal(t, "DRYDOCK-MOCK-OK model="+orSlug, chunks[1].Choices[0].Delta["content"])
			if tc.includeUsage {
				assert.Empty(t, chunks[3].Choices)
				require.NotNil(t, chunks[3].Usage)
				assert.NotZero(t, chunks[3].Usage.TotalTokens)
			}

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Streamed)
			assert.Zero(t, st.JSON)
			assert.True(t, orLast(t, ts.URL).Streamed)
			assertIdentity(t, st)
		})
	}
}

func TestOpenRouterTools(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  bool
	}{
		{"one tool", `,"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]`, true},
		{"tools with tool_choice and parallel_tool_calls", `,"tools":[{"type":"function"}],"tool_choice":"auto","parallel_tool_calls":true`, true},
		{"empty tools", `,"tools":[]`, false},
		{"no tools", ``, false},
		{"null tools", `,"tools":null`, false},
		{"tools of the wrong type", `,"tools":"f"`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, chatBody(orSlug, tc.extra))
			require.Equal(t, http.StatusOK, resp.StatusCode, "no field is refused")
			assert.Equal(t, tc.want, orLast(t, ts.URL).Tools)
		})
	}
}

func TestOpenRouterAcceptsAnyOtherField(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"message content as parts", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"x"}}]}]}`},
		{"tool role and tool_calls", `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"1"}]},{"role":"tool","tool_call_id":"1","content":"ok"}]}`},
		{"token limits and sampling", `{"model":"m","messages":[{}],"max_tokens":999999,"max_completion_tokens":5,"temperature":9,"top_p":0.1,"n":3,"seed":7}`},
		{"response_format and unknown fields", `{"model":"m","messages":[{}],"response_format":{"type":"json_object"},"anything":{"at":["all"]}}`},
		{"stream of the wrong type", `{"model":"m","messages":[{}],"stream":"yes"}`},
		{"model of the wrong type", `{"model":5,"messages":[{}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, tc.body)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.JSON)
			assert.Zero(t, st.Rejected)
		})
	}
}

func TestOpenRouterForbiddenKeys(t *testing.T) {
	tests := []struct {
		name      string
		extra     string
		forbidden []string
		neutral   []string
	}{
		{"none", ``, nil, nil},
		{"models with a value", `,"models":["a/b","c/d"]`, []string{"models"}, nil},
		{"plugins with a value", `,"plugins":[{"id":"web"}]`, []string{"plugins"}, nil},
		{"preset with a value", `,"preset":"@preset/x"`, []string{"preset"}, nil},
		{"route with a value", `,"route":"fallback"`, []string{"route"}, nil},
		{"models null", `,"models":null`, nil, []string{"models"}},
		{"models empty array", `,"models":[]`, nil, []string{"models"}},
		{"plugins empty array", `,"plugins":[]`, nil, []string{"plugins"}},
		{"preset null", `,"preset":null`, nil, []string{"preset"}},
		{"preset empty array", `,"preset":[]`, nil, []string{"preset"}},
		{"route null", `,"route":null`, nil, []string{"route"}},
		{"route empty array", `,"route":[]`, nil, []string{"route"}},
		{"null with whitespace around it", `,"route" : null , "preset":	null`, nil, []string{"preset", "route"}},
		{"empty array with whitespace inside", `,"models": [ ] ,"plugins":[
]`, nil, []string{"models", "plugins"}},
		{"other empty and false values are still values", `,"route":"","preset":false,"models":{},"plugins":0`, []string{"models", "plugins", "preset", "route"}, nil},
		{"an array with an element is a value", `,"models":[null],"plugins":[[]],"route":[{}]`, []string{"models", "plugins", "route"}, nil},
		{"all four with values", `,"route":"x","preset":"x","plugins":["x"],"models":["x"]`, []string{"models", "plugins", "preset", "route"}, nil},
		{"the gateway's shape: three null and plugins empty", `,"route":null,"preset":null,"plugins":[],"models":null`, nil, []string{"models", "plugins", "preset", "route"}},
		{"mixed", `,"route":"fallback","models":null,"plugins":["x"],"preset":[]`, []string{"plugins", "route"}, []string{"models", "preset"}},
		{"another spelling is another key", `,"Models":["x"],"routes":"x","Plugins":null`, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, chatBody(orSlug, tc.extra))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			last := orLast(t, ts.URL)
			assert.Equal(t, orEmpty(tc.forbidden), last.Forbidden)
			assert.Equal(t, orEmpty(tc.neutral), last.ForbiddenNeutral)

			var section struct {
				Last map[string]json.RawMessage `json:"last"`
			}
			require.NoError(t, json.Unmarshal(rawStats(t, ts.URL)["openrouter"], &section))
			for _, key := range []string{"forbidden", "forbidden_neutral"} {
				assert.True(t, strings.HasPrefix(string(section.Last[key]), "["), "%s is an array, never null", key)
			}
		})
	}
}

// TestOpenRouterRefusesPluginsNull pins what the real API does: plugins as
// JSON null is a 400 with OpenRouter's own error body, counted like any other
// refusal of a body.
func TestOpenRouterRefusesPluginsNull(t *testing.T) {
	const wantBody = `{"error":{"message":"plugins: Invalid input: expected array, received null","code":400}}`
	tests := []struct {
		name  string
		extra string
	}{
		{"plugins null alone", `,"plugins":null`},
		{"plugins null with whitespace", `,"plugins" :	null `},
		{"the other three neutral as well", `,"models":null,"route":null,"preset":null,"plugins":null`},
		{"another key with a value", `,"route":"fallback","plugins":null`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, logs := newTestServer(t)
			resp := orPost(t, ts.URL, chatBody(orSlug, tc.extra))
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
			assert.JSONEq(t, wantBody, resp.body, "OpenRouter's body: message and code, no type")

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Arrivals)
			assert.Equal(t, 1, st.Rejected)
			assert.Zero(t, st.JSON+st.Streamed)
			assert.True(t, st.AuthMatched, "the marker was fine; the body was not")
			assert.Nil(t, st.Last, "a refused request is not recorded as the last one")
			assert.Empty(t, st.Models)
			assertIdentity(t, st)
			assert.Contains(t, logs.String(), `"func":"rejectOpenRouter"`)
		})
	}

	t.Run("a refusal does not disturb the last accepted request", func(t *testing.T) {
		ts, _ := newTestServer(t)
		require.Equal(t, http.StatusOK, orPost(t, ts.URL, chatBody(orSlug, `,"plugins":[]`)).StatusCode)
		require.Equal(t, http.StatusBadRequest, orPost(t, ts.URL, chatBody(orSlug, `,"plugins":null`)).StatusCode)

		st := orStats(t, ts.URL)
		assert.Equal(t, 2, st.Arrivals)
		assert.Equal(t, 1, st.Rejected)
		assert.Equal(t, 1, st.JSON)
		assert.Equal(t, []string{"plugins"}, st.Last.ForbiddenNeutral)
		assertIdentity(t, st)
	})

	t.Run("the check is on plugins only", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := orPost(t, ts.URL, chatBody(orSlug, `,"models":null,"route":null,"preset":null`))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []string{"models", "preset", "route"}, orLast(t, ts.URL).ForbiddenNeutral)
	})

	t.Run("authorization is checked first", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, `,"plugins":null`), nil)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.False(t, orStats(t, ts.URL).AuthMatched)
	})
}

// orEmpty turns nil into an empty slice: the stats always hold arrays.
func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func TestOpenRouterProvider(t *testing.T) {
	atLimit := `{"only":["` + strings.Repeat("a", maxProviderBytes-13) + `"]}`
	overLimit := `{"only":["` + strings.Repeat("a", maxProviderBytes-12) + `"]}`
	require.Len(t, atLimit, maxProviderBytes)
	require.Len(t, overLimit, maxProviderBytes+1)

	tests := []struct {
		name     string
		provider string // the raw JSON value; empty means the key is not sent
		want     string
	}{
		{"as the gateway sends it", orProvider, orProviderCanonical},
		{"keys in another order", `{"zdr":true,"data_collection":"deny","allow_fallbacks":true,"only":["deepinfra"]}`, orProviderCanonical},
		{"with whitespace", "{ \"only\" : [ \"deepinfra\" ],\n\"zdr\":true , \"data_collection\":\"deny\",\"allow_fallbacks\" :true }", orProviderCanonical},
		{"a hostile caller object", `{"only":["elsewhere"],"allow_fallbacks":false,"sort":"price"}`, `{"allow_fallbacks":false,"only":["elsewhere"],"sort":"price"}`},
		{"nested keys are sorted too", `{"b":{"y":1,"x":2},"a":[{"d":1,"c":2}]}`, `{"a":[{"c":2,"d":1}],"b":{"x":2,"y":1}}`},
		{"numbers stay as written", `{"n":1.0,"big":12345678901234567890}`, `{"big":12345678901234567890,"n":1.0}`},
		{"empty object", `{}`, `{}`},
		{"a string", `"deepinfra"`, `"deepinfra"`},
		{"an array", `["a","b"]`, `["a","b"]`},
		{"a number", `7`, `7`},
		{"a boolean", `false`, `false`},
		{"null is present", `null`, `null`},
		{"absent", ``, ``},
		{"exactly 4096 bytes", atLimit, atLimit},
		{"one byte over 4096", overLimit, providerOversize},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			extra := ""
			if tc.provider != "" {
				extra = `,"provider":` + tc.provider
			}
			resp := orPost(t, ts.URL, chatBody(orSlug, extra))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, tc.want, orLast(t, ts.URL).Provider)
		})
	}

	t.Run("an oversize provider is not kept", func(t *testing.T) {
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, `,"provider":`+overLimit))
		resp := do(t, http.MethodGet, ts.URL+"/stats", "", nil)
		assert.Less(t, len(resp.body), maxProviderBytes)
	})
}

func TestOpenRouterModel(t *testing.T) {
	long := strings.Repeat("m", maxModelNameLen+1)
	exact := strings.Repeat("m", maxModelNameLen)
	tests := []struct {
		name       string
		body       string
		wantModel  string
		wantModels map[string]int
		wantReply  string
	}{
		{"a slug", chatBody(orSlug, ""), orSlug, map[string]int{orSlug: 1}, orSlug},
		{"exactly 128 bytes", chatBody(exact, ""), exact, map[string]int{exact: 1}, exact},
		{"over 128 bytes", chatBody(long, ""), "", map[string]int{"other": 1}, long},
		{"empty", chatBody("", ""), "", map[string]int{"other": 1}, ""},
		{"absent", `{"messages":[{}]}`, "", map[string]int{"other": 1}, ""},
		{"not a string", `{"model":["x"],"messages":[{}]}`, "", map[string]int{"other": 1}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, tc.body)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Contains(t, resp.body, `"content":"DRYDOCK-MOCK-OK model=`+tc.wantReply+`"`)
			assert.Equal(t, tc.wantModel, orLast(t, ts.URL).Model)
			assert.Equal(t, tc.wantModels, orStats(t, ts.URL).Models)
		})
	}
}

func TestOpenRouterModelCap(t *testing.T) {
	ts, _ := newTestServer(t)
	for i := 0; i < maxTrackedModels; i++ {
		resp := orPost(t, ts.URL, chatBody(fmt.Sprintf("m-%d", i), ""))
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	st := orStats(t, ts.URL)
	require.Len(t, st.Models, maxTrackedModels)
	assert.NotContains(t, st.Models, "other")

	orPost(t, ts.URL, chatBody("m-new", ""))
	// A name already tracked keeps its own key after the cap.
	orPost(t, ts.URL, chatBody("m-0", ""))

	st = orStats(t, ts.URL)
	assert.Len(t, st.Models, maxTrackedModels+1)
	assert.Equal(t, 1, st.Models["other"])
	assert.NotContains(t, st.Models, "m-new")
	assert.Equal(t, 2, st.Models["m-0"])
	assert.Equal(t, maxTrackedModels+2, st.JSON)
	assertIdentity(t, st)
}

func TestOpenRouterAuthorization(t *testing.T) {
	tests := []struct {
		name   string
		header func(http.Header)
	}{
		{"missing", func(http.Header) {}},
		{"empty", func(h http.Header) { h.Set("Authorization", "") }},
		{"another key", func(h http.Header) { h.Set("Authorization", "Bearer something-else") }},
		{"the marker without a scheme", func(h http.Header) { h.Set("Authorization", "drydock-mock-only") }},
		{"lowercase scheme", func(h http.Header) { h.Set("Authorization", "bearer drydock-mock-only") }},
		{"another scheme", func(h http.Header) { h.Set("Authorization", "Basic drydock-mock-only") }},
		{"the marker with a suffix", func(h http.Header) { h.Set("Authorization", orMarker+"x") }},
		{"the marker in another header", func(h http.Header) { h.Set("X-Api-Key", orMarker) }},
		{"two header values", func(h http.Header) {
			h.Add("Authorization", orMarker)
			h.Add("Authorization", orMarker)
		}},
		{"the marker and another value", func(h http.Header) {
			h.Add("Authorization", orMarker)
			h.Add("Authorization", "Bearer other")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+orURL, strings.NewReader(chatBody(orSlug, "")))
			require.NoError(t, err)
			tc.header(req.Header)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Arrivals, "a refused request still arrived")
			assert.Equal(t, 1, st.Rejected)
			assert.Zero(t, st.JSON+st.Streamed)
			assert.False(t, st.AuthMatched)
			assert.Nil(t, st.Last)
			assert.Empty(t, st.Models)
			assertIdentity(t, st)
		})
	}

	t.Run("authorization is checked before the body", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+orURL, "{not json", nil)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("auth_matched follows the latest arrival", func(t *testing.T) {
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, ""))
		assert.True(t, orStats(t, ts.URL).AuthMatched)

		do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, ""), map[string]string{"Authorization": "Bearer nope"})
		st := orStats(t, ts.URL)
		assert.False(t, st.AuthMatched)
		assert.NotNil(t, st.Last, "a refusal leaves the last accepted request in place")

		orPost(t, ts.URL, chatBody(orSlug, ""))
		assert.True(t, orStats(t, ts.URL).AuthMatched)
	})
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestOpenRouterBodyErrors(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"not JSON", "{not json", http.StatusBadRequest},
		{"empty body", "", http.StatusBadRequest},
		{"a JSON array", `[{"messages":[{}]}]`, http.StatusBadRequest},
		{"a JSON string", `"hi"`, http.StatusBadRequest},
		{"JSON null", `null`, http.StatusBadRequest},
		{"messages missing", `{"model":"m"}`, http.StatusBadRequest},
		{"messages empty", `{"model":"m","messages":[]}`, http.StatusBadRequest},
		{"messages null", `{"model":"m","messages":null}`, http.StatusBadRequest},
		{"messages a string", `{"model":"m","messages":"hi"}`, http.StatusBadRequest},
		{"messages an object", `{"model":"m","messages":{"role":"user"}}`, http.StatusBadRequest},
		{"body over 1 MiB", chatBody("m", `,"pad":"`+strings.Repeat("a", maxBodyBytes)+`"`), http.StatusRequestEntityTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := orPost(t, ts.URL, tc.body)
			require.Equal(t, tc.wantStatus, resp.StatusCode)

			var env struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(resp.body), &env))
			assert.NotEmpty(t, env.Error.Message)
			assert.Equal(t, "invalid_request_error", env.Error.Type)

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Arrivals)
			assert.Equal(t, 1, st.Rejected)
			assert.Zero(t, st.JSON+st.Streamed)
			assert.True(t, st.AuthMatched, "the marker was fine; the body was not")
			assert.Nil(t, st.Last)
			assertIdentity(t, st)
		})
	}

	t.Run("a body that cannot be read", func(t *testing.T) {
		s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, orURL, failingBody{})
		req.Header.Set("Authorization", orMarker)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, 1, s.stats.snapshot().Openrouter.Rejected)
	})
}

func TestOpenRouterRouting(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		t.Run(method+" on the chat path counts nothing", func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, method, ts.URL+orURL, "", orAuth())
			require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
			assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
			assert.Nil(t, getStats(t, ts.URL).Openrouter)
		})
	}

	otherPaths := []struct {
		name string
		path string
		want bool // counted as other_paths
	}{
		{"models list", "/api/v1/models", true},
		{"responses", "/api/v1/responses", true},
		{"messages", "/api/v1/messages", true},
		{"chat path with a trailing slash", orURL + "/", true},
		{"the prefix itself", "/api/v1/", true},
		{"a deeper path", "/api/v1/chat/completions/extra/path", true},
		{"the prefix without its slash", "/api/v1", false},
		{"another version", "/api/v2/chat/completions", false},
		{"the ordinary prefix", "/v1/other", false},
		{"unrelated", "/nope", false},
	}
	for _, tc := range otherPaths {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+" "+tc.name, func(t *testing.T) {
				ts, _ := newTestServer(t)
				resp := do(t, method, ts.URL+tc.path, chatBody(orSlug, ""), orAuth())
				require.Equal(t, http.StatusNotFound, resp.StatusCode)
				assert.Contains(t, resp.body, "unknown path "+tc.path)

				st := getStats(t, ts.URL).Openrouter
				if !tc.want {
					assert.Nil(t, st)
					return
				}
				require.NotNil(t, st)
				assert.Equal(t, 1, st.OtherPaths)
				assert.Zero(t, st.Arrivals, "another path is not an arrival")
				assert.Zero(t, st.Rejected)
				assert.Nil(t, st.Last)
				assertIdentity(t, st)
			})
		}
	}
}

func TestOpenRouterStatsAbsentUntilFirstHit(t *testing.T) {
	ts, _ := newTestServer(t)
	assert.NotContains(t, rawStats(t, ts.URL), "openrouter", "before any request")

	do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), nil)
	do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
	do(t, http.MethodGet, ts.URL+orURL, "", nil)
	do(t, http.MethodGet, ts.URL+"/nope", "", nil)
	assert.NotContains(t, rawStats(t, ts.URL), "openrouter", "after traffic that is not this route's")

	do(t, http.MethodGet, ts.URL+"/api/v1/models", "", nil)
	doc := rawStats(t, ts.URL)
	require.Contains(t, doc, "openrouter", "another path under the prefix creates it")
	assert.NotContains(t, string(doc["openrouter"]), `"last"`, "no last before an accepted request")
}

func TestOpenRouterCounterIdentity(t *testing.T) {
	ts, _ := newTestServer(t)
	orPost(t, ts.URL, chatBody(orSlug, ""))
	orPost(t, ts.URL, chatBody(orSlug, `,"stream":true`))
	orPost(t, ts.URL, chatBody(orSlug, `,"stream":true,"stream_options":{"include_usage":true}`))
	orPost(t, ts.URL, "{not json")
	do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, ""), nil)
	do(t, http.MethodGet, ts.URL+"/api/v1/models", "", nil)

	st := orStats(t, ts.URL)
	assert.Equal(t, 5, st.Arrivals)
	assert.Equal(t, 2, st.Rejected)
	assert.Equal(t, 1, st.JSON)
	assert.Equal(t, 2, st.Streamed)
	assert.Equal(t, 1, st.OtherPaths)
	assert.Equal(t, map[string]int{orSlug: 3}, st.Models)
	assertIdentity(t, st)
}

func TestOpenRouterIsolation(t *testing.T) {
	t.Run("this route leaves the other counters alone", func(t *testing.T) {
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, `,"stream":true`))
		orPost(t, ts.URL, chatBody(orSlug, ""))
		orPost(t, ts.URL, "{not json")
		do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, ""), map[string]string{"X-Drydock-Via": "agentgateway"})

		st := getStats(t, ts.URL)
		assert.Zero(t, st.ChatCompletions)
		assert.Zero(t, st.ViaGateway)
		assert.Zero(t, st.Streamed)
		assert.Empty(t, st.Models)
		assert.Nil(t, st.Bedrock)
	})

	t.Run("the other routes leave this one alone", func(t *testing.T) {
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, ""))
		before := orStats(t, ts.URL)

		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", `,"stream":true`), map[string]string{"X-Drydock-Via": "agentgateway"})
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody(orSlug, ""), nil)
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), nil)

		st := getStats(t, ts.URL)
		assert.Equal(t, *before, *st.Openrouter)
		assert.Equal(t, 2, st.ChatCompletions)
		require.NotNil(t, st.Bedrock)
		assert.Equal(t, 1, st.Bedrock.Messages)
	})
}

func TestOpenRouterHasNoFaultInjection(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"DRYDOCK-MOCK-FAULT status=500 until=3"}]}`

	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, nil)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, "the ordinary route still injects it")

	resp = orPost(t, ts.URL, body)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestOpenRouterConcurrent(t *testing.T) {
	ts, _ := newTestServer(t)
	const workers, perWorker = 8, 10
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				body, want := chatBody(orSlug, ""), http.StatusOK
				switch i % 3 {
				case 1:
					body = chatBody(orSlug, `,"stream":true`)
				case 2:
					body, want = "{not json", http.StatusBadRequest
				}
				resp, err := doErr(t.Context(), http.MethodPost, ts.URL+orURL, body, orAuth())
				if assert.NoError(t, err) {
					assert.Equal(t, want, resp.StatusCode)
				}
				_, _ = doErr(t.Context(), http.MethodGet, ts.URL+"/stats", "", nil)
			}
		}()
	}
	wg.Wait()

	st := orStats(t, ts.URL)
	// i in 0..9: 4 plain (0,3,6,9), 3 streamed (1,4,7), 3 bad (2,5,8).
	assert.Equal(t, workers*perWorker, st.Arrivals)
	assert.Equal(t, workers*4, st.JSON)
	assert.Equal(t, workers*3, st.Streamed)
	assert.Equal(t, workers*3, st.Rejected)
	assert.Equal(t, workers*7, st.Models[orSlug])
	assertIdentity(t, st)
}

func TestOpenRouterWithoutFlusher(t *testing.T) {
	s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, orURL, strings.NewReader(chatBody(orSlug, `,"stream":true`)))
	req.Header.Set("Authorization", orMarker)
	rec := httptest.NewRecorder()
	s.handleOpenRouter(noFlushWriter{rec}, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "data: [DONE]")
	assert.Equal(t, 1, s.stats.snapshot().Openrouter.Streamed)
}

// TestOpenRouterKeepsNoSecrets sends a canary where a credential goes and
// another where a prompt goes. Neither may reach /stats, the logs, or a reply.
func TestOpenRouterKeepsNoSecrets(t *testing.T) {
	const (
		canaryAuth   = "Bearer canary-authorization-7c1e"
		canaryPrompt = "canary-prompt-text-3b9f"
	)
	ts, logs := newTestServer(t)
	prompt := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"provider":%s,"tools":[{"type":"function"}],"models":null}`,
		orSlug, canaryPrompt, orProvider)
	streamed := strings.Replace(prompt, `"models":null`, `"stream":true,"route":"x"`, 1)

	replies := []reply{
		do(t, http.MethodPost, ts.URL+orURL, prompt, map[string]string{"Authorization": canaryAuth}),
		do(t, http.MethodPost, ts.URL+orURL, prompt, map[string]string{"Authorization": canaryAuth, "X-Drydock-Via": canaryAuth}),
		orPost(t, ts.URL, prompt),
		orPost(t, ts.URL, streamed),
		orPost(t, ts.URL, `{"messages":[],"note":"`+canaryPrompt+`"}`),
		orPost(t, ts.URL, `{not json `+canaryPrompt),
	}
	require.Equal(t, http.StatusUnauthorized, replies[0].StatusCode)
	require.Equal(t, http.StatusOK, replies[3].StatusCode)

	stats := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
	for _, canary := range []string{canaryAuth, "canary-authorization", canaryPrompt, "canary-prompt"} {
		assert.NotContains(t, stats, canary, "/stats")
		for i, r := range replies {
			assert.NotContains(t, r.body, canary, "reply %d", i)
		}
	}

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.NotEmpty(t, lines)
	for _, line := range lines {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		assert.NotEmpty(t, entry["func"], "every log line carries func: %s", line)
		for _, canary := range []string{canaryAuth, "canary-authorization", canaryPrompt, "canary-prompt"} {
			assert.NotContains(t, line, canary)
		}
	}
	assert.Contains(t, logs.String(), `"func":"rejectOpenRouter"`)
}

// TestOpenRouterStatsWireShape pins the JSON the e2e test reads: field names,
// types, order and the always-present arrays.
func TestOpenRouterStatsWireShape(t *testing.T) {
	ts, _ := newTestServer(t)
	orPost(t, ts.URL, chatBody(orSlug, `,"provider":`+orProvider))

	got := string(rawStats(t, ts.URL)["openrouter"])
	want := `{"arrivals":1,"rejected":0,"json":1,"streamed":0,"other_paths":0,` +
		`"models":{"deepseek/deepseek-v4.1-flash":1},"auth_matched":true,` +
		`"last":{"model":"deepseek/deepseek-v4.1-flash",` +
		`"provider":"{\"allow_fallbacks\":true,\"data_collection\":\"deny\",\"only\":[\"deepinfra\"],\"zdr\":true}",` +
		`"forbidden":[],"forbidden_neutral":[],"tools":false,"streamed":false}}`
	assert.Equal(t, want, got)
}

func TestParseOpenRouterRejects(t *testing.T) {
	for _, body := range []string{``, `null`, `1`, `[]`, `{}`, `{"messages":[]}`, `{"canary-key-1a2b":`} {
		t.Run(fmt.Sprintf("%q", body), func(t *testing.T) {
			_, _, err := parseOpenRouter([]byte(body))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "canary-key-1a2b", "the message is a fixed sentence")
		})
	}
}

func TestParseOpenRouterPluginsNull(t *testing.T) {
	tests := []struct {
		name    string
		extra   string
		wantErr bool
	}{
		{"plugins null", `,"plugins":null`, true},
		{"plugins an empty array", `,"plugins":[]`, false},
		{"plugins with a value", `,"plugins":[{"id":"web"}]`, false},
		{"plugins absent", ``, false},
		{"another key null", `,"models":null,"route":null,"preset":null`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseOpenRouter([]byte(chatBody(orSlug, tc.extra)))
			if tc.wantErr {
				require.ErrorIs(t, err, errPluginsNull)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestOpenRouterReasoningEffort pins openrouter.last.reasoning_effort: the
// string the gateway left in place, last on the wire, clamped, and never set by
// a decisions request. A value of another type counts as absent.
func TestOpenRouterReasoningEffort(t *testing.T) {
	t.Parallel()
	// 3-byte runes, so a cut at 128 bytes falls inside a rune.
	long := strings.Repeat("é€", 200)
	tests := []struct {
		name   string
		effort string // JSON value; "" omits the key
		want   string
	}{
		{"high", `"high"`, "high"},
		{"none", `"none"`, "none"},
		{"a word outside the enum", `"turbo"`, "turbo"},
		{"oversize is clamped", fmt.Sprintf("%q", long), clampLabel(long)},
		{"absent", ``, ""},
		{"empty string", `""`, ""},
		{"null", `null`, ""},
		{"number", `5`, ""},
		{"boolean", `true`, ""},
		{"object", `{"level":"high"}`, ""},
		{"list", `["high"]`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			extra := ""
			if tc.effort != "" {
				extra = `,"reasoning_effort":` + tc.effort
			}
			resp := orPost(t, ts.URL, chatBody(orSlug, extra))
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

			assert.Equal(t, tc.want, orLast(t, ts.URL).ReasoningEffort)
			assert.LessOrEqual(t, len(orLast(t, ts.URL).ReasoningEffort), maxModelNameLen)
			assert.True(t, utf8.ValidString(orLast(t, ts.URL).ReasoningEffort))
			assert.Contains(t, orStats(t, ts.URL).Models, orSlug)
			assert.NotContains(t, rawStats(t, ts.URL), "reasoning_effort", "the top-level section does not move")
			assert.Zero(t, getStats(t, ts.URL).ChatCompletions)
		})
	}
}

// TestOpenRouterReasoningObject pins openrouter.last.reasoning: the string
// effort of the body's reasoning object, clamped, absent when the object or a
// string effort is not there, and apart from reasoning_effort.
func TestOpenRouterReasoningObject(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é€", 200)
	tests := []struct {
		name      string
		reasoning string // JSON value of "reasoning"; "" omits the key
		want      string
	}{
		{"max", `{"effort":"max"}`, "max"},
		{"beside another key", `{"max_tokens":100,"effort":"high"}`, "high"},
		{"oversize is clamped", fmt.Sprintf(`{"effort":%q}`, long), clampLabel(long)},
		{"absent", ``, ""},
		{"null", `null`, ""},
		{"an empty object", `{}`, ""},
		{"an empty effort", `{"effort":""}`, ""},
		{"a string instead of an object", `"max"`, ""},
		{"a list instead of an object", `[{"effort":"max"}]`, ""},
		{"a number as the effort", `{"effort":5}`, ""},
		{"an object as the effort", `{"effort":{"level":"max"}}`, ""},
		{"a null effort", `{"effort":null}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			extra := ""
			if tc.reasoning != "" {
				extra = `,"reasoning":` + tc.reasoning
			}
			resp := orPost(t, ts.URL, chatBody(orSlug, extra))
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

			last := orLast(t, ts.URL)
			assert.Equal(t, tc.want, last.Reasoning)
			assert.Empty(t, last.ReasoningEffort, "the object is not reasoning_effort")
			assert.LessOrEqual(t, len(last.Reasoning), maxModelNameLen)
			assert.True(t, utf8.ValidString(last.Reasoning))
			assert.Equal(t, tc.want != "", strings.Contains(string(rawStats(t, ts.URL)["openrouter"]), `"reasoning":`), "omitted when empty")
		})
	}
	t.Run("a later request without it, and a decisions request, clear it", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, `,"reasoning":{"effort":"max"}`))
		require.Equal(t, "max", orLast(t, ts.URL).Reasoning)
		orPost(t, ts.URL, chatBody(orSlug, ""))
		assert.Empty(t, orLast(t, ts.URL).Reasoning)

		orPost(t, ts.URL, chatBody(orSlug, `,"reasoning":{"effort":"max"}`))
		resp := do(t, http.MethodPost, ts.URL+dORL,
			`{"model":"`+dSlug+`","state":"s","questions":{"q":{"type":"noul","instructions":"i"}},"reasoning":{"effort":"max"}}`, orAuth())
		require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
		assert.Empty(t, orLast(t, ts.URL).Reasoning)
	})
}

func TestOpenRouterReasoningEffortWireShape(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	orPost(t, ts.URL, chatBody(orSlug, `,"reasoning_effort":"high"`))

	got := string(rawStats(t, ts.URL)["openrouter"])
	want := `{"arrivals":1,"rejected":0,"json":1,"streamed":0,"other_paths":0,` +
		`"models":{"deepseek/deepseek-v4.1-flash":1},"auth_matched":true,` +
		`"last":{"model":"deepseek/deepseek-v4.1-flash","provider":"",` +
		`"forbidden":[],"forbidden_neutral":[],"tools":false,"streamed":false,"reasoning_effort":"high"}}`
	assert.JSONEq(t, want, got)
	assert.True(t, strings.HasSuffix(got, `"streamed":false,"reasoning_effort":"high"}}`), "reasoning_effort is the last field: %s", got)
}

func TestOpenRouterReasoningEffortIsCleared(t *testing.T) {
	t.Parallel()
	const q = `{"q":{"type":"noul","instructions":"i"}}`
	tests := []struct {
		name string
		next func(t *testing.T, base string)
	}{
		{"a later chat request without it", func(t *testing.T, base string) {
			t.Helper()
			orPost(t, base, chatBody(orSlug, ""))
		}},
		{"a decisions request, even one that carries it", func(t *testing.T, base string) {
			t.Helper()
			resp := do(t, http.MethodPost, base+dORL,
				`{"model":"`+dSlug+`","state":"s","questions":`+q+`,"reasoning_effort":"high"}`, orAuth())
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			orPost(t, ts.URL, chatBody(orSlug, `,"reasoning_effort":"high"`))
			require.Equal(t, "high", orLast(t, ts.URL).ReasoningEffort)

			tc.next(t, ts.URL)
			assert.Empty(t, orLast(t, ts.URL).ReasoningEffort)
			assert.NotContains(t, string(rawStats(t, ts.URL)["openrouter"]), "reasoning_effort")
		})
	}
}

func TestParseOpenRouterReasoningEffort(t *testing.T) {
	t.Parallel()
	_, last, err := parseOpenRouter([]byte(`{"model":"m","messages":[{}],"reasoning_effort":"low"}`))
	require.NoError(t, err)
	assert.Equal(t, "low", last.ReasoningEffort)

	_, last, err = parseOpenRouter([]byte(`{"model":"m","messages":[{}]}`))
	require.NoError(t, err)
	assert.Empty(t, last.ReasoningEffort)
}

package mockllm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// faultBody is a chat request whose last message holds content (raw JSON for
// the content field), after an earlier user message with earlier.
func faultBody(earlier, content, extra string) string {
	return fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q},{"role":"user","content":%s}]%s}`,
		earlier, content, extra)
}

func textContent(s string) string { return fmt.Sprintf("%q", s) }

func attemptHeaders(v string) map[string]string {
	if v == "" {
		return nil
	}
	return map[string]string{"x-retry-attempt": v}
}

func TestFaultStatus(t *testing.T) {
	parts := func(marker string) string {
		return fmt.Sprintf(`[{"type":"text","text":"hello"},{"type":"text","text":%q}]`, marker)
	}
	tests := []struct {
		name    string
		content string
		attempt string
		want    int
	}{
		{"503 until 1, no header", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), "", 503},
		{"503 until 1, attempt 1", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), "1", 200},
		{"until 3, attempt 0", textContent("DRYDOCK-MOCK-FAULT status=503 until=3"), "0", 503},
		{"until 3, attempt 1", textContent("DRYDOCK-MOCK-FAULT status=503 until=3"), "1", 503},
		{"until 3, attempt 2", textContent("DRYDOCK-MOCK-FAULT status=503 until=3"), "2", 503},
		{"until 3, attempt 3", textContent("DRYDOCK-MOCK-FAULT status=503 until=3"), "3", 200},
		{"until 3, attempt past", textContent("DRYDOCK-MOCK-FAULT status=503 until=3"), "99", 200},
		{"429", textContent("DRYDOCK-MOCK-FAULT status=429 until=1"), "", 429},
		{"500", textContent("DRYDOCK-MOCK-FAULT status=500 until=1"), "", 500},
		{"529", textContent("DRYDOCK-MOCK-FAULT status=529 until=1"), "", 529},
		{"marker among other text", textContent("please DRYDOCK-MOCK-FAULT status=500 until=2 thanks"), "1", 500},
		{"parts list content", parts("DRYDOCK-MOCK-FAULT status=503 until=1"), "", 503},
		{"parts list content, attempt 1", parts("DRYDOCK-MOCK-FAULT status=503 until=1"), "1", 200},
		{"header abc is 0", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), "abc", 503},
		{"header -1 is 0", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), "-1", 503},
		{"header overflow is 0", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), "99999999999999999999", 503},
		{"no marker", textContent("plain"), "", 200},
		{"no marker with header", textContent("plain"), "0", 200},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ts, _ := newTestServer(t)
				extra := ""
				if stream {
					extra = `,"stream":true`
				}
				resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
					faultBody("earlier", tc.content, extra), attemptHeaders(tc.attempt))
				require.Equal(t, tc.want, resp.StatusCode)

				if tc.want == http.StatusOK {
					if stream {
						assert.Contains(t, resp.body, "data: [DONE]")
					} else {
						assert.Contains(t, resp.body, "DRYDOCK-MOCK-OK")
					}
				} else {
					// Faults come before any SSE byte, so the body is the error JSON.
					assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
					assert.NotContains(t, resp.body, "data:")
					var got struct {
						Error struct {
							Message string `json:"message"`
							Type    string `json:"type"`
						} `json:"error"`
					}
					require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
					assert.NotEmpty(t, got.Error.Message)
					assert.NotEmpty(t, got.Error.Type)
				}

				st := getStats(t, ts.URL)
				assert.Equal(t, 1, st.ChatCompletions)
				if stream {
					assert.Equal(t, 1, st.Streamed)
				}
			})
		}
	}
}

func TestFaultMarkerIgnoredOutsideLastMessage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ts, _ := newTestServer(t)
			extra := ""
			if stream {
				extra = `,"stream":true`
			}
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				faultBody("DRYDOCK-MOCK-FAULT status=503 until=3", textContent("plain"), extra), nil)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
		})
	}
}

func TestFaultMalformed(t *testing.T) {
	tests := []struct {
		name   string
		marker string
	}{
		{"status 200", "DRYDOCK-MOCK-FAULT status=200 until=1"},
		{"status 404", "DRYDOCK-MOCK-FAULT status=404 until=1"},
		{"status longer", "DRYDOCK-MOCK-FAULT status=5030 until=1"},
		{"until 0", "DRYDOCK-MOCK-FAULT status=503 until=0"},
		{"until 4", "DRYDOCK-MOCK-FAULT status=503 until=4"},
		{"until 10", "DRYDOCK-MOCK-FAULT status=503 until=10"},
		{"until missing", "DRYDOCK-MOCK-FAULT status=503"},
		{"delay 0s", "DRYDOCK-MOCK-FAULT delay=0s"},
		{"delay 10s", "DRYDOCK-MOCK-FAULT delay=10s"},
		{"delay 1m", "DRYDOCK-MOCK-FAULT delay=1m"},
		{"delay without unit", "DRYDOCK-MOCK-FAULT delay=1"},
		{"bare marker", "DRYDOCK-MOCK-FAULT"},
		{"unknown key", "DRYDOCK-MOCK-FAULT mode=503"},
		{"bad marker first", "DRYDOCK-MOCK-FAULT x DRYDOCK-MOCK-FAULT status=503 until=1"},
		{"retry-after on 500", "DRYDOCK-MOCK-FAULT status=500 until=1 retry-after=5"},
		{"retry-after on 529", "DRYDOCK-MOCK-FAULT status=529 until=1 retry-after=5"},
		{"retry-after 0", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=0"},
		{"retry-after 10", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=10"},
		{"retry-after with a unit", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=5s"},
		{"retry-after negative", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=-1"},
		{"retry-after empty", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after="},
		{"retry-after bare", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after"},
		{"retry-after with until 4", "DRYDOCK-MOCK-FAULT status=429 until=4 retry-after=5"},
		{"midstream longer", "DRYDOCK-MOCK-FAULT midstreams"},
		{"midstream with a value", "DRYDOCK-MOCK-FAULT midstream1"},
		{"midstream with a suffix", "DRYDOCK-MOCK-FAULT midstream-x"},
		{"two spaces before retry-after", "DRYDOCK-MOCK-FAULT status=429 until=1  retry-after=5"},
		{"tab before retry-after", "DRYDOCK-MOCK-FAULT status=429 until=1\tretry-after=5"},
		{"space and tab before retry-after", "DRYDOCK-MOCK-FAULT status=429 until=1 \tretry-after=5"},
		{"comma before retry-after", "DRYDOCK-MOCK-FAULT status=429 until=1,retry-after=5"},
		{"comma and space before retry-after", "DRYDOCK-MOCK-FAULT status=429 until=1, retry-after=5"},
		{"retry-after on the next line", "DRYDOCK-MOCK-FAULT status=429 until=1\nretry-after=7"},
		{"retry_after", "DRYDOCK-MOCK-FAULT status=429 until=1 retry_after=5"},
		{"Retry-After", "DRYDOCK-MOCK-FAULT status=429 until=1 Retry-After=5"},
		{"retry-after misspelt", "DRYDOCK-MOCK-FAULT status=429 until=1 rety-after=5"},
		{"retry-after with a space for =", "DRYDOCK-MOCK-FAULT status=429 until=1 retry after 5"},
		{"retry-after twice", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=5 retry-after=6"},
		{"retry-after after a delay", "DRYDOCK-MOCK-FAULT delay=1s retry-after=5"},
		{"retry-after after midstream", "DRYDOCK-MOCK-FAULT midstream retry-after=5"},
		{"retry-after with a fraction", "DRYDOCK-MOCK-FAULT status=429 until=1 retry-after=5.5"},
		{"until with a suffix", "DRYDOCK-MOCK-FAULT status=503 until=1-x"},
		{"delay with a fraction", "DRYDOCK-MOCK-FAULT delay=1s.5"},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ts, _ := newTestServer(t)
				extra := ""
				if stream {
					extra = `,"stream":true`
				}
				resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
					faultBody("earlier", textContent(tc.marker), extra), nil)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				assert.NotContains(t, resp.body, "data:")
				var got struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
				assert.Contains(t, got.Error.Message, "status=<429|500|503|529> until=<1|2|3>")
				assert.Contains(t, got.Error.Message, "status=<429|503> until=<1|2|3> retry-after=<1-9>")
				assert.Contains(t, got.Error.Message, "delay=<1-9>s")
				assert.Contains(t, got.Error.Message, "midstream")

				assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
			})
		}
	}
}

func TestFaultRetryAfter(t *testing.T) {
	tests := []struct {
		name    string
		marker  string
		attempt string
		status  int
		header  string
	}{
		{"429 carries it", "status=429 until=1 retry-after=7", "", 429, "7"},
		{"503 carries it", "status=503 until=2 retry-after=9", "1", 503, "9"},
		{"the served attempt has none", "status=429 until=1 retry-after=7", "1", 200, ""},
		{"a refusal without the word has none", "status=429 until=1", "", 429, ""},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ts, _ := newTestServer(t)
				extra := ""
				if stream {
					extra = `,"stream":true`
				}
				resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
					faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT "+tc.marker), extra), attemptHeaders(tc.attempt))
				require.Equal(t, tc.status, resp.StatusCode)
				assert.Equal(t, tc.header, resp.Header.Get("Retry-After"))
				assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
			})
		}
	}
}

func TestFaultMidstream(t *testing.T) {
	const marker = "DRYDOCK-MOCK-FAULT midstream"

	t.Run("a streamed answer breaks off after its first chunk", func(t *testing.T) {
		ts, logs := newTestServer(t)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(faultBody("earlier", textContent(marker), `,"stream":true`)))
		require.NoError(t, err)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

		body, err := io.ReadAll(resp.Body)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the body must not end cleanly")
		assert.Equal(t, 1, strings.Count(string(body), "data: "), "one chunk: %s", body)
		assert.Contains(t, string(body), `"role":"assistant"`)
		assert.NotContains(t, string(body), "[DONE]")

		st := getStats(t, ts.URL)
		assert.Equal(t, 1, st.ChatCompletions)
		assert.Equal(t, 1, st.Streamed)
		ts.Close() // waits for the handlers, so the log is complete
		assert.Contains(t, logs.String(), `"status":200`, "a broken-off answer is logged")
	})

	t.Run("a request that does not stream is refused", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", faultBody("earlier", textContent(marker), ""), nil)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Contains(t, resp.body, "streamed request only")
		assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
	})

	t.Run("an earlier message's marker is ignored", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
			faultBody(marker, textContent("plain"), `,"stream":true`), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, resp.body, "data: [DONE]")
	})
}

func TestFaultDelay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ts, _ := newTestServer(t)
			extra := ""
			if stream {
				extra = `,"stream":true`
			}
			start := time.Now()
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
				faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT delay=1s"), extra), nil)
			elapsed := time.Since(start)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.GreaterOrEqual(t, elapsed, time.Second)
			assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
		})
	}
}

func TestFaultDelayCancelled(t *testing.T) {
	tests := []struct {
		name    string
		content string
		handled bool
	}{
		{"delay stops when the client goes away", textContent("DRYDOCK-MOCK-FAULT delay=9s"), true},
		{"no marker is never held", textContent("plain"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(""))
			rec := httptest.NewRecorder()

			start := time.Now()
			handled := applyFault(rec, req, json.RawMessage(fmt.Sprintf(`{"role":"user","content":%s}`, tc.content)), faultRoute{})

			assert.Equal(t, tc.handled, handled)
			assert.Less(t, time.Since(start), time.Second)
			assert.Empty(t, rec.Body.String(), "nothing is written for a client that left")
		})
	}
}

func TestFaultDelayCancelledOverHTTP(t *testing.T) {
	ts, _ := newTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	start := time.Now()
	failed := make(chan error, 1)
	go func() {
		_, err := doErr(ctx, http.MethodPost, ts.URL+"/v1/chat/completions",
			faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT delay=9s"), ""), nil)
		failed <- err
	}()
	// Leave only once the server has counted the request, so a slow machine cannot end it earlier.
	require.Eventually(t, func() bool {
		resp, err := doErr(t.Context(), http.MethodGet, ts.URL+"/stats", "", nil)
		var st Stats
		return err == nil && json.Unmarshal([]byte(resp.body), &st) == nil && st.ChatCompletions == 1
	}, 5*time.Second, 5*time.Millisecond)
	cancel()
	require.Error(t, <-failed)
	assert.Less(t, time.Since(start), 5*time.Second)

	// The request was counted before the delay began.
	assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
}

func TestFaultStatsShape(t *testing.T) {
	ts, _ := newTestServer(t)
	do(t, http.MethodPost, ts.URL+"/v1/chat/completions",
		faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT status=503 until=1"), ""), nil)
	resp := do(t, http.MethodGet, ts.URL+"/stats", "", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(resp.body), &keys))
	got := make([]string, 0, len(keys))
	for k := range keys {
		got = append(got, k)
	}
	assert.ElementsMatch(t, []string{"chat_completions", "via_gateway", "streamed", "models", "api_key_headers"}, got)
}

func TestParseFault(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantFound bool
		wantErr   bool
		want      fault
	}{
		{"status", `{"content":"DRYDOCK-MOCK-FAULT status=529 until=2"}`, true, false, fault{status: 529, until: 2}},
		{"delay", `{"content":"DRYDOCK-MOCK-FAULT delay=9s"}`, true, false, fault{delay: 9 * time.Second}},
		{"retry-after on 429", `{"content":"DRYDOCK-MOCK-FAULT status=429 until=2 retry-after=7"}`, true, false, fault{status: 429, until: 2, retryAfter: 7}},
		{"retry-after on 503", `{"content":"DRYDOCK-MOCK-FAULT status=503 until=1 retry-after=1 please"}`, true, false, fault{status: 503, until: 1, retryAfter: 1}},
		{"midstream", `{"content":"DRYDOCK-MOCK-FAULT midstream"}`, true, false, fault{midstream: true}},
		// The shapes of the text that the other suites put after a form.
		{"a dash and words follow", `{"content":"DRYDOCK-MOCK-FAULT delay=9s - the Agent is deleted while this runs"}`, true, false, fault{delay: 9 * time.Second}},
		{"a long dash and words follow", `{"content":"DRYDOCK-MOCK-FAULT delay=9s — dropped ack recovery"}`, true, false, fault{delay: 9 * time.Second}},
		{"a full stop and words follow", `{"content":"{\"criteria\":\"DRYDOCK-MOCK-FAULT delay=9s. Synthetic input.\"}"}`, true, false, fault{delay: 9 * time.Second}},
		{"a line break and words follow", `{"content":"DRYDOCK-MOCK-FAULT status=429 until=1\n\nthen say=hello"}`, true, false, fault{status: 429, until: 1}},
		{"a quoted word follows", `{"content":"DRYDOCK-MOCK-FAULT midstream \"now\""}`, true, false, fault{midstream: true}},
		{"a full stop ends it", `{"content":"DRYDOCK-MOCK-FAULT status=503 until=1 retry-after=5."}`, true, false, fault{status: 503, until: 1, retryAfter: 5}},
		{"a trailing space ends it", `{"content":"DRYDOCK-MOCK-FAULT status=503 until=1 "}`, true, false, fault{status: 503, until: 1}},
		{"absent", `{"content":"hello"}`, false, false, fault{}},
		{"malformed", `{"content":"DRYDOCK-MOCK-FAULT"}`, true, true, fault{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := parseFault([]byte(tc.raw))
			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.want, got)
		})
	}
}

// The markers act from a user message only. A tool message holds what the agent's tools read, a repository's
// files included, and no other role, named or not, may act either.
func TestMarkersActFromAUserMessageOnly(t *testing.T) {
	const schema = `,"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	tests := []struct {
		name   string
		marker string
		extra  string
		user   string // what the reply holds when the same text comes from a user
		status int    // and its status
	}{
		{"fault status", "DRYDOCK-MOCK-FAULT status=500 until=3", "", "injected fault", 500},
		{"fault typo", "DRYDOCK-MOCK-FAULT nonsense", "", "must be one of", 400},
		{"fault midstream without a stream", "DRYDOCK-MOCK-FAULT midstream", "", "streamed request only", 400},
		{"structured invalid", "DRYDOCK-MOCK-STRUCTURED-INVALID", schema, "drydock_mock_invalid", 200},
		// Only a decisions question reads this one, so a chat message never does.
		{"refuse", "DRYDOCK-MOCK-REFUSE", "", "DRYDOCK-MOCK-OK", 200},
	}
	// Each is the last message's role member.
	roles := []string{
		`"role":"user",`, `"role":"tool",`, `"role":"system",`, `"role":"developer",`, `"role":"assistant",`,
		`"role":"function",`, `"role":"User",`, `"role":"",`, `"role":7,`, "",
	}
	for _, tc := range tests {
		for i, role := range roles {
			t.Run(tc.name+"/"+role, func(t *testing.T) {
				ts, _ := newTestServer(t)
				body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"read it"},{%s"content":%q}]%s}`,
					role, "1|"+tc.marker, tc.extra)
				resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, nil)
				if i == 0 {
					require.Equal(t, tc.status, resp.StatusCode, resp.body)
					assert.Contains(t, resp.body, tc.user)
					return
				}
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
				assert.Contains(t, resp.body, "DRYDOCK-MOCK-OK model=m")
				assert.NotContains(t, resp.body, "drydock_mock_invalid")
			})
		}
	}

	for _, marker := range []string{"DRYDOCK-MOCK-FAULT midstream", "DRYDOCK-MOCK-FAULT status=503 until=3"} {
		t.Run("a streamed tool turn is answered whole: "+marker, func(t *testing.T) {
			ts, _ := newTestServer(t)
			body := fmt.Sprintf(`{"model":"m","stream":true,"messages":[{"role":"tool","content":%q}]}`, marker)
			resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.Contains(t, resp.body, "data: [DONE]")
		})
	}
}

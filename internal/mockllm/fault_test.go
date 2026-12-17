package mockllm

import (
	"context"
	"encoding/json"
	"fmt"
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
				// The decoded message shows both accepted forms.
				var got struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
				assert.Contains(t, got.Error.Message, "status=<429|500|503|529> until=<1|2|3>")
				assert.Contains(t, got.Error.Message, "delay=<1-9>s")

				assert.Equal(t, 1, getStats(t, ts.URL).ChatCompletions)
			})
		}
	}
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
			handled := applyFault(rec, req, json.RawMessage(fmt.Sprintf(`{"role":"user","content":%s}`, tc.content)))

			assert.Equal(t, tc.handled, handled)
			assert.Less(t, time.Since(start), time.Second)
			assert.Empty(t, rec.Body.String(), "nothing is written for a client that left")
		})
	}
}

func TestFaultDelayCancelledOverHTTP(t *testing.T) {
	ts, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := doErr(ctx, http.MethodPost, ts.URL+"/v1/chat/completions",
		faultBody("earlier", textContent("DRYDOCK-MOCK-FAULT delay=9s"), ""), nil)
	require.Error(t, err)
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
	assert.ElementsMatch(t, []string{"chat_completions", "via_gateway", "streamed", "models"}, got)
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

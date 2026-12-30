package mockllm

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	canaryPlain = "drydock-canary-not-a-token"
	sandboxKey  = "kagent-credential-injected"
)

// canaryToken has the shape of a signed token, with parts that occur nowhere else, so any trace of it shows. It is
// built here so that the source holds no literal of that shape.
var canaryToken = base64.RawURLEncoding.EncodeToString([]byte(`{"canary":"header"}`)) + "." +
	base64.RawURLEncoding.EncodeToString([]byte("canary-claims")) + "." +
	base64.RawURLEncoding.EncodeToString([]byte("canary-signature"))

func apiKey(value string) map[string]string { return map[string]string{"X-Api-Key": value} }

// keyRoute is one route that takes a model call, with a way to send it extra headers.
type keyRoute struct {
	name, model string
	send        func(t *testing.T, base string, extra map[string]string) reply
}

func keyRoutes() []keyRoute {
	chat := func(extra string) func(*testing.T, string, map[string]string) reply {
		return func(t *testing.T, base string, headers map[string]string) reply {
			t.Helper()
			return do(t, http.MethodPost, base+chatURL, chatBody("claude-sonnet-5-5", extra), headers)
		}
	}
	openRouter := func(extra string) func(*testing.T, string, map[string]string) reply {
		return func(t *testing.T, base string, headers map[string]string) reply {
			t.Helper()
			all := orAuth()
			maps.Copy(all, headers)
			return do(t, http.MethodPost, base+orURL, chatBody(orSlug, extra), all)
		}
	}
	signed := func(path, body string) func(*testing.T, string, map[string]string) reply {
		return func(t *testing.T, base string, headers map[string]string) reply {
			t.Helper()
			creds := issue(t, BedrockSession{Expires: time.Now().Add(time.Hour)})
			all := signedFor(t, base+path, body, creds, signing{})
			maps.Copy(all, headers)
			return do(t, http.MethodPost, base+path, body, all)
		}
	}
	keyed := func(body string) func(*testing.T, string, map[string]string) reply {
		return func(t *testing.T, base string, headers map[string]string) reply {
			t.Helper()
			return do(t, http.MethodPost, base+messagesURL, body, headers)
		}
	}
	converse := converseURL("", testConverseID, "converse")
	return []keyRoute{
		{"chat completions", "claude-sonnet-5-5", chat("")},
		{"chat completions, streamed", "claude-sonnet-5-5", chat(`,"stream":true`)},
		{"OpenRouter", orSlug, openRouter("")},
		{"OpenRouter, streamed", orSlug, openRouter(`,"stream":true`)},
		{"Anthropic Messages", testModelID, keyed(messagesBody(testModelID, ""))},
		{"Anthropic Messages, streamed", testModelID, keyed(messagesBody(testModelID, `,"stream":true`))},
		{"Messages", testModelID, signed(bedrockURL, messagesBody(testModelID, ""))},
		{"Messages, streamed", testModelID, signed(bedrockURL, messagesBody(testModelID, `,"stream":true`))},
		{"Converse", testConverseID, signed(converse, converseBody(""))},
		{"ConverseStream", testConverseID, signed(converse+"-stream", converseBody(""))},
	}
}

func TestStatsAPIKeyHeaderClasses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		value string
		want  APIKeyCounts
	}{
		{"a signed token", canaryToken, APIKeyCounts{Token: 1}},
		{"a short signed token", "eyJ0.e30.c2ln", APIKeyCounts{Token: 1}},
		{"the sandbox's placeholder", sandboxKey, APIKeyCounts{Placeholder: 1}},
		{"a provider key", canaryPlain, APIKeyCounts{Other: 1}},
		{"a token behind a scheme", "Bearer " + canaryToken, APIKeyCounts{Other: 1}},
		{"two parts", "eyJhbGci.eyJzdWIi", APIKeyCounts{Other: 1}},
		{"four parts", canaryToken + ".extra", APIKeyCounts{Other: 1}},
		{"three parts, the first not eyJ", "abc.def.ghi", APIKeyCounts{Other: 1}},
		{"an empty part", "eyJhbGci..c2ln", APIKeyCounts{Other: 1}},
		{"a part that is not base64url", "eyJhbGci.a+b/c=.c2ln", APIKeyCounts{Other: 1}},
		{"the placeholder in another case", "Kagent-Credential-Injected", APIKeyCounts{Other: 1}},
		{"the placeholder and more", sandboxKey + "x", APIKeyCounts{Other: 1}},
		{"an empty value", "", APIKeyCounts{Other: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+chatURL, chatBody("m", ""), apiKey(tc.value))
			require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			assert.Equal(t, map[string]APIKeyCounts{"m": tc.want}, getStats(t, ts.URL).APIKeyHeaders)
		})
	}
}

func TestStatsAPIKeyHeaders(t *testing.T) {
	t.Parallel()

	t.Run("the section is there and empty with no header", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		assert.JSONEq(t, `{}`, string(rawStats(t, ts.URL)["api_key_headers"]), "before any request")
		for _, route := range keyRoutes() {
			resp := route.send(t, ts.URL, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", route.name, resp.body)
		}
		assert.JSONEq(t, `{}`, string(rawStats(t, ts.URL)["api_key_headers"]))
	})

	t.Run("wire shape", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("m", ""), apiKey(canaryToken))
		assert.Equal(t, `{"chat_completions":1,"via_gateway":0,"streamed":0,"models":{"m":1},`+
			`"api_key_headers":{"m":{"token":1,"placeholder":0,"other":0}}}`,
			do(t, http.MethodGet, ts.URL+"/stats", "", nil).body)
	})

	for _, route := range keyRoutes() {
		t.Run("counted on "+route.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			for _, value := range []string{canaryToken, sandboxKey, canaryPlain, canaryToken} {
				resp := route.send(t, ts.URL, apiKey(value))
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
			}
			assert.Equal(t, map[string]APIKeyCounts{route.model: {Token: 2, Placeholder: 1, Other: 1}},
				getStats(t, ts.URL).APIKeyHeaders)
		})
	}

	t.Run("each model has its own counts", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("a", ""), apiKey(canaryToken))
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("b", ""), apiKey(sandboxKey))
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("c", ""), nil)
		st := getStats(t, ts.URL)
		assert.Equal(t, map[string]APIKeyCounts{"a": {Token: 1}, "b": {Placeholder: 1}}, st.APIKeyHeaders)
		assert.Equal(t, 1, st.Models["c"], "a request with no header is still a chat completion")
	})

	t.Run("each of several values is counted", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+chatURL, strings.NewReader(chatBody("m", "")))
		require.NoError(t, err)
		for _, value := range []string{sandboxKey, canaryToken, canaryToken, canaryPlain} {
			req.Header.Add("X-Api-Key", value)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, map[string]APIKeyCounts{"m": {Token: 2, Placeholder: 1, Other: 1}}, getStats(t, ts.URL).APIKeyHeaders)
	})

	t.Run("not counted for a refused request or on another route", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		header := apiKey(canaryToken)
		for _, body := range []string{
			`{`,
			`{"model":"m","messages":[{"role":"user","content":"DRYDOCK-MOCK-SCRIPT {"}]}`,
			`{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_schema"}}`,
		} {
			resp := do(t, http.MethodPost, ts.URL+chatURL, body, header)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		}
		do(t, http.MethodPost, ts.URL+orURL, chatBody(orSlug, ""), header)
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), header)
		do(t, http.MethodPost, converseURL(ts.URL, testConverseID, "converse"), converseBody(""), header)
		do(t, http.MethodGet, ts.URL+"/v1/models", "", header)
		do(t, http.MethodGet, ts.URL+"/stats", "", header)
		do(t, http.MethodPost, ts.URL+"/nope", chatBody("m", ""), header)
		assert.Empty(t, getStats(t, ts.URL).APIKeyHeaders)
	})

	t.Run("counted for a request that the mock accepts and then fails on purpose", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		body := `{"model":"m","messages":[{"role":"user","content":"DRYDOCK-MOCK-FAULT status=500 until=1"}]}`
		resp := do(t, http.MethodPost, ts.URL+chatURL, body, apiKey(canaryToken))
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Equal(t, map[string]APIKeyCounts{"m": {Token: 1}}, getStats(t, ts.URL).APIKeyHeaders)
	})

	t.Run("names are bounded as the models are", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		send := func(model, value string) {
			resp := do(t, http.MethodPost, ts.URL+chatURL, chatBody(model, ""), apiKey(value))
			require.Equal(t, http.StatusOK, resp.StatusCode)
		}
		longName := strings.Repeat("x", maxModelNameLen+1)
		send(longName, canaryToken)
		send("", sandboxKey)
		for i := range maxTrackedModels {
			send(fmt.Sprintf("m-%d", i), sandboxKey)
		}
		send("m-new", canaryPlain)
		send("m-0", canaryToken)
		got := getStats(t, ts.URL).APIKeyHeaders
		assert.Len(t, got, maxTrackedModels+1)
		assert.Equal(t, APIKeyCounts{Token: 1, Placeholder: 1, Other: 1}, got[otherModelBucket])
		assert.Equal(t, APIKeyCounts{Token: 1, Placeholder: 1}, got["m-0"])
		assert.NotContains(t, got, longName)
		assert.NotContains(t, got, "m-new")
	})

	t.Run("a model named other shares the overflow's entry", func(t *testing.T) {
		t.Parallel()
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+chatURL, chatBody(otherModelBucket, ""), apiKey(canaryToken))
		do(t, http.MethodPost, ts.URL+chatURL, chatBody("", ""), apiKey(sandboxKey))
		assert.Equal(t, map[string]APIKeyCounts{otherModelBucket: {Token: 1, Placeholder: 1}}, getStats(t, ts.URL).APIKeyHeaders)
	})
}

// TestStatsAPIKeyHeaderValuesStayUnseen plants values on every kind of request, accepted and refused, and looks
// for any part of them in the stats, in the log and in the answers.
func TestStatsAPIKeyHeaderValuesStayUnseen(t *testing.T) {
	t.Parallel()
	ts, logs := newTestServer(t)
	var seen strings.Builder
	for _, value := range []string{canaryToken, canaryPlain, "Bearer " + canaryToken} {
		header := apiKey(value)
		for _, route := range keyRoutes() {
			seen.WriteString(route.send(t, ts.URL, header).body)
		}
		for _, target := range []string{chatURL, orURL, bedrockURL, "/nope", "/api/v1/nope"} {
			seen.WriteString(do(t, http.MethodPost, ts.URL+target, `{`, header).body)
		}
	}
	stats := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
	require.Contains(t, stats, `"api_key_headers":{"`, "the values were counted")

	parts := append(strings.Split(canaryToken, "."), "eyJ", "canary", "not-a-token")
	for _, part := range parts {
		assert.NotContains(t, stats, part, "no header value in the stats")
		assert.NotContains(t, logs.String(), part, "no header value in the log")
		assert.NotContains(t, seen.String(), part, "no header value in an answer")
	}
}

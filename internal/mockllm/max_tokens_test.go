package mockllm

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limitRoute is one kind of route that records a request's output limit. send posts an accepted request for model
// whose limit member holds value, or no such member when value is "".
type limitRoute struct {
	name  string
	model string
	send  func(t *testing.T, base, model, value string) reply
}

func limitMember(name, value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf(`,%q:%s`, name, value)
}

func limitRoutes() []limitRoute {
	return []limitRoute{
		{"chat completions", "claude-opus-5-6", func(t *testing.T, base, model, value string) reply {
			t.Helper()
			return do(t, http.MethodPost, base+chatURL, chatBody(model, limitMember("max_tokens", value)), nil)
		}},
		{"openrouter", orSlug, func(t *testing.T, base, model, value string) reply {
			t.Helper()
			return orPost(t, base, chatBody(model, limitMember("max_tokens", value)))
		}},
		{"messages", testModelID, func(t *testing.T, base, model, value string) reply {
			t.Helper()
			return postBedrock(t, base, fmt.Sprintf(`{"model":%q%s,"messages":[{"role":"user","content":"hi"}]}`,
				model, limitMember("max_tokens", value)))
		}},
		{"converse", testModelID, func(t *testing.T, base, model, value string) reply {
			t.Helper()
			config := strings.TrimPrefix(limitMember("maxTokens", value), ",")
			return postConverse(t, base, model, "converse", converseBody(`,"inferenceConfig":{`+config+`}`))
		}},
	}
}

func TestMaxTokensRecorded(t *testing.T) {
	t.Parallel()
	for _, route := range limitRoutes() {
		t.Run(route.name, func(t *testing.T) {
			t.Parallel()
			ts, _ := newTestServer(t)
			for _, value := range []string{"32000", "1"} {
				resp := route.send(t, ts.URL, route.model, value)
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
				assert.JSONEq(t, fmt.Sprintf(`{%q:%s}`, route.model, value), string(rawStats(t, ts.URL)["max_tokens"]),
					"the model's last limit")
			}
		})
	}
}

// A value that is no integer above 0 is not recorded and drops the entry of an earlier request. The chat
// completions and OpenRouter routes accept such a request as before; the Bedrock routes refuse it as before, and
// a refused request changes nothing.
func TestMaxTokensNotRecorded(t *testing.T) {
	t.Parallel()
	accepted := map[string]int{"chat completions": http.StatusOK, "openrouter": http.StatusOK}
	cases := []struct{ name, value string }{
		{"none sent", ""},
		{"null", "null"},
		{"a string", `"31337"`},
		{"zero", "0"},
		{"negative", "-31337"},
		{"a decimal", "31337.5"},
		{"a whole decimal", "31337.0"},
		{"an exponent", "3e4"},
		{"past int64", "31337000000000000000000"},
		{"an object", `{"max":31337}`},
	}
	for _, route := range limitRoutes() {
		t.Run(route.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ts, _ := newTestServer(t)
					// Converse takes null and an absent member alike; Messages requires the member.
					want := accepted[route.name]
					if want == 0 {
						want = http.StatusBadRequest
						if route.name == "converse" && (tc.value == "" || tc.value == "null") {
							want = http.StatusOK
						}
					}

					first := route.send(t, ts.URL, route.model, tc.value)
					require.Equal(t, want, first.StatusCode, first.body)
					assert.NotContains(t, rawStats(t, ts.URL), "max_tokens", "the section stays absent")

					seed := route.send(t, ts.URL, route.model, "32000")
					require.Equal(t, http.StatusOK, seed.StatusCode, seed.body)
					again := route.send(t, ts.URL, route.model, tc.value)
					require.Equal(t, want, again.StatusCode, again.body)
					assert.NotContains(t, again.body, "31337", "a value is never echoed")
					st := getStats(t, ts.URL)
					if want == http.StatusOK {
						assert.Empty(t, st.MaxTokens, "the last accepted request carried no limit")
						return
					}
					assert.Equal(t, map[string]int{route.model: 32000}, st.MaxTokens, "a refused request changes nothing")
				})
			}
		})
	}
}

func TestMaxTokensPerModel(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	send := func(model, extra string) {
		resp := do(t, http.MethodPost, ts.URL+chatURL, chatBody(model, extra), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
	}
	send("claude-opus-5-6", `,"max_tokens":32000`)
	send("claude-sonnet-5-5", `,"max_tokens":8000`)
	send("claude-haiku-5-5", "")
	assert.Equal(t, map[string]int{"claude-opus-5-6": 32000, "claude-sonnet-5-5": 8000}, getStats(t, ts.URL).MaxTokens)
	send("claude-sonnet-5-5", "")
	assert.Equal(t, map[string]int{"claude-opus-5-6": 32000}, getStats(t, ts.URL).MaxTokens,
		"only the model of the request without a limit drops out")
}

// max_completion_tokens is not max_tokens: kagent sends the latter, and the mock records only it.
func TestMaxTokensIgnoresMaxCompletionTokens(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+chatURL, chatBody("claude-opus-5-6", `,"max_completion_tokens":32000`), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
	assert.NotContains(t, rawStats(t, ts.URL), "max_tokens")
}

func TestMaxTokensBounds(t *testing.T) {
	t.Parallel()
	c := newCounters()
	c.recordMaxTokens("", 1)
	c.recordMaxTokens(strings.Repeat("m", maxModelNameLen+1), 1)
	assert.Empty(t, c.snapshot().MaxTokens, "no name, or one too long to be a label")
	for i := range maxTrackedModels {
		c.recordMaxTokens(fmt.Sprintf("model-%d", i), 1)
	}
	c.recordMaxTokens("one-too-many", 1)
	c.recordMaxTokens("model-0", 2)
	got := c.snapshot().MaxTokens
	assert.Len(t, got, maxTrackedModels)
	assert.NotContains(t, got, "one-too-many")
	assert.Equal(t, 2, got["model-0"], "a tracked model is still updated")
}

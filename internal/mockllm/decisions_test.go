package mockllm

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	dURL  = "/v1/decisions"
	dORL  = "/api/v1/decisions"
	dSlug = "typesafe/jev-1.14"
)

type decisionReply struct {
	ID       string                    `json:"id"`
	Model    string                    `json:"model"`
	Provider string                    `json:"provider"`
	Answers  map[string]map[string]any `json:"answers"`
	Usage    map[string]int            `json:"usage"`
}

func dBody(model, state, questions string) string {
	return fmt.Sprintf(`{"model":%q,"state":%s,"questions":%s}`, model, state, questions)
}

func dPost(t *testing.T, base, path, body string, headers map[string]string) (reply, decisionReply) {
	t.Helper()
	resp := do(t, http.MethodPost, base+path, body, headers)
	var got decisionReply
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
	}
	return resp, got
}

func dStats(t *testing.T, base string) *DecisionStats {
	t.Helper()
	st := getStats(t, base).Decisions
	require.NotNil(t, st, "no decisions section in /stats")
	return st
}

func assertErrorBody(t *testing.T, resp reply, status int) {
	t.Helper()
	var env struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.body), &env))
	assert.Equal(t, status, env.Error.Code)
	assert.NotEmpty(t, env.Error.Message)
}

// both routes serve the same answers; the second takes the OpenRouter marker.
var dRoutes = []struct {
	name    string
	path    string
	headers map[string]string
}{
	{"v1", dURL, nil},
	{"openrouter", dORL, map[string]string{"Authorization": orMarker}},
}

func TestDecisionsAnswers(t *testing.T) {
	choice := `{"type":"choice","instructions":"pick","criteria":{"triage":"a","review":"b","e2e":"c"}}`
	tests := []struct {
		name      string
		state     string
		questions string
		check     func(t *testing.T, got decisionReply)
	}{
		{
			name:      "noul",
			state:     `"anything"`,
			questions: `{"q":{"type":"noul","instructions":"x"}}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, map[string]any{"type": "noul", "noul": 0.64, "confidence": 0.64}, got.Answers["q"])
			},
		},
		{
			name:      "choice state mentions an option",
			state:     `"please run a review of this"`,
			questions: `{"q":` + choice + `}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				a := got.Answers["q"]
				assert.Equal(t, "review", a["choice"])
				assert.InDelta(t, 0.8, a["confidence"], 1e-9)
				assert.Equal(t, map[string]any{"review": 0.8, "e2e": 0.1, "triage": 0.1}, a["probabilities"])
			},
		},
		{
			name:      "choice state mentions several, first sorted wins",
			state:     `"triage then review then e2e"`,
			questions: `{"q":` + choice + `}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, "e2e", got.Answers["q"]["choice"])
			},
		},
		{
			name:      "choice state mentions none, first sorted wins",
			state:     `"nothing relevant"`,
			questions: `{"q":` + choice + `}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				a := got.Answers["q"]
				assert.Equal(t, "e2e", a["choice"])
				assert.InDelta(t, 0.8, a["probabilities"].(map[string]any)["e2e"], 1e-9)
			},
		},
		{
			name:      "choice JSON state is searched by its encoding",
			state:     `{"task":{"kind":"triage"},"n":1}`,
			questions: `{"q":` + choice + `}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, "triage", got.Answers["q"]["choice"])
			},
		},
		{
			name:      "choice option matched case sensitively",
			state:     `"REVIEW"`,
			questions: `{"q":` + choice + `}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, "e2e", got.Answers["q"]["choice"])
			},
		},
		{
			name:      "score",
			state:     `"x"`,
			questions: `{"q":{"type":"score","criteria":["bad","ok","good"]}}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				a := got.Answers["q"]
				assert.Equal(t, "score", a["type"])
				assert.InDelta(t, 0.9, a["confidence"], 1e-9)
				assert.InDelta(t, 1.85, a["score"], 1e-9)
				assert.Equal(t, map[string]any{"0": 0.05, "1": 0.05, "2": 0.9}, a["probabilities"])
			},
		},
		{
			name:      "refusal marker",
			state:     `"x"`,
			questions: `{"q":{"type":"noul","instructions":"DRYDOCK-MOCK-REFUSE please"},"r":{"type":"choice","instructions":"ok","criteria":{"a":"","b":""}}}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, map[string]any{"type": "refusal"}, got.Answers["q"])
				assert.Equal(t, "a", got.Answers["r"]["choice"], "other questions are answered")
			},
		},
		{
			name:      "refusal marker on choice and score",
			state:     `"x"`,
			questions: `{"c":{"type":"choice","instructions":"DRYDOCK-MOCK-REFUSE","criteria":{"a":"","b":""}},"s":{"type":"score","instructions":"DRYDOCK-MOCK-REFUSE","criteria":["l","h"]}}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Equal(t, map[string]any{"type": "refusal"}, got.Answers["c"])
				assert.Equal(t, map[string]any{"type": "refusal"}, got.Answers["s"])
			},
		},
		{
			name:      "many questions",
			state:     `"x"`,
			questions: `{"a":{"type":"noul"},"b":{"type":"score","criteria":["l","h"]},"c":{"type":"choice","criteria":{"x":"","y":""}}}`,
			check: func(t *testing.T, got decisionReply) {
				t.Helper()
				assert.Len(t, got.Answers, 3)
			},
		},
	}
	for _, route := range dRoutes {
		for _, tc := range tests {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				ts, _ := newTestServer(t)
				resp, got := dPost(t, ts.URL, route.path, dBody(dSlug, tc.state, tc.questions), route.headers)
				require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
				assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
				assert.Equal(t, dSlug, got.Model)
				assert.Equal(t, "drydock-mock", got.Provider)
				assert.Equal(t, "mock-decision-1", got.ID)
				tc.check(t, got)
			})
		}
	}
}

func TestDecisionsUsageAndID(t *testing.T) {
	ts, _ := newTestServer(t)
	q := `{"q":{"type":"noul"}}`
	_, short := dPost(t, ts.URL, dURL, dBody("m", `"abc"`, q), nil)
	assert.Equal(t, map[string]int{"input_tokens": 1, "output_tokens": 0, "total_tokens": 1}, short.Usage)
	assert.Equal(t, "mock-decision-1", short.ID)

	_, long := dPost(t, ts.URL, dORL, dBody("m", `"`+strings.Repeat("a", 40)+`"`, q), orAuth())
	assert.Equal(t, map[string]int{"input_tokens": 10, "output_tokens": 0, "total_tokens": 10}, long.Usage)
	assert.Equal(t, "mock-decision-2", long.ID, "the sequence spans both routes")

	_, structured := dPost(t, ts.URL, dURL, dBody("m", `{ "k" : "abcdefghijkl" }`, q), nil)
	assert.Equal(t, 5, structured.Usage["input_tokens"], "usage counts the 20-byte compact encoding, not the 24 bytes sent")
}

func TestDecisionsDeterministic(t *testing.T) {
	ts, _ := newTestServer(t)
	body := dBody("m", `"hello"`, `{"q":{"type":"choice","criteria":{"b":"","a":"","c":""}},"s":{"type":"score","criteria":["1","2","3","4"]}}`)
	_, one := dPost(t, ts.URL, dURL, body, nil)
	_, two := dPost(t, ts.URL, dURL, body, nil)
	assert.Equal(t, one.Answers, two.Answers)
}

func TestDecisionsValidation(t *testing.T) {
	many := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`"q%d":{"type":"noul"}`, i)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	options := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf(`"o%d":""`, i)
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	levels := func(n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat(`"l",`, n), ",") + "]"
	}
	tests := []struct {
		name string
		body string
	}{
		{"empty body", ``},
		{"not json", `{nope`},
		{"array body", `[]`},
		{"null body", `null`},
		{"model missing", `{"state":"s","questions":{"q":{"type":"noul"}}}`},
		{"model empty", dBody("", `"s"`, `{"q":{"type":"noul"}}`)},
		{"model not a string", `{"model":3,"state":"s","questions":{"q":{"type":"noul"}}}`},
		{"state missing", `{"model":"m","questions":{"q":{"type":"noul"}}}`},
		{"state null", dBody("m", `null`, `{"q":{"type":"noul"}}`)},
		{"questions missing", `{"model":"m","state":"s"}`},
		{"questions not an object", dBody("m", `"s"`, `[]`)},
		{"questions empty", dBody("m", `"s"`, `{}`)},
		{"questions too many", dBody("m", `"s"`, many(maxQuestions+1))},
		{"question not an object", dBody("m", `"s"`, `{"q":"noul"}`)},
		{"question null", dBody("m", `"s"`, `{"q":null}`)},
		{"type missing", dBody("m", `"s"`, `{"q":{"instructions":"x"}}`)},
		{"type unknown", dBody("m", `"s"`, `{"q":{"type":"rank"}}`)},
		{"choice criteria missing", dBody("m", `"s"`, `{"q":{"type":"choice"}}`)},
		{"choice criteria an array", dBody("m", `"s"`, `{"q":{"type":"choice","criteria":["a","b"]}}`)},
		{"choice one option", dBody("m", `"s"`, `{"q":{"type":"choice","criteria":{"a":""}}}`)},
		{"choice too many options", dBody("m", `"s"`, `{"q":{"type":"choice","criteria":`+options(maxChoiceOptions+1)+`}}`)},
		{"score criteria missing", dBody("m", `"s"`, `{"q":{"type":"score"}}`)},
		{"score criteria an object", dBody("m", `"s"`, `{"q":{"type":"score","criteria":{"a":"","b":""}}}`)},
		{"score one level", dBody("m", `"s"`, `{"q":{"type":"score","criteria":["a"]}}`)},
		{"score too many levels", dBody("m", `"s"`, `{"q":{"type":"score","criteria":`+levels(maxScoreLevels+1)+`}}`)},
		{"score level not a string", dBody("m", `"s"`, `{"q":{"type":"score","criteria":["a",2]}}`)},
		{"one bad question among good ones", dBody("m", `"s"`, `{"a":{"type":"noul"},"b":{"type":"bogus"}}`)},
	}
	for _, route := range dRoutes {
		for _, tc := range tests {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				ts, _ := newTestServer(t)
				resp := do(t, http.MethodPost, ts.URL+route.path, tc.body, route.headers)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode, resp.body)
				assertErrorBody(t, resp, http.StatusBadRequest)

				if route.path == dURL {
					st := dStats(t, ts.URL)
					assert.Equal(t, 1, st.Rejected)
					assert.Zero(t, st.Requests)
					assert.Empty(t, st.Models)
					return
				}
				st := orStats(t, ts.URL)
				assert.Equal(t, 1, st.Rejected)
				assert.True(t, st.AuthMatched)
				assert.Zero(t, st.Decisions)
				assertIdentity(t, st)
			})
		}
	}

	t.Run("boundaries are accepted", func(t *testing.T) {
		ts, _ := newTestServer(t)
		for _, questions := range []string{
			many(maxQuestions),
			`{"q":{"type":"choice","criteria":` + options(maxChoiceOptions) + `}}`,
			`{"q":{"type":"choice","criteria":` + options(minChoiceOptions) + `}}`,
			`{"q":{"type":"score","criteria":` + levels(maxScoreLevels) + `}}`,
			`{"q":{"type":"score","criteria":` + levels(minScoreLevels) + `}}`,
		} {
			resp := do(t, http.MethodPost, ts.URL+dURL, dBody("m", `"s"`, questions), nil)
			assert.Equal(t, http.StatusOK, resp.StatusCode, resp.body)
		}
	})

	t.Run("a long question name is truncated in the message", func(t *testing.T) {
		ts, _ := newTestServer(t)
		name := strings.Repeat("n", 500)
		resp := do(t, http.MethodPost, ts.URL+dURL, dBody("m", `"s"`, `{"`+name+`":{"type":"bogus"}}`), nil)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Less(t, len(resp.body), 300)
	})

	t.Run("state may be any JSON value", func(t *testing.T) {
		ts, _ := newTestServer(t)
		for _, state := range []string{`""`, `0`, `false`, `[1,2]`, `{"a":{}}`} {
			resp := do(t, http.MethodPost, ts.URL+dURL, dBody("m", state, `{"q":{"type":"noul"}}`), nil)
			assert.Equal(t, http.StatusOK, resp.StatusCode, state)
		}
	})
}

func TestDecisionsBodyCap(t *testing.T) {
	pad := dBody("m", `"`+strings.Repeat("a", maxBodyBytes)+`"`, `{"q":{"type":"noul"}}`)
	for _, route := range dRoutes {
		t.Run(route.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+route.path, pad, route.headers)
			require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
			assertErrorBody(t, resp, http.StatusRequestEntityTooLarge)
			if route.path == dURL {
				assert.Equal(t, 1, dStats(t, ts.URL).Rejected)
			} else {
				assert.Equal(t, 1, orStats(t, ts.URL).Rejected)
			}
		})
	}

	t.Run("unreadable body", func(t *testing.T) {
		s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, dURL, failingBody{})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, 1, s.stats.snapshot().Decisions.Rejected)
	})
}

func TestDecisionsMethod(t *testing.T) {
	for _, route := range dRoutes {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			t.Run(route.name+"/"+method, func(t *testing.T) {
				ts, _ := newTestServer(t)
				resp := do(t, method, ts.URL+route.path, "", route.headers)
				assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
				assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
				assert.Nil(t, getStats(t, ts.URL).Decisions)
			})
		}
	}
}

func TestDecisionsAuthorization(t *testing.T) {
	body := dBody(dSlug, `"s"`, `{"q":{"type":"noul"}}`)
	tests := []struct {
		name   string
		header func(http.Header)
	}{
		{"missing", func(http.Header) {}},
		{"wrong", func(h http.Header) { h.Set("Authorization", "Bearer something-else") }},
		{"duplicated", func(h http.Header) {
			h.Add("Authorization", orMarker)
			h.Add("Authorization", orMarker)
		}},
	}
	for _, tc := range tests {
		t.Run("openrouter route refuses "+tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+dORL, strings.NewReader(body))
			require.NoError(t, err)
			tc.header(req.Header)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

			st := orStats(t, ts.URL)
			assert.Equal(t, 1, st.Arrivals)
			assert.Equal(t, 1, st.Rejected)
			assert.False(t, st.AuthMatched)
			assert.Zero(t, st.Decisions)
			assert.Nil(t, st.Last)
			assertIdentity(t, st)
			assert.Nil(t, getStats(t, ts.URL).Decisions, "the unauthenticated route's counters stay absent")
		})
	}

	t.Run("v1 route needs no authorization", func(t *testing.T) {
		ts, _ := newTestServer(t)
		for _, headers := range []map[string]string{nil, {"Authorization": "Bearer something-else"}, orAuth()} {
			resp := do(t, http.MethodPost, ts.URL+dURL, body, headers)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		}
	})

	t.Run("authorization is checked before the body", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+dORL, "{not json", nil)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assertErrorBody(t, resp, http.StatusUnauthorized)
	})
}

func TestDecisionsStats(t *testing.T) {
	q := `{"q":{"type":"noul"}}`

	t.Run("absent until the first hit", func(t *testing.T) {
		ts, _ := newTestServer(t)
		assert.NotContains(t, rawStats(t, ts.URL), "decisions")
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m", ""), nil)
		orPost(t, ts.URL, chatBody(orSlug, ""))
		doc := rawStats(t, ts.URL)
		assert.NotContains(t, doc, "decisions")
		assert.NotContains(t, string(doc["openrouter"]), "decisions")
	})

	t.Run("counts requests, via gateway, rejected and models", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, dBody("jev", `"s"`, q), map[string]string{"X-Drydock-Via": "agentgateway"})
		dPost(t, ts.URL, dURL, dBody("jev", `"s"`, q), nil)
		dPost(t, ts.URL, dURL, dBody("other", `"s"`, q), map[string]string{"X-Drydock-Via": "something-else"})
		dPost(t, ts.URL, dURL, `{}`, nil)

		st := dStats(t, ts.URL)
		assert.Equal(t, 3, st.Requests)
		assert.Equal(t, 1, st.ViaGateway)
		assert.Equal(t, 1, st.Rejected)
		assert.Equal(t, map[string]int{"jev": 2, "other": 1}, st.Models)

		full := getStats(t, ts.URL)
		assert.Zero(t, full.ChatCompletions, "decisions are not chat completions")
		assert.Nil(t, full.Openrouter)
	})

	t.Run("an empty or very long model name lands in other", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, dBody(strings.Repeat("m", maxModelNameLen+1), `"s"`, q), nil)
		assert.Equal(t, map[string]int{"other": 1}, dStats(t, ts.URL).Models)
	})

	t.Run("a rejection alone shows the object", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, `[]`, nil)
		st := dStats(t, ts.URL)
		assert.Equal(t, 1, st.Rejected)
		assert.Empty(t, st.Models)
	})

	t.Run("wire shape", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, dBody("jev", `"s"`, q), nil)
		assert.JSONEq(t, `{"requests":1,"via_gateway":0,"rejected":0,"models":{"jev":1}}`, string(rawStats(t, ts.URL)["decisions"]))
	})
}

func TestOpenRouterDecisionsRecording(t *testing.T) {
	q := `{"q":{"type":"noul"}}`

	t.Run("counted in the openrouter object only", func(t *testing.T) {
		ts, _ := newTestServer(t)
		body := fmt.Sprintf(`{"model":%q,"state":"s","questions":%s,"provider":%s,"plugins":[],"models":null,"route":"fallback"}`, dSlug, q, orProvider)
		resp := do(t, http.MethodPost, ts.URL+dORL, body, orAuth())
		require.Equal(t, http.StatusOK, resp.StatusCode, resp.body)

		st := orStats(t, ts.URL)
		assert.Equal(t, 1, st.Decisions)
		assert.Equal(t, 1, st.Arrivals)
		assert.Zero(t, st.JSON+st.Streamed+st.Rejected)
		assert.True(t, st.AuthMatched)
		assert.Equal(t, map[string]int{dSlug: 1}, st.Models)
		assertIdentity(t, st)
		assert.Equal(t, openRouterLast{
			Model:            dSlug,
			Provider:         orProviderCanonical,
			Forbidden:        []string{"route"},
			ForbiddenNeutral: []string{"models", "plugins"},
		}, *st.Last)
		assert.Nil(t, getStats(t, ts.URL).Decisions, "the /v1 counters are separate")
	})

	t.Run("decisions mix with chat in the identity", func(t *testing.T) {
		ts, _ := newTestServer(t)
		orPost(t, ts.URL, chatBody(orSlug, ""))
		dPost(t, ts.URL, dORL, dBody(dSlug, `"s"`, q), orAuth())
		dPost(t, ts.URL, dORL, `{}`, orAuth())
		do(t, http.MethodPost, ts.URL+dORL, dBody(dSlug, `"s"`, q), nil)
		st := orStats(t, ts.URL)
		assert.Equal(t, 4, st.Arrivals)
		assert.Equal(t, 1, st.JSON)
		assert.Equal(t, 1, st.Decisions)
		assert.Equal(t, 2, st.Rejected)
		assertIdentity(t, st)
	})

	t.Run("plugins null is refused as the real API does", func(t *testing.T) {
		ts, _ := newTestServer(t)
		body := fmt.Sprintf(`{"model":%q,"state":"s","questions":%s,"plugins":null}`, dSlug, q)
		resp := do(t, http.MethodPost, ts.URL+dORL, body, orAuth())
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assertErrorBody(t, resp, http.StatusBadRequest)
		assert.Equal(t, 1, orStats(t, ts.URL).Rejected)
	})

	t.Run("other paths under the prefix stay unknown", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+"/api/v1/decisions/extra", dBody(dSlug, `"s"`, q), orAuth())
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		st := orStats(t, ts.URL)
		assert.Equal(t, 1, st.OtherPaths)
		assert.Zero(t, st.Decisions)
	})

	t.Run("no fault injection", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp, _ := dPost(t, ts.URL, dURL, dBody("m", `"DRYDOCK-FAULT:status=500"`, `{"q":{"type":"noul","instructions":"DRYDOCK-FAULT:status=500"}}`), nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
}

func TestDecisionsConcurrent(t *testing.T) {
	ts, _ := newTestServer(t)
	const n = 20
	done := make(chan error, n)
	for range n {
		go func() {
			resp, err := doErr(t.Context(), http.MethodPost, ts.URL+dURL, dBody("m", `"s"`, `{"q":{"type":"noul"}}`), nil)
			if err == nil && resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("status %d", resp.StatusCode)
			}
			done <- err
		}()
	}
	for range n {
		require.NoError(t, <-done)
	}
	assert.Equal(t, n, dStats(t, ts.URL).Requests)
}

// TestDecisionsAndStructuredOutputStats pins the two optional stats objects to
// their own routes: each is absent until its route is used, both can sit in one
// document, and a decisions request is never counted as structured output.
func TestDecisionsAndStructuredOutputStats(t *testing.T) {
	q := `{"q":{"type":"noul"}}`
	rf := `{"type":"json_schema","json_schema":{"name":"kagent_output","strict":true,"schema":{"type":"object"}}}`

	t.Run("decisions alone leave structured_output absent", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, dBody("jev", `"s"`, q), nil)
		doc := rawStats(t, ts.URL)
		assert.Contains(t, doc, "decisions")
		assert.NotContains(t, doc, "structured_output")
	})

	t.Run("a decisions body with response_format is not structured output", func(t *testing.T) {
		ts, _ := newTestServer(t)
		body := strings.TrimSuffix(dBody("jev", `"s"`, q), "}") + `,"response_format":` + rf + "}"
		do(t, http.MethodPost, ts.URL+dURL, body, nil)
		assert.NotContains(t, rawStats(t, ts.URL), "structured_output")
	})

	t.Run("structured chat alone leaves decisions absent", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+"/v1/chat/completions", structuredChatBody("m", "", false, rf), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		doc := rawStats(t, ts.URL)
		assert.Contains(t, doc, "structured_output")
		assert.NotContains(t, doc, "decisions")
	})

	t.Run("both appear together with their own counts", func(t *testing.T) {
		ts, _ := newTestServer(t)
		dPost(t, ts.URL, dURL, dBody("jev", `"s"`, q), nil)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", structuredChatBody("m", "", false, rf), nil)
		st := getStats(t, ts.URL)
		require.NotNil(t, st.Decisions)
		require.NotNil(t, st.StructuredOutput)
		assert.Equal(t, 1, st.Decisions.Requests)
		assert.Equal(t, 1, st.StructuredOutput.Requests)
		assert.Equal(t, 1, st.ChatCompletions)
	})
}

package mockllm

import (
	"crypto/sha256"
	"encoding/hex"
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

const (
	bedrockURL = "/anthropic/v1/messages"
	// Synthetic values: shaped like AWS credentials, valid for nothing.
	testAccessKeyID = "AKIAEXAMPLEEXAMPLE0"
	testSigHex      = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testSession     = "synthetic-session-token-value"
	testModelID     = "us.anthropic.claude-example-opus-v1:0"
)

func sigV4(scope string) string {
	return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=content-type;host;x-amz-date, Signature=%s",
		testAccessKeyID, scope, testSigHex)
}

func signedHeaders() map[string]string {
	return map[string]string{
		"Authorization":        sigV4("20260101/us-east-1/bedrock/aws4_request"),
		"X-Amz-Security-Token": testSession,
	}
}

func messagesBody(model, extra string) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]%s}`, model, extra)
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestParseSigV4(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		wantErr string
		want    sigV4Scope
	}{
		{"valid", sigV4("20260101/us-east-1/bedrock/aws4_request"), "",
			sigV4Scope{Region: "us-east-1", Service: "bedrock", AccessKeyID: testAccessKeyID}},
		{"valid, no space after comma",
			"AWS4-HMAC-SHA256 Credential=K/20260101/eu-west-2/bedrock-runtime/aws4_request,SignedHeaders=host,Signature=" + testSigHex, "",
			sigV4Scope{Region: "eu-west-2", Service: "bedrock-runtime", AccessKeyID: "K"}},
		{"empty", "", "missing", sigV4Scope{}},
		{"blank", "   ", "missing", sigV4Scope{}},
		{"bearer", "Bearer abc", "malformed", sigV4Scope{}},
		{"other algorithm", strings.Replace(sigV4("20260101/us-east-1/bedrock/aws4_request"), "AWS4-HMAC-SHA256", "AWS4-HMAC-SHA512", 1), "malformed", sigV4Scope{}},
		{"short date", sigV4("2026/us-east-1/bedrock/aws4_request"), "malformed", sigV4Scope{}},
		{"wrong terminator", sigV4("20260101/us-east-1/bedrock/aws5_request"), "malformed", sigV4Scope{}},
		{"missing service", sigV4("20260101/us-east-1/aws4_request"), "malformed", sigV4Scope{}},
		{"uppercase region", sigV4("20260101/US-EAST-1/bedrock/aws4_request"), "malformed", sigV4Scope{}},
		{"no signed headers",
			"AWS4-HMAC-SHA256 Credential=K/20260101/us-east-1/bedrock/aws4_request, Signature=" + testSigHex, "malformed", sigV4Scope{}},
		{"empty signed headers",
			"AWS4-HMAC-SHA256 Credential=K/20260101/us-east-1/bedrock/aws4_request, SignedHeaders=, Signature=" + testSigHex, "malformed", sigV4Scope{}},
		{"short signature",
			"AWS4-HMAC-SHA256 Credential=K/20260101/us-east-1/bedrock/aws4_request, SignedHeaders=host, Signature=abc123", "malformed", sigV4Scope{}},
		{"non-hex signature",
			"AWS4-HMAC-SHA256 Credential=K/20260101/us-east-1/bedrock/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("g", 64), "malformed", sigV4Scope{}},
		{"trailing junk", sigV4("20260101/us-east-1/bedrock/aws4_request") + ", Extra=1", "malformed", sigV4Scope{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSigV4(tc.header)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestBedrockNonStream(t *testing.T) {
	for _, model := range []string{testModelID, "some-arbitrary-model"} {
		t.Run(model, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(model, ""), signedHeaders())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

			var got struct {
				ID         string `json:"id"`
				Type       string `json:"type"`
				Role       string `json:"role"`
				Model      string `json:"model"`
				StopReason string `json:"stop_reason"`
				Content    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Usage struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			}
			require.NoError(t, json.Unmarshal([]byte(resp.body), &got))
			assert.Equal(t, "message", got.Type)
			assert.Equal(t, "assistant", got.Role)
			assert.NotEmpty(t, got.ID)
			assert.Equal(t, model, got.Model)
			assert.Equal(t, "end_turn", got.StopReason)
			require.Len(t, got.Content, 1)
			assert.Equal(t, "text", got.Content[0].Type)
			assert.Equal(t, "DRYDOCK-MOCK-OK model="+model, got.Content[0].Text)
			assert.Equal(t, 10, got.Usage.InputTokens)
			assert.Equal(t, 8, got.Usage.OutputTokens)

			st := getStats(t, ts.URL)
			require.NotNil(t, st.Bedrock)
			assert.Equal(t, 1, st.Bedrock.Messages)
			assert.Zero(t, st.Bedrock.Streamed)
			assert.Equal(t, map[string]int{model: 1}, st.Bedrock.Models)
			assert.Zero(t, st.ChatCompletions, "Bedrock traffic is not a chat completion")
			assert.Zero(t, st.ViaGateway)
		})
	}
}

// sseNamedEvents splits a body into (event name, data object) pairs.
func sseNamedEvents(t *testing.T, body string) ([]string, []map[string]any) {
	t.Helper()
	var names []string
	var datas []map[string]any
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		lines := strings.Split(block, "\n")
		require.Len(t, lines, 2, "block %q", block)
		require.True(t, strings.HasPrefix(lines[0], "event: "), lines[0])
		require.True(t, strings.HasPrefix(lines[1], "data: "), lines[1])
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &data))
		names = append(names, strings.TrimPrefix(lines[0], "event: "))
		datas = append(datas, data)
		assert.Equal(t, names[len(names)-1], data["type"], "event name matches data.type")
	}
	return names, datas
}

func TestBedrockStream(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, `,"stream":true`), signedHeaders())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	names, datas := sseNamedEvents(t, resp.body)
	assert.Equal(t, []string{
		"message_start", "content_block_start", "ping", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop",
	}, names)

	start := datas[0]["message"].(map[string]any)
	assert.Equal(t, testModelID, start["model"])
	assert.EqualValues(t, 10, start["usage"].(map[string]any)["input_tokens"])
	delta := datas[3]["delta"].(map[string]any)
	assert.Equal(t, "text_delta", delta["type"])
	assert.Equal(t, "DRYDOCK-MOCK-OK model="+testModelID, delta["text"])
	final := datas[5]
	assert.Equal(t, "end_turn", final["delta"].(map[string]any)["stop_reason"])
	assert.EqualValues(t, 8, final["usage"].(map[string]any)["output_tokens"])

	st := getStats(t, ts.URL)
	require.NotNil(t, st.Bedrock)
	assert.Equal(t, 1, st.Bedrock.Messages)
	assert.Equal(t, 1, st.Bedrock.Streamed)
	assert.Zero(t, st.ChatCompletions)
	assert.Zero(t, st.Streamed, "the chat completions streamed counter does not move")
}

func TestBedrockRejectsBadAuth(t *testing.T) {
	tests := []struct {
		name      string
		headers   map[string]string
		wantType  string
		wantInMsg string
	}{
		{"no authorization", nil, "MissingAuthenticationToken", "Missing Authentication Token"},
		{"bearer token", map[string]string{"Authorization": "Bearer abc"}, "IncompleteSignature", "Authorization header requires"},
		{"truncated signature", map[string]string{
			"Authorization": "AWS4-HMAC-SHA256 Credential=K/20260101/us-east-1/bedrock/aws4_request, SignedHeaders=host, Signature=abc",
		}, "IncompleteSignature", "Authorization header requires"},
		{"x-api-key only", map[string]string{"X-Api-Key": "abc"}, "MissingAuthenticationToken", "Missing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), tc.headers)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			assert.Equal(t, tc.wantType, resp.Header.Get("X-Amzn-ErrorType"))
			assert.NotEmpty(t, resp.Header.Get("X-Amzn-RequestId"))
			var body map[string]string
			require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
			assert.Contains(t, body["message"], tc.wantInMsg)

			st := getStats(t, ts.URL)
			require.NotNil(t, st.Bedrock)
			assert.Equal(t, 1, st.Bedrock.Rejected)
			assert.Zero(t, st.Bedrock.Messages)
			assert.Empty(t, st.Bedrock.Models)
			assert.Nil(t, st.Bedrock.Last, "a rejected request records no scope")
			assert.Zero(t, st.ChatCompletions)
		})
	}

	t.Run("auth is checked before the body", func(t *testing.T) {
		ts, _ := newTestServer(t)
		resp := do(t, http.MethodPost, ts.URL+bedrockURL, "not json", nil)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Equal(t, 1, getStats(t, ts.URL).Bedrock.Rejected)
	})
}

func TestBedrockRecordsScopeAsHashes(t *testing.T) {
	tests := []struct {
		name        string
		headers     map[string]string
		wantRegion  string
		wantService string
		wantToken   string
	}{
		{"fixture region", signedHeaders(), "us-east-1", "bedrock", hashOf(testSession)},
		{"other region and service", map[string]string{
			"Authorization":        sigV4("20260101/eu-west-2/bedrock-runtime/aws4_request"),
			"X-Amz-Security-Token": testSession,
		}, "eu-west-2", "bedrock-runtime", hashOf(testSession)},
		{"no session token", map[string]string{
			"Authorization": sigV4("20260101/us-east-1/bedrock/aws4_request"),
		}, "us-east-1", "bedrock", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, logs := newTestServer(t)
			resp := do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), tc.headers)
			require.Equal(t, http.StatusOK, resp.StatusCode)

			last := getStats(t, ts.URL).Bedrock.Last
			require.NotNil(t, last)
			assert.Equal(t, bedrockLast{
				Region:             tc.wantRegion,
				Service:            tc.wantService,
				AccessKeySHA256:    hashOf(testAccessKeyID),
				SessionTokenSHA256: tc.wantToken,
			}, *last)

			raw := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
			for _, secret := range []string{testAccessKeyID, testSession, testSigHex} {
				assert.NotContains(t, raw, secret, "stats must hold hashes only")
				assert.NotContains(t, logs.String(), secret, "logs must not hold credentials")
				assert.NotContains(t, resp.body, secret)
			}
		})
	}

	t.Run("last follows the newest request", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
		rotated := signedHeaders()
		rotated["X-Amz-Security-Token"] = "rotated-session-token"
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), rotated)
		assert.Equal(t, hashOf("rotated-session-token"), getStats(t, ts.URL).Bedrock.Last.SessionTokenSHA256)
	})
}

func TestBedrockBodyErrors(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		body       string
		wantStatus int
	}{
		{"invalid JSON", http.MethodPost, "{", http.StatusBadRequest},
		{"no messages key", http.MethodPost, `{"model":"m"}`, http.StatusBadRequest},
		{"empty messages", http.MethodPost, `{"model":"m","messages":[]}`, http.StatusBadRequest},
		{"too large", http.MethodPost, `{"model":"m","messages":["` + strings.Repeat("a", maxBodyBytes) + `"]}`, http.StatusRequestEntityTooLarge},
		{"GET", http.MethodGet, "", http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t)
			resp := do(t, tc.method, ts.URL+bedrockURL, tc.body, signedHeaders())
			assert.Equal(t, tc.wantStatus, resp.StatusCode)
			if tc.method == http.MethodGet {
				assert.Equal(t, http.MethodPost, resp.Header.Get("Allow"))
			} else {
				var body struct {
					Type  string `json:"type"`
					Error struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(resp.body), &body))
				assert.Equal(t, "error", body.Type)
				assert.NotEmpty(t, body.Error.Message)
			}
			st := getStats(t, ts.URL)
			assert.Nil(t, st.Bedrock, "a request that fails validation is not counted")
		})
	}
}

func TestBedrockStatsIsolatedFromChat(t *testing.T) {
	t.Run("absent until the route is used", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), map[string]string{"X-Drydock-Via": "agentgateway"})
		raw := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
		assert.NotContains(t, raw, "bedrock")
	})

	t.Run("both routes keep their own counts", func(t *testing.T) {
		ts, _ := newTestServer(t)
		via := map[string]string{"X-Drydock-Via": "agentgateway"}
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("claude-opus-5-6", ""), via)
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, `,"stream":true`), signedHeaders())
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), nil)

		st := getStats(t, ts.URL)
		assert.Equal(t, 1, st.ChatCompletions)
		assert.Equal(t, st.ChatCompletions, st.ViaGateway, "chat_completions - via_gateway == 0 still holds")
		assert.Equal(t, map[string]int{"claude-opus-5-6": 1}, st.Models)
		require.NotNil(t, st.Bedrock)
		assert.Equal(t, 2, st.Bedrock.Messages)
		assert.Equal(t, 1, st.Bedrock.Streamed)
		assert.Equal(t, 1, st.Bedrock.Rejected)
		assert.Equal(t, map[string]int{testModelID: 2}, st.Bedrock.Models)
	})
}

func TestBedrockModelCap(t *testing.T) {
	ts, _ := newTestServer(t)
	post := func(model string) {
		t.Helper()
		resp := do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(model, ""), signedHeaders())
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	for i := 0; i < maxTrackedModels; i++ {
		post(fmt.Sprintf("m-%d", i))
	}
	post("m-new")
	post("m-0")
	post("")
	post(strings.Repeat("x", maxModelNameLen+1))

	got := getStats(t, ts.URL).Bedrock.Models
	assert.Len(t, got, maxTrackedModels+1)
	assert.Equal(t, 3, got["other"])
	assert.Equal(t, 2, got["m-0"])
	assert.NotContains(t, got, "m-new")
}

func TestBedrockConcurrent(t *testing.T) {
	ts, _ := newTestServer(t)
	const workers, each = 8, 10
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				resp, err := doErr(t.Context(), http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
				assert.NoError(t, err)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				resp, err = doErr(t.Context(), http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), nil)
				assert.NoError(t, err)
				assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	st := getStats(t, ts.URL).Bedrock
	require.NotNil(t, st)
	assert.Equal(t, workers*each, st.Messages)
	assert.Equal(t, workers*each, st.Rejected)
}

func TestBedrockStreamWithoutFlusher(t *testing.T) {
	s := New(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, bedrockURL, strings.NewReader(messagesBody("m", `,"stream":true`)))
	req.Header.Set("Authorization", sigV4("20260101/us-east-1/bedrock/aws4_request"))
	rec := httptest.NewRecorder()
	s.handleBedrockMessages(noFlushWriter{rec}, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "event: message_stop")
}

func TestSha256Hex(t *testing.T) {
	assert.Empty(t, sha256Hex(""), "an absent value has no hash")
	assert.Equal(t, hashOf("abc"), sha256Hex("abc"))
	assert.Len(t, sha256Hex("abc"), 64)
}

// TestBedrockRecordsThinking pins bedrock.last's thinking, effort and budget_tokens: the shape the gateway
// sends for a reasoning effort, additive to the scope fields and left out when not sent.
func TestBedrockRecordsThinking(t *testing.T) {
	long := strings.Repeat("a", maxModelNameLen+1)
	tests := []struct {
		name         string
		extra        string // fields added to the request body
		wantThinking string
		wantEffort   string
		wantBudget   bool
	}{
		{"adaptive with an effort", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}`, "adaptive", "high", false},
		{"enabled with a token budget", `,"thinking":{"type":"enabled","budget_tokens":4096}`, "enabled", "", true},
		{"a null budget still arrived", `,"thinking":{"type":"enabled","budget_tokens":null}`, "enabled", "", true},
		{"an effort with no thinking", `,"output_config":{"effort":"low"}`, "", "low", false},
		{"none sent", "", "", "", false},
		{"both null", `,"thinking":null,"output_config":null`, "", "", false},
		{"thinking is a string", `,"thinking":"adaptive","output_config":"high"`, "", "", false},
		{"both are arrays", `,"thinking":[],"output_config":[1]`, "", "", false},
		{"type and effort are numbers", `,"thinking":{"type":1},"output_config":{"effort":2}`, "", "", false},
		{"long values are clamped", `,"thinking":{"type":"` + long + `"},"output_config":{"effort":"` + long + `"}`, long[:maxModelNameLen], long[:maxModelNameLen], false},
	}
	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ts, _ := newTestServer(t)
				body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"x"}]%s}`, testModelID, stream, tc.extra)
				resp := do(t, http.MethodPost, ts.URL+bedrockURL, body, signedHeaders())
				require.Equal(t, http.StatusOK, resp.StatusCode, "a field the mock cannot read never fails the request")

				last := getStats(t, ts.URL).Bedrock.Last
				require.NotNil(t, last)
				assert.Equal(t, tc.wantThinking, last.Thinking)
				assert.Equal(t, tc.wantEffort, last.Effort)
				assert.Equal(t, tc.wantBudget, last.BudgetTokens)

				raw := do(t, http.MethodGet, ts.URL+"/stats", "", nil).body
				assert.Equal(t, tc.wantThinking != "", strings.Contains(raw, `"thinking":`), raw)
				assert.Equal(t, tc.wantEffort != "", strings.Contains(raw, `"effort":`), raw)
				assert.Equal(t, tc.wantBudget, strings.Contains(raw, `"budget_tokens":`), raw)
			})
		}
	}

	t.Run("last follows the newest request", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+bedrockURL,
			`{"model":"m","messages":["x"],"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`, signedHeaders())
		do(t, http.MethodPost, ts.URL+bedrockURL, messagesBody(testModelID, ""), signedHeaders())
		last := getStats(t, ts.URL).Bedrock.Last
		require.NotNil(t, last)
		assert.Empty(t, last.Thinking, "an earlier request's thinking must not linger")
		assert.Empty(t, last.Effort)
	})
}

package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testHost    = "reviews.example.test"
	testSubject = "system:serviceaccount:kagent:fixture-a"
	testOther   = "system:serviceaccount:kagent:fixture-b"
	testRoute   = "/agents/kagent/review"
	testTokenA  = "fixture-a"
	testTokenB  = "fixture-b"
)

func fixtureConfig() Config {
	return Config{
		Hostname: testHost, PublicPort: 443, Audience: Audience,
		Subjects: []string{testSubject, testOther}, Agents: []string{"review", "sample"},
	}
}

func fixtureReview(_ context.Context, token, audience string) (Identity, error) {
	var id Identity
	id.Authenticated = true
	id.Audiences = []string{audience}
	id.User.UID = token + "-uid"
	switch token {
	case testTokenA:
		id.User.Username = testSubject
	case testTokenB:
		id.User.Username = testOther
	case "expired":
		id.Authenticated = false
	case "wrong-audience":
		id.Audiences = []string{"other"}
	case "unknown":
		id.User.Username = "system:serviceaccount:kagent:fixture-c"
	case "empty-uid":
		id.User.Username, id.User.UID = testSubject, ""
	case "review-error":
		id.Error = "authentication denied"
	case "unavailable":
		return id, errors.New("fixture API unavailable")
	}
	return id, nil
}

func fixtureFilter(t *testing.T, review ReviewFunc, upstream http.HandlerFunc) http.Handler {
	t.Helper()
	h, err := New(fixtureConfig(), review, "http://controller.fixture.test", recordingClient(upstream))
	require.NoError(t, err)
	return h
}

type recordingTransport struct{ http.Handler }

func (t recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = r.URL.Host
	w := httptest.NewRecorder()
	t.ServeHTTP(w, r)
	return w.Result(), nil
}

func recordingClient(h http.Handler) *http.Client {
	return &http.Client{Transport: recordingTransport{h}}
}

func request(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := fixtureRequest(method, path, token, body)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func fixtureRequest(method, path, token, body string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"empty audience", func(c *Config) { c.Audience = "" }},
		{"wrong audience", func(c *Config) { c.Audience = "other" }},
		{"invalid hostname", func(c *Config) { c.Hostname = "https://example.test" }},
		{"IP literal", func(c *Config) { c.Hostname = "192.0.2.1" }},
		{"single-label hostname", func(c *Config) { c.Hostname = "review" }},
		{"trailing dot", func(c *Config) { c.Hostname = "reviews.example.test." }},
		{"port in hostname", func(c *Config) { c.Hostname = "localhost:18443" }},
		{"zero port", func(c *Config) { c.PublicPort = 0 }},
		{"out-of-range port", func(c *Config) { c.PublicPort = 65536 }},
		{"empty subjects", func(c *Config) { c.Subjects = nil }},
		{"unscoped subject", func(c *Config) { c.Subjects = []string{"fixture-a"} }},
		{"wildcard subject", func(c *Config) { c.Subjects = []string{"system:serviceaccount:kagent:*"} }},
		{"empty agents", func(c *Config) { c.Agents = nil }},
		{"invalid agent", func(c *Config) { c.Agents = []string{"other/review"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig()
			tc.change(&cfg)
			_, err := New(cfg, fixtureReview, "http://unused.example.test", &http.Client{})
			require.Error(t, err)
		})
	}
	_, err := New(fixtureConfig(), nil, "http://unused.example.test", &http.Client{})
	require.Error(t, err)
}

func TestAuthentication(t *testing.T) {
	var reviewed, dispatched atomic.Int32
	review := func(ctx context.Context, token, audience string) (Identity, error) {
		reviewed.Add(1)
		assert.Equal(t, Audience, audience)
		_, deadline := ctx.Deadline()
		assert.True(t, deadline)
		return fixtureReview(ctx, token, audience)
	}
	h := fixtureFilter(t, review, func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		assert.Equal(t, "Bearer "+testTokenA, r.Header.Get("Authorization"))
		var upstream rpcRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
			return
		}
		writeResult(w, upstream.ID, map[string]any{})
	})
	for _, tc := range []struct {
		name  string
		token string
		code  int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"oversize", strings.Repeat("x", maxTokenBytes+1), http.StatusUnauthorized},
		{"malformed", "not bearer", http.StatusUnauthorized},
		{"expired", "expired", http.StatusUnauthorized},
		{"wrong audience", "wrong-audience", http.StatusUnauthorized},
		{"empty UID", "empty-uid", http.StatusUnauthorized},
		{"review error", "review-error", http.StatusUnauthorized},
		{"unadmitted", "unknown", http.StatusForbidden},
		{"API unavailable", "unavailable", http.StatusServiceUnavailable},
		{"admitted", testTokenA, http.StatusOK},
		{"reviewed again", testTokenA, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(t, h, http.MethodPost, testRoute, tc.token, `{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"t1"}}`)
			assert.Equal(t, tc.code, w.Code)
			assert.NotContains(t, w.Body.String(), "fixture API unavailable")
		})
	}
	r := fixtureRequest(http.MethodPost, testRoute, testTokenA, "{}")
	r.Header.Add("Authorization", "Bearer "+testTokenB)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, int32(8), reviewed.Load())
	assert.Equal(t, int32(2), dispatched.Load())
	assert.Equal(t, http.StatusNoContent, request(t, h, http.MethodGet, "/readyz", "", "").Code)
}

func TestA2AAllowed(t *testing.T) {
	var mu sync.Mutex
	seenIDs := map[string]bool{}
	h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, testRoute, r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		assert.Empty(t, r.Header.Get("X-Share-Token"))
		assert.Empty(t, r.Header.Get("X-Remote-User"))
		assert.Empty(t, r.Header.Get("X-Drydock-Acceptance-ID"))
		assert.Equal(t, "1.0", r.Header.Get("A2A-Version"))
		var upstream rpcRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
			return
		}
		var upstreamID string
		if !assert.NoError(t, json.Unmarshal(upstream.ID, &upstreamID)) {
			return
		}
		assert.True(t, strings.HasPrefix(upstreamID, "drydock-rpc-"), "upstream ID %q must use controller prefix", upstreamID)
		assert.NotEqual(t, "call-1", upstreamID)
		mu.Lock()
		assert.False(t, seenIDs[upstreamID], "upstream ID %q must be unique", upstreamID)
		seenIDs[upstreamID] = true
		mu.Unlock()
		if upstream.Method == "GetTask" {
			var p getTask
			if assert.NoError(t, json.Unmarshal(upstream.Params, &p)) && p.HistoryLength != nil && *p.HistoryLength == 0 {
				// The filter proves ownership of the continued task before it forwards the SendMessage.
				if r.Header.Get("Authorization") == "Bearer "+testTokenA {
					writeResult(w, upstream.ID, map[string]any{"id": "task-1", "contextId": "session-1"})
					return
				}
				writeRPCError(w, upstream.ID, -32001, "Task not found")
				return
			}
		}
		if r.Header.Get("Authorization") == "Bearer "+testTokenB {
			writeRPCError(w, upstream.ID, -32001, "Task not found")
			return
		}
		assert.Equal(t, "Bearer "+testTokenA, r.Header.Get("Authorization"))
		writeResult(w, upstream.ID, map[string]any{"id": "task-1"})
	})
	for _, tc := range []struct {
		method string
		params string
	}{
		{"SendMessage", `{"message":{"messageId":"review-1","role":"ROLE_USER","parts":[{"text":"review this patch"}]},"configuration":{"returnImmediately":true}}`},
		{"SendMessage", `{"tenant":"kagent/review","message":{"messageId":"review-2","role":"ROLE_USER","parts":[{"text":"follow-up"}],"taskId":"task-1","contextId":"session-1"}}`},
		{"GetTask", `{"id":"task-1","historyLength":3}`},
		{"ListTasks", `{"contextId":"session-1","status":"TASK_STATE_COMPLETED","statusTimestampAfter":"2026-11-14T12:00:00Z","pageSize":5,"includeArtifacts":true,"historyLength":0}`},
		{"ListTasks", `{}`},
		{"CancelTask", `{"id":"task-1"}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":"call-1","method":"` + tc.method + `","params":` + tc.params + `}`
			w := httptest.NewRecorder()
			r := fixtureRequest(http.MethodPost, testRoute, testTokenA, body)
			r.Header.Set("X-Share-Token", "fixture-share")
			r.Header.Set("X-Remote-User", "different-subject")
			r.Header.Set("X-Drydock-Acceptance-ID", "case-a")
			h.ServeHTTP(w, r)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.JSONEq(t, `{"jsonrpc":"2.0","id":"call-1","result":{"id":"task-1"}}`, w.Body.String())

			w = request(t, h, http.MethodPost, testRoute, testTokenB, body)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.JSONEq(t, `{"jsonrpc":"2.0","id":"call-1","error":{"code":-32001,"message":"Task not found"}}`, w.Body.String())
		})
	}
	assert.Len(t, seenIDs, 13)
}

func TestA2ADeniesUnsupportedShapes(t *testing.T) {
	var dispatched atomic.Bool
	h := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) { dispatched.Store(true) })
	for _, tc := range []struct {
		name   string
		method string
		params string
		code   string
	}{
		{"push", "CreateTaskPushNotificationConfig", `{"taskId":"task-1"}`, "-32601"},
		{"stream", "SendStreamingMessage", `{}`, "-32601"},
		{"tenant beyond route", "GetTask", `{"tenant":"kagent/sample","id":"task-1"}`, "-32602"},
		{"oversize task page", "ListTasks", `{"pageSize":101}`, "-32602"},
		{"unsupported status", "ListTasks", `{"status":"pending"}`, "-32602"},
		{"negative history length", "GetTask", `{"id":"task-1","historyLength":-1}`, "-32602"},
		{"missing task id", "CancelTask", `{}`, "-32602"},
		{"no params", "ListTasks", `null`, "-32602"},
		{"empty message", "SendMessage", `{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":" "}]}}`, "-32602"},
		{"agent authored message", "SendMessage", `{"message":{"messageId":"msg-1","role":"ROLE_AGENT","parts":[{"text":"hello"}]}}`, "-32602"},
		{"non-text input", "SendMessage", `{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"data":{"title":"read me"}}]}}`, "-32602"},
		{"send callback", "SendMessage", `{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"hello"}]},"configuration":{"pushNotificationConfig":{"url":"https://example.test"}}}`, "-32602"},
		{"ambiguous arguments", "GetTask", `{"id":"task-1","id":"task-2"}`, "-32600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":` + tc.params + `}`
			w := request(t, h, http.MethodPost, testRoute, testTokenA, body)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Contains(t, w.Body.String(), `"code":`+tc.code)
		})
	}
	assert.False(t, dispatched.Load())
}

func TestBoundary(t *testing.T) {
	h := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) { t.Error("unexpected controller request") })
	for _, tc := range []struct {
		name, method, path string
		code               int
	}{
		{"REST", http.MethodGet, "/api/v1/sessions", http.StatusNotFound},
		{"other agent", http.MethodPost, "/agents/kagent/private", http.StatusNotFound},
		{"other namespace", http.MethodPost, "/agents/other/review", http.StatusNotFound},
		{"query", http.MethodPost, testRoute + "?scope=all", http.StatusNotFound},
		{"escaped path", http.MethodPost, "/agents/kagent/%72eview", http.StatusNotFound},
		{"get without card", http.MethodGet, testRoute, http.StatusMethodNotAllowed},
		{"post card", http.MethodPost, testRoute + cardSuffix, http.StatusMethodNotAllowed},
		{"unapproved MCP method", http.MethodGet, "/mcp", http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.code, request(t, h, tc.method, tc.path, testTokenA, "{}").Code)
		})
	}
	r := fixtureRequest(http.MethodPost, testRoute, testTokenA, strings.Repeat("x", maxRequestBytes+1))
	r.ContentLength = -1
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	assert.Equal(t, http.StatusRequestEntityTooLarge, request(t, h, http.MethodPost, "/mcp", testTokenA, strings.Repeat("x", maxRequestBytes+1)).Code)
	r = fixtureRequest(http.MethodPost, testRoute, testTokenA, "{}")
	r.Header.Set("Content-Encoding", "gzip")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
	r = fixtureRequest(http.MethodPost, testRoute, testTokenA, "{}")
	r.Header.Set("A2A-Version", "0.3")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestCardAndBoundedUpstream(t *testing.T) {
	h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "controller.fixture.test", r.Host) {
			return
		}
		switch r.URL.Path {
		case testRoute + cardSuffix:
			writeJSONBytes(w, []byte(`{"name":"review","version":"1.0","description":"Review agent","skills":[],"capabilities":{"pushNotifications":true},"supportedInterfaces":[{"url":"http://internal.example.test","protocolBinding":"GRPC","protocolVersion":"1.0"}]}`))
		case "/agents/kagent/sample" + cardSuffix:
			_, _ = io.WriteString(w, strings.Repeat("x", maxReplyBytes+1))
		default:
			http.Redirect(w, r, "http://redirect.fixture.test", http.StatusTemporaryRedirect)
		}
	})
	r := fixtureRequest(http.MethodGet, testRoute+cardSuffix, testTokenA, "")
	r.Host = "untrusted.example.test"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"name":"review","version":"1.0","description":"Review agent","skills":[],"defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],"capabilities":{},"supportedInterfaces":[{"url":"https://reviews.example.test/agents/kagent/review","protocolBinding":"JSONRPC","protocolVersion":"1.0","tenant":"kagent/review"}]}`, w.Body.String())
	assert.Equal(t, http.StatusUnauthorized, request(t, h, http.MethodGet, testRoute+cardSuffix, "", "").Code)
	assert.Equal(t, http.StatusBadGateway, request(t, h, http.MethodGet, "/agents/kagent/sample"+cardSuffix, testTokenA, "").Code)
	assert.Equal(t, http.StatusBadGateway, request(t, h, http.MethodPost, testRoute, testTokenA, `{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"task-1"}}`).Code)
}

func TestCardUsesCanonicalName(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		code         int
	}{
		{"case alias cannot supply the name", `"Name":"review"`, http.StatusBadGateway},
		{"case alias cannot override the name", `"name":"wrong","Name":"review"`, http.StatusBadGateway},
		{"duplicate canonical name", `"name":"wrong","name":"review"`, http.StatusBadGateway},
		{"invalid UTF-8", `"name":"review","ignored":"` + "\xff" + `"`, http.StatusBadGateway},
		{"canonical name takes precedence", `"name":"review","Name":"wrong"`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, _ *http.Request) {
				writeJSONBytes(w, []byte(`{`+tc.fields+`,"supportedInterfaces":[{"tenant":"wrong","Tenant":"kagent/review"}]}`))
			})
			response := request(t, h, http.MethodGet, testRoute+cardSuffix, testTokenA, "")
			require.Equal(t, tc.code, response.Code)
			if tc.code == http.StatusOK {
				var card agentCard
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &card))
				assert.Equal(t, "review", card.Name)
				assert.Equal(t, []agentInterface{{
					URL: "https://reviews.example.test" + testRoute, Binding: "JSONRPC",
					Version: "1.0", Tenant: "kagent/review",
				}}, card.Interfaces)
			}
		})
	}
}

func TestCardURLIncludesConfiguredPublicPort(t *testing.T) {
	cfg := fixtureConfig()
	cfg.Hostname, cfg.PublicPort = "localhost", 18443
	h, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, agentPathPrefix), cardSuffix)
		writeJSON(w, agentCard{Name: name})
	})))
	require.NoError(t, err)
	for _, agent := range cfg.Agents {
		t.Run(agent, func(t *testing.T) {
			path := agentPathPrefix + agent
			r := fixtureRequest(http.MethodGet, path+cardSuffix, testTokenA, "")
			r.Host = "untrusted.example.test:9999"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code)
			var card agentCard
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &card))
			require.Len(t, card.Interfaces, 1)
			assert.Equal(t, "https://localhost:18443"+path, card.Interfaces[0].URL)
		})
	}
}

func TestCardHyphenatedAgentName(t *testing.T) {
	const (
		hyphenAgent = "security-verify"
		hyphenRoute = agentPathPrefix + hyphenAgent
	)
	for _, tc := range []struct {
		name   string
		fields string
		code   int
	}{
		{"kagent underscore-normalized name accepted and canonicalized", `"name":"security_verify"`, http.StatusOK},
		{"exact hyphenated name accepted", `"name":"security-verify"`, http.StatusOK},
		{"different underscore agent rejected", `"name":"security_review"`, http.StatusBadGateway},
		{"unrelated name rejected", `"name":"other"`, http.StatusBadGateway},
		{"duplicate canonical name rejected", `"name":"security_verify","name":"security_verify"`, http.StatusBadGateway},
		{"case alias cannot supply name", `"Name":"security_verify"`, http.StatusBadGateway},
		{"case alias cannot override wrong name", `"name":"other","Name":"security_verify"`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig()
			cfg.Agents = append(cfg.Agents, hyphenAgent)
			h, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSONBytes(w, []byte(`{`+tc.fields+`,"supportedInterfaces":[{"url":"http://internal.example.test","protocolBinding":"GRPC","protocolVersion":"1.0","tenant":"wrong"}]}`))
			})))
			require.NoError(t, err)
			w := request(t, h, http.MethodGet, hyphenRoute+cardSuffix, testTokenA, "")
			require.Equal(t, tc.code, w.Code)
			if tc.code == http.StatusOK {
				var card agentCard
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &card))
				assert.Equal(t, hyphenAgent, card.Name)
				assert.Equal(t, []agentInterface{{
					URL:     "https://" + testHost + hyphenRoute,
					Binding: "JSONRPC",
					Version: "1.0",
					Tenant:  "kagent/" + hyphenAgent,
				}}, card.Interfaces)
			}
		})
	}
}

func TestCardDefaultOutputModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields string
		want   []string
	}{
		{"application/json preserved", `"defaultOutputModes":["application/json"]`, []string{"application/json"}},
		{"extra upstream modes stripped when application/json present", `"defaultOutputModes":["application/json","text/html"]`, []string{"application/json"}},
		{"case alias ignored", `"DefaultOutputModes":["application/json"]`, []string{"text/plain"}},
		{"text normalized to text/plain", `"defaultOutputModes":["text"]`, []string{"text/plain"}},
		{"arbitrary mode rejected to text/plain", `"defaultOutputModes":["text/html"]`, []string{"text/plain"}},
		{"omitted defaults to text/plain", ``, []string{"text/plain"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, _ *http.Request) {
				extra := ""
				if tc.fields != "" {
					extra = "," + tc.fields
				}
				writeJSONBytes(w, []byte(`{"name":"review"`+extra+`}`))
			})
			w := request(t, h, http.MethodGet, testRoute+cardSuffix, testTokenA, "")
			require.Equal(t, http.StatusOK, w.Code)
			var card agentCard
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &card))
			assert.Equal(t, tc.want, card.DefaultOutput)
			assert.NotContains(t, w.Body.String(), "text/html")
		})
	}
}

func a2aMethodBody(id, method string) string {
	params := map[string]string{
		"SendMessage": `{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"hello"}]}}`,
		"GetTask":     `{"id":"task-1"}`,
		"ListTasks":   `{"pageSize":5}`,
		"CancelTask":  `{"id":"task-1"}`,
	}[method]
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":` + params + `}`
}

func TestA2ACorrelatesUniqueIDsAndRestoresCallerID(t *testing.T) {
	maxInt := strconv.FormatInt(math.MaxInt64, 10)
	callerIDs := []struct {
		name, raw, want, body string
	}{
		{name: "string", raw: `"call-1"`, want: `"call-1"`},
		{name: "empty string", raw: `""`, want: `""`},
		{name: "string with HTML chars", raw: `"id<1>&2>3"`, want: `"id<1>&2>3"`},
		{name: "escaped string", raw: `"\u0061\/"`, want: `"\u0061\/"`},
		{name: "numeric one", raw: `1`, want: `1`},
		{name: "numeric zero", raw: `0`, want: `0`},
		{name: "negative integer", raw: `-42`, want: `-42`},
		{name: "max int64", raw: maxInt, want: maxInt},
		{
			name: "whitespace around id",
			want: `42`,
			body: `{"jsonrpc":"2.0", "id" :  42 , "method":"SendMessage","params":{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"hello"}]}}}`,
		},
		{name: "reused string 1 first", raw: `"1"`, want: `"1"`},
		{name: "reused string 1 second", raw: `"1"`, want: `"1"`},
	}
	replies := []struct {
		name   string
		field  string
		value  string
		prefix string
		suffix string
	}{
		{name: "result with HTML chars unescaped", field: "result", value: `{"id":"task-1","text":"a < b & c > d"}`},
		{name: "result with leading space and trailing newline", field: "result", value: `{"id":"task-1"}`, prefix: " ", suffix: "\n"},
		{name: "error without data", field: "error", value: `{"code":-32001,"message":"task <missing> & gone"}`},
		{name: "error with object data", field: "error", value: `{"code":-32001,"message":"denied","data":{"detail":"a < b & c > d"}}`},
		{name: "error with array data", field: "error", value: `{"code":-32001,"message":"not found","data":[{"reason":"TASK_NOT_FOUND"}]}`},
		{name: "error with null data", field: "error", value: `{"code":-32001,"message":"not found","data":null}`},
	}

	seen := map[string]bool{}
	for _, rep := range replies {
		t.Run(rep.name, func(t *testing.T) {
			h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
				var upstream rpcRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
					return
				}
				var controllerID string
				if !assert.NoError(t, json.Unmarshal(upstream.ID, &controllerID)) {
					return
				}
				assert.True(t, strings.HasPrefix(controllerID, "drydock-rpc-"))
				assert.False(t, seen[controllerID], "controller ID %q reused", controllerID)
				seen[controllerID] = true
				writeJSONBytes(w, []byte(rep.prefix+`{"jsonrpc":"2.0","id":`+string(upstream.ID)+`,"`+rep.field+`":`+rep.value+`}`+rep.suffix))
			})
			for _, cid := range callerIDs {
				t.Run(cid.name, func(t *testing.T) {
					reqBody := cid.body
					if reqBody == "" {
						reqBody = a2aMethodBody(cid.raw, "SendMessage")
					}
					w := request(t, h, http.MethodPost, testRoute, testTokenA, reqBody)
					require.Equal(t, http.StatusOK, w.Code)
					var got struct {
						Version string          `json:"jsonrpc"`
						ID      json.RawMessage `json:"id"`
						Result  json.RawMessage `json:"result"`
						Error   json.RawMessage `json:"error"`
					}
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
					assert.Equal(t, "2.0", got.Version)
					assert.Equal(t, cid.want, string(got.ID), "exact caller ID JSON bytes restored")
					if rep.field == "result" {
						assert.JSONEq(t, rep.value, string(got.Result))
						assert.Nil(t, got.Error)
					} else {
						assert.JSONEq(t, rep.value, string(got.Error))
						assert.Nil(t, got.Result)
					}
					if strings.Contains(rep.value, "<") || strings.Contains(cid.want, "<") {
						assert.Contains(t, w.Body.String(), "<")
						assert.NotContains(t, w.Body.String(), `\u003c`)
						assert.NotContains(t, w.Body.String(), `\u003e`)
						assert.NotContains(t, w.Body.String(), `\u0026`)
					}
				})
			}
		})
	}
	assert.Len(t, seen, len(replies)*len(callerIDs))
}

func TestA2ARejectsUncorrelatedOrMalformedReplies(t *testing.T) {
	const canary = "CANARY-CONTROLLER-SECRET"
	badReplies := []struct {
		name string
		body func(controllerID string) string
	}{
		{"mismatched string id", func(string) string {
			return `{"jsonrpc":"2.0","id":"other-id","result":{"secret":"` + canary + `"}}`
		}},
		{"numeric id", func(string) string {
			return `{"jsonrpc":"2.0","id":1,"result":{"secret":"` + canary + `"}}`
		}},
		{"null id", func(string) string {
			return `{"jsonrpc":"2.0","id":null,"result":{"secret":"` + canary + `"}}`
		}},
		{"missing id", func(string) string {
			return `{"jsonrpc":"2.0","result":{"secret":"` + canary + `"}}`
		}},
		{"wrong jsonrpc version", func(id string) string {
			return `{"jsonrpc":"1.0","id":` + id + `,"result":{"secret":"` + canary + `"}}`
		}},
		{"missing jsonrpc version", func(id string) string {
			return `{"id":` + id + `,"result":{"secret":"` + canary + `"}}`
		}},
		{"neither result nor error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `}`
		}},
		{"both result and error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"secret":"` + canary + `"},"error":{"code":-32001,"message":"` + canary + `"}}`
		}},
		{"result with null error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"secret":"` + canary + `"},"error":null}`
		}},
		{"null result with error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":null,"error":{"code":-32001,"message":"` + canary + `"}}`
		}},
		{"null result", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":null}`
		}},
		{"array result", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":["` + canary + `"]}`
		}},
		{"string result", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":"` + canary + `"}`
		}},
		{"null error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":null}`
		}},
		{"non-object error", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":"` + canary + `"}`
		}},
		{"error missing code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"message":"` + canary + `"}}`
		}},
		{"error null code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":null,"message":"` + canary + `"}}`
		}},
		{"error string code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":"-32001","message":"` + canary + `"}}`
		}},
		{"error fractional code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001.5,"message":"` + canary + `"}}`
		}},
		{"error missing message", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001}}`
		}},
		{"error null message", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":null}}`
		}},
		{"error non-string message", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":42}}`
		}},
		{"error unknown field", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"message":"no","extra":"` + canary + `"}}`
		}},
		{"unknown top-level field", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"extra":"` + canary + `","result":{}}`
		}},
		{"duplicate id key", func(id string) string {
			return `{"jsonrpc":"2.0","id":"wrong","id":` + id + `,"result":{"secret":"` + canary + `"}}`
		}},
		{"case-alias id key", func(id string) string {
			return `{"jsonrpc":"2.0","ID":` + id + `,"result":{"secret":"` + canary + `"}}`
		}},
		{"invalid JSON", func(string) string {
			return `{"` + canary + `":`
		}},
		{"SSE stream", func(string) string {
			return "data: {\"secret\":\"" + canary + "\"}\n\n"
		}},
		{"empty body", func(string) string {
			return ""
		}},
		{"non-object JSON root", func(string) string {
			return `["` + canary + `"]`
		}},
		{"oversized HTTP 200 body", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"canary":"` + canary + `","pad":"` + strings.Repeat("x", maxReplyBytes) + `"}}`
		}},
		{"trailing JSON tokens", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"secret":"` + canary + `"}}{}`
		}},
		{"invalid UTF-8 in result", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"secret":"` + canary + "\xff" + `"}}`
		}},
		{"error zero-decimal code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001.0,"message":"` + canary + `"}}`
		}},
		{"error exponent code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":1e2,"message":"` + canary + `"}}`
		}},
		{"error int64-overflow code", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":9223372036854775808,"message":"` + canary + `"}}`
		}},
		{"duplicate keys nested in result", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"result":{"secret":"a","secret":"` + canary + `"}}`
		}},
		{"case-variant Result key", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"Result":{"secret":"` + canary + `"}}`
		}},
		{"case-variant Error key", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"Error":{"code":-32001,"message":"` + canary + `"}}`
		}},
		{"case-variant Code key", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"Code":-32001,"message":"` + canary + `"}}`
		}},
		{"case-variant Message key", func(id string) string {
			return `{"jsonrpc":"2.0","id":` + id + `,"error":{"code":-32001,"Message":"` + canary + `"}}`
		}},
	}

	t.Run("SendMessage maps uncorrelated or malformed 200 replies to 409", func(t *testing.T) {
		for _, tc := range badReplies {
			t.Run(tc.name, func(t *testing.T) {
				h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
					var upstream rpcRequest
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.body(string(upstream.ID)))
				})
				w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, "SendMessage"))
				assert.Equal(t, http.StatusConflict, w.Code)
				assert.Equal(t, "Conflict\n", w.Body.String())
				assert.NotContains(t, w.Body.String(), canary)
			})
		}
	})

	t.Run("non-SendMessage methods map uncorrelated, malformed, and oversized 200 replies to 502", func(t *testing.T) {
		subset := []struct {
			name string
			body func(string) string
		}{
			badReplies[0],  // mismatched string id
			badReplies[7],  // both result and error
			badReplies[26], // invalid JSON
			badReplies[30], // oversized HTTP 200 body
		}
		for _, method := range []string{"GetTask", "ListTasks", "CancelTask"} {
			for _, tc := range subset {
				t.Run(method+"/"+tc.name, func(t *testing.T) {
					h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
						var upstream rpcRequest
						if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, tc.body(string(upstream.ID)))
					})
					w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, method))
					assert.Equal(t, http.StatusBadGateway, w.Code)
					assert.Equal(t, "Bad Gateway\n", w.Body.String())
					assert.NotContains(t, w.Body.String(), canary)
				})
			}
		}
	})

	t.Run("truncated HTTP 200 body maps to 409 for SendMessage and 502 for reads", func(t *testing.T) {
		for _, tc := range []struct {
			method   string
			wantCode int
			wantBody string
		}{
			{"SendMessage", http.StatusConflict, "Conflict\n"},
			{"GetTask", http.StatusBadGateway, "Bad Gateway\n"},
			{"ListTasks", http.StatusBadGateway, "Bad Gateway\n"},
			{"CancelTask", http.StatusBadGateway, "Bad Gateway\n"},
		} {
			t.Run(tc.method, func(t *testing.T) {
				client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(errReader{err: errors.New("stream reset: " + canary)}),
					}, nil
				})}
				h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
				require.NoError(t, err)
				w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, tc.method))
				assert.Equal(t, tc.wantCode, w.Code)
				assert.Equal(t, tc.wantBody, w.Body.String())
				assert.NotContains(t, w.Body.String(), canary)
			})
		}
	})

	t.Run("SendMessage transport errors, deadlines, and non-200 statuses keep existing mapping", func(t *testing.T) {
		t.Run("transport error", func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("connection refused: " + canary)
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, "SendMessage"))
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.NotContains(t, w.Body.String(), canary)
		})
		t.Run("deadline exceeded", func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
			require.NoError(t, err)
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			defer cancel()
			r := fixtureRequest(http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, "SendMessage")).WithContext(ctx)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assert.Equal(t, http.StatusGatewayTimeout, w.Code)
		})
		t.Run("post-200 body read deadline", func(t *testing.T) {
			for _, tc := range []struct {
				method   string
				wantCode int
				wantBody string
			}{
				{"SendMessage", http.StatusConflict, "Conflict\n"},
				{"GetTask", http.StatusGatewayTimeout, "Gateway Timeout\n"},
			} {
				t.Run(tc.method, func(t *testing.T) {
					// The deadline fires from the first body read, never on a timer, so a slow machine
					// cannot expire it before the filter has sent the request.
					ctx, expire := newLateDeadlineContext(t)
					client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(deadlineReader{ctx: r.Context(), before: expire}),
						}, nil
					})}
					h, err := New(fixtureConfig(), fixtureReview, "http://controller.fixture.test", client)
					require.NoError(t, err)
					r := fixtureRequest(http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, tc.method)).WithContext(ctx)
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					assert.Equal(t, tc.wantCode, w.Code)
					assert.Equal(t, tc.wantBody, w.Body.String())
				})
			}
		})
		t.Run("rewritten reply exceeding maxReplyBytes is rejected", func(t *testing.T) {
			longCallerID := `"` + strings.Repeat("i", 128) + `"`
			for _, tc := range []struct {
				name     string
				method   string
				extra    int
				wantCode int
				wantBody string
			}{
				{"SendMessage overflows after ID rewrite", "SendMessage", 1, http.StatusConflict, "Conflict\n"},
				{"ListTasks overflows after ID rewrite", "ListTasks", 1, http.StatusBadGateway, "Bad Gateway\n"},
				{"SendMessage fits maxReplyBytes exactly", "SendMessage", 0, http.StatusOK, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
						var upstream rpcRequest
						if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
							return
						}
						// Size the upstream reply so the rewritten envelope is maxReplyBytes + tc.extra bytes
						// while the upstream reply itself stays within maxReplyBytes.
						baseRewritten := `{"jsonrpc":"2.0","id":` + longCallerID + `,"result":{"c":"` + canary + `","p":""}}`
						padLen := maxReplyBytes - len(baseRewritten) + tc.extra
						reply := `{"jsonrpc":"2.0","id":` + string(upstream.ID) + `,"result":{"c":"` + canary + `","p":"` + strings.Repeat("x", padLen) + `"}}`
						assert.LessOrEqual(t, len(reply), maxReplyBytes)
						writeJSONBytes(w, []byte(reply))
					})
					w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(longCallerID, tc.method))
					assert.Equal(t, tc.wantCode, w.Code)
					if tc.wantCode == http.StatusOK {
						assert.Len(t, w.Body.Bytes(), maxReplyBytes)
					} else {
						assert.Equal(t, tc.wantBody, w.Body.String())
						assert.NotContains(t, w.Body.String(), canary)
					}
				})
			}
		})
		for _, tc := range []struct {
			upstream int
			want     int
		}{
			{http.StatusBadRequest, http.StatusBadRequest},
			{http.StatusUnauthorized, http.StatusUnauthorized},
			{http.StatusForbidden, http.StatusForbidden},
			{http.StatusNotFound, http.StatusNotFound},
			{http.StatusInternalServerError, http.StatusBadGateway},
			{http.StatusServiceUnavailable, http.StatusBadGateway},
		} {
			t.Run(strconv.Itoa(tc.upstream), func(t *testing.T) {
				h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.upstream)
					_, _ = io.WriteString(w, canary)
				})
				w := request(t, h, http.MethodPost, testRoute, testTokenA, a2aMethodBody(`"call-1"`, "SendMessage"))
				assert.Equal(t, tc.want, w.Code)
				assert.NotContains(t, w.Body.String(), canary)
			})
		}
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// deadlineReader blocks until ctx ends. before, when set, runs on every Read first; a test uses it
// to trigger the context's end only once the code under test has reached the body read.
type deadlineReader struct {
	ctx    context.Context
	before func()
}

func (r deadlineReader) Read([]byte) (int, error) {
	if r.before != nil {
		r.before()
	}
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestA2AReservesDDMMessageIDNamespace(t *testing.T) {
	t.Run("rejects reserved ddm- messageId before ownership lookup or send", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			messageID string
			extra     string
		}{
			{"fresh ddm-1", "ddm-1", ""},
			{"fresh bare prefix", "ddm-", ""},
			{"fresh ddm-abc_123", "ddm-abc_123", ""},
			{"continuation with taskId", "ddm-follow", `,"taskId":"task-a"`},
			{"continuation with contextId", "ddm-follow", `,"contextId":"context-a"`},
			{"continuation with taskId and contextId", "ddm-follow", `,"taskId":"task-a","contextId":"context-a"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				h := fixtureFilter(t, fixtureReview, func(http.ResponseWriter, *http.Request) {
					calls.Add(1)
				})
				body := `{"jsonrpc":"2.0","id":"call-1","method":"SendMessage","params":{"message":{"messageId":"` + tc.messageID + `","role":"ROLE_USER","parts":[{"text":"hello"}]` + tc.extra + `}}}`
				w := request(t, h, http.MethodPost, testRoute, testTokenA, body)
				assert.Equal(t, http.StatusOK, w.Code)
				assert.JSONEq(t, `{"jsonrpc":"2.0","id":"call-1","error":{"code":-32602,"message":"Invalid params"}}`, w.Body.String())
				assert.Zero(t, calls.Load(), "reserved ddm- messageId must be rejected before any controller call")
			})
		}
	})

	t.Run("allows non-reserved messageIds and ddm- non-message IDs", func(t *testing.T) {
		for _, msgID := range []string{"ddm", "xddm-1", "msg-ddm-1", "DDM-1"} {
			t.Run("SendMessage messageId="+msgID, func(t *testing.T) {
				var calls atomic.Int32
				h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var upstream rpcRequest
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
						return
					}
					writeResult(w, upstream.ID, map[string]any{"id": "task-1"})
				})
				body := `{"jsonrpc":"2.0","id":"call-1","method":"SendMessage","params":{"message":{"messageId":"` + msgID + `","role":"ROLE_USER","parts":[{"text":"hello"}]}}}`
				w := request(t, h, http.MethodPost, testRoute, testTokenA, body)
				assert.Equal(t, http.StatusOK, w.Code)
				assert.JSONEq(t, `{"jsonrpc":"2.0","id":"call-1","result":{"id":"task-1"}}`, w.Body.String())
				assert.Equal(t, int32(1), calls.Load())
			})
		}

		for _, tc := range []struct {
			name      string
			method    string
			params    string
			wantCalls []string
		}{
			{"GetTask with ddm- id", "GetTask", `{"id":"ddm-task-1"}`, []string{"GetTask"}},
			{"CancelTask with ddm- id", "CancelTask", `{"id":"ddm-task-1"}`, []string{"CancelTask"}},
			{"ListTasks with ddm- contextId", "ListTasks", `{"contextId":"ddm-ctx-1"}`, []string{"ListTasks"}},
			{
				"continuation SendMessage with ddm- taskId and contextId",
				"SendMessage",
				`{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"follow up"}],"taskId":"ddm-task-1","contextId":"ddm-ctx-1"}}`,
				[]string{"GetTask", "SendMessage"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var methods []string
				h := fixtureFilter(t, fixtureReview, func(w http.ResponseWriter, r *http.Request) {
					var upstream rpcRequest
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream)) {
						return
					}
					mu.Lock()
					methods = append(methods, upstream.Method)
					mu.Unlock()
					if upstream.Method == "GetTask" {
						writeResult(w, upstream.ID, map[string]any{"id": "ddm-task-1", "contextId": "ddm-ctx-1"})
						return
					}
					writeResult(w, upstream.ID, map[string]any{"id": "ddm-task-1"})
				})
				body := `{"jsonrpc":"2.0","id":"call-1","method":"` + tc.method + `","params":` + tc.params + `}`
				w := request(t, h, http.MethodPost, testRoute, testTokenA, body)
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Contains(t, w.Body.String(), `"result"`)
				assert.Equal(t, tc.wantCalls, methods)
			})
		}
	})
}

func TestA2ARequest(t *testing.T) {
	const controllerOrigin = "http://controller.fixture.test:8083"
	const controllerHost = "controller.fixture.test:8083"

	newTestFilter := func(t *testing.T, origin string, rt roundTripFunc) *filter {
		t.Helper()
		h, err := New(fixtureConfig(), fixtureReview, origin, &http.Client{Transport: rt})
		require.NoError(t, err)
		f, ok := h.(*filter)
		require.True(t, ok)
		return f
	}

	t.Run("dispatches allowlisted endpoints", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			origin          string
			method          string
			path            string
			body            []byte
			wantHost        string
			wantURL         string
			wantContentType string
		}{
			{
				name:            "allowlisted POST A2A path",
				origin:          controllerOrigin,
				method:          http.MethodPost,
				path:            testRoute,
				body:            []byte(`{"jsonrpc":"2.0","id":"1","method":"GetTask","params":{"id":"t1"}}`),
				wantHost:        controllerHost,
				wantURL:         controllerOrigin + testRoute,
				wantContentType: "application/json",
			},
			{
				name:     "allowlisted GET agent-card path",
				origin:   controllerOrigin,
				method:   http.MethodGet,
				path:     testRoute + cardSuffix,
				body:     nil,
				wantHost: controllerHost,
				wantURL:  controllerOrigin + testRoute + cardSuffix,
			},
			{
				name:            "IPv6 literal origin",
				origin:          "http://[::1]:8083",
				method:          http.MethodPost,
				path:            testRoute,
				body:            []byte(`{"jsonrpc":"2.0","id":"1","method":"GetTask","params":{"id":"t1"}}`),
				wantHost:        "[::1]:8083",
				wantURL:         "http://[::1]:8083" + testRoute,
				wantContentType: "application/json",
			},
			{
				name:     "trailing-colon origin strips empty port",
				origin:   "http://controller.fixture.test:",
				method:   http.MethodGet,
				path:     testRoute + cardSuffix,
				body:     nil,
				wantHost: "controller.fixture.test",
				wantURL:  "http://controller.fixture.test" + testRoute + cardSuffix,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				var captured *http.Request
				var capturedBody []byte
				f := newTestFilter(t, tc.origin, func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					captured = r
					var err error
					capturedBody, err = io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					}, nil
				})

				assert.Equal(t, tc.wantHost, f.origin.Host)
				reply, status, err := f.a2aRequest(t.Context(), "test", tc.method, tc.path, testTokenA, tc.body)
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, status)
				assert.Equal(t, `{"ok":true}`, string(reply))
				assert.Equal(t, int32(1), calls.Load())
				require.NotNil(t, captured)
				assert.Equal(t, tc.method, captured.Method)
				assert.Equal(t, "HTTP/1.1", captured.Proto)
				assert.Equal(t, 1, captured.ProtoMajor)
				assert.Equal(t, 1, captured.ProtoMinor)
				assert.Equal(t, tc.wantURL, captured.URL.String())
				assert.Equal(t, tc.wantHost, captured.URL.Host)
				assert.Equal(t, tc.wantHost, captured.Host)
				assert.Equal(t, int64(len(tc.body)), captured.ContentLength)
				assert.Equal(t, "Bearer "+testTokenA, captured.Header.Get("Authorization"))
				assert.Equal(t, "application/json", captured.Header.Get("Accept"))
				assert.Equal(t, a2aVersion, captured.Header.Get("A2A-Version"))
				if tc.wantContentType != "" {
					assert.Equal(t, tc.wantContentType, captured.Header.Get("Content-Type"))
				} else {
					assert.Empty(t, captured.Header.Values("Content-Type"))
				}
				require.NotNil(t, captured.GetBody)
				replayBody, err := captured.GetBody()
				require.NoError(t, err)
				defer func() { _ = replayBody.Close() }()
				gotReplay, err := io.ReadAll(replayBody)
				require.NoError(t, err)
				if len(tc.body) > 0 {
					assert.Equal(t, tc.body, capturedBody)
					assert.Equal(t, tc.body, gotReplay)
				} else {
					assert.Equal(t, http.NoBody, captured.Body)
					assert.Equal(t, http.NoBody, replayBody)
					assert.Empty(t, capturedBody)
					assert.Empty(t, gotReplay)
				}
			})
		}
	})

	t.Run("rejects unallowlisted endpoints, invalid methods, GET bodies, and nil context without upstream calls", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			nilCtx bool
			method string
			path   string
			body   []byte
		}{
			{"unallowlisted agent path", false, http.MethodPost, "/agents/kagent/other", []byte("{}")},
			{"gRPC-Web admin path", false, http.MethodPost, "/kagent.api.v1.SessionService/ListSessions", []byte("{}")},
			{"traversal path", false, http.MethodPost, "/agents/kagent/review/../other", []byte("{}")},
			{"query string path", false, http.MethodPost, "/agents/kagent/review?x=1", []byte("{}")},
			{"disallowed HTTP method", false, http.MethodDelete, testRoute, []byte("{}")},
			{"GET on A2A RPC path", false, http.MethodGet, testRoute, nil},
			{"POST on agent-card path", false, http.MethodPost, testRoute + cardSuffix, []byte("{}")},
			{"GET on agent-card path with non-empty body", false, http.MethodGet, testRoute + cardSuffix, []byte("{}")},
			{"nil context", true, http.MethodPost, testRoute, []byte("{}")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				f := newTestFilter(t, controllerOrigin, func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       http.NoBody,
					}, nil
				})

				ctx := t.Context()
				if tc.nilCtx {
					var empty context.Context
					ctx = empty
				}
				reply, status, err := f.a2aRequest(ctx, "test", tc.method, tc.path, testTokenA, tc.body)
				assert.Nil(t, reply)
				assert.Zero(t, status)
				require.ErrorIs(t, err, errBackend)
				assert.Zero(t, calls.Load())
			})
		}
	})

	t.Run("per-request URL value copy prevents endpoint map mutation", func(t *testing.T) {
		var seenURLs []string
		var seenHosts []string
		f := newTestFilter(t, controllerOrigin, func(r *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, r.URL.String())
			seenHosts = append(seenHosts, r.Host)
			if len(seenURLs) == 1 {
				r.URL.Path = "/agents/kagent/mutated"
				r.URL.Host = "mutated.example.test"
				r.URL.RawQuery = "tampered=1"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{}`)),
			}, nil
		})

		wantURL := controllerOrigin + testRoute + cardSuffix
		for range 2 {
			reply, status, err := f.a2aRequest(t.Context(), "test", http.MethodGet, testRoute+cardSuffix, testTokenA, nil)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, `{}`, string(reply))
		}
		assert.Equal(t, []string{wantURL, wantURL}, seenURLs)
		assert.Equal(t, []string{controllerHost, controllerHost}, seenHosts)
		stored := f.endpoints[endpointKey{method: http.MethodGet, path: testRoute + cardSuffix}]
		assert.Equal(t, wantURL, stored.String())
	})
}

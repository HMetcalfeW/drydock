package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
		writeJSONBytes(w, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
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
		if string(upstream.ID) == ownershipCheckID {
			// The filter proves ownership of the continued task before it forwards the SendMessage.
			assert.Equal(t, "GetTask", upstream.Method)
			if r.Header.Get("Authorization") == "Bearer "+testTokenA {
				writeJSONBytes(w, []byte(`{"jsonrpc":"2.0","id":"drydock-ownership-check","result":{"id":"task-1","contextId":"session-1"}}`))
				return
			}
			writeRPCError(w, upstream.ID, -32001, "Task not found")
			return
		}
		assert.Equal(t, `"call-1"`, string(upstream.ID))
		if r.Header.Get("Authorization") == "Bearer "+testTokenB {
			writeRPCError(w, upstream.ID, -32001, "Task not found")
			return
		}
		assert.Equal(t, "Bearer "+testTokenA, r.Header.Get("Authorization"))
		writeJSONBytes(w, []byte(`{"jsonrpc":"2.0","id":"call-1","result":{"id":"task-1"}}`))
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

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

func fixtureEnvAndMount(t *testing.T) (map[string]string, string) {
	t.Helper()
	config := map[string]string{
		"KUBERNETES_SERVICE_HOST":  "192.0.2.2",
		"KUBERNETES_SERVICE_PORT":  "443",
		"DRYDOCK_GATEWAY_HOSTNAME": "reviews.example.test",
		"DRYDOCK_ALLOWED_SUBJECTS": "system:serviceaccount:kagent:fixture-a",
		"DRYDOCK_ALLOWED_AGENTS":   "review,sample",
	}
	// The audience is a public Kubernetes authentication parameter.
	config["DRYDOCK_TOKEN_AUDIENCE"] = "kagent-invocation"
	mount := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	parent := &x509.Certificate{IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, parent, parent, &key.PublicKey, key)
	require.NoError(t, err)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), ca, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "token"), []byte("initial-fixture"), 0o600))
	return config, mount
}

// newHandler is newFilter without the sweeper, for the tests that exercise the handler alone.
func newHandler(getenv func(string) string, mount string) (http.Handler, func(), error) {
	handler, _, cleanup, err := newFilter(getenv, mount, nil)
	return handler, cleanup, err
}

func testHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func doGET(t *testing.T, client *http.Client, rawURL string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, string(body)
}

type faultListener struct {
	net.Listener
	mu        sync.Mutex
	injectErr error
	closeOnce sync.Once
	closeErr  error
}

func (l *faultListener) Close() error {
	l.closeOnce.Do(func() {
		l.closeErr = l.Listener.Close()
	})
	return l.closeErr
}

func (l *faultListener) Fail(err error) {
	l.mu.Lock()
	l.injectErr = err
	l.mu.Unlock()
	_ = l.Close()
}

func (l *faultListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		l.mu.Lock()
		injected := l.injectErr
		l.mu.Unlock()
		if injected != nil {
			return nil, injected
		}
		return nil, err
	}
	return conn, nil
}

type closeTrackingListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *closeTrackingListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

type closeHookConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *closeHookConn) Close() error {
	c.once.Do(c.onClose)
	return c.Conn.Close()
}

type connWrapListener struct {
	net.Listener
	onConnClose func()
}

func (l *connWrapListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &closeHookConn{Conn: conn, onClose: l.onConnClose}, nil
}

func TestInClusterHandler(t *testing.T) {
	t.Parallel()
	config, mount := fixtureEnvAndMount(t)
	getenv := func(key string) string { return config[key] }
	credential := filepath.Join(mount, "token")

	h, cleanup, err := newHandler(getenv, mount)
	require.NoError(t, err)
	defer cleanup()
	probe := httptest.NewRecorder()
	h.ServeHTTP(probe, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusNoContent, probe.Code)
	config["DRYDOCK_GATEWAY_HOSTNAME"] = "localhost"
	config["DRYDOCK_GATEWAY_PUBLIC_PORT"] = "18443"
	_, cleanup2, err := newHandler(getenv, mount)
	require.NoError(t, err)
	defer cleanup2()
	for _, port := range []string{"0", "65536", "-1", "invalid"} {
		config["DRYDOCK_GATEWAY_PUBLIC_PORT"] = port
		_, _, err = newHandler(getenv, mount)
		require.ErrorContains(t, err, "orchestration public port")
	}
	delete(config, "DRYDOCK_GATEWAY_PUBLIC_PORT")

	config["DRYDOCK_GATEWAY_HOSTNAME"] = "*.invalid"
	_, _, err = newHandler(getenv, mount)
	require.ErrorContains(t, err, "hostname")
	config["DRYDOCK_GATEWAY_HOSTNAME"] = "reviews.example.test"

	require.NoError(t, os.WriteFile(credential, []byte(" rotated-fixture\n"), 0o600))
	token, err := mountedCredential(mount)
	require.NoError(t, err)
	assert.Equal(t, "rotated-fixture", token)

	require.NoError(t, os.WriteFile(credential, []byte(strings.Repeat("x", 8193)), 0o600))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
	request.Header.Set("Authorization", "Bearer caller-fixture")
	reply := httptest.NewRecorder()
	h.ServeHTTP(reply, request)
	assert.Equal(t, http.StatusServiceUnavailable, reply.Code)
	delete(config, "KUBERNETES_SERVICE_PORT")
	_, _, err = newHandler(getenv, mount)
	require.ErrorContains(t, err, "Kubernetes service address")
	config["KUBERNETES_SERVICE_PORT"] = "443"
	_, _, err = newHandler(getenv, filepath.Join(t.TempDir(), "missing"))
	require.ErrorContains(t, err, "Kubernetes service CA")
	_, _, err = newHandler(getenv, t.TempDir())
	require.ErrorContains(t, err, "Kubernetes service CA")
	_, _, err = newHandler(getenv, mount)
	require.ErrorContains(t, err, "TokenReview credential")
}

func TestDecisionsEnvironment(t *testing.T) {
	const url = "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions"
	mount := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	parent := &x509.Certificate{IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, parent, parent, &key.PublicKey, key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "token"), []byte("initial-fixture"), 0o600))

	for _, tc := range []struct {
		name, model, url string
		wantErr          string
	}{
		{"neither", "", "", ""},
		{"both", "jev-1-14", url, ""},
		{"model only", "jev-1-14", "", "set together"},
		{"URL only", "", url, "set together"},
		{"bad model", "Jev_1", url, "DNS label"},
		{"bad URL", "jev-1-14", "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1/decisions", "decisions URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]string{
				"KUBERNETES_SERVICE_HOST": "192.0.2.2", "KUBERNETES_SERVICE_PORT": "443",
				"DRYDOCK_GATEWAY_HOSTNAME": "reviews.example.test",
				"DRYDOCK_ALLOWED_SUBJECTS": "system:serviceaccount:kagent:fixture-a",
				"DRYDOCK_ALLOWED_AGENTS":   "review,sample",
				"DRYDOCK_DECISIONS_MODEL":  tc.model,
				"DRYDOCK_DECISIONS_URL":    tc.url,
			}
			// The audience is a public Kubernetes authentication parameter.
			config["DRYDOCK_TOKEN_AUDIENCE"] = "kagent-invocation"
			h, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, h)
				assert.Nil(t, cleanup)
				return
			}
			require.NoError(t, err)
			defer cleanup()
			assert.NotNil(t, h)
		})
	}
}

func TestAgentDescriptionsEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      map[string]string
		wantErr   bool
	}{
		{"unset", "", nil, false},
		{"object", `{"review":"Reviews a patch."}`, map[string]string{"review": "Reviews a patch."}, false},
		{"empty object", `{}`, map[string]string{}, false},
		{"bad JSON", `{"review":`, nil, true},
		{"array", `["review"]`, nil, true},
		{"non-string value", `{"review":1}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := agentDescriptions(tc.raw)
			if tc.wantErr {
				require.ErrorContains(t, err, "DRYDOCK_AGENT_DESCRIPTIONS")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAgentDescriptionsReachNew(t *testing.T) {
	mount := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	parent := &x509.Certificate{IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, parent, parent, &key.PublicKey, key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(mount, "token"), []byte("initial-fixture"), 0o600))
	for _, tc := range []struct{ name, raw, wantErr string }{
		{"valid without decisions", `{"review":"Reviews a patch."}`, ""},
		{"unknown agent", `{"ghost":"x"}`, `"ghost"`},
		{"bad JSON", `nope`, "DRYDOCK_AGENT_DESCRIPTIONS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]string{
				"KUBERNETES_SERVICE_HOST": "192.0.2.2", "KUBERNETES_SERVICE_PORT": "443",
				"DRYDOCK_GATEWAY_HOSTNAME":   "reviews.example.test",
				"DRYDOCK_ALLOWED_SUBJECTS":   "system:serviceaccount:kagent:fixture-a",
				"DRYDOCK_ALLOWED_AGENTS":     "review,sample",
				"DRYDOCK_AGENT_DESCRIPTIONS": tc.raw,
			}
			// The audience is a public Kubernetes authentication parameter.
			config["DRYDOCK_TOKEN_AUDIENCE"] = "kagent-invocation"
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

func TestAgentDefinitionsEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw string
		want      map[string]orchestration.Definition
		wantErr   bool
	}{
		{"unset means none", "", nil, false},
		{"one definition", `{"sample":{"model":"claude-sonnet-5-5","provider":"mock"}}`,
			map[string]orchestration.Definition{"sample": {Model: "claude-sonnet-5-5", Provider: "mock"}}, false},
		{"the chart's own shape", `{"review":{"model":"claude-opus-5-6","provider":"mock"},"sample":{"model":"claude-opus-5-6","provider":"openrouter"}}`,
			map[string]orchestration.Definition{
				"review": {Model: "claude-opus-5-6", Provider: "mock"}, "sample": {Model: "claude-opus-5-6", Provider: "openrouter"},
			}, false},
		{"every provider type", `{"a":{"model":"m","provider":"anthropic"},"b":{"model":"m","provider":"bedrock"},"c":{"model":"m","provider":"selfhosted"}}`,
			map[string]orchestration.Definition{
				"a": {Model: "m", Provider: "anthropic"}, "b": {Model: "m", Provider: "bedrock"}, "c": {Model: "m", Provider: "selfhosted"},
			}, false},
		{"bad JSON", `{"sample":`, nil, true},
		{"not an object", `["sample"]`, nil, true},
		{"null", `null`, nil, true},
		{"a string value", `{"sample":"claude-sonnet-5-5"}`, nil, true},
		{"a null value", `{"sample":null}`, nil, true},
		{"an unknown field", `{"sample":{"model":"m","provider":"mock","region":"x"}}`, nil, true},
		{"a duplicate agent", `{"sample":{"model":"m","provider":"mock"},"sample":{"model":"n","provider":"mock"}}`, nil, true},
		{"a duplicate field", `{"sample":{"model":"m","model":"n","provider":"mock"}}`, nil, true},
		{"an empty name", `{"":{"model":"m","provider":"mock"}}`, nil, true},
		{"no model", `{"sample":{"provider":"mock"}}`, nil, true},
		{"an empty model", `{"sample":{"model":"","provider":"mock"}}`, nil, true},
		{"no provider", `{"sample":{"model":"m"}}`, nil, true},
		{"an unknown provider type", `{"sample":{"model":"m","provider":"ollama"}}`, nil, true},
		{"a self-hosted type spelled another way", `{"sample":{"model":"m","provider":"self-hosted"}}`, nil, true},
		{"a self-hosted type in capitals", `{"sample":{"model":"m","provider":"SelfHosted"}}`, nil, true},
		{"a model that is not a key", `{"sample":{"model":"a/b","provider":"mock"}}`, nil, true},
		{"trailing data", `{"sample":{"model":"m","provider":"mock"}} {}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := agentDefinitions(tc.raw)
			if tc.wantErr {
				require.ErrorContains(t, err, "DRYDOCK_AGENT_DEFINITIONS")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAgentDefinitionsReachNew(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, raw, wantErr string }{
		{"unset", "", ""},
		{"an allowed agent", `{"sample":{"model":"m","provider":"mock"}}`, ""},
		{"an allowed agent on a self-hosted model", `{"sample":{"model":"local-coder","provider":"selfhosted"}}`, ""},
		{"an agent that is not allowed", `{"ghost":{"model":"m","provider":"mock"}}`, `"ghost"`},
		{"bad JSON", `nope`, "DRYDOCK_AGENT_DEFINITIONS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_AGENT_DEFINITIONS"] = tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

func TestPrivateRepositoriesEnvironment(t *testing.T) {
	t.Parallel()
	const url, stored = "https://github.com/example-org/private-repo", "github-read-example"
	for _, tc := range []struct {
		name, raw string
		want      map[string]string
		wantErr   bool
	}{
		{"unset means none", "", nil, false},
		{"the chart's own shape", `{"` + url + `":"` + stored + `"}`, map[string]string{url: stored}, false},
		{"an empty object", `{}`, map[string]string{}, false},
		{"bad JSON", `{"` + url + `":"` + stored + `"`, nil, true},
		{"not an object", `["` + url + `"]`, nil, true},
		{"a string", `"` + stored + `"`, nil, true},
		{"null", `null`, nil, true},
		{"an object as a value", `{"` + url + `":{"secretName":"` + stored + `"}}`, nil, true},
		{"a number as a value", `{"` + url + `":1}`, nil, true},
		{"a repeated URL", `{"` + url + `":"` + stored + `","` + url + `":"` + stored + `"}`, nil, true},
		{"trailing data", `{"` + url + `":"` + stored + `"} {}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := privateRepositories(tc.raw)
			if tc.wantErr {
				require.ErrorContains(t, err, "DRYDOCK_PRIVATE_REPOSITORIES")
				assert.NotContains(t, err.Error(), stored)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPrivateRepositoriesReachNew(t *testing.T) {
	t.Parallel()
	const url, stored = "https://github.com/example-org/private-repo", "github-read-example"
	for _, tc := range []struct{ name, raw, wantErr string }{
		{"unset", "", ""},
		{"a listed repository", `{"` + url + `":"` + stored + `"}`, ""},
		{"a URL that is not canonical", `{"` + url + `.git":"` + stored + `"}`, "private repository"},
		{"a bad Secret name", `{"` + url + `":"Secret_Name"}`, "private repository"},
		{"bad JSON", stored, "DRYDOCK_PRIVATE_REPOSITORIES"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_PRIVATE_REPOSITORIES"] = tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NotContains(t, err.Error(), stored)
				assert.NotContains(t, err.Error(), "Secret_Name")
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

func TestWorkspaceAgentsEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw string
		want      []string
		wantErr   bool
	}{
		{"unset means none", "", nil, false},
		{"the chart's own shape", `["general-fast","sample"]`, []string{"general-fast", "sample"}, false},
		{"an empty list", `[]`, []string{}, false},
		{"bad JSON", `["sample"`, nil, true},
		{"not a list", `{"sample":true}`, nil, true},
		{"a string", `"sample"`, nil, true},
		{"null", `null`, nil, true},
		{"a number in the list", `["sample",1]`, nil, true},
		{"a null in the list", `["sample",null]`, nil, true},
		{"an empty name", `[""]`, nil, true},
		{"a duplicate name", `["sample","review","sample"]`, nil, true},
		{"a comma separated value", `sample,review`, nil, true},
		{"trailing data", `["sample"] []`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := workspaceAgents(tc.raw)
			if tc.wantErr {
				require.ErrorContains(t, err, "DRYDOCK_WORKSPACE_AGENTS")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWorkspaceAgentsReachNew(t *testing.T) {
	t.Parallel()
	const definitions = `{"sample":{"model":"m","provider":"mock"}}`
	for _, tc := range []struct{ name, definitions, raw, wantErr string }{
		{"unset", definitions, "", ""},
		{"unset with no definitions", "", "", ""},
		{"a declared agent", definitions, `["sample"]`, ""},
		{"an agent with no definition", definitions, `["ghost"]`, `"ghost"`},
		{"no definitions at all", "", `["sample"]`, `"sample"`},
		{"bad JSON", definitions, `nope`, "DRYDOCK_WORKSPACE_AGENTS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_AGENT_DEFINITIONS"], config["DRYDOCK_WORKSPACE_AGENTS"] = tc.definitions, tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

func TestBuildAgentsEnvironment(t *testing.T) {
	t.Parallel()
	const (
		definitions = `{"sample":{"model":"m","provider":"mock"},"review":{"model":"m","provider":"mock"}}`
		notAList    = "DRYDOCK_BUILD_AGENTS is not a JSON list of agent names"
		repeated    = "DRYDOCK_BUILD_AGENTS holds an empty or repeated name"
		noWorkspace = "DRYDOCK_BUILD_AGENTS names an agent that takes no workspace"
	)
	for _, tc := range []struct{ name, workspace, raw, wantErr string }{
		{"absent", `["sample"]`, "", ""},
		{"an empty list", `["sample"]`, `[]`, ""},
		{"an agent that takes a workspace", `["sample"]`, `["sample"]`, ""},
		{"bad JSON", `["sample"]`, `["sample"`, notAList},
		{"not a list", `["sample"]`, `{"sample":true}`, notAList},
		{"null", `["sample"]`, `null`, notAList},
		{"a number in the list", `["sample"]`, `[1]`, notAList},
		{"trailing data", `["sample"]`, `["sample"] []`, notAList},
		{"an empty name", `["sample"]`, `[""]`, repeated},
		{"a repeated name", `["sample"]`, `["sample","sample"]`, repeated},
		{"an agent that takes no workspace", `["sample"]`, `["review"]`, noWorkspace},
		{"the second takes no workspace", `["sample"]`, `["sample","review"]`, noWorkspace},
		{"no agent takes a workspace", "", `["sample"]`, noWorkspace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_AGENT_DEFINITIONS"], config["DRYDOCK_WORKSPACE_AGENTS"] = definitions, tc.workspace
			config["DRYDOCK_BUILD_AGENTS"] = tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

type fixtureBearer struct{}

func (fixtureBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer fixture")
	return http.DefaultTransport.RoundTrip(r)
}

// The filter that reads the variable refuses a build agent's request that names no repository, and prepares
// the same request of an agent that is not one.
func TestBuildAgentsReachNew(t *testing.T) {
	t.Parallel()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":{"authenticated":true,"audiences":["kagent-invocation"],`+
			`"user":{"username":"system:serviceaccount:kagent:fixture-a","uid":"fixture-uid"}}}`)
	}))
	t.Cleanup(api.Close)
	config, mount := fixtureEnvAndMount(t)
	host, port, err := net.SplitHostPort(strings.TrimPrefix(api.URL, "https://"))
	require.NoError(t, err)
	config["KUBERNETES_SERVICE_HOST"], config["KUBERNETES_SERVICE_PORT"] = host, port
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), caPEM, 0o600))
	config["DRYDOCK_AGENT_DEFINITIONS"] = `{"sample":{"model":"m","provider":"mock"},"review":{"model":"m","provider":"mock"}}`
	config["DRYDOCK_WORKSPACE_AGENTS"], config["DRYDOCK_BUILD_AGENTS"] = `["sample","review"]`, `["sample"]`
	handler, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	edge := httptest.NewServer(handler)
	t.Cleanup(edge.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1.0"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{
			Endpoint: edge.URL + "/mcp", HTTPClient: &http.Client{Transport: fixtureBearer{}, Timeout: 10 * time.Second},
			MaxRetries: -1, DisableStandaloneSSE: true,
		}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	for _, tc := range []struct{ name, agent, refusal string }{
		{"the build agent", "sample", "this agent builds a repository: pass workspace with a url and a commit"},
		{"another agent", "review", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "prepare_invoke", Arguments: map[string]any{
				"agent": map[string]any{"namespace": "kagent", "name": tc.agent}, "message": "build it",
			}})
			require.NoError(t, err)
			require.Equal(t, tc.refusal != "", res.IsError, "%+v", res)
			if tc.refusal != "" {
				require.Len(t, res.Content, 1)
				text, ok := res.Content[0].(*mcp.TextContent)
				require.True(t, ok)
				assert.Equal(t, tc.refusal, text.Text)
			}
		})
	}
}

func TestAgentEffortsEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw string
		want      map[string]orchestration.AgentEfforts
		wantErr   bool
	}{
		{"unset means none", "", nil, false},
		{"the chart's own shape", `{"review":{"allowed":["high"]},"sample":{"default":"xhigh","allowed":["high","max"]}}`,
			map[string]orchestration.AgentEfforts{
				"review": {Allowed: []string{"high"}}, "sample": {Default: "xhigh", Allowed: []string{"high", "max"}},
			}, false},
		{"bad JSON", `{"sample":`, nil, true},
		{"not an object", `["sample"]`, nil, true},
		{"null", `null`, nil, true},
		{"a list value", `{"sample":["high"]}`, nil, true},
		{"an unknown field", `{"sample":{"allowed":["high"],"models":["m"]}}`, nil, true},
		{"a duplicate agent", `{"sample":{"allowed":["high"]},"sample":{"allowed":["max"]}}`, nil, true},
		{"a level that is not a string", `{"sample":{"allowed":[1]}}`, nil, true},
		{"trailing data", `{"sample":{"allowed":["high"]}} {}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := agentEfforts(tc.raw)
			if tc.wantErr {
				require.ErrorContains(t, err, "DRYDOCK_AGENT_EFFORTS")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAgentEffortsReachNew(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, raw, wantErr string }{
		// A chart from before the variable sets none, and the filter starts as it did.
		{"absent", "", ""},
		{"a declared agent", `{"sample":{"default":"xhigh","allowed":["high"]}}`, ""},
		{"an agent with no definition", `{"review":{"allowed":["high"]}}`, `"review"`},
		{"no allowed level", `{"sample":{"default":"high"}}`, "effort"},
		{"bad JSON", `nope`, "DRYDOCK_AGENT_EFFORTS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_AGENT_DEFINITIONS"] = `{"sample":{"model":"m","provider":"mock"}}`
			config["DRYDOCK_AGENT_EFFORTS"] = tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

func TestCleanupWithDecisionsModel(t *testing.T) {
	t.Parallel()
	const url = "http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions"
	for _, tc := range []struct{ name, model, url string }{
		{"decision model configured", "jev-1-14", url},
		{"no decision model", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_DECISIONS_MODEL"], config["DRYDOCK_DECISIONS_URL"] = tc.model, tc.url
			h, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			require.NoError(t, err)
			_, closes := h.(interface{ CloseIdleConnections() })
			assert.True(t, closes, "the handler must expose the decisions transport's close to the cleanup")
			assert.NotPanics(t, cleanup)
			assert.NotPanics(t, cleanup)
		})
	}
}

func TestDefaultServerConfigTimingBudget(t *testing.T) {
	t.Parallel()
	cfg := defaultServerConfig()
	assert.Equal(t, listenAddr, cfg.listenAddr)
	assert.Equal(t, 10*time.Second, cfg.readinessDelay)
	assert.Equal(t, 95*time.Second, cfg.shutdownTimeout)
	assert.GreaterOrEqual(t, cfg.shutdownTimeout, orchestration.RequestTimeout)
	assert.Less(t, cfg.readinessDelay+cfg.shutdownTimeout, 120*time.Second)
}

func TestReadinessHandler(t *testing.T) {
	t.Parallel()
	config, mount := fixtureEnvAndMount(t)
	inner, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
	require.NoError(t, err)
	defer cleanup()

	var draining atomic.Bool
	h := &readinessHandler{draining: &draining, next: inner}

	t.Run("not draining delegates /readyz", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	})

	draining.Store(true)

	t.Run("draining returns 503 for exact GET /readyz", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
		assert.Equal(t, "Service Unavailable\n", rec.Body.String())
	})

	t.Run("draining delegates malformed /readyz and non-GET requests", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			method     string
			target     string
			wantStatus int
			checkReq   func(t *testing.T, r *http.Request)
		}{
			{
				name:       "query string",
				method:     http.MethodGet,
				target:     "/readyz?probe=1",
				wantStatus: http.StatusNotFound,
			},
			{
				name:       "trailing question mark",
				method:     http.MethodGet,
				target:     "/readyz?",
				wantStatus: http.StatusNotFound,
				checkReq: func(t *testing.T, r *http.Request) {
					t.Helper()
					require.True(t, r.URL.ForceQuery)
				},
			},
			{
				name:       "escaped raw path",
				method:     http.MethodGet,
				target:     "/%72eadyz",
				wantStatus: http.StatusNotFound,
				checkReq: func(t *testing.T, r *http.Request) {
					t.Helper()
					require.Equal(t, "/readyz", r.URL.Path)
					require.NotEmpty(t, r.URL.RawPath)
				},
			},
			{
				name:       "POST /readyz",
				method:     http.MethodPost,
				target:     "/readyz",
				wantStatus: http.StatusUnauthorized,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, nil)
				if tc.checkReq != nil {
					tc.checkReq(t, req)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				assert.Equal(t, tc.wantStatus, rec.Code)
			})
		}
	})
}

func TestRunServerReadinessDrainAndGracefulShutdown(t *testing.T) {
	t.Parallel()
	config, mount := fixtureEnvAndMount(t)
	realFilter, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
	require.NoError(t, err)
	defer cleanup()

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var releaseInFlightOnce sync.Once
	releaseInFlightFn := func() { releaseInFlightOnce.Do(func() { close(releaseInFlight) }) }

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/inflight":
			close(inFlightStarted)
			select {
			case <-releaseInFlight:
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "inflight-ok")
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
			}
		case "/during-drain":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "drain-window-ok")
		default:
			realFilter.ServeHTTP(w, r)
		}
	})

	ctx, cancel := context.WithCancel(t.Context())

	addrCh := make(chan net.Addr, 1)
	delayCh := make(chan time.Duration, 1)
	drainTick := make(chan time.Time)
	var releaseDrainOnce sync.Once
	releaseDrain := func() { releaseDrainOnce.Do(func() { close(drainTick) }) }

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	cfg := serverConfig{
		listenAddr:      "127.0.0.1:0",
		readinessDelay:  readinessDrainDelay,
		shutdownTimeout: 5 * time.Second,
		onListen: func(addr net.Addr) {
			addrCh <- addr
		},
		newTimer: func(d time.Duration) (<-chan time.Time, func() bool) {
			delayCh <- d
			return drainTick, func() bool { return true }
		},
	}

	serverExited := make(chan struct{})
	var serverErr error
	go func() {
		defer close(serverExited)
		serverErr = runServer(ctx, handler, cfg, logger)
	}()
	t.Cleanup(func() {
		releaseDrain()
		releaseInFlightFn()
		cancel()
		<-serverExited
	})

	var addr net.Addr
	select {
	case addr = <-addrCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server listener")
	}

	baseURL := "http://" + addr.String()
	client := testHTTPClient(t)

	status, headers, _ := doGET(t, client, baseURL+"/readyz")
	require.Equal(t, http.StatusNoContent, status)
	assert.Equal(t, "private, no-store", headers.Get("Cache-Control"))
	assert.Equal(t, "nosniff", headers.Get("X-Content-Type-Options"))

	type responseResult struct {
		status int
		body   string
		err    error
	}
	inFlightResult := make(chan responseResult, 1)
	inFlightClient := testHTTPClient(t)
	go func() {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/inflight", nil)
		if reqErr != nil {
			inFlightResult <- responseResult{err: reqErr}
			return
		}
		resp, doErr := inFlightClient.Do(req)
		if doErr != nil {
			inFlightResult <- responseResult{err: doErr}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		inFlightResult <- responseResult{status: resp.StatusCode, body: string(body), err: readErr}
	}()

	select {
	case <-inFlightStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight request to start")
	}

	// cancel stands in for SIGTERM.
	cancel()
	select {
	case gotDelay := <-delayCh:
		assert.Equal(t, readinessDrainDelay, gotDelay)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readiness drain timer")
	}

	status, headers, body := doGET(t, client, baseURL+"/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "private, no-store", headers.Get("Cache-Control"))
	assert.Equal(t, "nosniff", headers.Get("X-Content-Type-Options"))
	assert.Equal(t, "text/plain; charset=utf-8", headers.Get("Content-Type"))
	assert.Equal(t, "Service Unavailable\n", body)

	// During readinessDelay: malformed /readyz?probe=1 still delegates to inner handler (404).
	status, _, _ = doGET(t, client, baseURL+"/readyz?probe=1")
	assert.Equal(t, http.StatusNotFound, status)

	// During readinessDelay: a brand-new TCP connection (no keep-alive reuse) is still
	// accepted and served while endpoints propagate.
	freshDuringTransport := &http.Transport{
		DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		DisableKeepAlives: true,
	}
	defer freshDuringTransport.CloseIdleConnections()
	freshDuringClient := &http.Client{Transport: freshDuringTransport, Timeout: 5 * time.Second}
	status, _, body = doGET(t, freshDuringClient, baseURL+"/during-drain")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "drain-window-ok", body)

	releaseDrain()
	dialer := &net.Dialer{Timeout: 50 * time.Millisecond}
	require.Eventually(t, func() bool {
		conn, dialErr := dialer.DialContext(t.Context(), "tcp", addr.String())
		if dialErr == nil {
			_ = conn.Close()
			return false
		}
		return true
	}, 2*time.Second, 10*time.Millisecond, "new connections must be refused once Shutdown begins")

	freshAfterTransport := &http.Transport{
		DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
		DisableKeepAlives: true,
	}
	defer freshAfterTransport.CloseIdleConnections()
	freshAfterClient := &http.Client{Transport: freshAfterTransport, Timeout: 5 * time.Second}
	afterReq, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/during-drain", nil)
	require.NoError(t, reqErr)
	afterResp, afterErr := freshAfterClient.Do(afterReq)
	if afterResp != nil {
		_ = afterResp.Body.Close()
	}
	require.Error(t, afterErr)

	select {
	case <-serverExited:
		t.Fatalf("runServer exited before in-flight request completed: %v", serverErr)
	default:
	}

	releaseInFlightFn()
	select {
	case res := <-inFlightResult:
		require.NoError(t, res.err)
		assert.Equal(t, http.StatusOK, res.status)
		assert.Equal(t, "inflight-ok", res.body)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight request response")
	}

	select {
	case <-serverExited:
		require.NoError(t, serverErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runServer to return")
	}

	logs := logBuf.String()
	assert.Contains(t, logs, "orchestration filter draining")
	assert.Contains(t, logs, "orchestration filter stopped")
	assert.NotContains(t, logs, "initial-fixture")
}

func TestRunServerForcedCloseOnShutdownTimeout(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	handlerCtxErr := make(chan error, 1)
	handlerDone := make(chan struct{})
	var (
		ctxMu      sync.Mutex
		handlerCtx context.Context
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxMu.Lock()
		handlerCtx = r.Context()
		ctxMu.Unlock()
		close(started)
		<-r.Context().Done()
		// Attempting to write after cancellation must never reach the client because
		// server.Close runs before cancelBase.
		w.WriteHeader(http.StatusOK)
		handlerCtxErr <- r.Context().Err()
		close(handlerDone)
	})

	ctxErrAtCloseCh := make(chan error, 1)
	onConnClose := func() {
		ctxMu.Lock()
		hctx := handlerCtx
		ctxMu.Unlock()
		if hctx != nil {
			select {
			case ctxErrAtCloseCh <- hctx.Err():
			default:
			}
		}
	}

	ctx, cancel := context.WithCancel(t.Context())

	addrCh := make(chan net.Addr, 1)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	cfg := serverConfig{
		listenAddr:      "127.0.0.1:0",
		readinessDelay:  0,
		shutdownTimeout: 50 * time.Millisecond,
		onListen: func(addr net.Addr) {
			addrCh <- addr
		},
		listen: func(listenCtx context.Context, addr string) (net.Listener, error) {
			ln, err := (&net.ListenConfig{}).Listen(listenCtx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			return &connWrapListener{Listener: ln, onConnClose: onConnClose}, nil
		},
	}

	serverExited := make(chan struct{})
	var serverErr error
	go func() {
		defer close(serverExited)
		serverErr = runServer(ctx, handler, cfg, logger)
	}()
	t.Cleanup(func() {
		cancel()
		<-serverExited
	})

	var addr net.Addr
	select {
	case addr = <-addrCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server listener")
	}

	client := testHTTPClient(t)
	clientDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr.String()+"/hung", nil)
		if err != nil {
			clientDone <- err
			return
		}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		clientDone <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hung handler to start")
	}

	start := time.Now()
	cancel()

	select {
	case <-serverExited:
		require.ErrorIs(t, serverErr, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for forced close")
	}
	assert.Less(t, time.Since(start), 2*time.Second)

	select {
	case ctxErrAtClose := <-ctxErrAtCloseCh:
		require.NoError(t, ctxErrAtClose, "handler context must still be live when server.Close closes the socket")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active connection close observation")
	}

	select {
	case ctxErr := <-handlerCtxErr:
		require.ErrorIs(t, ctxErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler request context cancellation")
	}

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler goroutine to exit")
	}

	select {
	case clientErr := <-clientDone:
		require.Error(t, clientErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for client request to unblock")
	}

	assert.Contains(t, logBuf.String(), "orchestration filter graceful shutdown failed; forcing close")
}

func TestRunServerErrorsAndHelpers(t *testing.T) {
	t.Parallel()
	noop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	t.Run("invalid listen address", func(t *testing.T) {
		t.Parallel()
		err := runServer(t.Context(), noop, serverConfig{listenAddr: "127.0.0.1:99999"}, nil)
		require.Error(t, err)
	})

	t.Run("pre-canceled context returns before listen", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		start := time.Now()
		err := runServer(ctx, noop, serverConfig{
			listenAddr:      "127.0.0.1:0",
			readinessDelay:  readinessDrainDelay,
			shutdownTimeout: time.Second,
			onListen: func(net.Addr) {
				t.Error("onListen must not be called when context is pre-canceled")
			},
			listen: func(context.Context, string) (net.Listener, error) {
				t.Error("listen must not be called when context is pre-canceled")
				return nil, errors.New("unexpected listen")
			},
		}, logger)
		require.NoError(t, err)
		assert.Less(t, time.Since(start), time.Second)
		assert.Contains(t, logBuf.String(), "orchestration filter stopped")
	})

	t.Run("mid-listen cancellation stops cleanly", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		err := runServer(ctx, noop, serverConfig{
			listenAddr:     "127.0.0.1:0",
			readinessDelay: readinessDrainDelay,
			onListen: func(net.Addr) {
				t.Error("onListen must not be called when listen is canceled")
			},
			listen: func(listenCtx context.Context, _ string) (net.Listener, error) {
				cancel()
				<-listenCtx.Done()
				return nil, listenCtx.Err()
			},
		}, logger)
		require.NoError(t, err)
		logs := logBuf.String()
		assert.Contains(t, logs, "orchestration filter stopped")
		assert.NotContains(t, logs, "orchestration filter listener failed")
	})

	t.Run("cancellation during bind closes listener without serving", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		var tracked *closeTrackingListener
		start := time.Now()
		err := runServer(ctx, noop, serverConfig{
			listenAddr:      "127.0.0.1:0",
			readinessDelay:  readinessDrainDelay,
			shutdownTimeout: time.Second,
			onListen: func(net.Addr) {
				t.Error("onListen must not be called when ctx was canceled during bind")
			},
			newTimer: func(time.Duration) (<-chan time.Time, func() bool) {
				t.Error("readinessDelay must not run when ctx was canceled during bind")
				ch := make(chan time.Time)
				close(ch)
				return ch, func() bool { return false }
			},
			listen: func(listenCtx context.Context, addr string) (net.Listener, error) {
				ln, listenErr := (&net.ListenConfig{}).Listen(listenCtx, "tcp", addr)
				if listenErr != nil {
					return nil, listenErr
				}
				tracked = &closeTrackingListener{Listener: ln}
				cancel()
				return tracked, nil
			},
		}, logger)
		require.NoError(t, err)
		require.NotNil(t, tracked)
		assert.True(t, tracked.closed.Load())
		assert.Less(t, time.Since(start), time.Second)
		logs := logBuf.String()
		assert.Contains(t, logs, "orchestration filter stopped")
		assert.NotContains(t, logs, "orchestration filter draining")
	})

	t.Run("unexpected Serve error before SIGTERM", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		addrCh := make(chan net.Addr, 1)
		flCh := make(chan *faultListener, 1)
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		cfg := serverConfig{
			listenAddr:      "127.0.0.1:0",
			readinessDelay:  readinessDrainDelay,
			shutdownTimeout: time.Second,
			onListen: func(addr net.Addr) {
				addrCh <- addr
			},
			listen: func(listenCtx context.Context, addr string) (net.Listener, error) {
				ln, err := (&net.ListenConfig{}).Listen(listenCtx, "tcp", addr)
				if err != nil {
					return nil, err
				}
				fl := &faultListener{Listener: ln}
				flCh <- fl
				return fl, nil
			},
		}

		serverExited := make(chan struct{})
		var serverErr error
		go func() {
			defer close(serverExited)
			serverErr = runServer(ctx, noop, cfg, logger)
		}()
		t.Cleanup(func() {
			cancel()
			<-serverExited
		})

		select {
		case <-addrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for listener")
		}
		fl := <-flCh

		wantErr := errors.New("synthetic accept failure")
		fl.Fail(wantErr)

		select {
		case <-serverExited:
			require.ErrorIs(t, serverErr, wantErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for runServer to return")
		}
		logs := logBuf.String()
		assert.Contains(t, logs, "orchestration filter listener failed")
		assert.Contains(t, logs, wantErr.Error())
	})

	t.Run("unexpected Serve error during readinessDelay drains active request", func(t *testing.T) {
		t.Parallel()
		inFlightStarted := make(chan struct{})
		releaseInFlight := make(chan struct{})
		var releaseInFlightOnce sync.Once
		releaseInFlightFn := func() { releaseInFlightOnce.Do(func() { close(releaseInFlight) }) }

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(inFlightStarted)
			select {
			case <-releaseInFlight:
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "drained-ok")
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
			}
		})

		ctx, cancel := context.WithCancel(t.Context())
		addrCh := make(chan net.Addr, 1)
		flCh := make(chan *faultListener, 1)
		delayCh := make(chan time.Duration, 1)
		drainTick := make(chan time.Time)
		timerStopped := make(chan struct{})
		var stopOnce sync.Once
		var releaseDrainOnce sync.Once
		releaseDrain := func() { releaseDrainOnce.Do(func() { close(drainTick) }) }

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		cfg := serverConfig{
			listenAddr:      "127.0.0.1:0",
			readinessDelay:  readinessDrainDelay,
			shutdownTimeout: 5 * time.Second,
			onListen: func(addr net.Addr) {
				addrCh <- addr
			},
			listen: func(listenCtx context.Context, addr string) (net.Listener, error) {
				ln, err := (&net.ListenConfig{}).Listen(listenCtx, "tcp", addr)
				if err != nil {
					return nil, err
				}
				fl := &faultListener{Listener: ln}
				flCh <- fl
				return fl, nil
			},
			newTimer: func(d time.Duration) (<-chan time.Time, func() bool) {
				delayCh <- d
				return drainTick, func() bool {
					stopOnce.Do(func() { close(timerStopped) })
					return true
				}
			},
		}

		serverExited := make(chan struct{})
		var serverErr error
		go func() {
			defer close(serverExited)
			serverErr = runServer(ctx, handler, cfg, logger)
		}()
		t.Cleanup(func() {
			releaseDrain()
			releaseInFlightFn()
			cancel()
			<-serverExited
		})

		var addr net.Addr
		select {
		case addr = <-addrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for listener")
		}
		fl := <-flCh

		type responseResult struct {
			status int
			body   string
			err    error
		}
		inFlightResult := make(chan responseResult, 1)
		client := testHTTPClient(t)
		go func() {
			req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr.String()+"/inflight", nil)
			if reqErr != nil {
				inFlightResult <- responseResult{err: reqErr}
				return
			}
			resp, doErr := client.Do(req)
			if doErr != nil {
				inFlightResult <- responseResult{err: doErr}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, readErr := io.ReadAll(resp.Body)
			inFlightResult <- responseResult{status: resp.StatusCode, body: string(body), err: readErr}
		}()

		select {
		case <-inFlightStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight request to start")
		}

		// cancel stands in for SIGTERM.
		cancel()
		select {
		case gotDelay := <-delayCh:
			assert.Equal(t, readinessDrainDelay, gotDelay)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for readiness drain timer")
		}

		wantErr := errors.New("listener failed mid-drain")
		fl.Fail(wantErr)

		select {
		case <-timerStopped:
		case <-time.After(5 * time.Second):
			t.Fatal("expected readiness timer to stop immediately on Serve error")
		}

		select {
		case <-serverExited:
			t.Fatalf("runServer exited before draining active request: %v", serverErr)
		default:
		}

		releaseInFlightFn()
		select {
		case res := <-inFlightResult:
			require.NoError(t, res.err)
			assert.Equal(t, http.StatusOK, res.status)
			assert.Equal(t, "drained-ok", res.body)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight request response")
		}

		select {
		case <-serverExited:
			require.ErrorIs(t, serverErr, wantErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for runServer to return")
		}
		assert.Contains(t, logBuf.String(), "orchestration filter listener failed")
	})

	t.Run("unexpectedServeError", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		assert.NoError(t, unexpectedServeError(nil, logger))
		assert.NoError(t, unexpectedServeError(http.ErrServerClosed, logger))
		assert.Empty(t, logBuf.String())

		want := errors.New("listener closed unexpectedly")
		err := unexpectedServeError(want, logger)
		require.ErrorIs(t, err, want)
		assert.Contains(t, logBuf.String(), "orchestration filter listener failed")
	})
}

func TestRunMain(t *testing.T) {
	t.Parallel()

	t.Run("invalid config returns 1", func(t *testing.T) {
		t.Parallel()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		code := runMain(t.Context(), func(string) string { return "" }, t.TempDir(), defaultServerConfig(), logger)
		assert.Equal(t, 1, code)
		assert.Contains(t, logBuf.String(), "orchestration filter configuration is invalid")
	})

	t.Run("nil logger falls back to default on invalid config", func(t *testing.T) {
		t.Parallel()
		code := runMain(t.Context(), func(string) string { return "" }, t.TempDir(), defaultServerConfig(), nil)
		assert.Equal(t, 1, code)
	})

	t.Run("invalid listen address returns 1", func(t *testing.T) {
		t.Parallel()
		config, mount := fixtureEnvAndMount(t)
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		cfg := serverConfig{listenAddr: "127.0.0.1:99999"}
		code := runMain(t.Context(), func(key string) string { return config[key] }, mount, cfg, logger)
		assert.Equal(t, 1, code)
		assert.Contains(t, logBuf.String(), "orchestration filter listener failed")
	})

	t.Run("clean SIGTERM drain returns 0", func(t *testing.T) {
		t.Parallel()
		config, mount := fixtureEnvAndMount(t)
		ctx, cancel := context.WithCancel(t.Context())

		addrCh := make(chan net.Addr, 1)
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		cfg := serverConfig{
			listenAddr:      "127.0.0.1:0",
			readinessDelay:  10 * time.Millisecond,
			shutdownTimeout: time.Second,
			onListen: func(addr net.Addr) {
				addrCh <- addr
			},
		}

		mainExited := make(chan struct{})
		var code int
		go func() {
			defer close(mainExited)
			code = runMain(ctx, func(key string) string { return config[key] }, mount, cfg, logger)
		}()
		t.Cleanup(func() {
			cancel()
			<-mainExited
		})

		var addr net.Addr
		select {
		case addr = <-addrCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for runMain listener")
		}

		client := testHTTPClient(t)
		status, _, _ := doGET(t, client, "http://"+addr.String()+"/readyz")
		require.Equal(t, http.StatusNoContent, status)

		cancel()
		select {
		case <-mainExited:
			assert.Zero(t, code)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for runMain to exit")
		}
		assert.Contains(t, logBuf.String(), "orchestration filter stopped")
	})
}

// A filter that runs also sweeps: it lists the per-request Agents at once through the API-server client it
// already holds, never sends anything else to it, and stops sweeping when it stops serving.
func TestRunMainSweeps(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"metadata":{},"items":[]}`)
	}))
	t.Cleanup(api.Close)
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}

	config, mount := fixtureEnvAndMount(t)
	host, port, err := net.SplitHostPort(strings.TrimPrefix(api.URL, "https://"))
	require.NoError(t, err)
	config["KUBERNETES_SERVICE_HOST"], config["KUBERNETES_SERVICE_PORT"] = host, port
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), caPEM, 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := serverConfig{listenAddr: "127.0.0.1:0", readinessDelay: time.Millisecond, shutdownTimeout: time.Second}
	exited := make(chan int, 1)
	go func() {
		exited <- runMain(ctx, func(key string) string { return config[key] }, mount, cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	}()
	require.Eventually(t, func() bool { return len(seen()) > 0 }, 5*time.Second, 5*time.Millisecond, "the first pass runs at start-up")
	assert.Equal(t, "GET /apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents?limit=100", seen()[0])

	cancel()
	select {
	case code := <-exited:
		assert.Zero(t, code)
	case <-time.After(5 * time.Second):
		t.Fatal("runMain did not return: the sweep must stop with the server")
	}
	for _, r := range seen() {
		assert.True(t, strings.HasPrefix(r, "GET "), "the sweep only lists when nothing is to delete: %s", r)
	}
}

func TestMainProcessHelper(t *testing.T) {
	mode := os.Getenv("DRYDOCK_TEST_MAIN_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "invalid-config":
		serviceAccount = t.TempDir()
		newDefaultServerConfig = defaultServerConfig
		main()
	case "sigterm":
		serviceAccount = os.Getenv("DRYDOCK_TEST_MOUNT")
		newDefaultServerConfig = func() serverConfig {
			return serverConfig{
				listenAddr:      "127.0.0.1:0",
				readinessDelay:  50 * time.Millisecond,
				shutdownTimeout: 5 * time.Second,
				onListen: func(addr net.Addr) {
					_, _ = fmt.Fprintf(os.Stdout, "READY %s\n", addr.String())
				},
			}
		}
		main()
	default:
		t.Fatalf("unknown helper mode: %s", mode)
	}
}

func TestMainSignalAndExit(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)

	t.Run("invalid config exits 1", func(t *testing.T) {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMainProcessHelper$")
		cmd.Env = []string{"DRYDOCK_TEST_MAIN_HELPER=invalid-config"}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		runErr := cmd.Run()
		var exitErr *exec.ExitError
		require.ErrorAs(t, runErr, &exitErr)
		assert.Equal(t, 1, exitErr.ExitCode())
		assert.Contains(t, stderr.String(), "orchestration filter configuration is invalid")
	})

	t.Run("real SIGTERM drains and exits 0", func(t *testing.T) {
		t.Parallel()
		config, mount := fixtureEnvAndMount(t)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMainProcessHelper$")
		env := []string{
			"DRYDOCK_TEST_MAIN_HELPER=sigterm",
			"DRYDOCK_TEST_MOUNT=" + mount,
		}
		for k, v := range config {
			env = append(env, k+"="+v)
		}
		cmd.Env = env

		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, pipeErr := cmd.StdoutPipe()
		require.NoError(t, pipeErr)
		require.NoError(t, cmd.Start())

		readyCh := make(chan string, 1)
		stdoutDone := make(chan struct{})
		go func() {
			defer close(stdoutDone)
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				if addr, ok := strings.CutPrefix(scanner.Text(), "READY "); ok {
					select {
					case readyCh <- addr:
					default:
					}
				}
			}
		}()

		waited := false
		t.Cleanup(func() {
			if !waited {
				_ = cmd.Process.Kill()
				<-stdoutDone
				_ = cmd.Wait()
			}
		})

		var addr string
		select {
		case addr = <-readyCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for subprocess READY line")
		}

		client := testHTTPClient(t)
		status, _, _ := doGET(t, client, "http://"+addr+"/readyz")
		require.Equal(t, http.StatusNoContent, status)

		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))

		select {
		case <-stdoutDone:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for subprocess stdout EOF after SIGTERM")
		}
		waited = true
		require.NoError(t, cmd.Wait())

		errLogs := stderr.String()
		assert.Contains(t, errLogs, "orchestration filter draining")
		assert.Contains(t, errLogs, "orchestration filter stopped")
		assert.NotContains(t, errLogs, "initial-fixture")
	})
}

func TestWholeNumberEnvironment(t *testing.T) {
	t.Parallel()
	const name = "DRYDOCK_MAX_REPOSITORY_MIB"
	for _, tc := range []struct {
		name, raw string
		want      int
		wantErr   bool
	}{
		{"unset is the filter's default", "", 0, false},
		{"the chart's own shape", "250", 250, false},
		{"zero", "0", 0, true},
		{"negative", "-1", 0, true},
		{"not a number", "lots", 0, true},
		{"a unit", "250Mi", 0, true},
		{"a fraction", "1.5", 0, true},
		{"spaces", " 250 ", 0, true},
		{"an exponent", "1e3", 0, true},
		{"too large for a number", "99999999999999999999", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := wholeNumber(func(string) string { return tc.raw }, name)
			if tc.wantErr {
				require.ErrorContains(t, err, name)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Each limit's variable starts the filter at the ends of its range and when unset or empty, and stops it,
// naming the variable, outside the range or with anything that is not a number.
func TestLimitEnvironment(t *testing.T) {
	t.Parallel()
	for _, v := range []struct {
		name      string
		good, bad []string
	}{
		{"DRYDOCK_MAX_RUNS", []string{"", "4", "20", "200"}, []string{"0", "3", "201", "-1", "1.5", "lots", " 20 "}},
		{"DRYDOCK_SNAPSHOT_UPLOAD_MINUTES", []string{"", "1", "60"}, []string{"0", "61", "-1", "10m", "1.5"}},
		{"DRYDOCK_RUN_START_MINUTES", []string{"", "1", "30"}, []string{"0", "31", "-5", "5m", "1.5"}},
		{"DRYDOCK_RUN_MAX_AGE_HOURS", []string{"", "1", "24"}, []string{"0", "25", "-1", "24h", "1.5"}},
		{"DRYDOCK_ROUTING_CONFIDENCE", []string{"", "0.1", "0.7", "1"}, []string{"0", "0.09", "1.01", "-0.5", "NaN", "Inf", "70%", " 0.7 ", "lots"}},
		{"DRYDOCK_RESULT_PAGE_KIB", []string{"", "32", "1024"}, []string{"0", "4", "31", "1025", "-1", "128KiB", "1.5"}},
		{"DRYDOCK_LIST_RUNS", []string{"", "1", "20", "50"}, []string{"0", "51", "-1", "1.5", "twenty"}},
		{"DRYDOCK_MAX_CALLS", []string{"", "4", "48", "400"}, []string{"0", "3", "401", "-1", "1.5", "abc"}},
	} {
		start := func(t *testing.T, raw string) error {
			t.Helper()
			config, mount := fixtureEnvAndMount(t)
			config[v.name] = raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if err == nil {
				cleanup()
			}
			return err
		}
		for _, raw := range v.good {
			t.Run(v.name+" takes "+strconv.Quote(raw), func(t *testing.T) {
				t.Parallel()
				assert.NoError(t, start(t, raw))
			})
		}
		for _, raw := range v.bad {
			t.Run(v.name+" refuses "+strconv.Quote(raw), func(t *testing.T) {
				t.Parallel()
				assert.ErrorContains(t, start(t, raw), v.name)
			})
		}
	}
}

// The values reach the handler and the sweeper. Their fields are unexported, so the test reads them by name.
func TestLimitsReachTheFilterAndTheSweeper(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		env                  map[string]string
		start, grace, maxAge time.Duration
		keep, page, rows     int64
		confidence           float64
		calls                int
	}{
		{"unset", nil, 5 * time.Minute, 6 * time.Minute, 24 * time.Hour, 15, 128 << 10, 20, 0.7, 48},
		{"an operator's values", map[string]string{
			"DRYDOCK_MAX_RUNS": "60", "DRYDOCK_RUN_START_MINUTES": "12", "DRYDOCK_RUN_MAX_AGE_HOURS": "3",
			"DRYDOCK_ROUTING_CONFIDENCE": "0.9", "DRYDOCK_RESULT_PAGE_KIB": "64",
			"DRYDOCK_LIST_RUNS": "7", "DRYDOCK_MAX_CALLS": "96",
		}, 12 * time.Minute, 13 * time.Minute, 3 * time.Hour, 45, 64 << 10, 7, 0.9, 96},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			maps.Copy(config, tc.env)
			handler, sweeper, cleanup, err := newFilter(func(key string) string { return config[key] }, mount, slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			t.Cleanup(cleanup)

			filter := reflect.ValueOf(handler).Elem()
			assert.InDelta(t, tc.confidence, filter.FieldByName("routingConfidence").Float(), 0)
			assert.Equal(t, tc.page, filter.FieldByName("resultPageBytes").Int())
			assert.Equal(t, tc.rows, filter.FieldByName("listRuns").Int())
			assert.Equal(t, tc.calls, filter.FieldByName("calls").Cap())
			assert.Equal(t, int64(tc.start), filter.FieldByName("runs").Elem().FieldByName("readyDeadline").Int())
			rules := reflect.ValueOf(sweeper).Elem().FieldByName("rules")
			assert.Equal(t, int64(tc.grace), rules.FieldByName("grace").Int())
			assert.Equal(t, int64(tc.maxAge), rules.FieldByName("maxAge").Int())
			assert.Equal(t, tc.keep, rules.FieldByName("highWater").Int())
		})
	}
}

// The store's address reaches the handler: with none there is no upload path.
func TestSnapshotStoreReachesNew(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, store, minutes string
		limit                time.Duration
		wantErr              bool
	}{
		{"unset", "", "", 0, false},
		{"a store", "http://drydock-snapshots.kagent:8080", "", 10 * time.Minute, false},
		{"a store and a limit", "http://drydock-snapshots.kagent:8080", "25", 25 * time.Minute, false},
		{"not an origin refuses to start", "https://drydock-snapshots.kagent", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_SNAPSHOT_STORE"], config["DRYDOCK_SNAPSHOT_UPLOAD_MINUTES"] = tc.store, tc.minutes
			handler, _, cleanup, err := newFilter(func(key string) string { return config[key] }, mount, slog.New(slog.DiscardHandler))
			if tc.wantErr {
				require.ErrorContains(t, err, "snapshot store")
				return
			}
			require.NoError(t, err)
			t.Cleanup(cleanup)
			store := reflect.ValueOf(handler).Elem().FieldByName("snapshots")
			require.Equal(t, tc.limit == 0, store.IsNil())
			if tc.limit != 0 {
				assert.Equal(t, int64(tc.limit), store.Elem().FieldByName("uploadLimit").Int())
			}
		})
	}
}

func TestMaxRepositoryMiBReachesNew(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, raw, wantErr string }{
		{"unset", "", ""},
		{"a value", "1", ""},
		{"a bad value refuses to start", "none", "DRYDOCK_MAX_REPOSITORY_MIB"},
		{"beyond the bound refuses to start", "102401", "repository size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config, mount := fixtureEnvAndMount(t)
			config["DRYDOCK_MAX_REPOSITORY_MIB"] = tc.raw
			_, cleanup, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			cleanup()
		})
	}
}

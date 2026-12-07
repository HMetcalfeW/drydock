//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockedBuffer lets the test read the forward's stderr while the script is still writing it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startOrchestratorForward runs `hack/orchestrator.sh forward` on a free port, the way a person
// would, and returns the /mcp URL once the port accepts connections. Cleanup sends SIGTERM, which
// the script turns into a clean stop of its kubectl port-forward.
func startOrchestratorForward(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, filepath.Join(repoRoot(t), "hack", "orchestrator.sh"), "forward", strconv.Itoa(port)) //nolint:gosec // fixed repo script
	cmd.Dir = repoRoot(t)
	cmd.Env = cmdEnv(t)
	// SIGTERM, not the default SIGKILL, so the script stops its kubectl child.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	var forwardLog lockedBuffer
	cmd.Stderr = &forwardLog
	// Registered first so it runs last, after the forward has stopped and the log is complete.
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("hack/orchestrator.sh forward stderr:\n%s", forwardLog.String())
		}
	})
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	eventually(t, time.Minute, 200*time.Millisecond, "the forward accepts connections", func() (bool, string) {
		dctx, dcancel := context.WithTimeout(t.Context(), time.Second)
		defer dcancel()
		c, derr := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
		if derr != nil {
			return false, derr.Error()
		}
		_ = c.Close()
		return true, ""
	})
	return "http://" + addr + "/mcp"
}

// orchestratorHeaders returns the header hack/orchestrator.sh header prints, parsed. It never
// includes the output in a failure message.
func orchestratorHeaders(t *testing.T) map[string]string {
	t.Helper()
	res := run(t, time.Minute, filepath.Join(repoRoot(t), "hack", "orchestrator.sh"), "header")
	require.Equal(t, 0, res.code, "header failed: %s", res.stderr)
	assert.Empty(t, res.stderr, "the helper is silent on success")
	var h map[string]string
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &h), "the helper prints one JSON object")
	require.Len(t, h, 1)
	require.True(t, strings.HasPrefix(h["Authorization"], "Bearer "))
	return h
}

// headerTransport adds fixed headers to every request the MCP client makes.
type headerTransport struct{ headers map[string]string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connectMCP(ctx context.Context, url string, headers map[string]string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-e2e", Version: "0"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: headerTransport{headers: headers}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
}

// callText calls a tool and returns the text of the result, failing on a tool error.
func callText(ctx context.Context, t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err, name)
	out, err := json.Marshal(res)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s returned a tool error: %s", name, out)
	return string(out)
}

// TestOrchestratorBridge drives the kagent MCP endpoint through hack/orchestrator.sh, the workflow
// docs/orchestrator.md describes. It calls only list_agents and invoke_agent on the sample agent
// under the mock profile (requireNoLiveModels in TestMain refuses to start otherwise), so it spends
// nothing. It never calls subscription-probe.
func TestOrchestratorBridge(t *testing.T) {
	failDiag(t)
	url := startOrchestratorForward(t)
	headers := orchestratorHeaders(t)
	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()

	s, err := connectMCP(ctx, url, headers)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	tools, err := s.ListTools(ctx, nil)
	require.NoError(t, err)
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	t.Logf("%d tools: %s", len(names), strings.Join(names, " "))
	for _, want := range []string{"list_agents", "invoke_agent", "get_task", "list_sessions"} {
		assert.Contains(t, names, want)
	}

	t.Run("list_agents sees sample", func(t *testing.T) {
		assert.Contains(t, callText(ctx, t, s, "list_agents", map[string]any{}), "sample")
	})

	t.Run("invoke_agent runs the sample agent on the mock", func(t *testing.T) {
		before := readStats(t)
		out := callText(ctx, t, s, "invoke_agent", map[string]any{
			"agent":   map[string]any{"namespace": "kagent", "name": "sample"},
			"message": "say hello",
		})
		assert.Contains(t, out, fmt.Sprintf(markerFmt, "claude-opus-5-5"))
		after := readStats(t)
		assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1, "the request went through the gateway to the mock")
	})
}

// TestOrchestratorBridgeRejects covers the three ways in that must stay shut: no token, a token for
// another audience, and a Host header that is not localhost. Each is sent through the real forward.
func TestOrchestratorBridgeRejects(t *testing.T) {
	failDiag(t)
	url := startOrchestratorForward(t)
	good := orchestratorHeaders(t)["Authorization"]
	wrongAudience := "Bearer " + mintToken(t, "not-kagent-invocation")

	tests := []struct {
		name   string
		auth   string
		host   string
		status int
	}{
		{name: "no token", auth: "", status: http.StatusUnauthorized},
		{name: "a token for another audience", auth: wrongAudience, status: http.StatusUnauthorized},
		{name: "a token that is not a JWT", auth: "Bearer not-a-token", status: http.StatusUnauthorized},
		{name: "a valid token with a non-localhost Host", auth: good, host: "kagent.example.com", status: http.StatusForbidden},
		{name: "a valid token and localhost is accepted", auth: good, status: http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(mcpInitialize))
			require.NoError(t, err)
			for k, v := range mcpHeaders {
				req.Header.Set(k, v)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.host != "" {
				req.Host = tc.host
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, tc.status, resp.StatusCode)
		})
	}

	t.Run("the MCP client cannot connect without a token", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		s, err := connectMCP(ctx, url, nil)
		if err == nil {
			_ = s.Close()
		}
		require.Error(t, err)
	})
}

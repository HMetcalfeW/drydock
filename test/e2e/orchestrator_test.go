//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

func orchestrationOrigin(t *testing.T) string {
	t.Helper()
	url, _, err := gatewayOriginAndCA()
	require.NoError(t, err)
	origin, ok := prreview.NormalizeGatewayOrigin(url)
	require.True(t, ok, "DRYDOCK_GATEWAY_URL must be the configured HTTPS gateway origin")
	return origin
}

// orchestratorHeaders runs the header helper as Claude Code and Codex do: it mints a token for
// kagent/drydock-orchestrator, which the gateway must admit.
func orchestratorHeaders(t *testing.T) map[string]string {
	t.Helper()
	res := run(t, time.Minute, filepath.Join(repoRoot(t), "hack", "orchestrator.sh"), "header")
	require.Equal(t, 0, res.code, "header helper failed")
	if res.stderr != "" {
		t.Error("the helper wrote to stderr")
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(res.stdout), &headers); err != nil {
		t.Fatal("the helper must print one JSON object")
	}
	require.Len(t, headers, 1)
	if !mintedBearer.MatchString(headers["Authorization"]) {
		t.Fatal("the helper must print one minted bearer")
	}
	return headers
}

var mintedBearer = regexp.MustCompile(`^Bearer [A-Za-z0-9._~+/=-]+$`)

type gatewayMCPTransport struct {
	headers map[string]string
	base    *http.Transport
}

func (h gatewayMCPTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	response, err := h.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	edges := response.Header.Values("X-Drydock-Edge")
	if response.StatusCode < 300 && (len(edges) != 1 || edges[0] != "agentgateway") {
		_ = response.Body.Close()
		return nil, errors.New("MCP response is missing X-Drydock-Edge: agentgateway")
	}
	return response, nil
}

func gatewayMCPClient(t *testing.T, headers map[string]string) *http.Client {
	t.Helper()
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	_, path, err := gatewayOriginAndCA()
	require.NoError(t, err)
	if path != "" {
		pem, err := os.ReadFile(path) //nolint:gosec // CA supplied by the E2E runner or read from the local gateway
		require.NoError(t, err)
		config.RootCAs = x509.NewCertPool()
		require.True(t, config.RootCAs.AppendCertsFromPEM(pem), "DRYDOCK_GATEWAY_CA must contain the fixture CA")
	}
	base := &http.Transport{TLSClientConfig: config}
	t.Cleanup(base.CloseIdleConnections)
	return &http.Client{
		Transport: gatewayMCPTransport{headers: headers, base: base},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("MCP gateway redirects are refused")
		},
	}
}

func connectGatewayMCP(ctx context.Context, url string, httpClient *http.Client) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "drydock-e2e", Version: "0"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
}

func callText(ctx context.Context, t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s request failed", name)
	}
	require.False(t, res.IsError, "%s returned a tool error", name)
	out, err := json.Marshal(res)
	require.NoError(t, err)
	return string(out)
}

func TestOrchestratorGateway(t *testing.T) {
	failDiag(t)
	origin := orchestrationOrigin(t)
	ctx, cancel := context.WithTimeout(t.Context(), taskTimeout)
	defer cancel()

	s, err := connectGatewayMCP(ctx, origin+"/mcp", gatewayMCPClient(t, orchestratorHeaders(t)))
	if err != nil {
		t.Fatal("MCP initialization through the orchestration gateway failed")
	}
	defer func() { _ = s.Close() }()

	tools, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal("MCP tools/list through the orchestration gateway failed")
	}
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	assert.ElementsMatch(t, []string{"list_agents", "invoke_agent", "get_task", "list_sessions", "list_tasks"}, names)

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
		assert.GreaterOrEqual(t, after.ViaGateway, before.ViaGateway+1, "inference went through the gateway to the mock")
	})
}

func TestOrchestratorGatewayRejects(t *testing.T) {
	failDiag(t)
	endpoint := orchestrationOrigin(t) + "/mcp"
	tests := []struct {
		name    string
		headers map[string]string
	}{
		{name: "missing bearer"},
		{name: "invalid bearer", headers: map[string]string{"Authorization": "Bearer invalid-fixture"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			const init = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26",` +
				`"capabilities":{},"clientInfo":{"name":"drydock-e2e","version":"0"}}}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(init))
			require.NoError(t, err)
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			resp, err := gatewayMCPClient(t, tc.headers).Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

func TestGatewayClientUsesCurrentBearerAndPlatformTLS(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", "https://GATEWAY.example.invalid:18888/")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.invalid:8080")
	for _, bearer := range []string{fixtureToken, "fixture.replacement.bearer"} {
		t.Setenv("DRYDOCK_GATEWAY_TOKEN", bearer)
		c, err := gatewayClient()
		require.NoError(t, err)
		assert.Equal(t, fixtureOrigin, c.origin)
		assert.Equal(t, fixtureOrigin+reviewerPath, c.endpoint)
		assert.Equal(t, bearer, c.token)
		transport, ok := c.http.Transport.(*http.Transport)
		require.True(t, ok)
		assert.Nil(t, transport.Proxy)
		assert.Nil(t, transport.TLSClientConfig)
		assert.Nil(t, transport.DialTLSContext)
	}
}

func TestGatewayAcceptanceHeader(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", fixtureOrigin)
	t.Setenv("DRYDOCK_GATEWAY_TOKEN", fixtureToken)
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"optional", "", true},
		{"valid", fixtureAcceptance, true},
		{"short", fixtureAcceptance[:len(fixtureAcceptance)-1], false},
		{"uppercase", strings.ToUpper(fixtureAcceptance), false},
		{"injected header", fixtureAcceptance + "\r\nX-Example: fixture", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRYDOCK_GATEWAY_ACCEPTANCE_ID", tc.value)
			c, err := gatewayClient()
			if !tc.valid {
				require.ErrorContains(t, err, "DRYDOCK_GATEWAY_ACCEPTANCE_ID")
				assert.NotContains(t, err.Error(), tc.value)
				return
			}
			require.NoError(t, err)
			c.http.Transport = stubTransport(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, tc.value, req.Header.Get("X-Drydock-Acceptance-ID"))
				if tc.value == "" {
					assert.Empty(t, req.Header.Values("X-Drydock-Acceptance-ID"))
				}
				_ = req.Body.Close()
				return testResponse(http.StatusOK, "{}"), nil
			})
			_, err = c.request(t.Context(), http.MethodGet, c.endpoint+"/.well-known/agent-card.json", nil)
			require.NoError(t, err)
			_, err = c.request(t.Context(), http.MethodPost, c.endpoint, []byte("{}"))
			require.NoError(t, err)
		})
	}
}

func TestProgramRejectsMissingAndUnsafeGatewaySettings(t *testing.T) {
	path, _, _ := sampleReceipt(t, working)
	for _, tc := range []struct {
		name   string
		origin string
		bearer string
		want   string
	}{
		{"missing origin", "", fixtureToken, "DRYDOCK_GATEWAY_URL is required"},
		{"http", "http://gateway.example.invalid", fixtureToken, "bare HTTPS origin"},
		{"userinfo", "https://discard:private-fixture@gateway.example.invalid", fixtureToken, "bare HTTPS origin"},
		{"wrong route", fixtureOrigin + "/agents", fixtureToken, "bare HTTPS origin"},
		{"query", fixtureOrigin + "?token=private-fixture", fixtureToken, "bare HTTPS origin"},
		{"fragment", fixtureOrigin + "#private-fixture", fixtureToken, "bare HTTPS origin"},
		{"missing bearer", fixtureOrigin, "", "DRYDOCK_GATEWAY_TOKEN is required"},
		{"injected header", fixtureOrigin, fixtureToken + "\r\nX-Example: fixture", "valid bearer value"},
		{"oversized bearer", fixtureOrigin, strings.Repeat("a", maxTokenBytes+1), "valid bearer value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRYDOCK_GATEWAY_URL", tc.origin)
			t.Setenv("DRYDOCK_GATEWAY_TOKEN", tc.bearer)
			t.Setenv("KUBECONFIG", "/legacy/fixture.conf")
			t.Setenv("DRYDOCK_REVIEW_KUBECONFIG", "/legacy/fixture.conf")

			var out, errOut bytes.Buffer
			assert.Equal(t, 1, programMain([]string{"get", "--receipt", path}, &out, &errOut))
			assert.Contains(t, errOut.String(), tc.want)
			assert.NotContains(t, errOut.String(), fixtureToken)
			assert.NotContains(t, errOut.String(), "private-fixture")
			assert.Empty(t, out.String())
		})
	}
}

func TestReceiptRejectsDifferentGatewayAndUnboundLegacyReceipt(t *testing.T) {
	for _, state := range []string{unresolved, completed} {
		t.Run(state, func(t *testing.T) {
			path, receipt, _ := sampleReceipt(t, state)
			if state == completed {
				receipt.Result = &prreview.Result{Base: fixtureBase, Head: fixtureHead, Findings: []prreview.Finding{}}
				require.NoError(t, prreview.SaveReceipt(path, receipt))
			}
			raw := readReceiptFixture(t, path)
			otherGateway := func() (*a2aClient, error) {
				c := newA2AClient("https://other-gateway.example.invalid", fixtureToken)
				c.http.Transport = stubTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("receipt was sent to a different gateway")
					return nil, nil
				})
				return c, nil
			}
			for _, command := range []string{"get", "cancel"} {
				err := run(t.Context(), []string{command, "--receipt", path}, io.Discard, otherGateway)
				require.ErrorContains(t, err, "different AgentGateway origin")
				assert.Equal(t, raw, readReceiptFixture(t, path))
			}

			receipt.Version, receipt.GatewayOrigin = 1, ""
			raw, err := json.Marshal(receipt)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			never := func() (*a2aClient, error) {
				t.Fatal("legacy receipt reached gateway setup")
				return nil, nil
			}
			for _, command := range []string{"get", "cancel"} {
				var out bytes.Buffer
				err := run(t.Context(), []string{command, "--receipt", path}, &out, never)
				require.ErrorContains(t, err, "version 1 receipt has no AgentGateway binding")
				assert.Equal(t, raw, readReceiptFixture(t, path))
				assert.Empty(t, out.String())
			}
		})
	}
}

func readReceiptFixture(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // This fixture was created within the test's private directory.
	require.NoError(t, err)
	return raw
}

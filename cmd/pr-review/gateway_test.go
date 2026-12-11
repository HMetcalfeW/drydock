package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

// withBearer gives the client input as its standard input for the length of the test.
func withBearer(t *testing.T, input string) {
	t.Helper()
	previous := bearerInput
	bearerInput = strings.NewReader(input)
	t.Cleanup(func() { bearerInput = previous })
}

func TestGatewayClientReadsTheBearerFromStandardInputAndUsesPlatformTLS(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", "https://GATEWAY.example.invalid:18888/")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.invalid:8080")
	t.Setenv("DRYDOCK_GATEWAY_CA", "")
	for _, input := range []string{fixtureToken + "\n", "fixture.replacement.bearer"} {
		withBearer(t, input)
		c, err := gatewayClient()
		require.NoError(t, err)
		assert.Equal(t, fixtureOrigin, c.origin)
		assert.Equal(t, fixtureOrigin+reviewerPath, c.endpoint)
		assert.Equal(t, strings.TrimSuffix(input, "\n"), c.token)
		transport, ok := c.http.Transport.(*http.Transport)
		require.True(t, ok)
		assert.Nil(t, transport.Proxy)
		assert.Nil(t, transport.TLSClientConfig)
		assert.Nil(t, transport.DialTLSContext)
	}
}

func TestGatewayClientIgnoresABearerInTheEnvironment(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", fixtureOrigin)
	t.Setenv("DRYDOCK_GATEWAY_TOKEN", fixtureToken)
	withBearer(t, "")
	_, err := gatewayClient()
	require.ErrorContains(t, err, "bearer is required on standard input")
	assert.NotContains(t, err.Error(), fixtureToken)
}

// fixtureCA writes a self-signed CA certificate as PEM and returns its path.
func fixtureCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "drydock fixture CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path
}

func TestGatewayClientTrustsOnlyTheNamedCA(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", fixtureOrigin)
	ca := fixtureCA(t)
	notPEM := filepath.Join(t.TempDir(), "ca.txt")
	require.NoError(t, os.WriteFile(notPEM, []byte("not a certificate\n"), 0o600))
	for _, tc := range []struct {
		name, path, want string
	}{
		{name: "a PEM CA file", path: ca},
		{name: "a relative path", path: "ca.pem", want: "absolute path"},
		{name: "a missing file", path: filepath.Join(t.TempDir(), "absent.pem"), want: "not a readable file"},
		{name: "a file that is not PEM", path: notPEM, want: "no PEM certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRYDOCK_GATEWAY_CA", tc.path)
			withBearer(t, fixtureToken+"\n")
			c, err := gatewayClient()
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			transport, ok := c.http.Transport.(*http.Transport)
			require.True(t, ok)
			require.NotNil(t, transport.TLSClientConfig)
			require.NotNil(t, transport.TLSClientConfig.RootCAs)
			assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
			assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
		})
	}
}

func TestGatewayAcceptanceHeader(t *testing.T) {
	t.Setenv("DRYDOCK_GATEWAY_URL", fixtureOrigin)
	t.Setenv("DRYDOCK_GATEWAY_CA", "")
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
			withBearer(t, fixtureToken+"\n")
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
		{"missing bearer", fixtureOrigin, "", "bearer is required on standard input"},
		{"injected header", fixtureOrigin, fixtureToken + "\r\nX-Example: fixture", "valid bearer value"},
		{"two lines", fixtureOrigin, fixtureToken + "\n" + fixtureToken, "valid bearer value"},
		{"oversized bearer", fixtureOrigin, strings.Repeat("a", maxTokenBytes+1), "valid bearer value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DRYDOCK_GATEWAY_URL", tc.origin)
			t.Setenv("DRYDOCK_GATEWAY_CA", "")
			withBearer(t, tc.bearer+"\n")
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

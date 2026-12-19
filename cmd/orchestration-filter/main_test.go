package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInClusterHandler(t *testing.T) {
	config := map[string]string{
		"KUBERNETES_SERVICE_HOST": "192.0.2.2", "KUBERNETES_SERVICE_PORT": "443",
		"DRYDOCK_GATEWAY_HOSTNAME": "reviews.example.test",
		"DRYDOCK_ALLOWED_SUBJECTS": "system:serviceaccount:kagent:fixture-a",
		"DRYDOCK_ALLOWED_AGENTS":   "review,sample",
	}
	// The audience is a public Kubernetes authentication parameter.
	config["DRYDOCK_TOKEN_AUDIENCE"] = "kagent-invocation"
	getenv := func(key string) string { return config[key] }
	mount := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	parent := &x509.Certificate{IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, parent, parent, &key.PublicKey, key)
	require.NoError(t, err)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	require.NoError(t, os.WriteFile(filepath.Join(mount, "ca.crt"), ca, 0o600))
	credential := filepath.Join(mount, "token")
	require.NoError(t, os.WriteFile(credential, []byte("initial-fixture"), 0o600))

	h, err := newHandler(getenv, mount)
	require.NoError(t, err)
	probe := httptest.NewRecorder()
	h.ServeHTTP(probe, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusNoContent, probe.Code)
	config["DRYDOCK_GATEWAY_HOSTNAME"] = "localhost"
	config["DRYDOCK_GATEWAY_PUBLIC_PORT"] = "18443"
	_, err = newHandler(getenv, mount)
	require.NoError(t, err)
	for _, port := range []string{"0", "65536", "-1", "invalid"} {
		config["DRYDOCK_GATEWAY_PUBLIC_PORT"] = port
		_, err = newHandler(getenv, mount)
		require.ErrorContains(t, err, "orchestration public port")
	}
	delete(config, "DRYDOCK_GATEWAY_PUBLIC_PORT")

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
	_, err = newHandler(getenv, mount)
	require.ErrorContains(t, err, "Kubernetes service address")
	config["KUBERNETES_SERVICE_PORT"] = "443"
	_, err = newHandler(getenv, t.TempDir())
	require.ErrorContains(t, err, "Kubernetes service CA")
	_, err = newHandler(getenv, mount)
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
			h, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, h)
				return
			}
			require.NoError(t, err)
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
			_, err := newHandler(func(key string) string { return config[key] }, mount)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

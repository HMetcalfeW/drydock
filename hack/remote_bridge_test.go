package hack_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const (
	remoteTestHost       = "drydock.example.test"
	remoteTestOtherHost  = "other.example.test"
	remoteTestEvilHost   = "evil.invalid"
	remoteTestAcceptID   = "drydock-acceptance-0123456789abcdef0123456789abcdef"
	remoteTestSubject    = "system:serviceaccount:kagent:drydock-orchestrator"
	remoteTestPythonPath = "/usr/bin/python3"
)

// syntheticRemoteBearer constructs a synthetic JWT-shaped bearer at runtime so no static JWT string sits in the tree.
var remoteTestBearer = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
	base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"`+remoteTestSubject+`","exp":4102444800}`)) + ".sig-not-a-real-token"

// remotePKI holds a 1-tier offline name-constrained root CA and leaf certs for multi-consumer TLS tests.
type remotePKI struct {
	dir        string
	caPath     string
	caSHA256   string
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	wrongCAPEM []byte
	wrongCA    *x509.Certificate
	wrongKey   *ecdsa.PrivateKey
}

func newRemotePKI(t *testing.T, dir string) *remotePKI {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now().Add(-time.Hour)
	caTmpl := &x509.Certificate{
		SerialNumber:                big.NewInt(1),
		Subject:                     pkix.Name{CommonName: "drydock-edge-root-test"},
		NotBefore:                   now,
		NotAfter:                    now.Add(48 * time.Hour),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{"example.test", "localhost"},
		PermittedIPRanges: []*net.IPNet{
			{IP: net.IPv4(198, 51, 100, 0).To4(), Mask: net.CIDRMask(24, 32)},
			{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)},
		},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "edge-ca.pem")
	writeFile(t, caPath, string(caPEM), 0o600)
	sum := sha256.Sum256(caPEM)

	wrongKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	wrongTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "wrong-root-test"},
		NotBefore:             now,
		NotAfter:              now.Add(48 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	wrongDER, err := x509.CreateCertificate(rand.Reader, wrongTmpl, wrongTmpl, &wrongKey.PublicKey, wrongKey)
	require.NoError(t, err)
	wrongCert, err := x509.ParseCertificate(wrongDER)
	require.NoError(t, err)
	wrongPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: wrongDER})

	return &remotePKI{
		dir:        dir,
		caPath:     caPath,
		caSHA256:   hex.EncodeToString(sum[:]),
		caCert:     caCert,
		caKey:      caKey,
		wrongCAPEM: wrongPEM,
		wrongCA:    wrongCert,
		wrongKey:   wrongKey,
	}
}

func (p *remotePKI) issueLeaf(t *testing.T, signer *x509.Certificate, signerKey *ecdsa.PrivateKey, cn string, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now().Add(-time.Hour)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<60))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now,
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &leafKey.PublicKey, signerKey)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return pair
}

func sha256FileHex(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test fixture file
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type remoteTrustEntry struct {
	CAPath            string `json:"ca_path"`
	CASHA256          string `json:"ca_sha256"`
	TokenHelperPath   string `json:"token_helper_path"`
	TokenHelperSHA256 string `json:"token_helper_sha256"`
	Generation        int    `json:"generation"`
	Disabled          *bool  `json:"disabled,omitempty"`
}

func writeRemoteTrustJSON(t *testing.T, realHome string, origins map[string]remoteTrustEntry) {
	t.Helper()
	cfgDir := filepath.Join(realHome, ".config", "drydock")
	require.NoError(t, os.MkdirAll(cfgDir, 0o700))
	path := filepath.Join(cfgDir, "remote-trust.json")
	raw, err := json.MarshalIndent(origins, "", "  ")
	require.NoError(t, err)
	writeFile(t, path, string(raw)+"\n", 0o600)
}

func writeTokenHelper(t *testing.T, path, logPath string) string {
	t.Helper()
	script := "#!/bin/sh\nset -eu\n"
	if logPath != "" {
		script += `printf '%s\n' "$*" >> "` + logPath + "\"\n"
	}
	script += "printf '%s\\n' '" + remoteTestBearer + "'\n"
	writeFile(t, path, script, 0o700)
	return sha256FileHex(t, path)
}

func startTLSServer(t *testing.T, cert tls.Certificate, handler http.Handler) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	return port
}

var (
	builtPRReviewOnce sync.Once
	builtPRReviewDir  string
	builtPRReviewPath string
	builtPRReviewErr  error
)

func buildRealPRReviewBinary(t *testing.T) string {
	t.Helper()
	builtPRReviewOnce.Do(func() {
		dir, err := os.MkdirTemp("", "drydock-pr-review-bin-*")
		if err != nil {
			builtPRReviewErr = err
			return
		}
		out := filepath.Join(dir, "pr-review")
		cmd := exec.CommandContext(context.Background(), "go", "build", "-mod=readonly", "-o", out, "./cmd/pr-review") //nolint:gosec // builds repo binary under test
		cmd.Dir = repoRoot(t)
		if res, berr := cmd.CombinedOutput(); berr != nil {
			_ = os.RemoveAll(dir)
			builtPRReviewErr = &exec.ExitError{Stderr: res}
			return
		}
		builtPRReviewDir = dir
		builtPRReviewPath = out
	})
	require.NoError(t, builtPRReviewErr, "build ./cmd/pr-review")
	return builtPRReviewPath
}

// TestOrchestratorBridgeToolsListParity proves hack/orchestrator-bridge.py's static tools/list
// matches live orchestration.New(...) POST /mcp tools/list byte-for-byte, and exercises a live
// tools/call through the bridge over TLS with X-Drydock-Edge and X-Drydock-Acceptance-ID.
func TestOrchestratorBridgeToolsListParity(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	tmp := t.TempDir()
	pki := newRemotePKI(t, filepath.Join(tmp, "pki"))
	cert := pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost"}, nil)

	// Minimal fake controller for orchestration.New (not hit by initialize/tools/list/list_agents).
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(controller.Close)

	var seenAcceptID atomic.Value
	var edgeHandler http.Handler
	port := startTLSServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-Drydock-Acceptance-ID"); id != "" {
			seenAcceptID.Store(id)
		}
		w.Header().Set("X-Drydock-Edge", "agentgateway")
		edgeHandler.ServeHTTP(w, r)
	}))
	portInt, err := strconv.Atoi(port)
	require.NoError(t, err)

	review := func(_ context.Context, token, audience string) (orchestration.Identity, error) {
		if token == remoteTestBearer && audience == orchestration.Audience {
			var id orchestration.Identity
			id.Authenticated = true
			id.Audiences = []string{orchestration.Audience}
			id.User.Username = remoteTestSubject
			id.User.UID = "uid-test-1"
			return id, nil
		}
		return orchestration.Identity{}, nil
	}
	edgeHandler, err = orchestration.New(orchestration.Config{
		Hostname:   "localhost",
		PublicPort: portInt,
		Audience:   orchestration.Audience,
		Subjects:   []string{remoteTestSubject},
		Agents:     []string{"review"},
	}, review, controller.URL, controller.Client())
	require.NoError(t, err)

	// 1. Query live orchestration.New POST /mcp directly for tools/list.
	pool := x509.NewCertPool()
	caBytes, err := os.ReadFile(pki.caPath)
	require.NoError(t, err)
	require.True(t, pool.AppendCertsFromPEM(caBytes))
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}
	origin := "https://localhost:" + port
	doMCP := func(payload string) map[string]any {
		req, rerr := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/mcp", strings.NewReader(payload))
		require.NoError(t, rerr)
		req.Header.Set("Authorization", "Bearer "+remoteTestBearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		resp, derr := client.Do(req)
		require.NoError(t, derr)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, ierr := io.ReadAll(resp.Body)
		require.NoError(t, ierr)
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	initLive := doMCP(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"parity-test","version":"1.0"}}}`)
	require.Contains(t, initLive, "result")
	liveToolsResp := doMCP(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	liveResult, ok := liveToolsResp["result"].(map[string]any)
	require.True(t, ok)
	liveToolsJSON, err := json.Marshal(liveResult["tools"])
	require.NoError(t, err)

	// 2. Run hack/orchestrator-bridge.py bridge and compare tools/list byte-for-byte.
	realHome := filepath.Join(tmp, "home")
	scratchHome := filepath.Join(tmp, "scratch")
	require.NoError(t, os.MkdirAll(scratchHome, 0o700))
	helperPath := filepath.Join(tmp, "helper.sh")
	helperSHA := writeTokenHelper(t, helperPath, "")
	writeRemoteTrustJSON(t, realHome, map[string]remoteTrustEntry{
		origin: {
			CAPath:            pki.caPath,
			CASHA256:          pki.caSHA256,
			TokenHelperPath:   helperPath,
			TokenHelperSHA256: helperSHA,
			Generation:        1,
		},
	})

	cmd := exec.CommandContext(t.Context(), remoteTestPythonPath, "-I", "-B", "-W", "always", //nolint:gosec // repo script
		filepath.Join(root, "hack", "orchestrator-bridge.py"),
		"bridge",
		"--origin", origin,
		"--root", root,
		"--real-home", realHome,
		"--scratch-home", scratchHome,
		"--platform", "existing",
		"--acceptance-id", remoteTestAcceptID,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())

	reader := bufio.NewReader(stdout)
	sendLine := func(line string) map[string]any {
		_, werr := io.WriteString(stdin, line+"\n")
		require.NoError(t, werr)
		raw, rerr := reader.ReadBytes('\n')
		require.NoError(t, rerr, "stderr=%s", stderr.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}

	bridgeInit := sendLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	require.Contains(t, bridgeInit, "result")

	bridgeToolsResp := sendLine(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	bridgeResult, ok := bridgeToolsResp["result"].(map[string]any)
	require.True(t, ok)
	bridgeToolsJSON, err := json.Marshal(bridgeResult["tools"])
	require.NoError(t, err)

	assert.JSONEq(t, string(liveToolsJSON), string(bridgeToolsJSON), "bridge static tools/list must match live orchestration.New")

	// 3. Live tools/call (list_agents) through bridge reaches live orchestration.New over TLS.
	callResp := sendLine(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`)
	require.Contains(t, callResp, "result", "callResp=%v stderr=%s", callResp, stderr.String())
	callJSON, err := json.Marshal(callResp["result"])
	require.NoError(t, err)
	assert.Contains(t, string(callJSON), "review")
	assert.Equal(t, remoteTestAcceptID, seenAcceptID.Load())

	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait(), "stderr=%s", stderr.String())
	assert.Empty(t, stderr.String(), "zero warnings under -W always")
}

// TestRemoteMultiConsumerTLS qualifies the 1-tier name-constrained CA across all three real TLS
// consumers: Python bridge, /usr/bin/curl -q, and real built Go cmd/pr-review.
func TestRemoteMultiConsumerTLS(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	prReviewBin := buildRealPRReviewBinary(t)
	tmp := t.TempDir()
	pki := newRemotePKI(t, filepath.Join(tmp, "pki"))

	curlPath, err := exec.LookPath("curl")
	require.NoError(t, err)

	leaves := []struct {
		name      string
		host      string
		cert      tls.Certificate
		wantValid bool
	}{
		{
			name:      "valid_localhost",
			host:      "localhost",
			cert:      pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost"}, nil),
			wantValid: true,
		},
		{
			name:      "valid_dns",
			host:      remoteTestHost,
			cert:      pki.issueLeaf(t, pki.caCert, pki.caKey, remoteTestHost, []string{remoteTestHost}, nil),
			wantValid: true,
		},
		{
			name:      "dual_dns_violation",
			host:      "localhost",
			cert:      pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost", remoteTestEvilHost}, nil),
			wantValid: false,
		},
		{
			name:      "dual_ip_violation",
			host:      "localhost",
			cert:      pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost"}, []net.IP{net.IPv4(203, 0, 113, 9)}),
			wantValid: false,
		},
		{
			name:      "wrong_root",
			host:      "localhost",
			cert:      pki.issueLeaf(t, pki.wrongCA, pki.wrongKey, "localhost", []string{"localhost"}, nil),
			wantValid: false,
		},
		{
			name:      "wrong_host",
			host:      "localhost",
			cert:      pki.issueLeaf(t, pki.caCert, pki.caKey, remoteTestOtherHost, []string{remoteTestOtherHost}, nil),
			wantValid: false,
		},
	}

	for _, tc := range leaves {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int64
			var port string
			port = startTLSServer(t, tc.cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("X-Drydock-Edge", "agentgateway")
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/mcp":
					var req struct {
						ID any `json:"id"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"content": []map[string]string{{"type": "text", "text": "ok"}}},
					})
				case "/agents/kagent/review/.well-known/agent-card.json":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"name": "review",
						"supportedInterfaces": []map[string]string{{
							"protocolBinding": "JSONRPC",
							"protocolVersion": "1.0",
							"tenant":          "kagent/review",
							"url":             "https://" + tc.host + ":" + port + "/agents/kagent/review",
						}},
					})
				default:
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				}
			}))
			origin := "https://" + tc.host + ":" + port

			subTmp := t.TempDir()
			realHome := filepath.Join(subTmp, "home")
			scratchHome := filepath.Join(subTmp, "scratch")
			require.NoError(t, os.MkdirAll(scratchHome, 0o700))
			helperPath := filepath.Join(subTmp, "helper.sh")
			helperSHA := writeTokenHelper(t, helperPath, "")
			writeRemoteTrustJSON(t, realHome, map[string]remoteTrustEntry{
				origin: {
					CAPath:            pki.caPath,
					CASHA256:          pki.caSHA256,
					TokenHelperPath:   helperPath,
					TokenHelperSHA256: helperSHA,
					Generation:        1,
				},
			})

			// Consumer 1: Python bridge.
			before := hits.Load()
			bCmd := exec.CommandContext(t.Context(), remoteTestPythonPath, "-I", "-B", "-W", "always", //nolint:gosec // repo script
				filepath.Join(root, "hack", "orchestrator-bridge.py"),
				"bridge",
				"--origin", origin,
				"--root", root,
				"--real-home", realHome,
				"--scratch-home", scratchHome,
				"--platform", "existing",
				"--connect-host", "127.0.0.1",
			)
			bStdin, err := bCmd.StdinPipe()
			require.NoError(t, err)
			bStdout, err := bCmd.StdoutPipe()
			require.NoError(t, err)
			var bStderr bytes.Buffer
			bCmd.Stderr = &bStderr
			require.NoError(t, bCmd.Start())
			bReader := bufio.NewReader(bStdout)
			_, err = io.WriteString(bStdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`+"\n")
			require.NoError(t, err)
			_, err = bReader.ReadBytes('\n')
			require.NoError(t, err, "bridge init stderr=%s", bStderr.String())
			_, err = io.WriteString(bStdin, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`+"\n")
			require.NoError(t, err)
			callLine, err := bReader.ReadBytes('\n')
			require.NoError(t, err, "bridge call stderr=%s", bStderr.String())
			require.NoError(t, bStdin.Close())
			require.NoError(t, bCmd.Wait(), "bridge stderr=%s", bStderr.String())
			assert.Empty(t, bStderr.String())
			var callResp map[string]any
			require.NoError(t, json.Unmarshal(callLine, &callResp))
			if tc.wantValid {
				assert.Contains(t, callResp, "result")
				assert.Equal(t, before+1, hits.Load())
			} else {
				errObj, ok := callResp["error"].(map[string]any)
				require.True(t, ok, "expected error, got %v", callResp)
				assert.Equal(t, "certificate validation failed", errObj["message"])
				assert.Equal(t, before, hits.Load(), "bridge must send zero bearer bytes on bad leaf")
			}

			// Consumer 2: /usr/bin/curl -q.
			curlBefore := hits.Load()
			cCmd := exec.CommandContext(t.Context(), curlPath, "-q", "-sS", //nolint:gosec // system curl
				"--proto", "=https", "--tlsv1.2",
				"--cacert", pki.caPath,
				"--resolve", tc.host+":"+port+":127.0.0.1",
				origin+"/health",
			)
			cOut, cErr := cCmd.CombinedOutput()
			if tc.wantValid {
				require.NoError(t, cErr, "curl should accept %s: %s", tc.name, string(cOut))
				assert.Equal(t, curlBefore+1, hits.Load())
			} else {
				require.Error(t, cErr, "curl should reject %s (output=%s)", tc.name, string(cOut))
				assert.Equal(t, curlBefore, hits.Load(), "curl must send zero HTTP requests on bad leaf %s", tc.name)
			}

			// Consumer 3: Real built Go cmd/pr-review binary (for localhost leaves).
			if tc.host == "localhost" {
				goBefore := hits.Load()
				recDir := filepath.Join(subTmp, "rec")
				require.NoError(t, os.MkdirAll(recDir, 0o700))
				receiptPath := filepath.Join(recDir, "receipt.json")
				writeFile(t, receiptPath, `{"version":2,"gateway_origin":"`+origin+`","reviewer":"kagent/review","message_id":"m1","context_id":"c1","task_id":"t1","state":"TASK_STATE_WORKING","prompt_sha256":"`+strings.Repeat("a", 64)+`","snapshot":{"base":"`+strings.Repeat("a", 40)+`","head":"`+strings.Repeat("b", 40)+`","paths":{"a.txt":1}}}`+"\n", 0o600)
				pCmd := exec.CommandContext(t.Context(), prReviewBin, "get", "--receipt", receiptPath) //nolint:gosec // real compiled binary
				pCmd.Env = []string{
					"PATH=/usr/bin:/bin",
					"HOME=" + scratchHome,
					"DRYDOCK_GATEWAY_URL=" + origin,
					"DRYDOCK_GATEWAY_CA=" + pki.caPath,
				}
				pCmd.Stdin = strings.NewReader(remoteTestBearer + "\n")
				pOut, pErr := pCmd.CombinedOutput()
				if tc.wantValid {
					// card lookup + GetTask reached server (GetTask returns 200 {"ok":true}, which proves TLS succeeded).
					assert.Greater(t, hits.Load(), goBefore, "Go cmd/pr-review must connect on valid leaf (out=%s)", string(pOut))
				} else {
					require.Error(t, pErr, "Go cmd/pr-review must reject %s", tc.name)
					assert.Equal(t, goBefore, hits.Load(), "Go cmd/pr-review must send zero HTTP requests on bad leaf %s (out=%s)", tc.name, string(pOut))
				}
			}
		})
	}
}

// TestPRReviewRemoteGenerationAndInterceptor runs hack/pr-review.sh with the REAL compiled cmd/pr-review
// binary against a synthetic TLS A2A server with zero kubectl installed, verifying:
//   - SendMessage == 1 on submit + 0 on get
//   - atomic 0600 <receipt>.gen creation and generation binding across submit/get/cancel/verify-mcp
//   - all 4 -receipt flag forms, sibling flag skipping (--criteria -receipt=decoy), duplicate rejection,
//     and bare relative filename "review receipt.json"
//   - failed submit removes .gen; successful submit preserves .gen
//   - retire-orphan-gen succeeds when receipt absent and refuses when receipt exists
func TestPRReviewRemoteGenerationAndInterceptor(t *testing.T) {
	t.Parallel()
	prReviewBin := buildRealPRReviewBinary(t)

	tmp := t.TempDir()
	pki := newRemotePKI(t, filepath.Join(tmp, "pki"))
	cert := pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost"}, nil)

	var sendCount, getCount, failSend atomic.Int64
	var savedMsgMu sync.Mutex
	var savedMsg map[string]any
	var port string
	port = startTLSServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+remoteTestBearer {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Drydock-Edge", "agentgateway")
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/agents/kagent/review/.well-known/agent-card.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "review",
				"supportedInterfaces": []map[string]string{{
					"protocolBinding": "JSONRPC",
					"protocolVersion": "1.0",
					"tenant":          "kagent/review",
					"url":             "https://localhost:" + port + "/agents/kagent/review",
				}},
			})
			return
		}
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
			Params struct {
				Message map[string]any `json:"message"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "SendMessage":
			sendCount.Add(1)
			if failSend.Load() != 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			savedMsgMu.Lock()
			savedMsg = req.Params.Message
			savedMsgMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"task": map[string]any{
						"id":        "task-remote-1",
						"contextId": "ctx-remote-1",
						"status":    map[string]string{"state": "TASK_STATE_WORKING"},
					},
				},
			})
		case "GetTask":
			getCount.Add(1)
			savedMsgMu.Lock()
			msg := savedMsg
			savedMsgMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"id":        "task-remote-1",
					"contextId": "ctx-remote-1",
					"status":    map[string]string{"state": "TASK_STATE_WORKING"},
					"history":   []map[string]any{msg},
				},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	origin := "https://localhost:" + port

	f := prReviewFixture(t, 0)
	// Replace stub client with REAL compiled cmd/pr-review binary and remove kubectl to prove 0 kubectl dependency.
	copyFile(t, prReviewBin, filepath.Join(f.rec, "client"), 0o700)
	require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))

	// Create a target git repo to review with two commits and a tracked file.
	targetRepo := filepath.Join(tmp, "target-repo")
	require.NoError(t, os.MkdirAll(targetRepo, 0o700))
	gitRun(t, targetRepo, "init", "-q")
	writeFile(t, filepath.Join(targetRepo, "a.txt"), "v1\n", 0o600)
	gitRun(t, targetRepo, "add", "a.txt")
	gitRun(t, targetRepo, "-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "-m", "base")
	baseCmd := exec.CommandContext(t.Context(), "git", "-C", targetRepo, "rev-parse", "HEAD") //nolint:gosec // fixed git command in temp repo
	baseOut, err := baseCmd.Output()
	require.NoError(t, err)
	baseSHA := strings.TrimSpace(string(baseOut))

	writeFile(t, filepath.Join(targetRepo, "a.txt"), "v2\n", 0o600)
	gitRun(t, targetRepo, "add", "a.txt")
	gitRun(t, targetRepo, "-c", "user.name=t", "-c", "user.email=t@example.test", "commit", "-q", "-m", "head")
	headCmd := exec.CommandContext(t.Context(), "git", "-C", targetRepo, "rev-parse", "HEAD") //nolint:gosec // fixed git command in temp repo
	headOut, err := headCmd.Output()
	require.NoError(t, err)
	headSHA := strings.TrimSpace(string(headOut))

	// Put criteria file at a sibling-flag-tricky path ("-receipt=decoy") to verify parser skips sibling values!
	workDir := filepath.Join(tmp, "work")
	require.NoError(t, os.MkdirAll(workDir, 0o700))
	criteriaFile := filepath.Join(workDir, "-receipt=decoy")
	writeFile(t, criteriaFile, "Check code quality.\n", 0o600)

	helperLog := filepath.Join(tmp, "helper.log")
	helperPath := filepath.Join(tmp, "token-helper.sh")
	helperSHA := writeTokenHelper(t, helperPath, helperLog)
	writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
		origin: {
			CAPath:            pki.caPath,
			CASHA256:          pki.caSHA256,
			TokenHelperPath:   helperPath,
			TokenHelperSHA256: helperSHA,
			Generation:        1,
		},
	})

	runInWorkDir := func(args []string, extra ...string) result {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "pr-review.sh"), args...) //nolint:gosec // fixture script
		cmd.Dir = workDir
		env := f.env(append([]string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL=" + origin}, extra...)...)
		f.writeTestEnv(t, env)
		cmd.Env = env
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		rerr := cmd.Run()
		res := result{stdout: out.String(), stderr: errb.String()}
		if rerr != nil {
			var ee *exec.ExitError
			require.ErrorAs(t, rerr, &ee)
			res.code = ee.ExitCode()
		}
		return res
	}

	// 1. Bare relative filename "review receipt.json" with bare relative --criteria -receipt=decoy
	// so parse_remote_receipt_arg genuinely skips a sibling flag value starting with "-receipt=".
	res := runInWorkDir([]string{
		"submit",
		"--repo", targetRepo,
		"--base", baseSHA,
		"--head", headSHA,
		"--criteria", "-receipt=decoy",
		"--receipt", "review receipt.json",
		"--", "a.txt",
	})
	require.Equal(t, 0, res.code, "stderr=%s stdout=%s", res.stderr, res.stdout)
	assert.Equal(t, int64(1), sendCount.Load(), "submit must call SendMessage exactly once")
	receiptPath := filepath.Join(workDir, "review receipt.json")
	genPath := receiptPath + ".gen"
	assert.FileExists(t, receiptPath)
	genInfo, err := os.Lstat(genPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), genInfo.Mode().Perm())
	genRaw, err := os.ReadFile(genPath) //nolint:gosec // fixture file
	require.NoError(t, err)
	assert.Equal(t, "generation=1\n", string(genRaw))

	// 2. All 4 -receipt flag forms succeed on get without sending another SendMessage.
	for _, form := range [][]string{
		{"get", "-receipt", "review receipt.json"},
		{"get", "--receipt", "review receipt.json"},
		{"get", "-receipt=review receipt.json"},
		{"get", "--receipt=review receipt.json"},
	} {
		gRes := runInWorkDir(form)
		require.Equal(t, 0, gRes.code, "form=%v stderr=%s", form, gRes.stderr)
	}
	assert.Equal(t, int64(1), sendCount.Load(), "get must never trigger SendMessage")
	assert.Equal(t, int64(4), getCount.Load())

	// 3. Duplicate -receipt and unknown flags/positional args before -- are rejected exit 2 before reserving .gen or minting.
	callsBefore := len(strings.Split(strings.TrimSpace(readFixtureFile(t, helperLog)), "\n"))
	dupRes := runInWorkDir([]string{"get", "-receipt", "review receipt.json", "--receipt=review receipt.json"})
	assert.Equal(t, 2, dupRes.code)
	assert.Contains(t, dupRes.stderr, "duplicate -receipt flag")
	assert.Len(t, strings.Split(strings.TrimSpace(readFixtureFile(t, helperLog)), "\n"), callsBefore)

	unknownGenReceipt := filepath.Join(workDir, "unknown-flag.json")
	for _, badArgs := range [][]string{
		{"submit", "--bogus-flag", "val", "--repo", targetRepo, "--base", baseSHA, "--head", headSHA, "--criteria", "-receipt=decoy", "--receipt", unknownGenReceipt, "--", "a.txt"},
		{"submit", "stray-positional", "--repo", targetRepo, "--base", baseSHA, "--head", headSHA, "--criteria", "-receipt=decoy", "--receipt", unknownGenReceipt, "--", "a.txt"},
		{"get", "--unknown-flag", "--receipt", unknownGenReceipt},
	} {
		uRes := runInWorkDir(badArgs)
		assert.Equal(t, 2, uRes.code, "args=%v stderr=%s", badArgs, uRes.stderr)
		assert.Contains(t, uRes.stderr, "invalid review command or arguments")
		assert.NoFileExists(t, unknownGenReceipt+".gen", "unknown flag must not create .gen")
		assert.Len(t, strings.Split(strings.TrimSpace(readFixtureFile(t, helperLog)), "\n"), callsBefore, "unknown flag must not mint token")
	}

	// 4. retire-orphan-gen refuses while receipt exists.
	retireLive := runInWorkDir([]string{"retire-orphan-gen", "-receipt", "review receipt.json"})
	assert.NotEqual(t, 0, retireLive.code)
	assert.FileExists(t, genPath)

	// 5. Generation advance rejects get/cancel/verify-mcp exit 2 before minting.
	writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
		origin: {
			CAPath:            pki.caPath,
			CASHA256:          pki.caSHA256,
			TokenHelperPath:   helperPath,
			TokenHelperSHA256: helperSHA,
			Generation:        2,
		},
	})
	for _, sub := range []string{"get", "cancel", "verify-mcp"} {
		beforeMints := len(strings.Split(strings.TrimSpace(readFixtureFile(t, helperLog)), "\n"))
		mRes := runInWorkDir([]string{sub, "--receipt", "review receipt.json"})
		assert.Equal(t, 2, mRes.code, "sub=%s stderr=%s", sub, mRes.stderr)
		assert.Contains(t, mRes.stderr, "does not match active trust generation")
		assert.Len(t, strings.Split(strings.TrimSpace(readFixtureFile(t, helperLog)), "\n"), beforeMints, "sub=%s must not mint on gen mismatch", sub)
	}

	// 6a. Failed submit before receipt creation cleans up its newly created .gen sidecar.
	preFailReceipt := filepath.Join(workDir, "pre-failed-submit.json")
	preFailRes := runInWorkDir([]string{
		"submit",
		"--repo", targetRepo,
		"--base", baseSHA,
		"--head", headSHA,
		"--criteria", filepath.Join(workDir, "missing-criteria.md"),
		"--receipt", preFailReceipt,
		"--", "a.txt",
	})
	assert.NotEqual(t, 0, preFailRes.code)
	assert.NoFileExists(t, preFailReceipt)
	assert.NoFileExists(t, preFailReceipt+".gen", "failed submit before receipt must remove unused .gen")

	// 6b. Failed submit after unresolved receipt creation preserves both the receipt and its .gen sidecar.
	failSend.Store(1)
	failReceipt := filepath.Join(workDir, "failed-submit.json")
	fRes := runInWorkDir([]string{
		"submit",
		"--repo", targetRepo,
		"--base", baseSHA,
		"--head", headSHA,
		"--criteria", criteriaFile,
		"--receipt", failReceipt,
		"--", "a.txt",
	})
	assert.NotEqual(t, 0, fRes.code)
	assert.FileExists(t, failReceipt)
	assert.FileExists(t, failReceipt+".gen", "failed submit after unresolved receipt must preserve .gen")

	// 7. Orphan .gen without receipt is retired cleanly by retire-orphan-gen (including leading-dash relative name).
	orphanReceipt := filepath.Join(workDir, "orphan.json")
	writeFile(t, orphanReceipt+".gen", "generation=1\n", 0o600)
	retireOrphan := runInWorkDir([]string{"retire-orphan-gen", "-receipt", orphanReceipt})
	assert.Equal(t, 0, retireOrphan.code, retireOrphan.stderr)
	assert.NoFileExists(t, orphanReceipt+".gen")

	// 8. Leading-dash relative receipt filename ("-rev.json") works across submit, get, and retire-orphan-gen.
	failSend.Store(0)
	dashRes := runInWorkDir([]string{
		"submit",
		"--repo", targetRepo,
		"--base", baseSHA,
		"--head", headSHA,
		"--criteria", "-receipt=decoy",
		"--receipt", "-rev.json",
		"--", "a.txt",
	})
	require.Equal(t, 0, dashRes.code, "stderr=%s stdout=%s", dashRes.stderr, dashRes.stdout)
	dashPath := filepath.Join(workDir, "-rev.json")
	assert.FileExists(t, dashPath)
	assert.FileExists(t, dashPath+".gen")
	dashGet := runInWorkDir([]string{"get", "--receipt", "-rev.json"})
	require.Equal(t, 0, dashGet.code, "stderr=%s", dashGet.stderr)
	require.NoError(t, os.Remove(dashPath))
	dashRetire := runInWorkDir([]string{"retire-orphan-gen", "--receipt", "-rev.json"})
	require.Equal(t, 0, dashRetire.code, "stderr=%s", dashRetire.stderr)
	assert.NoFileExists(t, dashPath+".gen")
}

func readFixtureFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // test fixture file
	require.NoError(t, err)
	return string(raw)
}

// TestDisposableTokenHelper exercises hack/disposable-token-helper.sh positive and negative paths,
// including live kube-system/drydock-e2e-disposable marker verification and strict origin/TTL/caller gating.
func TestDisposableTokenHelper(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	pki := newRemotePKI(t, filepath.Join(tmp, "pki"))

	dispClusterUID := "disp-uid-0123456789abcdef"
	dispKC := filepath.Join(tmp, "disp-kubeconfig")
	writeFile(t, dispKC, `apiVersion: v1
kind: Config
clusters:
- name: d
  cluster:
    server: https://127.0.0.1:6443
    certificate-authority-data: Y2E=
users:
- name: u
  user:
    client-certificate-data: Y2VydA==
    client-key-data: a2V5
contexts:
- name: c
  context:
    cluster: d
    user: u
current-context: c
`, 0o600)
	apiCASum := sha256.Sum256([]byte("ca"))
	apiCASHA := hex.EncodeToString(apiCASum[:])

	makeDispFixture := func(t *testing.T, origin string) (*fixture, string, string) {
		t.Helper()
		f := newFixture(t, "disposable-token-helper.sh", "gateway-client.sh", "orchestrator-bridge.py")
		f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
		f.trusted(t, "kubectl", `case " $* " in
  *" get configmap drydock-e2e-disposable "*)
    if [ -n "${DISP_NO_MARKER:-}" ]; then
      echo 'NotFound' >&2
      exit 1
    fi
    uid="${DISP_CLUSTER_UID}"
    [ -z "${DISP_BAD_MARKER:-}" ] || uid="wrong-uid"
    printf '{"kind":"ConfigMap","metadata":{"name":"drydock-e2e-disposable","namespace":"kube-system"},"data":{"mode":"disposable","disposable":"true","cluster_uid":"%s","api_server":"https://127.0.0.1:6443"}}\n' "$uid" ;;
  *" create token "*)
    printf '%s\n' "`+remoteTestBearer+`" ;;
  *) exit 64 ;;
esac`)
		helperPath := filepath.Join(f.root, "hack", "disposable-token-helper.sh")
		helperSHA := sha256FileHex(t, helperPath)
		trustPath := filepath.Join(t.TempDir(), "disposable-trust.json")
		trustDoc := map[string]any{
			"api_server":          "https://127.0.0.1:6443",
			"api_ca_sha256":       apiCASHA,
			"kubeconfig_path":     dispKC,
			"cluster_uid":         dispClusterUID,
			"gateway_url":         origin,
			"ca_path":             pki.caPath,
			"ca_sha256":           pki.caSHA256,
			"token_helper_path":   helperPath,
			"token_helper_sha256": helperSHA,
			"generation":          1,
		}
		rawTrust, err := json.MarshalIndent(trustDoc, "", "  ")
		require.NoError(t, err)
		writeFile(t, trustPath, string(rawTrust)+"\n", 0o600)
		return f, trustPath, sha256FileHex(t, trustPath)
	}

	for _, okOrigin := range []string{"https://disposable.example.test:8443", "https://localhost:18443"} {
		t.Run("positive "+okOrigin, func(t *testing.T) {
			t.Parallel()
			f, trustPath, trustSHA := makeDispFixture(t, okOrigin)
			res := f.run(t, "disposable-token-helper.sh", []string{"--ttl", "1800", "--caller", "orchestrator"},
				"DRYDOCK_PLATFORM=disposable",
				"DRYDOCK_DISPOSABLE_TRUST_FILE="+trustPath,
				"DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
				"DRYDOCK_GATEWAY_URL="+okOrigin,
				"DISP_CLUSTER_UID="+dispClusterUID,
			)
			require.Equal(t, 0, res.code, "stderr=%s", res.stderr)
			assert.Empty(t, res.stderr)
			assert.Equal(t, remoteTestBearer+"\n", res.stdout)
			calls := strings.Join(f.callsTo(t, "kubectl"), "\n")
			assert.Contains(t, calls, "get\tconfigmap\tdrydock-e2e-disposable")
			assert.Contains(t, calls, "create\ttoken\tdrydock-orchestrator\t--audience\tkagent-invocation\t--duration\t1800s")
		})
	}

	negCases := []struct {
		name      string
		origin    string
		args      []string
		override  func(trustPath, trustSHA string) []string
		wantErr   string
		persistCA bool
	}{
		{
			name:   "non-disposable platform refused",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "orchestrator"},
			override: func(_, _ string) []string {
				return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443"}
			},
			wantErr: "DRYDOCK_PLATFORM=disposable",
		},
		{
			name:   "disallowed prod origin refused",
			origin: "https://prod.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "orchestrator"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://prod.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "https://disposable.*",
		},
		{
			name:   "ttl below 600 refused",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "599", "--caller", "orchestrator"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "600",
		},
		{
			name:   "ttl above 3600 refused",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "3601", "--caller", "orchestrator"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "3600",
		},
		{
			name:   "unknown caller refused",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "bogus"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "caller",
		},
		{
			name:   "wrong disposable trust sha256 refused",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "orchestrator"},
			override: func(tp, _ string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + strings.Repeat("0", 64),
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "sha256",
		},
		{
			name:   "mismatched cluster marker refuses mint",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "orchestrator"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
					"DISP_BAD_MARKER=1",
				}
			},
			wantErr: "cluster_uid",
		},
		{
			name:   "missing cluster marker refuses mint",
			origin: "https://disposable.example.test:8443",
			args:   []string{"--ttl", "1800", "--caller", "orchestrator"},
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
					"DISP_NO_MARKER=1",
				}
			},
			wantErr: "missing or unreadable",
		},
		{
			name:      "persistent cluster-trust.json collision refuses mint",
			origin:    "https://disposable.example.test:8443",
			args:      []string{"--ttl", "1800", "--caller", "orchestrator"},
			persistCA: true,
			override: func(tp, ts string) []string {
				return []string{
					"DRYDOCK_PLATFORM=disposable",
					"DRYDOCK_DISPOSABLE_TRUST_FILE=" + tp,
					"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + ts,
					"DRYDOCK_GATEWAY_URL=https://disposable.example.test:8443",
					"DISP_CLUSTER_UID=" + dispClusterUID,
				}
			},
			wantErr: "collides with enrolled persistent cluster-trust.json",
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f2, trustPath, trustSHA := makeDispFixture(t, tc.origin)
			if tc.persistCA {
				cfgDir := filepath.Join(f2.home, ".config", "drydock")
				require.NoError(t, os.MkdirAll(cfgDir, 0o700))
				writeFile(t, filepath.Join(cfgDir, "cluster-trust.json"),
					`{"api_server":"https://127.0.0.1:6443","api_ca_sha256":"`+apiCASHA+`"}`+"\n", 0o600)
			}
			res := f2.run(t, "disposable-token-helper.sh", tc.args, tc.override(trustPath, trustSHA)...)
			assert.NotEqual(t, 0, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, strings.ToLower(res.stderr), strings.ToLower(tc.wantErr))
			assert.NotContains(t, strings.Join(f2.callsTo(t, "kubectl"), "\n"), "create\ttoken", "must never mint on negative case")
		})
	}
}

// TestRemoteOrchestratorAndTaskIntegration tests 3-way routing, orchestrator.sh bridge/print-config/header,
// and task.sh remote TIMEOUT_MAX=3540, #gen=N, X-Drydock-Acceptance-ID derivation, and live generation recheck.
func TestRemoteOrchestratorAndTaskIntegration(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	pki := newRemotePKI(t, filepath.Join(tmp, "pki"))
	cert := pki.issueLeaf(t, pki.caCert, pki.caKey, "localhost", []string{"localhost"}, nil)

	t.Run("orchestrator.sh remote print-config emits pure stdio + 7 tools, header fails closed exit 2, bridge preserves stdin & cleans scratch on SIGTERM", func(t *testing.T) {
		t.Parallel()
		var mcpHits atomic.Int64
		port := startTLSServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mcpHits.Add(1)
			w.Header().Set("X-Drydock-Edge", "agentgateway")
			w.Header().Set("Content-Type", "application/json")
			var req struct {
				ID any `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]string{{"type": "text", "text": "bridge-ok"}}},
			})
		}))
		origin := "https://localhost:" + port

		f := orchFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
		helperPath := filepath.Join(f.rec, "helper.sh")
		helperSHA := writeTokenHelper(t, helperPath, "")
		writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
			origin: {
				CAPath:            pki.caPath,
				CASHA256:          pki.caSHA256,
				TokenHelperPath:   helperPath,
				TokenHelperSHA256: helperSHA,
				Generation:        1,
			},
		})

		// print-config on enrolled remote emits pure stdio + all 7 tools.
		pcRes := f.run(t, "orchestrator.sh", []string{"print-config"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin)
		require.Equal(t, 0, pcRes.code, pcRes.stderr)
		assert.NotContains(t, pcRes.stdout, "headersHelper")
		assert.NotContains(t, pcRes.stdout, "NODE_EXTRA_CA_CERTS")
		assert.NotContains(t, pcRes.stdout, "CODEX_CA_CERTIFICATE")
		assert.Contains(t, pcRes.stdout, `"type":"stdio"`)
		assert.Contains(t, pcRes.stdout, `"args":["bridge","--origin","`+origin+`"]`)
		for _, tool := range []string{"list_agents", "prepare_invoke", "invoke_agent", "find_invocation", "list_sessions", "list_tasks", "get_task"} {
			assert.Contains(t, pcRes.stdout, `"mcp__drydock__`+tool+`"`)
			assert.Contains(t, pcRes.stdout, "[mcp_servers.drydock.tools."+tool+"]\napproval_mode = \"prompt\"\n")
		}

		// header fails closed exit 2 on enrolled remote and on non-loopback CLAUDE_CODE_MCP_SERVER_URL.
		hdrRes := f.run(t, "orchestrator.sh", []string{"header"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin)
		assert.Equal(t, 2, hdrRes.code)
		assert.Empty(t, hdrRes.stdout)
		hdrNonLoop := f.run(t, "orchestrator.sh", []string{"header"}, "DRYDOCK_GATEWAY_URL=", "CLAUDE_CODE_MCP_SERVER_URL=https://other.example.test/mcp")
		assert.Equal(t, 2, hdrNonLoop.code)
		assert.Empty(t, hdrNonLoop.stdout)

		// Branch 1 refuses DRYDOCK_TOKEN_HELPER exit 2.
		br1Res := f.run(t, "orchestrator.sh", []string{"print-config"}, "DRYDOCK_GATEWAY_URL=https://localhost:18443", "DRYDOCK_TOKEN_HELPER="+helperPath)
		assert.Equal(t, 2, br1Res.code)

		// bridge rejects --connect-host.
		badFlag := f.run(t, "orchestrator.sh", []string{"bridge", "--origin", origin, "--connect-host", "127.0.0.1"}, "DRYDOCK_PLATFORM=existing")
		assert.Equal(t, 2, badFlag.code)

		// bridge canonicalizes DRYDOCK_GATEWAY_URL identically to --origin for equivalent IPv6 origins.
		ipv6Canon := "https://[2001:db8::1]:8443"
		ipv6Expanded := "https://[2001:0db8::1]:8443"
		writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
			origin: {
				CAPath:            pki.caPath,
				CASHA256:          pki.caSHA256,
				TokenHelperPath:   helperPath,
				TokenHelperSHA256: helperSHA,
				Generation:        1,
			},
			ipv6Canon: {
				CAPath:            pki.caPath,
				CASHA256:          pki.caSHA256,
				TokenHelperPath:   helperPath,
				TokenHelperSHA256: helperSHA,
				Generation:        1,
			},
		})
		for _, pair := range [][2]string{
			{ipv6Canon, ipv6Expanded},
			{ipv6Expanded, ipv6Canon},
		} {
			eqRes := f.run(t, "orchestrator.sh", []string{"bridge", "--origin", pair[0]}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+pair[1])
			assert.Equal(t, 0, eqRes.code, "origin=%s env=%s stderr=%s", pair[0], pair[1], eqRes.stderr)
		}
		diffRes := f.run(t, "orchestrator.sh", []string{"bridge", "--origin", ipv6Canon}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL=https://[2001:db8::2]:8443")
		assert.Equal(t, 2, diffRes.code)
		assert.Contains(t, diffRes.stderr, "--origin differs from DRYDOCK_GATEWAY_URL")

		// bridge preserves stdin (<&0 &) through initialize, tools/list, and live tools/call; cleans SCRATCH_HOME on SIGTERM.
		scratchParent := shortTmp(t)
		require.NoError(t, os.MkdirAll(scratchParent, 0o700))
		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "orchestrator.sh"), "bridge", "--origin", origin) //nolint:gosec // fixture script
		cmd.Env = f.env("DRYDOCK_PLATFORM=existing", "TMPDIR="+scratchParent)
		f.writeTestEnv(t, cmd.Env)
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err := cmd.StdoutPipe()
		require.NoError(t, err)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		require.NoError(t, cmd.Start())

		rdr := bufio.NewReader(stdout)
		_, err = io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`+"\n")
		require.NoError(t, err)
		line1, err := rdr.ReadString('\n')
		require.NoError(t, err, "stderr=%s", stderr.String())
		assert.Contains(t, line1, `"protocolVersion":"2025-11-25"`)

		_, err = io.WriteString(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}`+"\n")
		require.NoError(t, err)
		line2, err := rdr.ReadString('\n')
		require.NoError(t, err, "stderr=%s", stderr.String())
		assert.Contains(t, line2, `"bridge-ok"`)
		assert.Equal(t, int64(1), mcpHits.Load())

		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		_ = cmd.Wait()
		assert.Empty(t, leftovers(t, scratchParent), "orchestrator.sh bridge must clean SCRATCH_HOME on SIGTERM")
	})

	t.Run("task.sh remote TIMEOUT_MAX=3540, #gen=N, acceptance-id derivation, CA byte-hash verify, and live generation recheck on retry", func(t *testing.T) {
		t.Parallel()
		var sendAcceptIDs, getAcceptIDs, sendMsgIDs []string
		var mu sync.Mutex
		var failFirstSend atomic.Int64
		var onFirstFailure func()

		port := startTLSServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Drydock-Edge", "agentgateway")
			w.Header().Set("Content-Type", "application/json")
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
				Params struct {
					Message struct {
						MessageID string `json:"messageId"`
					} `json:"message"`
				} `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			switch req.Method {
			case "SendMessage":
				sendAcceptIDs = append(sendAcceptIDs, r.Header.Get("X-Drydock-Acceptance-ID"))
				sendMsgIDs = append(sendMsgIDs, req.Params.Message.MessageID)
			case "GetTask":
				getAcceptIDs = append(getAcceptIDs, r.Header.Get("X-Drydock-Acceptance-ID"))
			}
			mu.Unlock()
			if req.Method == "SendMessage" && failFirstSend.CompareAndSwap(1, 0) {
				if onFirstFailure != nil {
					onFirstFailure()
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			switch req.Method {
			case "SendMessage":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"task": map[string]any{
							"id":        "task-remote-9",
							"contextId": "ctx-remote-9",
							"status":    map[string]string{"state": "TASK_STATE_WORKING"},
						},
					},
				})
			case "GetTask":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"id":        "task-remote-9",
						"contextId": "ctx-remote-9",
						"status":    map[string]string{"state": "TASK_STATE_COMPLETED"},
						"artifacts": []map[string]any{{
							"parts": []map[string]string{{"text": "remote-task-done"}},
						}},
					},
				})
			}
		}))
		origin := "https://localhost:" + port

		f := gatewayFixture(t, "task.sh")
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
		f.stub(t, "sleep", "exit 0")
		helperLog := filepath.Join(f.rec, "helper.log")
		helperPath := filepath.Join(f.rec, "helper.sh")
		helperSHA := writeTokenHelper(t, helperPath, helperLog)
		writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
			origin: {
				CAPath:            pki.caPath,
				CASHA256:          pki.caSHA256,
				TokenHelperPath:   helperPath,
				TokenHelperSHA256: helperSHA,
				Generation:        1,
			},
		})

		// KAGENT_TASK_TIMEOUT=3541 refused on remote before minting.
		badTO := f.run(t, "task.sh", []string{"hello"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "KAGENT_TASK_TIMEOUT=3541")
		assert.NotEqual(t, 0, badTO.code)
		assert.Contains(t, badTO.stderr, "3540")
		assert.NoFileExists(t, helperLog)

		// Invalid acceptance ID refused exit 2 before minting.
		badAcc := f.run(t, "task.sh", []string{"hello"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "DRYDOCK_GATEWAY_ACCEPTANCE_ID=bad")
		assert.Equal(t, 2, badAcc.code)
		assert.NoFileExists(t, helperLog)

		// Caller-supplied DRYDOCK_GATEWAY_CA at different path with matching bytes (0600) succeeds; 0644 fails closed exit 2.
		altCA := filepath.Join(f.rec, "alt-ca.pem")
		copyFile(t, pki.caPath, altCA, 0o600)
		badPermCA := filepath.Join(f.rec, "badperm-ca.pem")
		copyFile(t, pki.caPath, badPermCA, 0o644)
		permRes := f.run(t, "task.sh", []string{"hello"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "DRYDOCK_GATEWAY_CA="+badPermCA)
		assert.Equal(t, 2, permRes.code)

		// Valid remote task with KAGENT_TASK_TIMEOUT=3540 (caps helper --ttl at 3600), altCA, and acceptance ID -> succeeds and sends derived GetTask acceptance ID.
		okRes := f.run(t, "task.sh", []string{"hello"},
			"DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "KAGENT_TASK_TIMEOUT=3540",
			"DRYDOCK_GATEWAY_CA="+altCA, "DRYDOCK_GATEWAY_ACCEPTANCE_ID="+remoteTestAcceptID)
		require.Equal(t, 0, okRes.code, "stderr=%s", okRes.stderr)
		assert.Equal(t, "remote-task-done\n", okRes.stdout)
		assert.Contains(t, readFixtureFile(t, helperLog), "--ttl 3600 --caller task")

		sum := sha256.Sum256([]byte(remoteTestAcceptID + ":GetTask"))
		wantGetAcceptID := "drydock-acceptance-" + hex.EncodeToString(sum[:])[:32]
		mu.Lock()
		require.Len(t, sendAcceptIDs, 1)
		require.Len(t, getAcceptIDs, 1)
		assert.Equal(t, remoteTestAcceptID, sendAcceptIDs[0])
		assert.Equal(t, wantGetAcceptID, getAcceptIDs[0])
		gen1MsgID := sendMsgIDs[0]
		mu.Unlock()

		// Generation bump changes #gen=<N> messageId bind; bumping during retry aborts retry with exit 2.
		writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
			origin: {
				CAPath:            pki.caPath,
				CASHA256:          pki.caSHA256,
				TokenHelperPath:   helperPath,
				TokenHelperSHA256: helperSHA,
				Generation:        2,
			},
		})
		okGen2 := f.run(t, "task.sh", []string{"hello"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "KAGENT_TASK_TIMEOUT=60")
		require.Equal(t, 0, okGen2.code, okGen2.stderr)
		mu.Lock()
		require.Len(t, sendMsgIDs, 2)
		gen2MsgID := sendMsgIDs[1]
		mu.Unlock()
		// Different generation produces different bind suffix (after timestamp/random prefix, last segment is bind hash).
		parts1 := strings.Split(gen1MsgID, "-")
		parts2 := strings.Split(gen2MsgID, "-")
		assert.NotEqual(t, parts1[len(parts1)-1], parts2[len(parts2)-1], "GATEWAY_LABEL #gen=<N> must change messageId bind across generations")

		// Generation bump during retry aborts before 2nd SendMessage attempt!
		failFirstSend.Store(1)
		onFirstFailure = func() {
			writeRemoteTrustJSON(t, f.home, map[string]remoteTrustEntry{
				origin: {
					CAPath:            pki.caPath,
					CASHA256:          pki.caSHA256,
					TokenHelperPath:   helperPath,
					TokenHelperSHA256: helperSHA,
					Generation:        3,
				},
			})
		}
		mu.Lock()
		sendsBefore := len(sendMsgIDs)
		mu.Unlock()
		abortRes := f.run(t, "task.sh", []string{"hello"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_GATEWAY_URL="+origin, "KAGENT_TASK_TIMEOUT=60")
		assert.Equal(t, 2, abortRes.code, "stderr=%s", abortRes.stderr)
		mu.Lock()
		assert.Len(t, sendMsgIDs, sendsBefore+1, "generation bump must abort retry before second SendMessage")
		mu.Unlock()
	})
}

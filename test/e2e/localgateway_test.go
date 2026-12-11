//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The private orchestration gateway make up installs on kind (hack/local-gateway.sh). With no
// DRYDOCK_GATEWAY_URL the suite reaches it as hack/task.sh does: one kubectl port-forward to its
// Service for the whole run, and the CA from its TLS Secret's chain, checked as check_local_chain does,
// in a private temporary file. DRYDOCK_GATEWAY_URL and DRYDOCK_GATEWAY_CA name a deployed gateway instead.
const localGatewayService = "orchestration"

var (
	localGatewayOnce   sync.Once
	localGatewayOrigin string
	localGatewayCA     string
	localGatewayErr    error
	localGatewayStop   = func() {}

	forwardLine = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([0-9]{1,5}) -> `)
)

// gatewayOriginAndCA returns the gateway origin and the CA file the suite trusts for it ("" for the
// system's trust store).
func gatewayOriginAndCA() (origin, caFile string, err error) {
	if url := os.Getenv("DRYDOCK_GATEWAY_URL"); url != "" {
		return url, os.Getenv("DRYDOCK_GATEWAY_CA"), nil
	}
	localGatewayOnce.Do(func() {
		localGatewayOrigin, localGatewayCA, localGatewayStop, localGatewayErr = openLocalGateway()
		if localGatewayStop == nil {
			localGatewayStop = func() {}
		}
	})
	return localGatewayOrigin, localGatewayCA, localGatewayErr
}

// stopLocalGateway ends the port-forward and removes the CA file; TestMain calls it after the run.
func stopLocalGateway() { localGatewayStop() }

func kubectlOutput(root string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...) //nolint:gosec // fixed tool, arguments from the test code
	cmd.Dir = root
	cmd.Env = baseEnv(root)
	return cmd.Output()
}

// localGatewayCAPEM returns the CA of the chain in the gateway listener's TLS Secret, once checkLocalChain
// accepts the chain.
func localGatewayCAPEM(root string) ([]byte, error) {
	name, err := kubectlOutput(root, "-n", nsKagent, "get", "gateway", localGatewayService, "-o",
		`jsonpath={.spec.listeners[?(@.name=="https")].tls.certificateRefs[0].name}`)
	if err != nil || len(name) == 0 {
		return nil, errors.New("no orchestration gateway on the cluster: run make orchestration (part of make up), or set DRYDOCK_GATEWAY_URL")
	}
	chain, err := kubectlOutput(root, "-n", nsKagent, "get", "secret", string(name), "-o",
		`go-template={{index .data "tls.crt" | base64decode}}`)
	if err != nil {
		return nil, fmt.Errorf("read the gateway's TLS Secret %s: %w", name, err)
	}
	ca, err := checkLocalChain(chain)
	if err != nil {
		return nil, fmt.Errorf("refusing the CA in the gateway's TLS Secret %s: %w; run make orchestration to reissue it", name, err)
	}
	return ca, nil
}

// The extensions local-gateway.sh issues, by OID: "CRITICAL VALUE", CRITICAL 1 or 0 and the DER value in
// hex, as LOCAL_CA_* and LOCAL_SERVER_EXTENSIONS in hack/gateway-client.sh. Besides them a certificate may
// carry only key identifiers (keyIDExtensions), and no extension twice.
var (
	localCAExtensions = map[string]string{
		"2.5.29.19": "1 30060101ff020100",                                           // basicConstraints CA:TRUE, pathlen:0
		"2.5.29.15": "1 03020106",                                                   // keyUsage keyCertSign, cRLSign
		"2.5.29.30": "1 301ba019300b82096c6f63616c686f7374300a87087f000001ffffffff", // permitted DNS:localhost, IP:127.0.0.1/32
	}
	localServerExtensions = map[string]string{
		"2.5.29.19": "1 3000",                                   // basicConstraints CA:FALSE
		"2.5.29.15": "1 030205a0",                               // keyUsage digitalSignature, keyEncipherment
		"2.5.29.37": "0 300a06082b06010505070301",               // extendedKeyUsage serverAuth
		"2.5.29.17": "0 301182096c6f63616c686f737487047f000001", // subjectAltName DNS:localhost, IP:127.0.0.1
	}
	keyIDExtensions = map[string]*regexp.Regexp{
		"2.5.29.14": regexp.MustCompile(`^0 0414[0-9a-f]{40}$`),     // subjectKeyIdentifier
		"2.5.29.35": regexp.MustCompile(`^0 30168014[0-9a-f]{40}$`), // authorityKeyIdentifier, keyid form
	}
)

// onlyExtensions reports whether cert's extensions are exactly required, plus key identifiers, each once.
func onlyExtensions(cert *x509.Certificate, required map[string]string) bool {
	seen := map[string]bool{}
	for _, ext := range cert.Extensions {
		oid := ext.Id.String()
		if seen[oid] {
			return false
		}
		seen[oid] = true
		got := "0 " + hex.EncodeToString(ext.Value)
		if ext.Critical {
			got = "1 " + hex.EncodeToString(ext.Value)
		}
		if want, ok := required[oid]; ok {
			if got != want {
				return false
			}
			continue
		}
		if pattern, ok := keyIDExtensions[oid]; !ok || !pattern.MatchString(got) {
			return false
		}
	}
	for oid := range required {
		if !seen[oid] {
			return false
		}
	}
	return true
}

// checkLocalChain is check_local_chain of hack/gateway-client.sh with crypto/x509: the chain must be
// exactly a server certificate for localhost and 127.0.0.1 and the CA that signed it, a CA limited to
// pathlen 0 and, by a critical name constraint, to localhost and 127.0.0.1, each with exactly the
// extensions local-gateway.sh issues. It returns the CA as PEM.
func checkLocalChain(chain []byte) ([]byte, error) {
	var certs []*x509.Certificate
	for rest := chain; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("it holds a %s block", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	if len(certs) != 2 {
		return nil, fmt.Errorf("it holds %d certificates, not a server certificate and its CA", len(certs))
	}
	server, ca := certs[0], certs[1]
	loopback := net.IPNet{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(32, 32)}
	switch {
	case !ca.BasicConstraintsValid || !ca.IsCA || ca.MaxPathLen != 0 || !ca.MaxPathLenZero:
		return nil, errors.New("its CA is not a CA limited to pathlen 0")
	case !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, []string{"localhost"}) ||
		len(ca.PermittedIPRanges) != 1 || ca.PermittedIPRanges[0].String() != loopback.String() ||
		len(ca.ExcludedDNSDomains)+len(ca.ExcludedIPRanges)+len(ca.PermittedEmailAddresses)+len(ca.ExcludedEmailAddresses)+
			len(ca.PermittedURIDomains)+len(ca.ExcludedURIDomains) != 0:
		return nil, errors.New("its CA is not limited to localhost and 127.0.0.1 by a critical name constraint")
	case !onlyExtensions(ca, localCAExtensions):
		return nil, errors.New("its CA carries an extension other than its constraints and key identifiers, or one of them twice")
	case !onlyExtensions(server, localServerExtensions) || server.IsCA || !slices.Equal(server.DNSNames, []string{"localhost"}) || len(server.IPAddresses) != 1 ||
		!server.IPAddresses[0].Equal(loopback.IP) || len(server.EmailAddresses)+len(server.URIs) != 0:
		return nil, errors.New("its server certificate is not one for localhost and 127.0.0.1 only")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if _, err := server.Verify(x509.VerifyOptions{DNSName: "localhost", Roots: roots}); err != nil {
		return nil, fmt.Errorf("its CA did not sign its server certificate: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), nil
}

func openLocalGateway() (origin, caFile string, stop func(), err error) {
	root, err := findRoot()
	if err != nil {
		return "", "", nil, err
	}
	ca, err := localGatewayCAPEM(root)
	if err != nil {
		return "", "", nil, err
	}
	dir, err := os.MkdirTemp("", "drydock-e2e-gateway-")
	if err != nil {
		return "", "", nil, err
	}
	caFile = filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, ca, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "-n", nsKagent, "port-forward", "--address", "127.0.0.1",
		"svc/"+localGatewayService, ":443")
	cmd.Dir = root
	cmd.Env = baseEnv(root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return "", "", nil, fmt.Errorf("start the port-forward to the local gateway: %w", err)
	}
	stop = func() {
		cancel()
		_ = cmd.Wait()
		_ = os.RemoveAll(dir)
	}
	port := make(chan string, 1)
	go func() {
		r := bufio.NewReader(out)
		s, _ := r.ReadString('\n')
		m := forwardLine.FindStringSubmatch(s)
		if m == nil {
			port <- ""
		} else {
			port <- m[1]
		}
		_, _ = io.Copy(io.Discard, r)
	}()
	select {
	case p := <-port:
		if p == "" {
			stop()
			return "", "", nil, fmt.Errorf("the port-forward to the local gateway failed: %s", strings.TrimSpace(stderr.String()))
		}
		return "https://localhost:" + p, caFile, stop, nil
	case <-time.After(30 * time.Second):
		stop()
		return "", "", nil, errors.New("the port-forward to the local gateway did not start within 30s")
	}
}

var (
	orchestrationValuesOnce sync.Once
	orchestrationValues     []byte
	orchestrationValuesErr  error
)

// localOrchestrationValues returns the release's orchestration values, read once at first use, as a
// values file body, or nil when the release has no gateway. Every upgrade in the suite except a reset
// reuses the values, so the first read is the one make up installed.
func localOrchestrationValues() ([]byte, error) {
	orchestrationValuesOnce.Do(func() {
		root, err := findRoot()
		if err != nil {
			orchestrationValuesErr = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "helm", "get", "values", release, "-n", nsInference, "-o", "json")
		cmd.Dir = root
		cmd.Env = baseEnv(root)
		out, err := cmd.Output()
		if err != nil {
			orchestrationValuesErr = fmt.Errorf("read the release values: %w", err)
			return
		}
		var vals struct {
			Orchestration map[string]any `json:"orchestration"`
		}
		if err := json.Unmarshal(out, &vals); err != nil {
			orchestrationValuesErr = err
			return
		}
		if enabled, _ := vals.Orchestration["enabled"].(bool); !enabled {
			return
		}
		orchestrationValues, orchestrationValuesErr = json.Marshal(map[string]any{"orchestration": vals.Orchestration})
	})
	return orchestrationValues, orchestrationValuesErr
}

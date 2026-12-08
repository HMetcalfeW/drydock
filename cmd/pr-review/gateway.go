package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const maxTokenBytes = 16 << 10

var validBearer = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
var validAcceptanceID = regexp.MustCompile(`^drydock-acceptance-[0-9a-f]{32}$`)

// bearerInput is where the client reads its bearer. hack/pr-review.sh mints a short-lived token for every
// call and writes it, one line, to the client's standard input: never to its environment, an argument or a
// file.
var bearerInput io.Reader = os.Stdin

func gatewayClient() (*a2aClient, error) {
	rawOrigin := os.Getenv("DRYDOCK_GATEWAY_URL")
	if rawOrigin == "" {
		return nil, errors.New("DRYDOCK_GATEWAY_URL is required")
	}
	origin, ok := prreview.NormalizeGatewayOrigin(rawOrigin)
	if !ok {
		return nil, errors.New("DRYDOCK_GATEWAY_URL must be a bare HTTPS origin")
	}
	tlsConfig, err := gatewayTLS(os.Getenv("DRYDOCK_GATEWAY_CA"))
	if err != nil {
		return nil, err
	}
	acceptanceID := os.Getenv("DRYDOCK_GATEWAY_ACCEPTANCE_ID")
	if acceptanceID != "" && !validAcceptanceID.MatchString(acceptanceID) {
		return nil, errors.New("DRYDOCK_GATEWAY_ACCEPTANCE_ID must match drydock-acceptance- followed by 32 lowercase hexadecimal digits")
	}
	token, err := readBearer(bearerInput)
	if err != nil {
		return nil, err
	}
	client := newA2AClient(origin, token)
	client.acceptanceID = acceptanceID
	if tlsConfig != nil {
		transport, ok := client.http.Transport.(*http.Transport)
		if !ok {
			return nil, errors.New("unexpected AgentGateway transport")
		}
		transport.TLSClientConfig = tlsConfig
	}
	return client, nil
}

// readBearer reads one bearer line and nothing more than the bound allows.
func readBearer(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxTokenBytes+2))
	if err != nil {
		return "", errors.New("could not read the bearer from standard input")
	}
	token := strings.TrimSuffix(string(data), "\n")
	if token == "" {
		return "", errors.New("the bearer is required on standard input; run the client through hack/pr-review.sh, which mints one")
	}
	if len(token) > maxTokenBytes || !validBearer.MatchString(token) {
		return "", errors.New("standard input does not hold a valid bearer value")
	}
	return token, nil
}

// gatewayTLS returns the TLS configuration that trusts only the PEM certificates in path, or nil (the
// system's trust store) when path is empty.
func gatewayTLS(path string) (*tls.Config, error) {
	if path == "" {
		return nil, nil //nolint:nilnil // nil means the platform's own verifier
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("DRYDOCK_GATEWAY_CA must be an absolute path to a PEM file")
	}
	pem, err := os.ReadFile(path) //nolint:gosec // the operator names the gateway's CA file
	if err != nil {
		return nil, errors.New("DRYDOCK_GATEWAY_CA is not a readable file")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("DRYDOCK_GATEWAY_CA holds no PEM certificate")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

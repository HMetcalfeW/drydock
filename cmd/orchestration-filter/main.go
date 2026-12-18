// Command orchestration-filter hosts the private kagent ingress filter.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const (
	listenAddr       = ":8080"
	controllerOrigin = "http://kagent-controller.kagent.svc.cluster.local:8083"
	serviceAccount   = "/var/run/secrets/kubernetes.io/serviceaccount/"
)

func main() {
	handler, err := newHandler(os.Getenv, serviceAccount)
	if err != nil {
		slog.Error("orchestration filter configuration is invalid", "func", "main", "error", err)
		os.Exit(1)
	}
	server := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      orchestration.RequestTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("orchestration filter listener failed", "func", "main")
		os.Exit(1)
	}
}

func newHandler(getenv func(string) string, mount string) (http.Handler, error) {
	host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT")
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if net.ParseIP(host) == nil || err != nil || portNumber == 0 {
		return nil, errors.New("missing or invalid Kubernetes service address")
	}
	publicPort := getenv("DRYDOCK_GATEWAY_PUBLIC_PORT")
	if publicPort == "" {
		publicPort = "443"
	}
	publicPortNumber, err := strconv.ParseUint(publicPort, 10, 16)
	if err != nil || publicPortNumber == 0 {
		return nil, errors.New("invalid orchestration public port")
	}
	caPEM, err := readMount(mount, "ca.crt", 1<<20)
	ca := x509.NewCertPool()
	if err != nil || !ca.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("missing or invalid Kubernetes service CA")
	}
	credential := func() (string, error) {
		return mountedCredential(mount)
	}
	if _, err := credential(); err != nil {
		return nil, err
	}
	reviewTransport := newTransport()
	reviewTransport.TLSClientConfig = &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}
	review := orchestration.TokenReviewer(&http.Client{Transport: reviewTransport, Timeout: 5 * time.Second},
		"https://"+net.JoinHostPort(host, port), credential)
	descriptions, err := agentDescriptions(getenv("DRYDOCK_AGENT_DESCRIPTIONS"))
	if err != nil {
		return nil, err
	}
	return orchestration.New(orchestration.Config{
		Hostname:   getenv("DRYDOCK_GATEWAY_HOSTNAME"),
		PublicPort: int(publicPortNumber),
		Audience:   getenv("DRYDOCK_TOKEN_AUDIENCE"),
		Subjects:   strings.Split(getenv("DRYDOCK_ALLOWED_SUBJECTS"), ","),
		Agents:     strings.Split(getenv("DRYDOCK_ALLOWED_AGENTS"), ","),

		DecisionsModel: getenv("DRYDOCK_DECISIONS_MODEL"),
		DecisionsURL:   getenv("DRYDOCK_DECISIONS_URL"),

		AgentDescriptions: descriptions,
	}, review, controllerOrigin, &http.Client{Transport: newTransport(), Timeout: orchestration.RequestTimeout})
}

// agentDescriptions parses the optional JSON object of agent name -> description; unset means none.
func agentDescriptions(raw string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var descriptions map[string]string
	if err := json.Unmarshal([]byte(raw), &descriptions); err != nil {
		return nil, errors.New("DRYDOCK_AGENT_DESCRIPTIONS is not a JSON object of strings")
	}
	return descriptions, nil
}

func mountedCredential(mount string) (string, error) {
	data, err := readMount(mount, "token", 8192)
	token := strings.TrimSpace(string(data))
	if err != nil || token == "" {
		return "", errors.New("missing or invalid TokenReview credential")
	}
	return token, nil
}

func readMount(mount, name string, maxBytes int64) ([]byte, error) {
	root, err := os.OpenRoot(mount)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("mounted file exceeds its limit")
	}
	return data, err
}

func newTransport() *http.Transport {
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:           64,
		MaxIdleConnsPerHost:    32,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    5 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		DisableCompression:     true,
	}
}

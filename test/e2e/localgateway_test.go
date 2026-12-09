//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The private orchestration gateway make up installs on kind (hack/local-gateway.sh). With no
// DRYDOCK_GATEWAY_URL the suite reaches it as hack/task.sh does: one kubectl port-forward to its
// Service for the whole run, and the CA from the last certificate of its TLS Secret's chain, in a
// private temporary file. DRYDOCK_GATEWAY_URL and DRYDOCK_GATEWAY_CA name a deployed gateway instead.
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

// localGatewayCAPEM returns the last certificate of the chain in the gateway listener's TLS Secret.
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
	return lastCertificate(chain)
}

// lastCertificate returns the last CERTIFICATE block of a PEM chain, re-encoded.
func lastCertificate(chain []byte) ([]byte, error) {
	var last *pem.Block
	for rest := chain; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			last = block
		}
	}
	if last == nil {
		return nil, errors.New("the gateway's TLS Secret holds no certificate")
	}
	return pem.EncodeToMemory(last), nil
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

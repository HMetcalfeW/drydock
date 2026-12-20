//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

const (
	probePod      = "drydock-e2e-probe"
	invocationAud = "kagent-invocation"
	a2aListTasks  = `{"jsonrpc":"2.0","id":"1","method":"ListTasks","params":{}}`
	mcpInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26",` +
		`"capabilities":{},"clientInfo":{"name":"drydock-e2e","version":"0"}}}`
)

var forwardingRe = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:(\d+) -> \d+`)

// startPortForward forwards an ephemeral local port to target (for example svc/kagent-controller)
// and returns "http://127.0.0.1:PORT". A port-forward is made by the container runtime inside the
// pod's network namespace, so NetworkPolicies do not apply to it. The tests exercise the
// controller's own authentication through this operator-only path.
func startPortForward(t testing.TB, namespace, target string, remotePort int, kubectlFlags ...string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := append(append([]string{}, kubectlFlags...), "-n", namespace, "port-forward", "--address", "127.0.0.1",
		target, fmt.Sprintf(":%d", remotePort))
	cmd := exec.CommandContext(ctx, "kubectl", args...) //nolint:gosec // fixed tool, test-chosen target
	cmd.Dir = repoRoot(t)
	cmd.Env = cmdEnv(t)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})

	port := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		sent := false
		for sc.Scan() {
			if m := forwardingRe.FindStringSubmatch(sc.Text()); m != nil && !sent {
				port <- m[1]
				sent = true
			}
		}
	}()
	select {
	case p := <-port:
		return "http://127.0.0.1:" + p
	case <-time.After(time.Minute):
		require.FailNow(t, "port-forward did not report a local port", "%s/%s", namespace, target)
		return ""
	}
}

type httpResult struct {
	status int
	header http.Header
	body   string
}

// send issues one request; bearer is the token to present, empty for none.
func send(t testing.TB, method, url, bearer string, headers map[string]string, body string) httpResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	require.NoError(t, err)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return httpResult{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

func mintToken(t testing.TB, audience string) string {
	t.Helper()
	return strings.TrimSpace(kubectl(t, "-n", nsKagent, "create", "token", "drydock-orchestrator",
		"--audience", audience, "--duration", "10m"))
}

var (
	a2aHeaders  = map[string]string{"A2A-Version": "1.0", "Content-Type": "application/json"}
	mcpHeaders  = map[string]string{"Accept": "application/json, text/event-stream", "Content-Type": "application/json"}
	grpcHeaders = map[string]string{"Content-Type": "application/grpc-web+proto", "X-Grpc-Web": "1"}
)

// TestControllerRequiresAuthentication checks that the controller refuses callers with no
// credentials. Under `mode: insecure`, each header-less request below answered 2xx (and the gRPC
// call returned the agent list): the controller treated every caller as admin@kagent.dev. The port-forward bypasses NetworkPolicy, so this proves the
// controller itself refuses, not the network.
func TestControllerRequiresAuthentication(t *testing.T) {
	failDiag(t)
	base := startPortForward(t, nsKagent, "svc/kagent-controller", 8083)

	t.Run("header-less requests are 401", func(t *testing.T) {
		cases := []struct {
			name, method, path, body string
			headers                  map[string]string
		}{
			{"A2A ListTasks", http.MethodPost, "/agents/kagent/sample", a2aListTasks, a2aHeaders},
			{"A2A agent card", http.MethodGet, "/agents/kagent/sample/.well-known/agent-card.json", "", a2aHeaders},
			{"MCP initialize", http.MethodPost, "/mcp", mcpInitialize, mcpHeaders},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := send(t, tc.method, base+tc.path, "", tc.headers, tc.body)
				assert.Equal(t, http.StatusUnauthorized, res.status, res.body)
			})
		}
	})

	t.Run("header-less gRPC-Web ListAgents is UNAUTHENTICATED", func(t *testing.T) {
		res := send(t, http.MethodPost, base+"/kagent.api.v1.AgentService/ListAgents", "", grpcHeaders, "\x00\x00\x00\x00\x00")
		assert.Equal(t, "16", res.header.Get("Grpc-Status"), "grpc-status 16 is UNAUTHENTICATED; message %q", res.header.Get("Grpc-Message"))
		assert.NotContains(t, res.body, "sample", "no agent list without credentials")
	})

	t.Run("bad credentials are 401", func(t *testing.T) {
		cases := []struct{ name, token string }{
			{"not a JWT", "not-a-jwt"},
			{"ServiceAccount token for another audience", mintToken(t, "not-kagent")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := send(t, http.MethodPost, base+"/agents/kagent/sample", tc.token, a2aHeaders, a2aListTasks)
				assert.Equal(t, http.StatusUnauthorized, res.status, res.body)
			})
		}
	})

	t.Run("a verified ServiceAccount token is accepted", func(t *testing.T) {
		res := send(t, http.MethodPost, base+"/agents/kagent/sample", mintToken(t, invocationAud), a2aHeaders, a2aListTasks)
		require.Equal(t, http.StatusOK, res.status, res.body)
		assert.Contains(t, res.body, `"result"`)
	})
}

type probeTarget struct {
	key  string
	host string
	port int
}

const probeBatchScript = `set -euo pipefail
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
i=0
pids=()
while [ "$#" -ge 2 ]; do
  host="$1"
  port="$2"
  shift 2
  idx="$i"
  i=$((i + 1))
  (
    rc=0
    timeout 5 bash -c 'exec 3<>/dev/tcp/"$1"/"$2"' _ "$host" "$port" 2>/dev/null || rc=$?
    # 1: /dev/tcp connection failure; 124: GNU timeout; 143: BusyBox timeout (128 + SIGTERM).
    case "$rc" in
      0) printf 'reachable\n' >"$dir/$idx" ;;
      1 | 124 | 143) printf 'blocked\n' >"$dir/$idx" ;;
      *) printf 'error:%d\n' "$rc" >"$dir/$idx" ;;
    esac
  ) &
  pids+=("$!")
done
for pid in ${pids[@]+"${pids[@]}"}; do
  wait "$pid"
done
for ((j = 0; j < i; j++)); do
  status="$(cat "$dir/$j")"
  printf '%d %s\n' "$j" "$status"
done`

// parseProbeBatchOutput parses stdout from probeBatchScript fail-closed: every expected probe
// index must appear exactly once with status "reachable" or "blocked".
func parseProbeBatchOutput(stdout string, probes []probeTarget) (map[string]bool, error) {
	if len(probes) == 0 {
		return nil, errors.New("probes must not be empty")
	}
	seenKeys := make(map[string]struct{}, len(probes))
	for _, p := range probes {
		if _, dup := seenKeys[p.key]; dup {
			return nil, fmt.Errorf("duplicate probe key %q", p.key)
		}
		seenKeys[p.key] = struct{}{}
	}

	byIdx := make(map[int]bool, len(probes))
	sc := bufio.NewScanner(strings.NewReader(stdout))
	for sc.Scan() {
		line := sc.Text()
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("unexpected probe output line %q", line)
		}
		idx, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("invalid probe index in %q: %w", line, err)
		}
		if idx < 0 || idx >= len(probes) {
			return nil, fmt.Errorf("probe index %d out of range [0, %d)", idx, len(probes))
		}
		if _, dup := byIdx[idx]; dup {
			return nil, fmt.Errorf("duplicate probe index %d in output", idx)
		}
		switch fields[1] {
		case "reachable":
			byIdx[idx] = true
		case "blocked":
			byIdx[idx] = false
		default:
			return nil, fmt.Errorf("unexpected probe status in %q: want reachable or blocked", line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan probe output: %w", err)
	}
	if len(byIdx) != len(probes) {
		return nil, fmt.Errorf("expected %d probe results, got %d", len(probes), len(byIdx))
	}

	out := make(map[string]bool, len(probes))
	for i, p := range probes {
		reachable, ok := byIdx[i]
		if !ok {
			return nil, fmt.Errorf("missing probe result for index %d (%s)", i, p.key)
		}
		out[p.key] = reachable
	}
	return out, nil
}

// probeConnectBatch runs all TCP probes concurrently in one kubectl exec inside probePod, each with
// a 5 s timeout, writing to per-index files and printing results sequentially. Parsing fails closed:
// a non-zero exit, missing index, duplicate index, or unexpected status fails the test immediately.
func probeConnectBatch(t testing.TB, namespace string, probes []probeTarget) map[string]bool {
	t.Helper()
	return probeConnectBatchFrom(t, namespace, probePod, probes)
}

// probeConnectBatchFrom is probeConnectBatch from the named pod, for a test that runs several probe pods.
func probeConnectBatchFrom(t testing.TB, namespace, pod string, probes []probeTarget) map[string]bool {
	t.Helper()
	require.NotEmpty(t, probes)
	seenKeys := make(map[string]struct{}, len(probes))
	args := make([]string, 0, 8+len(probes)*2)
	args = append(args, "-n", namespace, "exec", pod, "--", "bash", "-c", probeBatchScript, "_")
	for _, p := range probes {
		_, dup := seenKeys[p.key]
		require.False(t, dup, "duplicate probe key %q", p.key)
		seenKeys[p.key] = struct{}{}
		args = append(args, p.host, strconv.Itoa(p.port))
	}

	res := run(t, time.Minute, "kubectl", args...)
	require.Zero(t, res.code, "probe batch in %s failed\nstdout: %s\nstderr: %s", namespace, res.stdout, res.stderr)

	out, err := parseProbeBatchOutput(res.stdout, probes)
	require.NoError(t, err, "probe batch in %s returned invalid output (stdout: %q)", namespace, res.stdout)
	return out
}

func TestParseProbeBatchOutput(t *testing.T) {
	t.Parallel()
	probes := []probeTarget{
		{key: "control:api", host: "10.96.0.1", port: 443},
		{key: "controller svc", host: "10.96.0.10", port: 8083},
		{key: "controller pod", host: "10.244.0.10", port: 8083},
	}

	t.Run("mixed reachable and blocked results", func(t *testing.T) {
		t.Parallel()
		got, err := parseProbeBatchOutput("0 reachable\n2 blocked\n1 blocked\n", probes)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{
			"control:api":    true,
			"controller svc": false,
			"controller pod": false,
		}, got)
	})

	badCases := []struct {
		name    string
		probes  []probeTarget
		stdout  string
		wantErr string
	}{
		{"empty probes", nil, "", "probes must not be empty"},
		{"duplicate probe keys", []probeTarget{{key: "a"}, {key: "a"}}, "0 blocked\n1 blocked\n", "duplicate probe key"},
		{"missing index", probes, "0 reachable\n1 blocked\n", "expected 3 probe results, got 2"},
		{"duplicate index", probes, "0 reachable\n1 blocked\n1 blocked\n", "duplicate probe index 1"},
		{"negative index", probes, "-1 reachable\n1 blocked\n2 blocked\n", "out of range"},
		{"index out of bounds", probes, "0 reachable\n1 blocked\n3 blocked\n", "out of range"},
		{"malformed single field", probes, "0\n1 blocked\n2 blocked\n", "unexpected probe output line"},
		{"malformed extra field", probes, "0 reachable extra\n1 blocked\n2 blocked\n", "unexpected probe output line"},
		{"non-numeric index", probes, "x reachable\n1 blocked\n2 blocked\n", "invalid probe index"},
		{"unexpected error exit code", probes, "0 reachable\n1 error:127\n2 blocked\n", "unexpected probe status"},
		{"unexpected OOM error exit code", probes, "0 reachable\n1 blocked\n2 error:137\n", "unexpected probe status"},
		{"unknown status word", probes, "0 reachable\n1 maybe\n2 blocked\n", "unexpected probe status"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseProbeBatchOutput(tc.stdout, tc.probes)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestProbeBatchScriptExitCodes(t *testing.T) {
	t.Parallel()
	stubDir := t.TempDir()
	// probeBatchScript calls: timeout 5 bash -c '...' _ "$host" "$port"
	// The stub exits with $7 (port) so each probeTarget selects a deterministic exit code.
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "timeout"), []byte("#!/bin/sh\nexit \"$7\"\n"), 0o700)) //nolint:gosec // test fixture stub executable

	runBatch := func(t *testing.T, probes []probeTarget) string {
		t.Helper()
		args := make([]string, 0, 3+len(probes)*2)
		args = append(args, "-c", probeBatchScript, "_")
		for _, p := range probes {
			args = append(args, p.host, strconv.Itoa(p.port))
		}
		cmd := exec.CommandContext(t.Context(), "/bin/bash", args...) //nolint:gosec // fixed shell, test-owned script
		cmd.Env = []string{"PATH=" + stubDir + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "probeBatchScript failed: %s", string(out))
		return string(out)
	}

	t.Run("classifies reachable and blocked exit codes", func(t *testing.T) {
		t.Parallel()
		probes := []probeTarget{
			{key: "control:api", host: "10.96.0.1", port: 0},
			{key: "conn-refused", host: "10.96.0.2", port: 1},
			{key: "gnu-timeout", host: "10.96.0.3", port: 124},
			{key: "busybox-timeout", host: "10.96.0.4", port: 143},
		}
		stdout := runBatch(t, probes)
		assert.Equal(t, "0 reachable\n1 blocked\n2 blocked\n3 blocked\n", stdout)
		got, err := parseProbeBatchOutput(stdout, probes)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{
			"control:api":     true,
			"conn-refused":    false,
			"gnu-timeout":     false,
			"busybox-timeout": false,
		}, got)
	})

	for _, rc := range []int{125, 126, 127, 137} {
		t.Run("fails closed on exit "+strconv.Itoa(rc), func(t *testing.T) {
			t.Parallel()
			probes := []probeTarget{
				{key: "control:api", host: "10.96.0.1", port: 0},
				{key: "broken-probe", host: "10.96.0.2", port: rc},
			}
			stdout := runBatch(t, probes)
			assert.Equal(t, fmt.Sprintf("0 reachable\n1 error:%d\n", rc), stdout)
			_, err := parseProbeBatchOutput(stdout, probes)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unexpected probe status")
		})
	}
}

func jsonValue(t testing.TB, namespace, resource, path string) string {
	t.Helper()
	return strings.TrimSpace(kubectl(t, "-n", namespace, "get", resource, "-o", "jsonpath="+path))
}

func TestOrchestrationControllerPolicy(t *testing.T) {
	res := run(t, time.Minute, "helm", "template", "drydock", "charts/drydock", "-n", nsInference,
		"--skip-schema-validation", "--show-only", "templates/security/networkpolicy-kagent.yaml",
		"-f", "charts/testdata/overlay/orchestration.yaml")
	require.Zero(t, res.code, res.stderr)
	var policy struct {
		Spec struct {
			Ingress []struct {
				From  []map[string]any
				Ports []map[string]any
			}
		}
	}
	for _, doc := range strings.Split(res.stdout, "\n---\n") {
		if strings.Contains(doc, "name: kagent-controller\n") {
			require.NoError(t, yaml.Unmarshal([]byte(doc), &policy))
			break
		}
	}
	require.Len(t, policy.Spec.Ingress, 1)
	rule := policy.Spec.Ingress[0]
	selector := func(labels map[string]any) any { return map[string]any{"matchLabels": labels} }
	assert.ElementsMatch(t, []map[string]any{
		{
			"namespaceSelector": selector(map[string]any{"kubernetes.io/metadata.name": "ate-system"}),
			"podSelector":       selector(map[string]any{"app": "atenet-egress"}),
		},
		{"podSelector": selector(map[string]any{"app.kubernetes.io/name": "kagent", "app.kubernetes.io/component": "ui"})},
		{"podSelector": selector(map[string]any{"app.kubernetes.io/name": "orchestration-filter"})},
	}, rule.From)
	assert.Equal(t, []map[string]any{{"port": float64(8083), "protocol": "TCP"}}, rule.Ports)
}

// TestKagentInstallsNoExampleAgents checks that the install did not create kagent's example agents. The pinned
// kagent 1.1.0 CLI turns them on unless install/values/kagent.yaml sets examples.enabled to false, and they bring
// tools that can apply, delete and exec in the cluster. The chart renders each drydock agent as an AgentTemplate, so
// the second check is that every AgentTemplate in the cluster belongs to the drydock Helm release: a kagent example
// template still fails it.
func TestKagentInstallsNoExampleAgents(t *testing.T) {
	failDiag(t)
	assert.Empty(t, strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "agent.api.kagent.dev/platform-agent",
		"--ignore-not-found", "-o", "name")), "the example agent platform-agent must not exist")
	unowned, err := e2eguard.UnownedAgentTemplatesIn(
		[]byte(kubectl(t, "get", "agenttemplates.api.kagent.dev", "--all-namespaces", "-o", "json")), release, nsInference)
	require.NoError(t, err)
	assert.Empty(t, unowned, "every AgentTemplate must belong to the %s Helm release: kagent's example templates must not be installed", release)
}

// TestNetworkPoliciesIsolateTheStack checks that a pod in `default`, and an unlabelled pod in
// `kagent` itself, reach neither the controller, the gateways, the mock, the filter nor the UI, by Service address or by
// pod address, while they still reach the Kubernetes API (so a failure to connect is the policy,
// not a broken probe). The `kagent` probe fails a policy widened to every pod in that namespace.
func TestNetworkPoliciesIsolateTheStack(t *testing.T) {
	failDiag(t)
	// The kagent chart's own PostgreSQL image has bash; reusing it needs no extra pull.
	image := jsonValue(t, nsKagent, "deploy/kagent-postgresql", "{.spec.template.spec.containers[0].image}")
	apiIP := jsonValue(t, "default", "svc/kubernetes", "{.spec.clusterIP}")
	// The controller TLS rows below probe a port the Service must still list; this catches a rename or
	// removal of that port. It does not prove a listener is up: a refused connection also counts as blocked.
	assert.Contains(t, strings.Fields(jsonValue(t, nsKagent, "svc/kagent-controller", "{.spec.ports[*].port}")), "8444",
		"the kagent-controller Service must list the controller-tls port 8444")

	targets := []struct {
		name, ns, svc, podSelector string
		port                       int
	}{
		{"controller", nsKagent, "svc/kagent-controller", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller", 8083},
		// kagent 1.1.0 serves a TLS listener beside 8083 and adds the controller-tls Service port. The policy
		// admits only 8083, so 8444 must stay closed to these two sources too.
		{"controller TLS", nsKagent, "svc/kagent-controller", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller", 8444},
		{"ui", nsKagent, "svc/kagent-ui", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=ui", 8080},
		{"gateway", nsInference, "svc/inference-gateway", "gateway.networking.k8s.io/gateway-name=inference-gateway", 8080},
		{"mock", nsInference, "svc/mock-llm", "app.kubernetes.io/name=mock-llm", 8080},
	}
	if kubectl(t, "-n", nsKagent, "get", "svc/orchestration-filter", "--ignore-not-found", "-o", "name") != "" {
		targets = append(targets, []struct {
			name, ns, svc, podSelector string
			port                       int
		}{
			{"orchestration filter", nsKagent, "svc/orchestration-filter", "app.kubernetes.io/name=orchestration-filter", 8080},
			{"orchestration gateway", nsKagent, "svc/orchestration", "gateway.networking.k8s.io/gateway-name=orchestration", 443},
		}...)
	}
	type resolvedTarget struct {
		name  string
		svcIP string
		podIP string
		port  int
	}
	resolved := make([]resolvedTarget, 0, len(targets))
	for _, tg := range targets {
		svcIP := jsonValue(t, tg.ns, tg.svc, "{.spec.clusterIP}")
		podIP := strings.TrimSpace(kubectl(t, "-n", tg.ns, "get", "pods", "-l", tg.podSelector,
			"-o", "jsonpath={.items[0].status.podIP}"))
		require.NotEmpty(t, svcIP, tg.name)
		require.NotEmpty(t, podIP, tg.name)
		resolved = append(resolved, resolvedTarget{name: tg.name, svcIP: svcIP, podIP: podIP, port: tg.port})
	}

	for _, from := range []string{"default", nsKagent} {
		t.Run("from "+from, func(t *testing.T) {
			t.Parallel()
			cleanup := func() {
				run(t, 2*time.Minute, "kubectl", "-n", from, "delete", "--ignore-not-found", "--wait=false", "pod/"+probePod)
			}
			cleanup()
			t.Cleanup(cleanup)
			kubectl(t, "-n", from, "run", probePod, "--image", image, "--image-pull-policy=IfNotPresent",
				"--restart=Never", "--command", "--", "sleep", "600")
			kubectl(t, "-n", from, "wait", "--for=condition=Ready", "--timeout=3m", "pod/"+probePod)

			const controlKey = "control:api"
			probes := make([]probeTarget, 0, 1+len(resolved)*2)
			probes = append(probes, probeTarget{key: controlKey, host: apiIP, port: 443})
			for _, tg := range resolved {
				probes = append(probes,
					probeTarget{key: tg.name + " by Service address", host: tg.svcIP, port: tg.port},
					probeTarget{key: tg.name + " by pod address", host: tg.podIP, port: tg.port},
				)
			}
			reachable := probeConnectBatch(t, from, probes)
			require.True(t, reachable[controlKey], "control: the probe must reach the Kubernetes API Service")

			for _, tg := range resolved {
				svcKey := tg.name + " by Service address"
				podKey := tg.name + " by pod address"
				t.Run(svcKey, func(t *testing.T) {
					assert.False(t, reachable[svcKey], "%s:%d must be unreachable from %s", tg.svcIP, tg.port, from)
				})
				t.Run(podKey, func(t *testing.T) {
					assert.False(t, reachable[podKey], "%s:%d must be unreachable from %s", tg.podIP, tg.port, from)
				})
			}
		})
	}
}

const (
	// decisionsProbePod names the probe pods of TestDecisionsListenerAdmitsOnlyTheFilter. They differ from
	// probePod so a pod the isolation test deleted without waiting can never collide with them.
	decisionsProbePod = "drydock-e2e-dprobe"
	filterLabel       = "app.kubernetes.io/name"
	filterLabelValue  = "orchestration-filter"
)

// probePodManifest is a probe pod that is never Ready. The orchestration filter's Service selects
// app.kubernetes.io/name=orchestration-filter, and a Ready pod with that label would be given the filter's
// traffic; a pod that never passes its readiness probe is left out of the Service's endpoints. It has no
// grace period, so deleting it does not leave a pod behind for a later test to pick up by label.
func probePodManifest(t testing.TB, namespace, name, image string, labels map[string]string) string {
	t.Helper()
	meta := map[string]any{"name": name, "namespace": namespace}
	if len(labels) > 0 {
		meta["labels"] = labels
	}
	out, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   meta,
		"spec": map[string]any{
			"restartPolicy":                 "Never",
			"terminationGracePeriodSeconds": 0,
			"containers": []any{map[string]any{
				"name":            "probe",
				"image":           image,
				"imagePullPolicy": "IfNotPresent",
				"command":         []string{"sleep", "600"},
				"readinessProbe":  map[string]any{"exec": map[string]any{"command": []string{"false"}}, "periodSeconds": 5},
			}},
		},
	})
	require.NoError(t, err)
	return string(out)
}

// startProbePod creates a probe pod, waits until it runs and deletes it, waiting, when the test ends.
func startProbePod(t *testing.T, namespace, name, image string, labels map[string]string) {
	t.Helper()
	cleanup := func() {
		run(t, 3*time.Minute, "kubectl", "-n", namespace, "delete", "--ignore-not-found", "--timeout=2m", "pod/"+name)
	}
	cleanup()
	t.Cleanup(cleanup)
	res := runIn(t, 2*time.Minute, cmdEnv(t), probePodManifest(t, namespace, name, image, labels), "kubectl", "create", "-f", "-")
	require.Equal(t, 0, res.code, "create probe pod %s/%s\nstdout: %s\nstderr: %s", namespace, name, res.stdout, res.stderr)
	kubectl(t, "-n", namespace, "wait", "--for=jsonpath={.status.phase}=Running", "--timeout=3m", "pod/"+name)
}

// netpolPeer and netpolRule are the parts of an ingress rule the decisions listener test reads.
type netpolPeer struct {
	NamespaceSelector *struct {
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"namespaceSelector"`
	PodSelector *struct {
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"podSelector"`
}

type netpolRule struct {
	From  []netpolPeer `json:"from"`
	Ports []struct {
		Protocol string `json:"protocol"`
		Port     int    `json:"port"`
	} `json:"ports"`
}

func (r netpolRule) opens(port int) bool {
	for _, p := range r.Ports {
		if p.Port == port {
			return true
		}
	}
	return false
}

// admits reports whether the rule has a peer selecting pods labelled labels in the namespace named by
// namespace's kubernetes.io/metadata.name label.
func (r netpolRule) admits(namespace string, labels map[string]string) bool {
	for _, peer := range r.From {
		if peer.NamespaceSelector != nil && peer.PodSelector != nil &&
			maps.Equal(peer.NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": namespace}) &&
			maps.Equal(peer.PodSelector.MatchLabels, labels) {
			return true
		}
	}
	return false
}

// TestDecisionsListenerAdmitsOnlyTheFilter checks the NetworkPolicy that guards the gateway's decisions
// listener (8081). When the release has orchestration enabled with a decision model, the policy holds one
// rule for 8081, admitting a kagent pod labelled app.kubernetes.io/name=orchestration-filter and nobody
// else, and the filter's label gets no way to the chat listener (8080). Probe pods prove it on the wire:
// a pod in default, a labelled pod in default, an unlabelled pod in kagent and a labelled pod in kagent. They
// reach the Kubernetes API (so a failure to connect is the policy, not a broken probe), none reaches
// 8080, and 8081 is reachable from the labelled pod in kagent alone. With the rule not rendered no pod
// reaches 8081, the labelled one included.
//
// It cannot probe from the Substrate egress gateway: a pod labelled app=atenet-egress in ate-system could be
// adopted by that gateway's own controller. The policy's rule for it is read instead (8080 only, never
// 8081), and TestAgentTaskPerModelConfig shows its path to 8080 works.
func TestDecisionsListenerAdmitsOnlyTheFilter(t *testing.T) {
	failDiag(t)
	orch := readOrchestrationRelease(t)
	ruleRendered := orch.Enabled && orch.DecisionModel != ""
	t.Logf("orchestration enabled=%t decisionModel=%q: the 8081 rule is expected=%t", orch.Enabled, orch.DecisionModel, ruleRendered)

	var policy struct {
		Spec struct {
			Ingress []netpolRule `json:"ingress"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsInference, "get", "networkpolicy/inference-gateway", "-o", "json")), &policy))
	filterLabels := map[string]string{filterLabel: filterLabelValue}
	atenetLabels := map[string]string{"app": "atenet-egress"}

	t.Run("the NetworkPolicy opens 8081 to the filter alone, and only when it is configured", func(t *testing.T) {
		var open8081 []netpolRule
		for _, rule := range policy.Spec.Ingress {
			if rule.opens(decisionsPort) {
				open8081 = append(open8081, rule)
			}
		}
		if !ruleRendered {
			assert.Empty(t, open8081, "NetworkPolicy inference-gateway must not open TCP %d: the release has no orchestration with a decision model", decisionsPort)
			return
		}
		require.Len(t, open8081, 1, "NetworkPolicy inference-gateway must carry the one ingress rule that admits kagent pods labelled "+
			"%s=%s on TCP %d (orchestration is enabled with decision model %q); the rule is withheld or duplicated",
			filterLabel, filterLabelValue, decisionsPort, orch.DecisionModel)
		rule := open8081[0]
		assert.True(t, rule.admits(nsKagent, filterLabels), "the 8081 rule must admit kagent pods labelled %s=%s", filterLabel, filterLabelValue)
		assert.Len(t, rule.From, 1, "the 8081 rule admits nothing but the filter")
		require.Len(t, rule.Ports, 1, "the 8081 rule opens nothing but 8081")
		assert.Equal(t, "TCP", rule.Ports[0].Protocol)
		assert.Equal(t, decisionsPort, rule.Ports[0].Port)
	})

	t.Run("the Substrate egress gateway's rule stays on 8080 and the filter has no rule for 8080", func(t *testing.T) {
		var atenet int
		for _, rule := range policy.Spec.Ingress {
			if rule.admits("ate-system", atenetLabels) {
				atenet++
				assert.True(t, rule.opens(chatPort), "the Substrate egress gateway reaches 8080")
				assert.False(t, rule.opens(decisionsPort), "the Substrate egress gateway must not reach 8081")
				assert.Len(t, rule.Ports, 1, "the Substrate egress gateway's rule opens one port")
			}
			if rule.opens(chatPort) {
				assert.False(t, rule.admits(nsKagent, filterLabels), "the filter must not be admitted to 8080")
			}
		}
		assert.Equal(t, 1, atenet, "one rule admits the Substrate egress gateway")
	})

	image := jsonValue(t, nsKagent, "deploy/kagent-postgresql", "{.spec.template.spec.containers[0].image}")
	apiIP := jsonValue(t, "default", "svc/kubernetes", "{.spec.clusterIP}")
	gwSvcIP := jsonValue(t, nsInference, "svc/inference-gateway", "{.spec.clusterIP}")
	gwPodIP := strings.TrimSpace(kubectl(t, "-n", nsInference, "get", "pods", "-l", "gateway.networking.k8s.io/gateway-name=inference-gateway",
		"-o", "jsonpath={.items[0].status.podIP}"))
	require.NotEmpty(t, gwSvcIP)
	require.NotEmpty(t, gwPodIP)

	sources := []struct {
		name, namespace, pod string
		labels               map[string]string
		reaches8081          bool
	}{
		{"default, unlabelled", "default", decisionsProbePod, nil, false},
		{"default, labelled as the filter", "default", decisionsProbePod + "-filter", filterLabels, false},
		{"kagent, unlabelled", nsKagent, decisionsProbePod, nil, false},
		{"kagent, labelled as the filter", nsKagent, decisionsProbePod + "-filter", filterLabels, ruleRendered},
	}
	for _, src := range sources {
		startProbePod(t, src.namespace, src.pod, image, src.labels)
	}
	for _, src := range sources {
		t.Run("from "+src.name, func(t *testing.T) {
			const controlKey = "control:api"
			keys := map[int]string{chatPort: "gateway 8080", decisionsPort: "gateway 8081"}
			probes := []probeTarget{
				{key: controlKey, host: apiIP, port: 443},
				{key: keys[chatPort] + " by Service address", host: gwSvcIP, port: chatPort},
				{key: keys[chatPort] + " by pod address", host: gwPodIP, port: chatPort},
				{key: keys[decisionsPort] + " by Service address", host: gwSvcIP, port: decisionsPort},
				{key: keys[decisionsPort] + " by pod address", host: gwPodIP, port: decisionsPort},
			}
			reachable := probeConnectBatchFrom(t, src.namespace, src.pod, probes)
			require.True(t, reachable[controlKey], "control: the probe must reach the Kubernetes API Service")

			for _, port := range []int{chatPort, decisionsPort} {
				for _, how := range []string{"by Service address", "by pod address"} {
					key := keys[port] + " " + how
					t.Run(key, func(t *testing.T) {
						if port == decisionsPort && src.reaches8081 {
							assert.True(t, reachable[key], "NetworkPolicy inference-gateway must admit kagent pods labelled %s=%s on TCP %d: "+
								"the ingress rule is withheld or not effective, because orchestration is enabled with decision model %q "+
								"and the probe (%s) could not connect", filterLabel, filterLabelValue, decisionsPort, orch.DecisionModel, key)
							return
						}
						assert.False(t, reachable[key], "%s must be unreachable from %s", key, src.name)
					})
				}
			}
		})
	}
}

// A legacy RoleBinding still allows reading agent metadata after upgrading, while all
// controller bypass and shared identity permissions are revoked.
func TestDispatcherRoleAllowsOnlyAgentDiscovery(t *testing.T) {
	failDiag(t)
	const user = "drydock-e2e-dispatcher"
	cleanup := func() {
		run(t, time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "rolebinding/"+user)
	}
	cleanup()
	t.Cleanup(cleanup)
	kubectl(t, "-n", nsKagent, "create", "rolebinding", user, "--role=drydock-orchestrator", "--user="+user)

	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"mint the orchestrator token", []string{"create", "serviceaccounts/drydock-orchestrator", "--subresource=token"}, false},
		{"get the controller Service", []string{"get", "service/kagent-controller"}, false},
		{"create pods/portforward", []string{"create", "pods", "--subresource=portforward"}, false},
		{"get pods", []string{"get", "pods"}, false},
		{"get agents", []string{"get", "agents.api.kagent.dev"}, true},
		{"get agenttemplates", []string{"get", "agenttemplates.api.kagent.dev"}, false},
		{"list agents", []string{"list", "agents.api.kagent.dev"}, true},
		{"get secrets", []string{"get", "secrets"}, false},
		{"get another Service", []string{"get", "service/kagent-ui"}, false},
		{"mint another ServiceAccount's token", []string{"create", "serviceaccounts/default", "--subresource=token"}, false},
		{"exec into pods", []string{"create", "pods", "--subresource=exec"}, false},
		{"delete agents", []string{"delete", "agents.api.kagent.dev"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-n", nsKagent, "auth", "can-i"}, tc.args...)
			res := run(t, time.Minute, "kubectl", append(args, "--as="+user)...)
			if tc.want {
				assert.Equal(t, "yes", strings.TrimSpace(res.stdout), res.combined())
			} else {
				assert.Equal(t, "no", strings.TrimSpace(res.stdout), res.combined())
			}
		})
	}
}

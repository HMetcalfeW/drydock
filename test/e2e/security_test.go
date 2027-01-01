//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
		{"podSelector": selector(map[string]any{"app.kubernetes.io/name": "orchestration-filter"})},
	}, rule.From)
	assert.Equal(t, []map[string]any{{"port": float64(8083), "protocol": "TCP"}}, rule.Ports)
}

// TestKagentInstallsNoExampleAgents checks that the install did not create kagent's example agents. The pinned
// kagent 1.1.1 CLI turns them on unless install/values/kagent.yaml sets examples.enabled to false, and they bring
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
// `kagent` itself, reach none of the controller, the gateways, the mock, the filter, the database and
// agentgateway's controller, by Service address or by pod address, while they still reach the Kubernetes API (so a failure to connect is the policy,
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
		// kagent 1.1.1 serves a TLS listener beside 8083 and adds the controller-tls Service port. The policy
		// admits only 8083, so 8444 must stay closed to these two sources too.
		{"controller TLS", nsKagent, "svc/kagent-controller", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller", 8444},
		{"gateway", nsInference, "svc/inference-gateway", "gateway.networking.k8s.io/gateway-name=inference-gateway", 8080},
		{"mock", nsInference, "svc/mock-llm", "app.kubernetes.io/name=mock-llm", 8080},
		// Both admit peers by label, and neither probe pod carries one: kubectl run labels it run=<name> alone.
		{"database", nsKagent, "svc/kagent-postgresql", databaseSelector, 5432},
		{"agentgateway controller", nsAgentgateway, "svc/agentgateway",
			"app.kubernetes.io/name=agentgateway,app.kubernetes.io/instance=agentgateway", 9978},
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
		{"get another Service", []string{"get", "service/kagent-postgresql"}, false},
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

const (
	perRequestCreator = "system:serviceaccount:kagent:orchestration-filter"
	kagentController  = "system:serviceaccount:kagent:kagent-controller"
	orchestratorUser  = "system:serviceaccount:kagent:drydock-orchestrator"
	perRequestDenied  = "ValidatingAdmissionPolicy 'drydock-per-request-agents'"
	prefixDenied      = "ValidatingAdmissionPolicy 'drydock-per-request-names-reserved'"
	controllerDenied  = "ValidatingAdmissionPolicy 'drydock-kagent-controller-no-config-writes'"
	// perRequestRepo and perRequestSHA are a well-formed public repository and commit. Only dry runs name
	// them, so nothing is fetched.
	perRequestRepo = "https://github.com/HMetcalfeW/drydock"
	perRequestSHA  = "0123456789abcdef0123456789abcdef01234567"
)

// perRequestName is a fresh name in the per-request pattern, dd-run-<20 lowercase hex>.
func perRequestName(t testing.TB) string {
	t.Helper()
	b := make([]byte, 10)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "dd-run-" + hex.EncodeToString(b)
}

// thinAgentSpec is the one shape the per-request policy admits: a template ref to the release's sample
// AgentTemplate, the kagent-default Harness and, when repo is set, one repository at a full SHA.
func thinAgentSpec(repo bool) map[string]any {
	spec := map[string]any{
		"template":   map[string]any{"ref": map[string]any{"name": "sample"}},
		"harnessRef": map[string]any{"name": "kagent-default"},
	}
	if repo {
		spec["workspace"] = map[string]any{"repositories": []any{map[string]any{"url": perRequestRepo, "ref": perRequestSHA}}}
	}
	return spec
}

// agentManifest renders an Agent in kagent as JSON; metadata holds any key beside name and namespace.
func agentManifest(t testing.TB, name string, metadata, spec map[string]any) string {
	t.Helper()
	meta := map[string]any{"namespace": nsKagent}
	if name != "" {
		meta["name"] = name
	}
	maps.Copy(meta, metadata)
	data, err := json.Marshal(map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent", "metadata": meta, "spec": spec,
	})
	require.NoError(t, err)
	return string(data)
}

// kubectlAs runs kubectl as user (empty: the cluster admin) with manifest on stdin.
func kubectlAs(t testing.TB, user, manifest string, args ...string) cmdResult {
	t.Helper()
	if user != "" {
		args = append(args, "--as="+user)
	}
	return runIn(t, 2*time.Minute, cmdEnv(t), manifest, "kubectl", args...)
}

// dryRunCreate asks the API server to admit manifest as user, without persisting it.
func dryRunCreate(t testing.TB, user, manifest string) cmdResult {
	t.Helper()
	return kubectlAs(t, user, manifest, "create", "--dry-run=server", "-o", "name", "-f", "-")
}

// TestPerRequestCreatorRBAC checks the per-request creator's grant: create, delete, get, list and watch on
// Agents in kagent, and nothing else. It also checks that drydock-orchestrator, the callers' identity, still
// cannot create or delete an Agent. It fails before the chart binds the creator Role.
func TestPerRequestCreatorRBAC(t *testing.T) {
	failDiag(t)
	cases := []struct {
		user string
		args []string
		want bool
	}{
		{perRequestCreator, []string{"create", "agents.api.kagent.dev"}, true},
		{perRequestCreator, []string{"delete", "agents.api.kagent.dev"}, true},
		{perRequestCreator, []string{"get", "agents.api.kagent.dev"}, true},
		{perRequestCreator, []string{"list", "agents.api.kagent.dev"}, true},
		{perRequestCreator, []string{"watch", "agents.api.kagent.dev"}, true},
		{perRequestCreator, []string{"update", "agents.api.kagent.dev"}, false},
		{perRequestCreator, []string{"patch", "agents.api.kagent.dev"}, false},
		{perRequestCreator, []string{"deletecollection", "agents.api.kagent.dev"}, false},
		{perRequestCreator, []string{"create", "agenttemplates.api.kagent.dev"}, false},
		{perRequestCreator, []string{"create", "harnesses.api.kagent.dev"}, false},
		{perRequestCreator, []string{"create", "egresspolicies.api.kagent.dev"}, false},
		{perRequestCreator, []string{"create", "pods"}, false},
		{perRequestCreator, []string{"create", "pods", "--subresource=portforward"}, false},
		{perRequestCreator, []string{"get", "secrets"}, false},
		{perRequestCreator, []string{"create", "serviceaccounts/drydock-orchestrator", "--subresource=token"}, false},
		{perRequestCreator, []string{"create", "agents.api.kagent.dev", "-n", "default"}, false},
		{orchestratorUser, []string{"create", "agents.api.kagent.dev"}, false},
		{orchestratorUser, []string{"delete", "agents.api.kagent.dev"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.user+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			args := append([]string{"-n", nsKagent, "auth", "can-i"}, tc.args...)
			res := run(t, time.Minute, "kubectl", append(args, "--as="+tc.user)...)
			want := map[bool]string{true: "yes", false: "no"}[tc.want]
			assert.Equal(t, want, strings.TrimSpace(res.stdout), res.combined())
		})
	}
}

// TestKagentControllerRightsStayInKagent checks that the kagent controller reads and writes Secrets, ConfigMaps
// and Agents in its own namespace only. The yes rows are controls: a probe that always answers no cannot pass.
func TestKagentControllerRightsStayInKagent(t *testing.T) {
	failDiag(t)
	type check struct {
		args []string
		want bool
	}
	cases := []check{
		{[]string{"list", "agents.api.kagent.dev", "--all-namespaces"}, false},
		{[]string{"get", "namespaces"}, false},
		{[]string{"get", "secrets", "-n", nsKagent}, true},
		{[]string{"list", "configmaps", "-n", nsKagent}, true},
		{[]string{"list", "agents.api.kagent.dev", "-n", nsKagent}, true},
		{[]string{"update", "secrets", "-n", nsKagent}, true},
		{[]string{"create", "configmaps", "-n", nsKagent}, true},
		{[]string{"create", "tokenreviews.authentication.k8s.io"}, true},
	}
	scopes := [][]string{{"-n", nsInference}, {"-n", "ate-system"}, {"-n", "kube-system"}, {"-n", "default"}, {"--all-namespaces"}}
	for _, scope := range scopes {
		for _, resource := range []string{"secrets", "configmaps"} {
			for _, verb := range []string{"get", "list", "watch", "create", "update", "delete"} {
				cases = append(cases, check{append([]string{verb, resource}, scope...), false})
			}
		}
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			args := append([]string{"auth", "can-i"}, tc.args...)
			res := run(t, time.Minute, "kubectl", append(args, "--as="+kagentController)...)
			want := map[bool]string{true: "yes", false: "no"}[tc.want]
			assert.Equal(t, want, strings.TrimSpace(res.stdout), res.combined())
		})
	}
}

// TestKagentUIIsNotInstalled checks that kagent's web UI, which nothing here uses, is not installed.
func TestKagentUIIsNotInstalled(t *testing.T) {
	failDiag(t)
	// Control: the same query finds the controller, so an empty answer below means absent.
	get := []string{"-n", nsKagent, "get", "--ignore-not-found", "-o", "name"}
	require.NotEmpty(t, strings.TrimSpace(kubectl(t, append(get, "deployment/kagent-controller")...)))
	for _, what := range [][]string{
		{"deployment/kagent-ui"},
		{"service/kagent-ui"},
		{"serviceaccount/kagent-ui"},
		{"networkpolicy/kagent-ui"},
		{"pods", "-l", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=ui"},
	} {
		t.Run(strings.Join(what, " "), func(t *testing.T) {
			assert.Empty(t, strings.TrimSpace(kubectl(t, append(slices.Clone(get), what...)...)))
		})
	}
}

// TestPerRequestAgentAdmission checks the allow-list policy on the per-request creator's writes: a thin
// Agent is admitted, and every other shape, name, update and delete of a release Agent is refused by the
// policy and not merely by RBAC. Refusals are server-side dry runs, so a missing policy changes nothing.
func TestPerRequestAgentAdmission(t *testing.T) {
	failDiag(t)
	withRepo := func(url, ref string, extra map[string]any) map[string]any {
		spec := thinAgentSpec(false)
		repo := map[string]any{"url": url, "ref": ref}
		maps.Copy(repo, extra)
		spec["workspace"] = map[string]any{"repositories": []any{repo}}
		return spec
	}
	with := func(key string, value any) map[string]any {
		spec := thinAgentSpec(true)
		spec[key] = value
		return spec
	}
	const workspaceMsg = "spec.workspace: at most one repository"

	t.Run("a thin Agent is admitted", func(t *testing.T) {
		for _, repo := range []bool{true, false} {
			res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, thinAgentSpec(repo)))
			assert.Equal(t, 0, res.code, res.combined())
		}
	})

	refused := []struct {
		name     string
		agent    string
		metadata map[string]any
		spec     map[string]any
		want     string
	}{
		{"an inline template", "", nil, with("template", map[string]any{"inline": map[string]any{
			"modelConfig": map[string]any{"name": "claude-haiku-5-5"}, "systemPrompt": "x",
		}}), "spec.template must be a ref"},
		{"a template the release does not install", "", nil,
			with("template", map[string]any{"ref": map[string]any{"name": "drydock-e2e-other-template"}}), "spec.template must be a ref"},
		{"a release template of an agent that takes no repository", "", nil,
			with("template", map[string]any{"ref": map[string]any{"name": "review"}}), "spec.template must be a ref"},
		{"a level the release does not allow", "", nil,
			with("template", map[string]any{"ref": map[string]any{"name": "sample.high"}}), "spec.template must be a ref"},
		{"egressPolicyRefs", "", nil, with("egressPolicyRefs", []any{map[string]any{"name": "drydock-e2e-egress"}}), "found: egressPolicyRefs"},
		{"the claude-default Harness", "", nil, with("harnessRef", map[string]any{"name": "claude-default"}), "spec.harnessRef must name a Harness"},
		{"the drydock-build Harness", "", nil, with("harnessRef", map[string]any{"name": "drydock-build"}), "spec.harnessRef must name a Harness"},
		{"a non-GitHub host", "", nil, withRepo("https://gitlab.com/a/b", perRequestSHA, nil), workspaceMsg},
		{"a lookalike host", "", nil, withRepo("https://github.com.evil.example/a/b", perRequestSHA, nil), workspaceMsg},
		{"a port on github.com", "", nil, withRepo("https://github.com:8443/a/b", perRequestSHA, nil), workspaceMsg},
		{"a path traversal", "", nil, withRepo("https://github.com/../b", perRequestSHA, nil), workspaceMsg},
		{"a third path segment", "", nil, withRepo("https://github.com/a/b/c", perRequestSHA, nil), workspaceMsg},
		{"a branch ref", "", nil, withRepo(perRequestRepo, "main", nil), workspaceMsg},
		{"a short SHA", "", nil, withRepo(perRequestRepo, "a9e8ca5", nil), workspaceMsg},
		{"an upper-case SHA", "", nil, withRepo(perRequestRepo, strings.ToUpper(perRequestSHA), nil), workspaceMsg},
		{"a credentialRef", "", nil, withRepo(perRequestRepo, perRequestSHA,
			map[string]any{"credentialRef": map[string]any{"name": "drydock-e2e-git", "key": "token"}}), workspaceMsg},
		{"a credentialProvider", "", nil, withRepo(perRequestRepo, perRequestSHA,
			map[string]any{"credentialProvider": map[string]any{"name": "git.example", "path": "a"}}), workspaceMsg},
		{"a name outside the pattern", "sample-copy", nil, thinAgentSpec(true), "not a per-request Agent name"},
		{"a reserved chart name", "subscription-probe", nil, thinAgentSpec(true), "not a per-request Agent name"},
		{"a generated name", "-", map[string]any{"generateName": "dd-run-"}, thinAgentSpec(true), "not a per-request Agent name"},
		{"labels", "", map[string]any{"labels": map[string]any{"app": "x"}}, thinAgentSpec(true), "found: labels"},
		{"Helm ownership annotations", "", map[string]any{"annotations": map[string]any{
			"meta.helm.sh/release-name": "drydock", "meta.helm.sh/release-namespace": nsInference,
		}}, thinAgentSpec(true), "found: annotations"},
		{"finalizers", "", map[string]any{"finalizers": []any{"example.test/hold"}}, thinAgentSpec(true), "found: finalizers"},
		{"ownerReferences", "", map[string]any{"ownerReferences": []any{map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "name": "x", "uid": "00000000-0000-0000-0000-000000000000",
		}}}, thinAgentSpec(true), "found: ownerReferences"},
	}
	for _, tc := range refused {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			name := tc.agent
			switch name {
			case "":
				name = perRequestName(t)
			case "-":
				name = ""
			}
			res := dryRunCreate(t, perRequestCreator, agentManifest(t, name, tc.metadata, tc.spec))
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, perRequestDenied)
			assert.Contains(t, res.stderr, tc.want)
		})
	}

	t.Run("deleting a release Agent is refused", func(t *testing.T) {
		res := kubectlAs(t, perRequestCreator, "", "-n", nsKagent, "delete", "--dry-run=server", "agent.api.kagent.dev/sample")
		assert.NotEqual(t, 0, res.code, res.combined())
		assert.Contains(t, res.stderr, perRequestDenied)
		assert.Contains(t, res.stderr, "refused: DELETE of Agent sample")
	})

	t.Run("updates are refused and the creator deletes its own Agent", func(t *testing.T) {
		// RBAC already refuses the creator an update. This Role, for the test only, lets the request reach
		// admission, so the assertion is that the policy refuses it.
		const role = "drydock-e2e-creator-update"
		cleanup := func() {
			run(t, time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "rolebinding/"+role, "role/"+role)
		}
		cleanup()
		t.Cleanup(cleanup)
		kubectl(t, "-n", nsKagent, "create", "role", role, "--verb=update,patch", "--resource=agents.api.kagent.dev")
		kubectl(t, "-n", nsKagent, "create", "rolebinding", role, "--role="+role, "--serviceaccount=kagent:orchestration-filter")
		eventually(t, time.Minute, 2*time.Second, "the test Role takes effect", func() (bool, string) {
			res := run(t, time.Minute, "kubectl", "-n", nsKagent, "auth", "can-i", "patch", "agents.api.kagent.dev", "--as="+perRequestCreator)
			return strings.TrimSpace(res.stdout) == "yes", res.combined()
		})

		name := perRequestName(t)
		t.Cleanup(func() {
			run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=false", "agent.api.kagent.dev/"+name)
		})
		res := kubectlAs(t, perRequestCreator, agentManifest(t, name, nil, thinAgentSpec(false)), "create", "-f", "-")
		require.Equal(t, 0, res.code, res.combined())

		patch := `{"spec":{"harnessRef":{"name":"kagent-default"},"workspace":{"repositories":[{"url":"` + perRequestRepo + `","ref":"` + perRequestSHA + `"}]}}}`
		for _, tc := range []struct{ agent, want string }{
			{name, "per-request Agents are immutable"},
			{"sample", "refused: UPDATE of Agent sample"},
		} {
			res := kubectlAs(t, perRequestCreator, "", "-n", nsKagent, "patch", "--dry-run=server", "--type=merge",
				"agent.api.kagent.dev/"+tc.agent, "-p", patch)
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, perRequestDenied, tc.agent)
			assert.Contains(t, res.stderr, tc.want, tc.agent)
		}

		res = kubectlAs(t, perRequestCreator, "", "-n", nsKagent, "delete", "--wait=false", "agent.api.kagent.dev/"+name)
		assert.Equal(t, 0, res.code, res.combined())
	})
}

// TestSnapshotAgentAdmission is the second URL form the policy admits, a folder snapshot's, and what comes near
// it, asked as the creating identity by server-side dry run. The policy holds the form with or without a store.
func TestSnapshotAgentAdmission(t *testing.T) {
	failDiag(t)
	const (
		fingerprint = "0123456789abcdef"
		commit      = "90e435c42d21b363c29b80363048f0c1998cbb42"
		base        = "https://drydock-snapshots.kagent.svc"
		good        = base + "/" + fingerprint + "/" + commit
		path        = "/" + fingerprint + "/" + commit
	)
	for _, tc := range []struct {
		name, url, ref string
		admitted       bool
		extra          map[string]any
	}{
		{"a snapshot's URL whose last segment is the ref", good, commit, true, nil},
		{"a public github.com repository", workspaceRepo, workspaceCommit, true, nil},
		{"the controller's host", "https://kagent-controller.kagent.svc" + path, commit, false, nil},
		{"port 8443", base + ":8443" + path, commit, false, nil},
		{"a longer host", base + ".example.com" + path, commit, false, nil},
		{"the full cluster name", base + ".cluster.local" + path, commit, false, nil},
		{"namespace default", "https://drydock-snapshots.default.svc" + path, commit, false, nil},
		{"a trailing slash", good + "/", commit, false, nil},
		{"upper-case hex", base + "/" + fingerprint + "/" + strings.ToUpper(commit), commit, false, nil},
		{"a ref that is not the last segment", good, workspaceCommit, false, nil},
		{"a 64-hex ref", good, strings.Repeat("0", 64), false, nil},
		{"a branch as ref", good, "snapshot", false, nil},
		{"a credentialRef", good, commit, false, map[string]any{"credentialRef": map[string]any{"name": "x", "key": "authorization"}}},
		{"a third path segment", good + "/" + commit, commit, false, nil},
		{"dots in the path", base + "/" + fingerprint + "/.." + path, commit, false, nil},
		{"a 15-hex fingerprint", base + "/" + fingerprint[1:] + "/" + commit, commit, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := map[string]any{"url": tc.url, "ref": tc.ref}
			maps.Copy(repo, tc.extra)
			spec := thinAgentSpec(false)
			spec["workspace"] = map[string]any{"repositories": []any{repo}}
			res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, spec))
			if tc.admitted {
				assert.Equal(t, 0, res.code, res.combined())
				return
			}
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, perRequestDenied)
			assert.Contains(t, res.stderr, "spec.workspace: at most one repository")
		})
	}
}

// TestPerRequestEffortAdmission checks that allowing an agent a level adds exactly one template name,
// "<agent>.<level>", to what the per-request creator may reference: no other dotted name is admitted.
func TestPerRequestEffortAdmission(t *testing.T) {
	requireWorkspaceFixture(t)
	allowSampleEffort(t, workspaceModel, effortDefault, effortChosen)
	create := func(t *testing.T, template string) cmdResult {
		t.Helper()
		spec := thinAgentSpec(true)
		spec["template"] = map[string]any{"ref": map[string]any{"name": template}}
		return dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, spec))
	}
	// The API server takes a moment to apply a changed policy.
	allowed := workspaceAgent + "." + effortChosen
	eventually(t, time.Minute, 2*time.Second, "the policy admits "+allowed, func() (bool, string) {
		res := create(t, allowed)
		return res.code == 0, res.combined()
	})
	for _, template := range []string{
		workspaceAgent + "." + effortDefault, workspaceAgent + ".max", "review." + effortChosen,
		allowed + "." + effortChosen, effortChosen,
	} {
		t.Run(template+" is refused", func(t *testing.T) {
			res := create(t, template)
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, perRequestDenied)
			assert.Contains(t, res.stderr, "spec.template must be a ref")
		})
	}
}

// TestPerRequestPrefixIsReserved checks that no identity but the creator, the cluster admin included, writes
// an Agent with a dd-run- name, whether it names the Agent or has the API server generate the name from
// generateName, while the admin's other Agents are admitted. The policy judges the object's final name.
func TestPerRequestPrefixIsReserved(t *testing.T) {
	failDiag(t)
	for _, tc := range []struct {
		name     string
		agent    string
		metadata map[string]any
	}{
		{"a dd-run- name", perRequestName(t), nil},
		{"a generated dd-run- name", "", map[string]any{"generateName": "dd-run-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := dryRunCreate(t, "", agentManifest(t, tc.agent, tc.metadata, thinAgentSpec(true)))
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, prefixDenied)
			assert.Contains(t, res.stderr, "refused: Agent dd-run-")
			assert.Contains(t, res.stderr, "the dd-run- prefix is reserved")
		})
	}

	res := dryRunCreate(t, "", agentManifest(t, "drydock-e2e-admin-agent", nil, thinAgentSpec(true)))
	assert.Equal(t, 0, res.code, "an admin Agent outside the prefix is admitted: %s", res.combined())
}

// createPerRequestAgent creates a real thin Agent as the per-request creator and deletes it at cleanup.
func createPerRequestAgent(t *testing.T) string {
	t.Helper()
	name := perRequestName(t)
	t.Cleanup(func() {
		run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=false", "agent.api.kagent.dev/"+name)
	})
	res := kubectlAs(t, perRequestCreator, agentManifest(t, name, nil, thinAgentSpec(false)), "create", "-f", "-")
	require.Equal(t, 0, res.code, res.combined())
	return name
}

// agentGone reports whether the Agent no longer exists.
func agentGone(t testing.TB, name string) (bool, string) {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "--ignore-not-found", "-o", "name", "agent.api.kagent.dev/"+name)
	return res.code == 0 && strings.TrimSpace(res.stdout) == "", res.combined()
}

// TestPerRequestAgentFinalizerRemoval checks that a foreground or orphan delete of a per-request Agent
// finishes. Those deletes add a finalizer that the garbage collector removes with an UPDATE under its own
// identity, which the name reservation must let through, but only that: an UPDATE of a live Agent, or of a
// terminating one that changes anything besides its finalizers, is still refused. A ConfigMap that owns
// nothing but blocks the deletion of its owner (blockOwnerDeletion, plus a finalizer of its own) holds an
// Agent in Terminating for as long as the test needs.
func TestPerRequestAgentFinalizerRemoval(t *testing.T) {
	failDiag(t)
	const bound = 3 * time.Minute

	for _, cascade := range []string{"foreground", "orphan"} {
		t.Run("a "+cascade+" delete finishes", func(t *testing.T) {
			name := createPerRequestAgent(t)
			res := run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--cascade="+cascade, "--wait=false", "agent.api.kagent.dev/"+name)
			require.Equal(t, 0, res.code, res.combined())
			eventually(t, bound, 3*time.Second, "the "+cascade+"-deleted Agent is gone", func() (bool, string) { return agentGone(t, name) })
		})
	}

	t.Run("only a finalizer change is open on a terminating Agent", func(t *testing.T) {
		// A live Agent takes no update from anyone but the creator, a finalizer-only one included.
		live := createPerRequestAgent(t)
		agentRefused(t, "agent.api.kagent.dev/"+live, "a finalizer on a live Agent", `{"metadata":{"finalizers":["example.test/hold"]}}`)

		name, holdUID, release := holdAgentTerminating(t)
		agent := "agent.api.kagent.dev/" + name
		refused := func(what, body string) { agentRefused(t, agent, what, body) }

		refused("a spec change", `{"spec":{"harnessRef":{"name":"kagent-default"},"workspace":{"repositories":[{"url":"`+perRequestRepo+`","ref":"`+perRequestSHA+`"}]}}}`)
		refused("a label", `{"metadata":{"labels":{"drydock-e2e":"x"}}}`)
		refused("an annotation", `{"metadata":{"annotations":{"drydock-e2e":"x"}}}`)
		refused("an ownerReference", `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"drydock-e2e-hold-`+
			strings.TrimPrefix(name, "dd-run-")+`","uid":"`+holdUID+`"}]}}`)
		refused("a label beside the finalizer removal", `{"metadata":{"finalizers":null,"labels":{"drydock-e2e":"x"}}}`)
		res := agentPatch(t, agent, `{"metadata":{"finalizers":null}}`)
		assert.Equal(t, 0, res.code, "removing the finalizers of a terminating Agent is admitted: %s", res.combined())

		// Release the hold: the garbage collector removes foregroundDeletion with a real UPDATE.
		release()
		eventually(t, bound, 3*time.Second, "the held Agent is gone once its dependent is", func() (bool, string) { return agentGone(t, name) })
	})
}

// agentPatch asks the API server, as the cluster admin, to admit a merge patch of agent without persisting it.
func agentPatch(t testing.TB, agent, body string) cmdResult {
	t.Helper()
	return kubectlAs(t, "", "", "-n", nsKagent, "patch", "--dry-run=server", "--type=merge", agent, "-p", body)
}

// agentRefused asserts that the name reservation refuses the patch.
func agentRefused(t testing.TB, agent, what, body string) {
	t.Helper()
	res := agentPatch(t, agent, body)
	assert.NotEqual(t, 0, res.code, "%s: %s", what, res.combined())
	assert.Contains(t, res.stderr, prefixDenied, what)
	assert.Contains(t, res.stderr, "the dd-run- prefix is reserved", what)
}

const (
	// holdSettle is the time the garbage collector gets to see the hold ConfigMap before its owner is
	// deleted, and holdRecheck how long a held Agent must stay Terminating to count as held.
	holdSettle  = 5 * time.Second
	holdRecheck = 5 * time.Second
	holdTries   = 3
)

// holdAgentTerminating returns a per-request Agent that is Terminating with its deletion held by a ConfigMap
// that owns nothing and blocks its owner's deletion (blockOwnerDeletion, plus a finalizer of its own), the
// ConfigMap's uid, and a release for the hold. The garbage collector builds its view of the ConfigMap
// asynchronously: an Agent deleted before it has seen the ConfigMap finishes at once and the hold is
// useless. So the delete waits holdSettle after the ConfigMap exists, and an Agent that is gone, or no longer
// Terminating, holdRecheck after the delete counts as a lost race and the whole sequence runs again, up to
// holdTries times.
func holdAgentTerminating(t *testing.T) (name, holdUID string, release func()) {
	t.Helper()
	for try := 1; try <= holdTries; try++ {
		name = createPerRequestAgent(t)
		agent := "agent.api.kagent.dev/" + name
		uid := jsonPath(t, nsKagent, agent, "{.metadata.uid}")
		require.NotEmpty(t, uid)
		holdName := "drydock-e2e-hold-" + strings.TrimPrefix(name, "dd-run-")
		hold, err := json.Marshal(map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{
				"name": holdName, "namespace": nsKagent,
				"finalizers": []any{"example.test/hold"},
				"ownerReferences": []any{map[string]any{
					"apiVersion": "api.kagent.dev/v1alpha3", "kind": "Agent", "name": name, "uid": uid, "blockOwnerDeletion": true,
				}},
			},
		})
		require.NoError(t, err)
		release = func() {
			run(t, time.Minute, "kubectl", "-n", nsKagent, "patch", "--type=merge", "configmap/"+holdName, "-p", `{"metadata":{"finalizers":null}}`)
		}
		t.Cleanup(func() {
			release()
			run(t, time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=false", "configmap/"+holdName)
		})
		res := kubectlAs(t, "", string(hold), "create", "-f", "-")
		require.Equal(t, 0, res.code, res.combined())
		holdUID = jsonPath(t, nsKagent, "configmap/"+holdName, "{.metadata.uid}")
		require.NotEmpty(t, holdUID)

		time.Sleep(holdSettle)
		res = run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--cascade=foreground", "--wait=false", agent)
		require.Equal(t, 0, res.code, res.combined())
		held := func() (bool, string) {
			ts := jsonPath(t, nsKagent, agent, "{.metadata.deletionTimestamp}")
			fin := jsonPath(t, nsKagent, agent, "{.metadata.finalizers}")
			return ts != "" && strings.Contains(fin, "foregroundDeletion"), "deletionTimestamp " + ts + ", finalizers " + fin
		}
		eventually(t, time.Minute, 2*time.Second, "the Agent is Terminating with its deletion held", func() (bool, string) {
			if gone, _ := agentGone(t, name); gone {
				return true, "gone"
			}
			return held()
		})
		time.Sleep(holdRecheck)
		ok, detail := held()
		if ok {
			return name, holdUID, release
		}
		t.Logf("try %d of %d: the garbage collector did not honour the hold (%s); running the sequence again", try, holdTries, detail)
		release()
		eventually(t, 3*time.Minute, 3*time.Second, "the lost-race Agent is gone", func() (bool, string) { return agentGone(t, name) })
	}
	require.FailNow(t, "no Agent was held Terminating", "the garbage collector finished %d deletes that a blocking dependent should have held", holdTries)
	return "", "", nil
}

// TestKagentControllerCannotWriteConfig checks that the kagent controller's identity, which its management API
// writes with, cannot create, change or delete configuration kinds, while the release's Agents stay Ready. The
// rule also names the kagent-tools ServiceAccount as a tripwire; the server is disabled in
// install/values/kagent.yaml, so that account does not exist and TestKagentServiceAccountsAreNotClusterAdmin
// checks its absence.
func TestKagentControllerCannotWriteConfig(t *testing.T) {
	failDiag(t)
	template, err := json.Marshal(map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "AgentTemplate",
		"metadata": map[string]any{"name": "drydock-e2e-controller-template", "namespace": nsKagent},
		"spec":     map[string]any{"modelConfig": map[string]any{"name": "claude-haiku-5-5"}, "systemPrompt": "x"},
	})
	require.NoError(t, err)
	// retried marks a patch or a delete of an existing object: the API server may run admission a second
	// time when its first read of the object was stale, so such a refusal can count twice.
	cases := []struct {
		name    string
		user    string
		stdin   string
		args    []string
		want    string
		retried bool
	}{
		{"create an Agent", kagentController, agentManifest(t, "drydock-e2e-controller-agent", nil, thinAgentSpec(false)),
			[]string{"create", "--dry-run=server", "-f", "-"}, "may not CREATE agents", false},
		{"create an AgentTemplate", kagentController, string(template), []string{"create", "--dry-run=server", "-f", "-"}, "may not CREATE agenttemplates", false},
		{"change an Agent's spec", kagentController, "", []string{"patch", "--dry-run=server", "--type=merge", "agent.api.kagent.dev/sample",
			"-p", `{"spec":{"egressPolicyRefs":[{"name":"drydock-e2e-egress"}]}}`}, "may not UPDATE agents kagent/sample", true},
		{"change a ModelConfig", kagentController, "", []string{"patch", "--dry-run=server", "--type=merge", "modelconfig.api.kagent.dev/claude-opus-5-6",
			"-p", `{"spec":{"model":"drydock-e2e-other"}}`}, "may not UPDATE modelconfigs", true},
		{"delete a ModelConfig", kagentController, "", []string{"delete", "--dry-run=server", "modelconfig.api.kagent.dev/claude-opus-5-6"}, "may not DELETE modelconfigs", true},
		{"delete an Agent", kagentController, "", []string{"delete", "--dry-run=server", "agent.api.kagent.dev/sample"}, "may not DELETE agents", true},
	}

	kubectl(t, "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=3m", "agent.api.kagent.dev/sample")

	// The API server counts every refusal, a server-side dry run included, in a counter that has no series
	// until the first refusal of any policy: a missing family before the cases is zero, and after them it is
	// a failure, never a reason to skip the check. Subtests run in turn, so each refusal's share of the
	// counter is read right after it: one count, or two for a retried request.
	last, _ := controllerDenials(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := kubectlAs(t, tc.user, tc.stdin, append([]string{"-n", nsKagent}, tc.args...)...)
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, controllerDenied)
			assert.Contains(t, res.stderr, tc.want)

			now, exposed := controllerDenials(t)
			require.True(t, exposed, "%s has no series after a refusal by %s", admissionCheckMetric, controllerPolicyName)
			maxCount := 1.0
			if tc.retried {
				maxCount = 2
			}
			assert.GreaterOrEqual(t, now-last, 1.0, "the refusal must be counted")
			assert.LessOrEqual(t, now-last, maxCount, "more than this refusal was counted: the controller met the rule on its own")
			last = now
		})
	}
	kubectl(t, "-n", nsKagent, "wait", "--for=condition=Ready", "--timeout=3m", "agent.api.kagent.dev/sample")

	// The rule must refuse nothing the controller does on its own. A kagent upgrade that starts writing a
	// main resource (a new finalizer, a new kind) would be refused silently. With no deliberate request in
	// flight, the counter must not move over a bounded window, and the controller's log, from its start,
	// must never name the rule. The counter is not compared with its value since the cluster started: it
	// also holds the refusals of earlier runs of this test on a long-lived cluster, and retries.
	time.Sleep(controllerQuietWindow)
	after, exposed := controllerDenials(t)
	require.True(t, exposed, "%s has no series", admissionCheckMetric)
	assert.InDelta(t, last, after, 0, "%s with enforcement_action=deny moved while no refusal was requested", admissionCheckMetric)

	// The whole log is read on purpose. Every refusal this test asks for comes from kubectl --as, which the API
	// server answers without the controller process hearing of it, so a line that names the rule can only come
	// from the controller's own request, at any time since it started (including before this test) and in
	// any component of its log. A narrower filter on error lines would miss a refusal the controller logs at
	// info level or through its client library.
	logArgs := []string{"-n", nsKagent, "logs", "-l", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller",
		"--all-containers", "--tail=-1"}
	assert.NotContains(t, kubectl(t, logArgs...), controllerPolicyName, "the kagent controller met the config-write rule on its own")
	// The log of an earlier container exists only after a restart.
	if prev := run(t, 2*time.Minute, "kubectl", append(logArgs, "--previous")...); prev.code == 0 {
		assert.NotContains(t, prev.stdout, controllerPolicyName, "the previous kagent controller met the config-write rule on its own")
	}
}

// TestKagentControllerFinalizerException checks the one write the controller rule lets through: a SandboxTemplate
// UPDATE that changes nothing but finalizers (how the reconciler adds and removes its preparation finalizer),
// while the same identity's label patch of that SandboxTemplate is refused. The SandboxTemplate is a real one,
// created as the cluster admin with an image digest that exists nowhere, so the controller's preparation of it
// fails and nothing runs; both patches are server-side dry runs and persist nothing.
func TestKagentControllerFinalizerException(t *testing.T) {
	failDiag(t)
	const name = "drydock-e2e-controller-sandbox"
	location := jsonPath(t, nsKagent, "harness.api.kagent.dev/kagent-default", "{.spec.substrate.snapshotPolicy.location}")
	require.NotEmpty(t, location, "the kagent-default Harness must name its snapshot location")
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3", "kind": "SandboxTemplate",
		"metadata": map[string]any{"name": name, "namespace": nsKagent},
		"spec": map[string]any{
			"workload": map[string]any{"image": "registry.invalid/drydock-e2e@sha256:" + strings.Repeat("0", 64)},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "kagent-default"},
				"snapshotPolicy": map[string]any{"location": location},
			},
		},
	})
	require.NoError(t, err)
	resource := "sandboxtemplate.api.kagent.dev/" + name
	t.Cleanup(func() {
		run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=false", resource)
		// The controller removes its finalizer on delete; if it does not, the admin does, so nothing is left behind.
		deadline := time.Now().Add(time.Minute)
		for time.Now().Before(deadline) {
			if res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "--ignore-not-found", "-o", "name", resource); res.code == 0 && strings.TrimSpace(res.stdout) == "" {
				return
			}
			time.Sleep(3 * time.Second)
		}
		run(t, time.Minute, "kubectl", "-n", nsKagent, "patch", "--type=merge", resource, "-p", `{"metadata":{"finalizers":null}}`)
	})
	res := kubectlAs(t, "", string(manifest), "create", "-f", "-")
	require.Equal(t, 0, res.code, res.combined())

	patch := func(body string) cmdResult {
		return kubectlAs(t, kagentController, "", "-n", nsKagent, "patch", "--dry-run=server", "--type=merge", resource, "-p", body)
	}
	t.Run("a finalizer-only update is admitted", func(t *testing.T) {
		res := patch(`{"metadata":{"finalizers":["example.test/e2e"]}}`)
		assert.Equal(t, 0, res.code, res.combined())
		assert.NotContains(t, res.stderr, controllerDenied)
	})
	for _, tc := range []struct{ name, body string }{
		{"a label is refused", `{"metadata":{"labels":{"drydock-e2e":"x"}}}`},
		{"a label beside a finalizer is refused", `{"metadata":{"finalizers":["example.test/e2e"],"labels":{"drydock-e2e":"x"}}}`},
		{"a spec change is refused", `{"spec":{"env":[{"name":"DRYDOCK_E2E","value":"x"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := patch(tc.body)
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Contains(t, res.stderr, controllerDenied)
			assert.Contains(t, res.stderr, "may not UPDATE sandboxtemplates")
		})
	}
}

const (
	admissionCheckMetric  = "apiserver_validating_admission_policy_check_total"
	controllerPolicyName  = "drydock-kagent-controller-no-config-writes"
	controllerQuietWindow = 30 * time.Second
)

// controllerDenials reads the API server's count of refusals by the controller rule, and whether the metric
// family is exposed at all.
func controllerDenials(t testing.TB) (float64, bool) {
	t.Helper()
	total, exposed, err := admissionDenials(kubectl(t, "get", "--raw", "/metrics"), controllerPolicyName)
	require.NoError(t, err)
	return total, exposed
}

// admissionDenials sums admissionCheckMetric over the series of policy whose enforcement_action is deny, from
// Prometheus text. exposed reports whether the metric family appears at all; a family with no series yet
// counts as zero.
func admissionDenials(metrics, policy string) (total float64, exposed bool, err error) {
	policyLabel := regexp.MustCompile(`[{,]policy="` + regexp.QuoteMeta(policy) + `"[,}]`)
	denyLabel := regexp.MustCompile(`[{,]enforcement_action="deny"[,}]`)
	for _, line := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(line, "# TYPE "+admissionCheckMetric+" ") {
			exposed = true
			continue
		}
		if !strings.HasPrefix(line, admissionCheckMetric+"{") {
			continue
		}
		exposed = true
		end := strings.LastIndex(line, "}")
		if end < 0 {
			return 0, exposed, fmt.Errorf("malformed series: %q", line)
		}
		labels, fields := line[:end+1], strings.Fields(line[end+1:])
		if !policyLabel.MatchString(labels) || !denyLabel.MatchString(labels) {
			continue
		}
		if len(fields) == 0 {
			return 0, exposed, fmt.Errorf("series without a value: %q", line)
		}
		v, perr := strconv.ParseFloat(fields[0], 64)
		if perr != nil {
			return 0, exposed, fmt.Errorf("series value %q: %w", fields[0], perr)
		}
		total += v
	}
	return total, exposed, nil
}

func TestAdmissionDenials(t *testing.T) {
	const m = admissionCheckMetric
	policy := controllerPolicyName
	for _, tc := range []struct {
		name    string
		text    string
		total   float64
		exposed bool
		err     bool
	}{
		{"absent", "# TYPE other counter\nother 3\n", 0, false, false},
		{"family with no series", "# TYPE " + m + " counter\n", 0, true, false},
		{"sums the deny series of the policy", "# TYPE " + m + " counter\n" +
			m + `{enforcement_action="deny",error_type="no_error",policy="` + policy + `",policy_binding="` + policy + `"} 4` + "\n" +
			m + `{enforcement_action="deny",error_type="invalid_error",policy="` + policy + `",policy_binding="` + policy + `"} 1` + "\n" +
			m + `{enforcement_action="warn",error_type="no_error",policy="` + policy + `",policy_binding="` + policy + `"} 7` + "\n" +
			m + `{enforcement_action="deny",error_type="no_error",policy="drydock-per-request-agents",policy_binding="` + policy + `"} 9` + "\n",
			5, true, false},
		{"a longer policy name is another policy", m + `{enforcement_action="deny",policy="` + policy + `-2"} 2` + "\n", 0, true, false},
		{"a malformed value", m + `{enforcement_action="deny",policy="` + policy + `"} x` + "\n", 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			total, exposed, err := admissionDenials(tc.text, policy)
			if tc.err {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.InDelta(t, tc.total, total, 0)
			assert.Equal(t, tc.exposed, exposed)
		})
	}
}

// TestAgentQuota checks that the quota on Agents in kagent is in force: the quota controller reports a hard
// limit and the current count for the custom resource.
func TestAgentQuota(t *testing.T) {
	failDiag(t)
	const key = "count/agents.api.kagent.dev"
	eventually(t, 2*time.Minute, 2*time.Second, "the Agent quota reports usage", func() (bool, string) {
		res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", "resourcequota/drydock-agents", "-o", "json")
		if res.code != 0 {
			return false, res.combined()
		}
		var quota struct {
			Spec   struct{ Hard map[string]string }
			Status struct{ Hard, Used map[string]string }
		}
		if err := json.Unmarshal([]byte(res.stdout), &quota); err != nil {
			return false, err.Error()
		}
		hard, used := quota.Status.Hard[key], quota.Status.Used[key]
		n, err := strconv.Atoi(used)
		return hard != "" && hard == quota.Spec.Hard[key] && err == nil && n >= 1,
			fmt.Sprintf("spec %q, status hard %q used %q", quota.Spec.Hard[key], hard, used)
	})
}

// --- Per-request workspace runs through the gateway (WS3) ---
//
// The tests below are new functions only. The chart's HTTPRoute has no path for a per-request Agent and the
// filter derives its name from the verified caller, so a run is reachable through /mcp and nowhere else.

const (
	gatewayCardSuffix = "/.well-known/agent-card.json"
	a2aListFirst      = `{"jsonrpc":"2.0","id":"1","method":"ListTasks","params":{"pageSize":1,"historyLength":0}}`
	a2aSendHello      = `{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"drydock-e2e-mcp-only",` +
		`"role":"ROLE_USER","parts":[{"text":"say hello"}]},"configuration":{"returnImmediately":true}}}`
)

// requireNotRouted requires that the gateway refused a request on its own: a 4xx without the edge marker that
// the route's response filter sets, so the request matched no route and never reached the filter.
func requireNotRouted(t *testing.T, what string, reply gatewayReply) {
	t.Helper()
	t.Logf("%s answered %d", what, reply.status)
	assert.GreaterOrEqual(t, reply.status, 400, what)
	assert.Less(t, reply.status, 500, what)
	assert.Empty(t, reply.edge, "%s reached a route: the response carries the edge marker", what)
	assert.NotContains(t, reply.body, "DRYDOCK-MOCK-OK", what)
}

// TestPerRequestAgentsAreMCPOnly checks that a per-request Agent answers through /mcp (the positive control,
// which fails on a gateway with no workspace routing) and that an A2A POST and a card GET to its path through
// the real gateway route are refused, with every route path of type Exact and none that could name one.
func TestPerRequestAgentsAreMCPOnly(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	run := startWorkspaceRun(ctx, t, c, "describe this repository")
	runName := run.receipt.RunAgent
	settled := settledStats(t)

	t.Run("every route path is Exact and none names a per-request Agent", func(t *testing.T) {
		var route struct {
			Spec struct {
				Rules []struct {
					Matches []struct {
						Path struct {
							Type  string `json:"type"`
							Value string `json:"value"`
						} `json:"path"`
						Method string `json:"method"`
					} `json:"matches"`
				} `json:"rules"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", "httproute.gateway.networking.k8s.io/orchestration", "-o", "json")), &route))
		want, got := map[string]bool{"/mcp": true}, map[string]bool{}
		orchestration := readOrchestrationRelease(t)
		for _, agent := range orchestration.callableAgents() {
			want["/agents/kagent/"+agent] = true
			want["/agents/kagent/"+agent+gatewayCardSuffix] = true
		}
		// The upload path is there for a release with a snapshot store and for no other.
		var uploadMethods, wantUploadMethods []string
		if orchestration.SnapshotImage != "" {
			want[uploadPath], wantUploadMethods = true, []string{http.MethodPost}
		}
		for _, rule := range route.Spec.Rules {
			for _, m := range rule.Matches {
				assert.Equal(t, "Exact", m.Path.Type, m.Path.Value)
				assert.NotContains(t, m.Path.Value, "dd-run-")
				got[m.Path.Value] = true
				if m.Path.Value == uploadPath {
					uploadMethods = append(uploadMethods, m.Method)
				}
			}
		}
		assert.Equal(t, want, got, "the route serves /mcp, the admitted agents' A2A paths and a store's upload path, nothing else")
		assert.Equal(t, wantUploadMethods, uploadMethods, "%s takes POST and nothing else", uploadPath)
	})

	client := gatewayMCPClient(t, orchestratorHeaders(t))
	a2a := func(method, path, body string) gatewayReply {
		return gatewayRequest(ctx, t, client, method, path, map[string]string{"Accept": "application/json", "A2A-Version": "1.0", "Content-Type": "application/json"}, body)
	}
	t.Run("the same A2A requests are served for an admitted agent", func(t *testing.T) {
		card := a2a(http.MethodGet, "/agents/kagent/"+workspaceAgent+gatewayCardSuffix, "")
		assert.Equal(t, http.StatusOK, card.status, card.body)
		assert.Equal(t, []string{"agentgateway"}, card.edge)
		list := a2a(http.MethodPost, "/agents/kagent/"+workspaceAgent, a2aListFirst)
		assert.Equal(t, http.StatusOK, list.status, list.body)
		assert.Equal(t, []string{"agentgateway"}, list.edge)
	})
	t.Run("A2A to the per-request Agent is refused at the gateway", func(t *testing.T) {
		requireNotRouted(t, "the agent card", a2a(http.MethodGet, "/agents/kagent/"+runName+gatewayCardSuffix, ""))
		requireNotRouted(t, "A2A ListTasks", a2a(http.MethodPost, "/agents/kagent/"+runName, a2aListFirst))
		requireNotRouted(t, "A2A SendMessage", a2a(http.MethodPost, "/agents/kagent/"+runName, a2aSendHello))
	})
	assertNoModelCall(t, settled)
	assert.Equal(t, []string{runName}, runAgentNamesIn(t, runName), "the run's Agent is untouched")
}

// TestPerRequestAgentCannotBeNamed checks that, with a live per-request Agent, a caller who passes its name as
// agent is refused permission_denied by every tool that takes an agent, with no model call and no new Agent.
func TestPerRequestAgentCannotBeNamed(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	const text = "describe this repository"
	run := startWorkspaceRun(ctx, t, c, text)
	named := run.receipt
	named.Agent.Name = run.receipt.RunAgent
	settled := settledStats(t)
	agents := runAgentNames(t)

	t.Run("the definition itself is accepted", func(t *testing.T) {
		defer c.as(t)()
		res := c.call(ctx, "list_sessions", map[string]any{"agent": agentArgOf(workspaceAgent)})
		assert.False(t, res.IsError, toolText(res))
	})
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"prepare_invoke", "prepare_invoke", map[string]any{"agent": agentArgOf(named.RunAgent), "message": text}},
		{"prepare_invoke with a workspace", "prepare_invoke", map[string]any{"agent": agentArgOf(named.RunAgent), "message": text, "workspace": pinnedWorkspace()}},
		{"asynchronous invoke_agent", "invoke_agent", invokeArgs(named, text, nil)},
		{"asynchronous invoke_agent with the workspace", "invoke_agent", invokeArgs(named, text, pinnedWorkspace())},
		{"synchronous invoke_agent", "invoke_agent", map[string]any{"agent": agentArgOf(named.RunAgent), "message": text}},
		{"list_sessions", "list_sessions", map[string]any{"agent": agentArgOf(named.RunAgent)}},
		{"a fresh find_invocation", "find_invocation", findArgs(named, nil)},
		{"a fresh find_invocation with the workspace", "find_invocation", findArgs(named, pinnedWorkspace())},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			defer c.as(t)()
			requireRefused(t, c.call(ctx, tc.tool, tc.args), "permission_denied")
		})
	}
	assertNoModelCall(t, settled)
	assert.Equal(t, agents, runAgentNames(t), "no refusal created an Agent")
}

// TestRunSessionsListedOnlyToTheirCaller checks that list_sessions for a definition gives the caller of a
// workspace run that run's session under runs, with the pinned repository and commit, and gives a second caller
// neither a runs key nor any mention of the run's Agent, repository or commit. Neither listing makes a model
// call or creates an Agent.
func TestRunSessionsListedOnlyToTheirCaller(t *testing.T) {
	requireWorkspaceFixture(t)
	c := newGatewayCaller(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	run := startWorkspaceRun(ctx, t, c, "describe this repository")
	settled := settledStats(t)
	agents := runAgentNames(t)
	list := map[string]any{"agent": agentArgOf(workspaceAgent)}

	t.Run("the caller of the run finds it", func(t *testing.T) {
		defer c.as(t)()
		type found struct {
			ID        string       `json:"id"`
			Agent     string       `json:"agent"`
			Workspace workspaceArg `json:"workspace"`
		}
		got := decodeSuccess[struct {
			Runs []found `json:"runs"`
		}](t, c.call(ctx, "list_sessions", list))
		assert.Contains(t, got.Runs, found{
			ID: run.task.SessionID, Agent: nsKagent + "/" + run.receipt.RunAgent, Workspace: *pinnedWorkspace(),
		})
	})
	t.Run("another caller is told nothing of it", func(t *testing.T) {
		other := gatewayMCPClient(t, map[string]string{"Authorization": "Bearer " + mintScopedToken(t, "drydock-e2e-other", "10m")})
		callCtx, done := context.WithTimeout(ctx, callBudget)
		defer done()
		s, err := connectGatewayMCP(callCtx, orchestrationOrigin(t)+"/mcp", other)
		require.NoError(t, err, "MCP initialization as the second caller failed")
		defer func() { _ = s.Close() }()
		res, err := s.CallTool(callCtx, &mcp.CallToolParams{Name: "list_sessions", Arguments: list})
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		structured := decodeSuccess[map[string]any](t, res)
		assert.NotContains(t, structured, "runs")
		assert.NotContains(t, structured, "runs_truncated")
		assert.NotContains(t, structured, "runs_unavailable", "the runs were read, so their absence means something")
		whole := mustJSON(t, res)
		for _, secret := range []string{run.receipt.RunAgent, run.task.SessionID, workspaceRepo, workspaceCommit} {
			assert.NotContains(t, whole, secret)
		}
	})
	assertNoModelCall(t, settled)
	assert.Equal(t, agents, runAgentNames(t), "no listing created an Agent")
}

var (
	structuredPostStatus = regexp.MustCompile(`\bstatus="([0-9]{3})[ "]`)
	plainPostStatus      = regexp.MustCompile(`\bPOST https?://\S+ ([0-9]{3}) `)
)

// postStatus is the HTTP status of the last POST that a kubectl run logged at -v=6, in either format client-go
// has used for it (key=value pairs with verb="POST", or "POST <url> <status> in <n> milliseconds"), and whether
// there was one.
func postStatus(log string) (int, bool) {
	var last string
	for _, line := range strings.Split(log, "\n") {
		re := plainPostStatus
		if strings.Contains(line, `verb="POST"`) {
			re = structuredPostStatus
		}
		if m := re.FindStringSubmatch(line); m != nil {
			last = m[1]
		}
	}
	status, err := strconv.Atoi(last)
	return status, err == nil
}

func TestPostStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		log  string
		want int
		ok   bool
	}{
		{"the structured format", `I1220 10:00:00.1 1 round_trippers.go:632] "Response" verb="POST" url="https://127.0.0.1:1/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents?dryRun=All&fieldManager=kubectl-create" status="422 Unprocessable Entity" milliseconds=9`, 422, true},
		{"the plain format", "I1220 10:00:00.1 1 round_trippers.go:553] POST https://127.0.0.1:1/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents?dryRun=All 201 Created in 9 milliseconds", 201, true},
		{"the last POST wins", "POST https://h/a 403 Forbidden in 1 milliseconds\nPOST https://h/b 422 Unprocessable Entity in 2 milliseconds\n", 422, true},
		{"a GET is not a POST", `"Response" verb="GET" url="https://127.0.0.1:1/api" status="200 OK" milliseconds=1`, 0, false},
		{"no log", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := postStatus(tc.log)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// createAsFilter creates manifest as the filter's ServiceAccount (a dry run or for real) with request logging on,
// and returns the HTTP status the API server answered the POST with.
func createAsFilter(t testing.TB, manifest string, dryRun bool) (cmdResult, int) {
	t.Helper()
	args := []string{"create", "-v=6", "-o", "name", "-f", "-"}
	if dryRun {
		args = append(args, "--dry-run=server")
	}
	res := kubectlAs(t, perRequestCreator, manifest, args...)
	status, ok := postStatus(res.stderr)
	require.True(t, ok, "kubectl logged no POST response\n%s", res.stderr)
	return res, status
}

// TestPerRequestCanaryDenialStatus pins what the filter's admission canary reads: a dry-run create of the thin
// Agent plus one forbidden label, as the filter's identity, is denied with HTTP 422 by the
// per-request policy, whose text names the policy and the finding "found: labels". The same Agent without the
// label is admitted (201). The canary treats anything else, a 201 included, as admission not enforcing.
func TestPerRequestCanaryDenialStatus(t *testing.T) {
	failDiag(t)
	before := runAgentNames(t)
	thin := agentManifest(t, perRequestName(t), nil, thinAgentSpec(true))
	canary := agentManifest(t, perRequestName(t), map[string]any{"labels": map[string]any{"drydock-admission-canary": "true"}}, thinAgentSpec(true))

	t.Run("the thin Agent is admitted", func(t *testing.T) {
		res, status := createAsFilter(t, thin, true)
		assert.Equal(t, 0, res.code, res.combined())
		assert.Equal(t, http.StatusCreated, status)
	})
	t.Run("the canary is denied with 422 by the policy", func(t *testing.T) {
		res, status := createAsFilter(t, canary, true)
		assert.NotEqual(t, 0, res.code, res.combined())
		assert.Equal(t, http.StatusUnprocessableEntity, status, res.stderr)
		assert.Contains(t, res.stderr, perRequestDenied)
		assert.Contains(t, res.stderr, "found: labels")
	})
	assert.Equal(t, before, runAgentNames(t), "a dry run persists nothing")
}

// TestPerRequestFilterCreatesOnlyThinAgents checks, as the filter's own ServiceAccount and with real creates (no
// dry run), that every Agent that is not the thin shape is refused by the policy with a 422 and persisted
// nothing, so a compromised filter cannot create more than the filter's own code does. It fails if the
// allow-list is widened. The thin Agent is admitted as the positive control.
func TestPerRequestFilterCreatesOnlyThinAgents(t *testing.T) {
	failDiag(t)
	baseline(t)
	before := runAgentNames(t)
	with := func(key string, value any) map[string]any {
		spec := thinAgentSpec(true)
		spec[key] = value
		return spec
	}
	badRepo := func(url, ref string) map[string]any {
		spec := thinAgentSpec(false)
		spec["workspace"] = map[string]any{"repositories": []any{map[string]any{"url": url, "ref": ref}}}
		return spec
	}
	t.Run("a thin Agent is admitted", func(t *testing.T) {
		res, status := createAsFilter(t, agentManifest(t, perRequestName(t), nil, thinAgentSpec(true)), true)
		assert.Equal(t, 0, res.code, res.combined())
		assert.Equal(t, http.StatusCreated, status)
	})
	for _, tc := range []struct {
		name     string
		agent    string
		metadata map[string]any
		spec     map[string]any
	}{
		{"an inline template", "", nil, with("template", map[string]any{"inline": map[string]any{
			"modelConfig": map[string]any{"name": "claude-haiku-5-5"}, "systemPrompt": "x",
		}})},
		{"an egress policy", "", nil, with("egressPolicyRefs", []any{map[string]any{"name": "drydock-e2e-egress"}})},
		{"the claude-default Harness", "", nil, with("harnessRef", map[string]any{"name": "claude-default"})},
		{"a repository on another host", "", nil, badRepo("https://gitlab.com/a/b", perRequestSHA)},
		{"a branch as the ref", "", nil, badRepo(perRequestRepo, "main")},
		{"a label", "", map[string]any{"labels": map[string]any{"app": "x"}}, thinAgentSpec(true)},
		{"an annotation", "", map[string]any{"annotations": map[string]any{"drydock-e2e": "x"}}, thinAgentSpec(true)},
		{"a finalizer", "", map[string]any{"finalizers": []any{"example.test/hold"}}, thinAgentSpec(true)},
		{"a name outside the pattern", "drydock-e2e-not-a-run", nil, thinAgentSpec(true)},
	} {
		t.Run(tc.name+" is refused and persists nothing", func(t *testing.T) {
			name := tc.agent
			if name == "" {
				name = perRequestName(t)
			}
			t.Cleanup(func() {
				run(t, 2*time.Minute, "kubectl", "-n", nsKagent, "delete", "--ignore-not-found", "--wait=false", "agent.api.kagent.dev/"+name)
			})
			res, status := createAsFilter(t, agentManifest(t, name, tc.metadata, tc.spec), false)
			assert.NotEqual(t, 0, res.code, res.combined())
			assert.Equal(t, http.StatusUnprocessableEntity, status, res.stderr)
			assert.Contains(t, res.stderr, perRequestDenied)
			gone, detail := agentGone(t, name)
			assert.True(t, gone, "the refused Agent must not exist: %s", detail)
		})
	}
	assert.Equal(t, before, runAgentNames(t), "no Agent was created")
	assertKagentUnchanged(t)
}

// --- The cluster-wide admission policies ---

// clusterPolicyRequest is kubectlAs that also counts, for TestMain, a response naming one of the two cluster-wide
// policies. The API server counts each of these refusals once: a server-side dry run evaluates admission once, and
// so does a proxy connection. A persisted update can be evaluated twice, so the refused updates here are dry runs.
func clusterPolicyRequest(t testing.TB, user, manifest string, args ...string) cmdResult {
	t.Helper()
	res := kubectlAs(t, user, manifest, args...)
	for _, policy := range []string{ownerNamesPolicy, gcProxyPolicy} {
		if strings.Contains(res.stderr, refusalBy(policy)) {
			observedRefusals.Add(1)
		}
	}
	return res
}

// refusalBy is how the API server names a policy in a refusal.
func refusalBy(policy string) string { return "ValidatingAdmissionPolicy '" + policy + "'" }

// ownedConfigMap is a ConfigMap whose one owner, if ownerName is set, is a ConfigMap of that name.
func ownedConfigMap(t testing.TB, namespace, name, ownerName, ownerUID string) string {
	t.Helper()
	meta := map[string]any{"name": name, "namespace": namespace}
	if ownerName != "" {
		meta["ownerReferences"] = []any{map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap", "name": ownerName, "uid": ownerUID,
		}}
	}
	return string(mustJSON(t, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta}))
}

// TestOwnerReferenceNamesAdmission checks that a create or an update whose owner name is not a valid object name
// is refused, and that an object with a real owner, or with none, is admitted.
func TestOwnerReferenceNamesAdmission(t *testing.T) {
	failDiag(t)
	const (
		message = "ownerReferences[].name must be a valid object name (no '/', '%', '.', '..')"
		noUID   = "00000000-0000-0000-0000-000000000000"
		owner   = "drydock.e2e.owner"
		unowned = "unowned"
	)
	namespace := "drydock-e2e-owners-" + randHex(t, 4)
	t.Cleanup(func() {
		run(t, 2*time.Minute, "kubectl", "delete", "--ignore-not-found", "--wait=false", "namespace/"+namespace)
	})
	kubectl(t, "create", "namespace", namespace)

	create := func(t *testing.T, manifest string) {
		t.Helper()
		res := clusterPolicyRequest(t, "", manifest, "create", "-f", "-")
		require.Zero(t, res.code, res.combined())
	}
	create(t, ownedConfigMap(t, namespace, owner, "", ""))
	uid := jsonValue(t, namespace, "configmap/"+owner, "{.metadata.uid}")
	require.NotEmpty(t, uid)

	t.Run("an object with a real owner whose name has dots is admitted", func(t *testing.T) {
		create(t, ownedConfigMap(t, namespace, "owned", owner, uid))
	})
	t.Run("an object with no owner is admitted", func(t *testing.T) {
		create(t, ownedConfigMap(t, namespace, unowned, "", ""))
	})

	refused := func(t *testing.T, res cmdResult) {
		t.Helper()
		assert.NotZero(t, res.code, res.combined())
		assert.Contains(t, res.stderr, refusalBy(ownerNamesPolicy))
		assert.Contains(t, res.stderr, message)
	}
	for _, name := range []string{"a/b", "a%2Fb", ".", ".."} {
		t.Run("a create with the owner name "+strconv.Quote(name)+" is refused", func(t *testing.T) {
			refused(t, clusterPolicyRequest(t, "", ownedConfigMap(t, namespace, "refused", name, noUID),
				"create", "--dry-run=server", "-f", "-"))
		})
	}
	t.Run("an update that adds such an owner is refused", func(t *testing.T) {
		patch := `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"a/b","uid":"` +
			noUID + `"}]}}`
		refused(t, clusterPolicyRequest(t, "", "", "-n", namespace, "patch", "--dry-run=server", "--type=merge",
			"configmap/"+unowned, "-p", patch))
	})
}

// TestGarbageCollectorProxyAdmission checks that the garbage collector's ServiceAccount and
// kube-controller-manager are refused the pods, services and nodes proxy subresources, and that the policy
// refuses nobody else. The names asked for do not exist: admission answers before the lookup.
func TestGarbageCollectorProxyAdmission(t *testing.T) {
	failDiag(t)
	const (
		collector = "system:serviceaccount:kube-system:generic-garbage-collector"
		manager   = "system:kube-controller-manager"
		message   = "the garbage collector does not use proxy subresources"
		absent    = "drydock-e2e-absent"
	)
	// past is the API server's answer to a request that admission let through. For a Service it is about endpoints.
	for _, tc := range []struct{ resource, path, past string }{
		{"services", "/api/v1/namespaces/default/services/" + absent + "/proxy/",
			`no endpoints available for service "` + absent + `"`},
		{"pods", "/api/v1/namespaces/default/pods/" + absent + "/proxy/", `"` + absent + `" not found`},
		{"nodes", "/api/v1/nodes/" + absent + "/proxy/", `"` + absent + `" not found`},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			get := func(t *testing.T, user string, flags ...string) cmdResult {
				t.Helper()
				return clusterPolicyRequest(t, user, "", append([]string{"get", "--raw", tc.path}, flags...)...)
			}
			t.Run("the garbage collector is refused", func(t *testing.T) {
				res := get(t, collector)
				assert.NotZero(t, res.code, res.combined())
				assert.Contains(t, res.stderr, refusalBy(gcProxyPolicy))
				assert.Contains(t, res.stderr, message)
			})
			t.Run("kube-controller-manager is refused", func(t *testing.T) {
				// Its own role may grant no proxy, and then RBAC answers before admission does. RBAC lets this group
				// through, so the policy, which matches on the user name alone, has to refuse.
				res := get(t, manager, "--as-group=system:masters")
				assert.NotZero(t, res.code, res.combined())
				assert.Contains(t, res.stderr, refusalBy(gcProxyPolicy))
				assert.Contains(t, res.stderr, message)
			})
			t.Run("the cluster admin is not refused by the policy", func(t *testing.T) {
				res := get(t, "")
				assert.NotContains(t, res.stderr, refusalBy(gcProxyPolicy))
				assert.Contains(t, res.stderr, tc.past)
			})
		})
	}
}

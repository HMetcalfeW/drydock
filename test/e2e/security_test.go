//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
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

// mintToken returns a short-lived token for the drydock-orchestrator ServiceAccount.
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

// probeConnect reports whether the probe pod can open a TCP connection to host:port within 5 s.
// The probe runs bash's /dev/tcp inside the pod, so it needs no extra tool in the image.
func probeConnect(t testing.TB, namespace, host string, port int) bool {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "-n", namespace, "exec", probePod, "--",
		"timeout", "5", "bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", host, port))
	return res.code == 0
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

// TestNetworkPoliciesIsolateTheStack checks that a pod in `default`, and an unlabelled pod in
// `kagent` itself, reach neither the controller, the gateways, the mock, the filter nor the UI, by Service address or by
// pod address, while they still reach the Kubernetes API (so a failure to connect is the policy,
// not a broken probe). The `kagent` probe fails a policy widened to every pod in that namespace.
func TestNetworkPoliciesIsolateTheStack(t *testing.T) {
	failDiag(t)
	// The kagent chart's own PostgreSQL image has bash; reusing it needs no extra pull.
	image := jsonValue(t, nsKagent, "deploy/kagent-postgresql", "{.spec.template.spec.containers[0].image}")
	apiIP := jsonValue(t, "default", "svc/kubernetes", "{.spec.clusterIP}")

	targets := []struct {
		name, ns, svc, podSelector string
		port                       int
	}{
		{"controller", nsKagent, "svc/kagent-controller", "app.kubernetes.io/name=kagent,app.kubernetes.io/component=controller", 8083},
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
	for _, from := range []string{"default", nsKagent} {
		t.Run("from "+from, func(t *testing.T) {
			cleanup := func() {
				run(t, 2*time.Minute, "kubectl", "-n", from, "delete", "--ignore-not-found", "--wait=false", "pod/"+probePod)
			}
			cleanup()
			t.Cleanup(cleanup)
			kubectl(t, "-n", from, "run", probePod, "--image", image, "--image-pull-policy=IfNotPresent",
				"--restart=Never", "--command", "--", "sleep", "600")
			kubectl(t, "-n", from, "wait", "--for=condition=Ready", "--timeout=3m", "pod/"+probePod)
			require.True(t, probeConnect(t, from, apiIP, 443), "control: the probe must reach the Kubernetes API Service")

			for _, tg := range targets {
				svcIP := jsonValue(t, tg.ns, tg.svc, "{.spec.clusterIP}")
				podIP := strings.TrimSpace(kubectl(t, "-n", tg.ns, "get", "pods", "-l", tg.podSelector,
					"-o", "jsonpath={.items[0].status.podIP}"))
				require.NotEmpty(t, svcIP, tg.name)
				require.NotEmpty(t, podIP, tg.name)
				t.Run(tg.name+" by Service address", func(t *testing.T) {
					assert.False(t, probeConnect(t, from, svcIP, tg.port), "%s:%d must be unreachable from %s", svcIP, tg.port, from)
				})
				t.Run(tg.name+" by pod address", func(t *testing.T) {
					assert.False(t, probeConnect(t, from, podIP, tg.port), "%s:%d must be unreachable from %s", podIP, tg.port, from)
				})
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
		{"list agents", []string{"list", "agents.api.kagent.dev"}, true},
		{"get secrets", []string{"get", "secrets"}, false},
		{"get another Service", []string{"get", "service/kagent-ui"}, false},
		{"mint another ServiceAccount's token", []string{"create", "serviceaccounts/default", "--subresource=token"}, false},
		{"exec into pods", []string{"create", "pods", "--subresource=exec"}, false},
		{"delete agents", []string{"delete", "agents.api.kagent.dev"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

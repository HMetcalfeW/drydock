//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proxyBase is the kubectl proxy address ("http://127.0.0.1:PORT"). Requests go through the API
// server's Service proxy, so the gateway and the mock need no port-forward. kubectl proxy is used
// rather than `kubectl get --raw` because kubectl replaces the body of a 404 with a generic
// message, and the allow-list test must see the gateway's own model_not_found body.
var proxyBase string

// startProxy runs `kubectl proxy` on a free port and returns a stop function.
func startProxy() (stop func(), err error) {
	root, err := findRoot()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "proxy", "--port=0", "--address=127.0.0.1")
	cmd.Dir = root
	cmd.Env = baseEnv(root)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start kubectl proxy: %w", err)
	}
	stop = func() {
		cancel()
		_ = cmd.Wait()
	}
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(out).ReadString('\n')
		line <- s
		_, _ = io.Copy(io.Discard, out)
	}()
	select {
	case s := <-line:
		_, addr, ok := strings.Cut(s, "Starting to serve on ")
		if !ok {
			stop()
			return nil, fmt.Errorf("unexpected kubectl proxy output %q", s)
		}
		proxyBase = "http://" + strings.TrimSpace(addr)
		return stop, nil
	case <-time.After(30 * time.Second):
		stop()
		return nil, errors.New("kubectl proxy did not start within 30s")
	}
}

// findRoot is repoRoot without a testing.TB, for TestMain.
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// baseEnv is the standard command environment for TestMain.
func baseEnv(root string) []string {
	env := []string{
		"PATH=" + filepath.Join(root, ".bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KUBECONFIG=" + filepath.Join(root, ".kube", "config"),
	}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, "KUBECONFIG=") {
			env = append(env, kv)
		}
	}
	return env
}

func serviceURL(svc, path string) string {
	return serviceURLAt(svc, 8080, path)
}

// serviceURLAt is serviceURL for a Service port other than 8080, such as the gateway's decisions
// listener on 8081.
func serviceURLAt(svc string, port int, path string) string {
	return fmt.Sprintf("%s/api/v1/namespaces/%s/services/http:%s:%d/proxy%s", proxyBase, nsInference, svc, port, path)
}

func httpDo(t testing.TB, method, url string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

// chat posts one chat completion to the gateway.
func chat(t testing.TB, model string, stream bool) (int, string) {
	t.Helper()
	req := map[string]any{
		"model":    model,
		"messages": []map[string]string{{"role": "user", "content": "say hello"}},
	}
	if stream {
		req["stream"] = true
		req["stream_options"] = map[string]bool{"include_usage": true}
	}
	return httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"), mustJSON(t, req))
}

type mockStructuredOutputLast struct {
	Type         string `json:"type"`
	Name         string `json:"name,omitempty"`
	Strict       *bool  `json:"strict,omitempty"`
	SchemaSHA256 string `json:"schema_sha256,omitempty"`
}

type mockStructuredOutputStats struct {
	Requests int                       `json:"requests"`
	Last     *mockStructuredOutputLast `json:"last,omitempty"`
}

// mockStats is the mock's GET /stats document.
type mockStats struct {
	ChatCompletions  int                        `json:"chat_completions"`
	ViaGateway       int                        `json:"via_gateway"`
	Streamed         int                        `json:"streamed"`
	Models           map[string]int             `json:"models"`
	StructuredOutput *mockStructuredOutputStats `json:"structured_output,omitempty"`
}

func readStats(t testing.TB) mockStats {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var s mockStats
	require.NoError(t, json.Unmarshal([]byte(body), &s), body)
	if s.Models == nil {
		s.Models = map[string]int{}
	}
	return s
}

func assertOtherModelsUnmoved(t testing.TB, before, after mockStats, skip string) {
	t.Helper()
	seen := map[string]bool{}
	for m := range before.Models {
		seen[m] = true
	}
	for m := range after.Models {
		seen[m] = true
	}
	for m := range seen {
		if m == skip {
			continue
		}
		assert.Equal(t, before.Models[m], after.Models[m], "counter for %s must not move", m)
	}
}

// chatContent extracts the assistant text from a non-stream reply or an SSE stream.
func chatContent(t testing.TB, body string, stream bool) string {
	t.Helper()
	if !stream {
		var r struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &r), body)
		require.NotEmpty(t, r.Choices, body)
		return r.Choices[0].Message.Content
	}
	var sb strings.Builder
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &c), data)
		for _, ch := range c.Choices {
			sb.WriteString(ch.Delta.Content)
		}
	}
	return sb.String()
}

// waitGatewayMock waits until the gateway serves the mock again after a profile change, since the
// data plane picks up configuration slightly after the resources report Accepted.
func waitGatewayMock(t testing.TB) {
	t.Helper()
	eventually(t, 2*time.Minute, 2*time.Second, "gateway routes to the mock", func() (bool, string) {
		status, body := chat(t, models[0], false)
		return status == http.StatusOK && strings.Contains(body, "DRYDOCK-MOCK-OK"), fmt.Sprintf("%d %s", status, body)
	})
}

func TestGatewayServesEachModel(t *testing.T) {
	failDiag(t)
	for _, model := range models {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", model, stream), func(t *testing.T) {
				before := readStats(t)
				const calls = 2
				for range calls {
					status, body := chat(t, model, stream)
					require.Equal(t, http.StatusOK, status, body)
					assert.Equal(t, fmt.Sprintf(markerFmt, model), chatContent(t, body, stream))
				}
				after := readStats(t)
				assert.Equal(t, before.Models[model]+calls, after.Models[model], "model counter")
				assert.Equal(t, before.ViaGateway+calls, after.ViaGateway, "via_gateway")
				assert.Equal(t, before.ChatCompletions+calls, after.ChatCompletions, "chat_completions")
				assertOtherModelsUnmoved(t, before, after, model)
			})
		}
	}
}

func TestGatewayListsModels(t *testing.T) {
	failDiag(t)
	status, body := httpDo(t, http.MethodGet, serviceURL("inference-gateway", "/v1/models"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &list), body)
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	// Whether /v1/models on 8080 also lists a model attached only to the 8081 listener is unverified. The
	// decision model may appear; any other extra id, or a missing chat model, fails.
	decisionModel := mockDecisionModel(t)
	if i := slices.Index(ids, decisionModel); i >= 0 {
		t.Logf("%s is listed on 8080 though it is not routable there (decisions are served on 8081 only)", decisionModel)
		ids = slices.Delete(ids, i, i+1)
	}
	assert.ElementsMatch(t, models, ids)
}

func TestGatewayRejectsUnknownModel(t *testing.T) {
	failDiag(t)
	for _, model := range []string{"claude-opus-4", "claude-opus-5-6-20261101", "gpt-4o", ""} {
		t.Run(fmt.Sprintf("model=%q", model), func(t *testing.T) {
			before := readStats(t)
			status, body := chat(t, model, false)
			assert.Equal(t, http.StatusNotFound, status, body)
			assert.Contains(t, body, "model_not_found")
			after := readStats(t)
			assert.Equal(t, before, after, "the mock must not be reached")
		})
	}
}

// The access log holds text that the caller chose. As JSON, a line break in it is escaped, so it cannot
// start a line of its own.
func TestInferenceAccessLogKeepsRequestTextOnOneLine(t *testing.T) {
	failDiag(t)
	marker := "drydock-log-" + randHex(t, 8)
	sent := "mp3\n" + marker + " forged=true"
	// The mock does not serve this path, so the status does not matter. The gateway logs the request.
	httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/audio/speech"),
		mustJSON(t, map[string]any{"model": models[0], "encoding_format": sent}))

	// The marker has to show up: if the gateway stops logging this text, the test proves nothing and fails.
	line, entry := accessLogEntry(t, marker)
	assert.False(t, strings.HasPrefix(line, marker), "request text started a log line: %s", line)
	assert.Equal(t, []any{sent}, entry["gen_ai.request.encoding_formats"])

	// `make diag` reads these keys at the top level of the line (request_log in hack/diag.sh). The log
	// carries the seed, so it marks this test's own answered request.
	seed := time.Now().Unix()
	status, body := httpDo(t, http.MethodPost, serviceURL("inference-gateway", "/v1/chat/completions"),
		mustJSON(t, map[string]any{
			"model":    models[0],
			"messages": []map[string]string{{"role": "user", "content": "say hello"}},
			"seed":     seed,
		}))
	require.Equal(t, http.StatusOK, status, body)
	line, entry = accessLogEntry(t, fmt.Sprintf(`"gen_ai.request.seed":%d`, seed))
	for _, key := range []string{"time", "level", "route", "duration"} {
		assert.IsType(t, "", entry[key], "%s in %s", key, line)
	}
	assert.Equal(t, "request", entry["scope"], line)
	assert.Equal(t, models[0], entry["agw.ai.original_model"], line)
	assert.EqualValues(t, http.StatusOK, entry["http.status"], line)
	assert.Equal(t, []any{"stop"}, entry["gen_ai.response.finish_reasons"], line)
	assert.EqualValues(t, 8, entry["gen_ai.usage.output_tokens"], "the mock's completion tokens: %s", line)
	assert.NotContains(t, entry, "reason", "an answered request has no error reason: %s", line)
}

// accessLogEntry waits for the one line of the inference gateway's log that holds marker.
func accessLogEntry(t *testing.T, marker string) (string, map[string]any) {
	t.Helper()
	var marked []string
	eventually(t, 30*time.Second, time.Second, "the access log holds "+marker, func() (bool, string) {
		// Without --tail, a selector returns ten lines of each pod.
		logs := kubectl(t, "-n", nsInference, "logs", "-l", "gateway.networking.k8s.io/gateway-name=inference-gateway",
			"--since=5m", "--tail=-1")
		marked = nil
		for _, line := range strings.Split(logs, "\n") {
			if strings.Contains(line, marker) {
				marked = append(marked, line)
			}
		}
		return len(marked) > 0, "no line holds " + marker
	})
	require.Len(t, marked, 1, "lines that hold %s", marker)
	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(marked[0]), &entry), "the line is not a JSON object: %s", marked[0])
	return marked[0], entry
}

func TestInferenceGatewayServiceIsClusterIP(t *testing.T) {
	failDiag(t)

	var svc struct {
		Spec struct {
			Type        string   `json:"type"`
			ExternalIPs []string `json:"externalIPs"`
			Ports       []struct {
				Port int `json:"port"`
			} `json:"ports"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsInference, "get", "svc/inference-gateway", "-o", "json")), &svc))
	assert.Equal(t, "ClusterIP", svc.Spec.Type)
	assert.Empty(t, svc.Spec.ExternalIPs)
	ports := make([]int, 0, len(svc.Spec.Ports))
	for _, p := range svc.Spec.Ports {
		ports = append(ports, p.Port)
	}
	assert.Contains(t, ports, 8080)
	assert.Contains(t, ports, 8081, "the decisions listener's port, which the mock profile's decision model needs")

	type parametersRef struct {
		Group string `json:"group"`
		Kind  string `json:"kind"`
		Name  string `json:"name"`
	}
	var gw struct {
		Spec struct {
			Infrastructure struct {
				ParametersRef parametersRef `json:"parametersRef"`
			} `json:"infrastructure"`
			Listeners []struct {
				Name string `json:"name"`
				Port int    `json:"port"`
			} `json:"listeners"`
		} `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(
		[]byte(kubectl(t, "-n", nsInference, "get", "gateway.gateway.networking.k8s.io/inference-gateway", "-o", "json")),
		&gw,
	))
	assert.Equal(t, parametersRef{
		Group: "agentgateway.dev",
		Kind:  "AgentgatewayParameters",
		Name:  "inference-gateway",
	}, gw.Spec.Infrastructure.ParametersRef)

	listeners := map[string]int{}
	for _, l := range gw.Spec.Listeners {
		listeners[l.Name] = l.Port
	}
	assert.Equal(t, map[string]int{"http": 8080, "decisions": 8081}, listeners, "the chat listener and the decisions listener")
}
